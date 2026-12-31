// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build (linux && bpf) || (windows && npm)

package tracer

import (
	"fmt"
	"sync"
	"time"

	lru "github.com/hashicorp/golang-lru/v2"
	"github.com/prometheus/client_golang/prometheus"
	"golang.org/x/time/rate"

	"github.com/DataDog/datadog-agent/comp/core/telemetry/def"
	telemetryimpl "github.com/DataDog/datadog-agent/comp/core/telemetry/impl"
	"github.com/DataDog/datadog-agent/pkg/network/events"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

const (
	// the queue is oversized to account for the procfs snapshot when system-probe starts.
	// these are pointers, so the memory cost is not severe
	maxProcessQueueLen = 2048
	// maxProcessListSize is the max size of a processList
	maxProcessListSize     = 3
	processCacheModuleName = "network_tracer__process_cache"
	defaultExpiry          = 2 * time.Minute

	// procfsRetryInterval is how long a PID that procfs could not recover waits
	// before a cache miss for it reads procfs again.
	procfsRetryInterval = defaultExpiry
	// procfsLookupsPerSecond and procfsLookupBurst cap the procfs reads that
	// cache misses cause across all PIDs, so a burst of misses for short-lived
	// or exited processes can't turn into a procfs storm on the connection path.
	procfsLookupsPerSecond = 50
	procfsLookupBurst      = 100
)

var processCacheTelemetry = struct {
	cacheEvicts   telemetry.Counter
	cacheLength   *prometheus.Desc
	eventsDropped telemetry.Counter
	eventsSkipped telemetry.Counter

	procfsRecoveries        telemetry.Counter
	procfsRecoveryFailures  telemetry.Counter
	procfsRecoveryThrottled telemetry.Counter
}{
	telemetryimpl.GetCompatComponent().NewCounter(processCacheModuleName, "cache_evicts", []string{}, "Counter measuring the number of evictions in the process cache"),
	prometheus.NewDesc(processCacheModuleName+"__cache_length", "Gauge measuring the current size of the process cache", nil, nil),
	telemetryimpl.GetCompatComponent().NewCounter(processCacheModuleName, "events_dropped", []string{}, "Counter measuring the number of dropped process events"),
	telemetryimpl.GetCompatComponent().NewCounter(processCacheModuleName, "events_skipped", []string{}, "Counter measuring the number of skipped process events"),
	telemetryimpl.GetCompatComponent().NewCounter(processCacheModuleName, "procfs_recoveries", []string{}, "Counter measuring the number of processes missing from the process cache that were recovered from procfs"),
	telemetryimpl.GetCompatComponent().NewCounter(processCacheModuleName, "procfs_recovery_failures", []string{}, "Counter measuring the number of procfs lookups after a process cache miss that recovered nothing for the connection"),
	telemetryimpl.GetCompatComponent().NewCounter(processCacheModuleName, "procfs_recovery_throttled", []string{}, "Counter measuring the number of process cache misses that skipped the procfs lookup because of the rate limit"),
}

type processList []*events.Process

type processCache struct {
	mu sync.Mutex

	// cache of pid -> list of processes holds a list of processes
	// with the same pid but differing start times up to a max of
	// maxProcessListSize. this is used to determine the closest
	// match to a connection's timestamp
	cacheByPid map[uint32]processList
	// lru cache; keyed by (pid, start time)
	cache *lru.Cache[processCacheKey, *events.Process]

	// resolveFromProcfs reads a running process from procfs after a cache miss;
	// nil where procfs recovery is not supported
	resolveFromProcfs func(pid uint32) *events.Process
	// procfsAttempts holds, per PID, when a cache miss for it may read procfs
	// again. A PID is added before its lookup, so concurrent misses for it
	// read procfs once, and removed when the lookup recovers it.
	procfsAttempts *lru.Cache[uint32, int64]
	// procfsLimiter caps the procfs lookups across all PIDs
	procfsLimiter *rate.Limiter
	// recovered holds the cached entries that came from procfs rather than
	// from process events
	recovered map[*events.Process]struct{}

	in      chan *events.Process
	stopped chan struct{}
	stop    sync.Once
}

type processCacheKey struct {
	pid       uint32
	startTime int64
}

func newProcessCache(maxProcs int) (*processCache, error) {
	pc := &processCache{
		cacheByPid:        map[uint32]processList{},
		resolveFromProcfs: defaultProcfsResolver,
		procfsLimiter:     rate.NewLimiter(procfsLookupsPerSecond, procfsLookupBurst),
		recovered:         map[*events.Process]struct{}{},
		in:                make(chan *events.Process, maxProcessQueueLen),
		stopped:           make(chan struct{}),
	}

	var err error
	if pc.procfsAttempts, err = lru.New[uint32, int64](maxProcs); err != nil {
		return nil, err
	}

	pc.cache, err = lru.NewWithEvict(maxProcs, func(_ processCacheKey, p *events.Process) {
		log.TraceFunc(func() string { return fmt.Sprintf("evicting process %+v", p) })
		delete(pc.recovered, p)
		pl := pc.cacheByPid[p.Pid]
		if pl = pl.remove(p); len(pl) == 0 {
			delete(pc.cacheByPid, p.Pid)
			return
		}

		pc.cacheByPid[p.Pid] = pl
	})

	if err != nil {
		return nil, err
	}

	go func() {
		for {
			select {
			case <-pc.stopped:
				return
			case p := <-pc.in:
				pc.add(p)
			}
		}
	}()

	return pc, nil
}

func (pc *processCache) HandleProcessEvent(entry *events.Process) {

	select {
	case <-pc.stopped:
		return
	default:
	}

	p := pc.processEvent(entry)
	if p == nil {
		processCacheTelemetry.eventsSkipped.Inc()
		return
	}

	select {
	case pc.in <- p:
	default:
		// dropped
		processCacheTelemetry.eventsDropped.Inc()
	}
}

func (pc *processCache) processEvent(entry *events.Process) *events.Process {
	if len(entry.Tags) == 0 && entry.ContainerID == nil {
		// CWS event had no container ID — cgroup migration may not have
		// completed yet. Try reading /proc/<pid>/cgroup directly as a
		// fallback; by this point the migration is more likely to have
		// finished.
		return rescueEventWithProcfs(entry)
	}

	return entry
}

func (pc *processCache) Trim() {
	if pc == nil {
		return
	}

	pc.mu.Lock()
	defer pc.mu.Unlock()

	now := time.Now().Unix()
	trimmed := 0
	for _, v := range pc.cache.Values() {
		if now > v.Expiry {
			// Remove will call the evict callback which will
			// delete from the cacheByPid map
			log.TraceFunc(func() string {
				return fmt.Sprintf("trimming process %+v", v)
			})
			pc.cache.Remove(processCacheKey{pid: v.Pid, startTime: v.StartTime})
			trimmed++
		}
	}

	if trimmed > 0 {
		log.Debugf("Trimmed %d process cache entries", trimmed)
	}
}

func (pc *processCache) Stop() {
	if pc == nil {
		return
	}

	pc.stop.Do(func() { close(pc.stopped) })
}

func (pc *processCache) add(p *events.Process) {
	if pc == nil {
		return
	}

	pc.mu.Lock()
	defer pc.mu.Unlock()

	pc.dropRecoveredLocked(p.Pid)
	pc.addLocked(p)
}

// dropRecoveredLocked removes the entries recovered from procfs for pid. A
// process event is authoritative for the PID: a recovered entry is either the
// same process with less data (no tracer metadata tags), whose start time
// comes from a different clock and can shadow the event's entry in closest,
// or an earlier process at the PID.
func (pc *processCache) dropRecoveredLocked(pid uint32) {
	var drop []processCacheKey
	for _, cached := range pc.cacheByPid[pid] {
		if _, ok := pc.recovered[cached]; ok {
			drop = append(drop, processCacheKey{pid: cached.Pid, startTime: cached.StartTime})
		}
	}
	for _, k := range drop {
		// Remove calls the evict callback, which updates cacheByPid and recovered
		pc.cache.Remove(k)
	}
}

func (pc *processCache) addLocked(p *events.Process) {
	if log.ShouldLog(log.TraceLvl) {
		log.Tracef("adding process %+v to process cache", p)
	}
	p.Expiry = time.Now().Add(defaultExpiry).Unix()
	if evicted := pc.cache.Add(processCacheKey{pid: p.Pid, startTime: p.StartTime}, p); evicted {
		processCacheTelemetry.cacheEvicts.Inc()
	}

	pl := pc.cacheByPid[p.Pid]
	pc.cacheByPid[p.Pid] = pl.update(p)
}

// Get returns the process with the given pid that was running at ts. When the
// cache has no such entry, for instance because the process was evicted or
// trimmed while it kept running, Get tries to recover it from procfs.
func (pc *processCache) Get(pid uint32, ts int64) (*events.Process, bool) {
	if pc == nil {
		return nil, false
	}

	if p, ok := pc.get(pid, ts); ok {
		return p, true
	}

	return pc.recoverFromProcfs(pid, ts)
}

func (pc *processCache) get(pid uint32, ts int64) (*events.Process, bool) {
	pc.mu.Lock()
	defer pc.mu.Unlock()

	log.TraceFunc(func() string { return fmt.Sprintf("looking up pid %d %v", pid, ts) })

	pl := pc.cacheByPid[pid]
	if closest := pl.closest(ts); closest != nil {
		pc.touchLocked(closest)
		log.TraceFunc(func() string { return fmt.Sprintf("found entry for pid %d: %+v", pid, closest) })
		return closest, true
	}

	log.TraceFunc(func() string { return fmt.Sprintf("entry not found for process %d", pid) })
	return nil, false
}

// touchLocked refreshes the expiry and LRU position of a cached process
func (pc *processCache) touchLocked(p *events.Process) {
	p.Expiry = time.Now().Add(defaultExpiry).Unix()
	pc.cache.Get(processCacheKey{pid: p.Pid, startTime: p.StartTime})
}

// recoverFromProcfs reads the process running as pid from procfs, adds it to
// the cache, and returns it if it was already running at ts. A process that
// started after ts reuses the PID of the one that made the connection, so it
// is cached for its own connections but not returned.
//
// Lookups are bounded: a PID that recovers nothing is not looked up again for
// procfsRetryInterval, and procfsLimiter caps lookups across all PIDs.
func (pc *processCache) recoverFromProcfs(pid uint32, ts int64) (*events.Process, bool) {
	// pid 0 is the kernel: connections it owns have no process to recover
	if pc.resolveFromProcfs == nil || pid == 0 {
		return nil, false
	}

	now := time.Now()
	pc.mu.Lock()
	if retryAt, ok := pc.procfsAttempts.Peek(pid); ok && now.UnixNano() < retryAt {
		pc.mu.Unlock()
		return nil, false
	}
	if !pc.procfsLimiter.AllowN(now, 1) {
		pc.mu.Unlock()
		processCacheTelemetry.procfsRecoveryThrottled.Inc()
		return nil, false
	}
	pc.procfsAttempts.Add(pid, now.Add(procfsRetryInterval).UnixNano())
	pc.mu.Unlock()

	// read procfs without holding the lock, so process events and lookups
	// for other PIDs are not held up
	p := pc.resolveFromProcfs(pid)

	pc.mu.Lock()
	defer pc.mu.Unlock()

	// a process event may have added the process while procfs was read: an
	// event-sourced entry carries more (tracer metadata tags), so it wins
	if cached := pc.cacheByPid[pid].closest(ts); cached != nil {
		pc.procfsAttempts.Remove(pid)
		pc.touchLocked(cached)
		return cached, true
	}

	if p == nil {
		processCacheTelemetry.procfsRecoveryFailures.Inc()
		return nil, false
	}

	// never replace an entry with the same start time
	if !pc.cache.Contains(processCacheKey{pid: p.Pid, startTime: p.StartTime}) {
		pc.addLocked(p)
		pc.recovered[p] = struct{}{}
	}
	if p.StartTime > ts {
		log.TraceFunc(func() string {
			return fmt.Sprintf("pid %d was reused by a process that started at %d, after the connection at %d", pid, p.StartTime, ts)
		})
		processCacheTelemetry.procfsRecoveryFailures.Inc()
		return nil, false
	}

	pc.procfsAttempts.Remove(pid)
	processCacheTelemetry.procfsRecoveries.Inc()
	log.TraceFunc(func() string { return fmt.Sprintf("recovered process from procfs: %+v", p) })
	return p, true
}

// GetAllPIDTags returns a map of PID -> []string tags for all processes in the cache.
// For each PID, the most recent (latest StartTime) process entry is used.
func (pc *processCache) GetAllPIDTags() map[uint32][]string {
	if pc == nil {
		return nil
	}

	pc.mu.Lock()
	defer pc.mu.Unlock()

	now := time.Now().Unix()
	result := make(map[uint32][]string, len(pc.cacheByPid))
	for pid, pl := range pc.cacheByPid {
		// pick the most recent entry for this PID
		var latest *events.Process
		for _, p := range pl {
			if now > p.Expiry {
				continue
			}
			if latest == nil || p.StartTime > latest.StartTime {
				latest = p
			}
		}
		if latest == nil || len(latest.Tags) == 0 {
			continue
		}
		tags := make([]string, 0, len(latest.Tags))
		for _, t := range latest.Tags {
			if t == nil {
				continue
			}
			if s, ok := t.Get().(string); ok {
				tags = append(tags, s)
			}
		}
		if len(tags) > 0 {
			result[pid] = tags
		}
	}
	return result
}

func (pc *processCache) Dump() (interface{}, error) {
	res := map[uint32]interface{}{}
	if pc == nil {
		return res, nil
	}

	pc.mu.Lock()
	defer pc.mu.Unlock()

	for pid, pl := range pc.cacheByPid {
		res[pid] = pl
	}

	return res, nil
}

// Describe returns all descriptions of the collector.
func (pc *processCache) Describe(ch chan<- *prometheus.Desc) {
	ch <- processCacheTelemetry.cacheLength
}

// Collect returns the current state of all metrics of the collector.
func (pc *processCache) Collect(ch chan<- prometheus.Metric) {
	ch <- prometheus.MustNewConstMetric(processCacheTelemetry.cacheLength, prometheus.GaugeValue, float64(pc.cache.Len()))
}

func (pl processList) update(p *events.Process) processList {
	for i := range pl {
		if pl[i].StartTime == p.StartTime {
			pl[i] = p
			return pl
		}
	}

	if len(pl) == maxProcessListSize {
		copy(pl, pl[1:])
		pl = pl[:len(pl)-1]
	}

	if pl == nil {
		pl = make(processList, 0, maxProcessListSize)
	}

	return append(pl, p)
}

func (pl processList) remove(p *events.Process) processList {
	for i := range pl {
		if pl[i] == p {
			return append(pl[:i], pl[i+1:]...)
		}
	}

	return pl
}

func abs(i int64) int64 {
	if i < 0 {
		return -i
	}

	return i
}

func (pl processList) closest(ts int64) *events.Process {
	var closest *events.Process
	for i := range pl {
		if ts >= pl[i].StartTime &&
			(closest == nil ||
				abs(closest.StartTime-ts) > abs(pl[i].StartTime-ts)) {
			closest = pl[i]
		}
	}

	return closest
}
