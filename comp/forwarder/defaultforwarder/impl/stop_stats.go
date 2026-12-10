// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package defaultforwarderimpl

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

const (
	stopStatsFileName = "forwarder_stop_stats.json"
	// stopStatsCarryWindow is how long the forwarder must run after loading the
	// previous stop stats for them to be considered reported. It matches the
	// start_after of the forwarder-stop agent telemetry profile: if the
	// forwarder stops sooner, the stats are merged into the ones written at
	// that stop instead of being lost.
	stopStatsCarryWindow = 30 * time.Second

	dropReasonCancelledInflight      = "cancelled_inflight"
	dropReasonRetryQueueNotPersisted = "retry_queue_not_persisted"
)

type stopDrop struct {
	Endpoint string `json:"endpoint"`
	Reason   string `json:"reason"`
	Count    int    `json:"count"`
}

// stopStats is what one DefaultForwarder.Stop dropped and how long it took.
type stopStats struct {
	DurationSeconds float64    `json:"duration_seconds"`
	TimedOut        bool       `json:"timed_out"`
	TimeoutPending  int        `json:"timeout_pending,omitempty"`
	Dropped         []stopDrop `json:"dropped,omitempty"`
}

func (s stopStats) report() {
	tlmStopDuration.Set(s.DurationSeconds, strconv.FormatBool(s.TimedOut))
	if s.TimeoutPending > 0 {
		tlmStopTimeoutPending.Set(float64(s.TimeoutPending))
	}
	for _, d := range s.Dropped {
		tlmTxDroppedOnStop.Add(float64(d.Count), d.Endpoint, d.Reason)
	}
}

// merge adds the unreported stats of an earlier stop to s.
func (s stopStats) merge(prev stopStats) stopStats {
	// Keep the duration and timed_out of the longer stop together.
	if prev.DurationSeconds > s.DurationSeconds {
		s.DurationSeconds, s.TimedOut = prev.DurationSeconds, prev.TimedOut
	}
	s.TimeoutPending += prev.TimeoutPending
	counts := map[stopDropKey]int{}
	for _, d := range append(s.Dropped, prev.Dropped...) {
		counts[stopDropKey{d.Endpoint, d.Reason}] += d.Count
	}
	s.Dropped = make([]stopDrop, 0, len(counts))
	for k, n := range counts {
		s.Dropped = append(s.Dropped, stopDrop{Endpoint: k.endpoint, Reason: k.reason, Count: n})
	}
	return s
}

// writeStopStats atomically writes stats to path.
func writeStopStats(path string, s stopStats) error {
	data, err := json.Marshal(s)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	// No-op once renamed.
	defer os.Remove(tmp.Name())
	if _, err = tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err = tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// readStopStats reads and removes the stats file left by the previous Stop.
// It returns false when there is no file.
func readStopStats(path string) (stopStats, bool, error) {
	var s stopStats
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return s, false, nil
	}
	if err != nil {
		return s, false, err
	}
	// Remove before parsing so a corrupt file is not read again at every start.
	if err := os.Remove(path); err != nil {
		return s, false, err
	}
	s, err = decodeStopStats(data)
	return s, err == nil, err
}

func decodeStopStats(data []byte) (stopStats, error) {
	var s stopStats
	err := json.Unmarshal(data, &s)
	return s, err
}

type stopDropKey struct {
	endpoint string
	reason   string
}

// stopDropCounter accumulates the transactions dropped during one Stop. Once
// sealed it ignores further drops, since goroutines left running after a stop
// timeout must not add to a snapshot that was already taken. A nil counter
// ignores drops.
type stopDropCounter struct {
	mu             sync.Mutex
	counts         map[stopDropKey]int
	stoppedDomains map[string]struct{}
	// flushing holds, per domain, the retry queue size read just before the
	// final flush, since the flush empties the queue before its disk I/O ends.
	flushing map[string]int
	sealed   bool
	stopping atomic.Bool // set for the duration of a Stop
}

func newStopDropCounter() *stopDropCounter {
	c := &stopDropCounter{}
	c.reset()
	return c
}

func (c *stopDropCounter) add(endpoint, reason string, n int) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.addLocked(endpoint, reason, n)
}

func (c *stopDropCounter) addLocked(endpoint, reason string, n int) {
	if c.sealed || n <= 0 {
		return
	}
	c.counts[stopDropKey{endpoint, reason}] += n
}

// domainFlushing records the retry queue size of a domain about to flush it.
func (c *stopDropCounter) domainFlushing(domain string, retryQueueSize int) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.flushing[domain] = retryQueueSize
}

// addAll adds counts by endpoint for reason.
func (c *stopDropCounter) addAll(reason string, counts map[string]int) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for endpoint, n := range counts {
		c.addLocked(endpoint, reason, n)
	}
}

// domainStopped counts the transactions a domain forwarder did not persist,
// by endpoint, and marks it as stopped, in one step so that sealOnTimeout
// counts them at most once.
func (c *stopDropCounter) domainStopped(domain string, notPersisted map[string]int) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for endpoint, n := range notPersisted {
		c.addLocked(endpoint, dropReasonRetryQueueNotPersisted, n)
	}
	c.stoppedDomains[domain] = struct{}{}
}

// sealOnTimeout seals the counter and returns an estimate of the transactions
// queued or in flight in the domain forwarders that have not stopped. They are
// not counted as dropped: the domain forwarders keep running and may still send
// or persist some of them before exit, but what they drop from now on is not
// counted. It never waits for a retry queue lock. It excludes a retry batch
// that retryTransactions has extracted from the queue and is still dispatching.
func (c *stopDropCounter) sealOnTimeout(dfs map[string]*domainForwarder) int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	count := 0
	for _, df := range dfs {
		// Skip stopped domain forwarders, and alternate domains sharing one.
		if _, ok := c.stoppedDomains[df.domain]; ok {
			continue
		}
		c.stoppedDomains[df.domain] = struct{}{}
		// The channels are already drained when the final flush starts.
		if n, ok := c.flushing[df.domain]; ok {
			count += n
		} else {
			count += df.pendingCount()
		}
	}
	c.sealed = true
	return count
}

// start clears the counts of a previous Stop and marks the forwarder as stopping.
func (c *stopDropCounter) start() {
	c.reset()
	c.stopping.Store(true)
}

func (c *stopDropCounter) isStopping() bool {
	return c != nil && c.stopping.Load()
}

func (c *stopDropCounter) reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.counts = map[stopDropKey]int{}
	c.stoppedDomains = map[string]struct{}{}
	c.flushing = map[string]int{}
	c.sealed = false
}

// seal stops accepting drops and returns the drops counted so far.
func (c *stopDropCounter) seal() []stopDrop {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sealed = true
	drops := make([]stopDrop, 0, len(c.counts))
	for k, n := range c.counts {
		drops = append(drops, stopDrop{Endpoint: k.endpoint, Reason: k.reason, Count: n})
	}
	return drops
}
