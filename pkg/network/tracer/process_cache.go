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
	// earlyEvictionAge is the default connections check interval. Connections, closed ones included, are matched
	// to their process when the check runs, so an entry evicted sooner than this after it was added or last
	// matched can leave a short-lived process's connections without a container.
	earlyEvictionAge = 30 * time.Second
	// sameProcessTolerance bounds how far apart two start times of one pid can be and still be one process. The
	// fork, exec and memfd seal events of a process carry the same fork time, but each converts it to wall-clock
	// time separately, so the values can differ slightly.
	sameProcessTolerance = time.Millisecond
)

var processCacheTelemetry = struct {
	cacheEvicts   telemetry.Counter
	earlyEvicts   telemetry.Counter
	cacheLength   *prometheus.Desc
	eventsDropped telemetry.Counter
	eventsSkipped telemetry.Counter
}{
	telemetryimpl.GetCompatComponent().NewCounter(processCacheModuleName, "cache_evicts", []string{}, "Counter measuring the number of evictions in the process cache"),
	telemetryimpl.GetCompatComponent().NewCounter(processCacheModuleName, "early_evicts", []string{}, "Counter measuring process cache evictions of entries added or matched less than one connections check interval before, a sign the cache is too small"),
	prometheus.NewDesc(processCacheModuleName+"__cache_length", "Gauge measuring the current size of the process cache", nil, nil),
	telemetryimpl.GetCompatComponent().NewCounter(processCacheModuleName, "events_dropped", []string{}, "Counter measuring the number of dropped process events"),
	telemetryimpl.GetCompatComponent().NewCounter(processCacheModuleName, "events_skipped", []string{}, "Counter measuring the number of skipped process events"),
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

	in      chan *events.Process
	stopped chan struct{}
	stop    sync.Once

	// adding is set while add inserts into cache, so the evict callback can tell evictions for capacity from
	// removals
	adding bool
	now    func() time.Time
}

type processCacheKey struct {
	pid       uint32
	startTime int64
}

func newProcessCache(maxProcs int) (*processCache, error) {
	pc := &processCache{
		cacheByPid: map[uint32]processList{},
		in:         make(chan *events.Process, maxProcessQueueLen),
		stopped:    make(chan struct{}),
		now:        time.Now,
	}

	var err error
	pc.cache, err = lru.NewWithEvict(maxProcs, func(_ processCacheKey, p *events.Process) {
		log.TraceFunc(func() string { return fmt.Sprintf("evicting process %+v", p) })
		// Expiry is set defaultExpiry after the entry was added or last matched
		if pc.adding && pc.now().Unix()-(p.Expiry-int64(defaultExpiry/time.Second)) < int64(earlyEvictionAge/time.Second) {
			processCacheTelemetry.earlyEvicts.Inc()
		}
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

	now := pc.now().Unix()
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

	if log.ShouldLog(log.TraceLvl) {
		log.Tracef("adding process %+v to process cache", p)
	}
	// The exec of a process replaces the entry its fork added, so a fork and exec take one entry, not two.
	if prev := pc.cacheByPid[p.Pid].sameProcess(p); prev != nil && prev.StartTime != p.StartTime {
		// the evict callback removes it from cacheByPid
		pc.cache.Remove(processCacheKey{pid: prev.Pid, startTime: prev.StartTime})
	}

	p.Expiry = pc.now().Add(defaultExpiry).Unix()
	pc.adding = true
	evicted := pc.cache.Add(processCacheKey{pid: p.Pid, startTime: p.StartTime}, p)
	pc.adding = false
	if evicted {
		processCacheTelemetry.cacheEvicts.Inc()
	}

	pl := pc.cacheByPid[p.Pid]
	pc.cacheByPid[p.Pid] = pl.update(p)
}

func (pc *processCache) Get(pid uint32, ts int64) (*events.Process, bool) {
	if pc == nil {
		return nil, false
	}

	pc.mu.Lock()
	defer pc.mu.Unlock()

	log.TraceFunc(func() string { return fmt.Sprintf("looking up pid %d %v", pid, ts) })

	pl := pc.cacheByPid[pid]
	if closest := pl.closest(ts); closest != nil {
		closest.Expiry = pc.now().Add(defaultExpiry).Unix()
		pc.cache.Get(processCacheKey{pid: closest.Pid, startTime: closest.StartTime})
		log.TraceFunc(func() string { return fmt.Sprintf("found entry for pid %d: %+v", pid, closest) })
		return closest, true
	}

	log.TraceFunc(func() string { return fmt.Sprintf("entry not found for process %d", pid) })
	return nil, false
}

// GetAllPIDTags returns a map of PID -> []string tags for all processes in the cache.
// For each PID, the most recent (latest StartTime) process entry is used.
func (pc *processCache) GetAllPIDTags() map[uint32][]string {
	if pc == nil {
		return nil
	}

	pc.mu.Lock()
	defer pc.mu.Unlock()

	now := pc.now().Unix()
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

// sameProcess returns the entry for the process p belongs to: the one whose start time is within
// sameProcessTolerance of p's.
func (pl processList) sameProcess(p *events.Process) *events.Process {
	for _, q := range pl {
		if abs(q.StartTime-p.StartTime) <= int64(sameProcessTolerance) {
			return q
		}
	}
	return nil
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
