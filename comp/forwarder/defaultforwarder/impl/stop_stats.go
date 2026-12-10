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

	telemetryimpl "github.com/DataDog/datadog-agent/comp/core/telemetry/impl"
	"github.com/DataDog/datadog-agent/comp/forwarder/defaultforwarder/transaction"
)

const (
	stopStatsFileName = "forwarder_stop_stats.json"

	dropReasonCancelledInflight      = "cancelled_inflight"
	dropReasonRetryQueueNotPersisted = "retry_queue_not_persisted"
	dropReasonStopTimeout            = "stop_timeout"
)

var (
	tlmTxDroppedOnStop = telemetryimpl.GetCompatComponent().NewCounter("transactions", "dropped_on_stop",
		[]string{"endpoint", "reason"}, "Transactions dropped while the forwarder was stopping")
	tlmStopDuration = telemetryimpl.GetCompatComponent().NewGauge("transactions", "stop_duration_seconds",
		[]string{"timed_out"}, "Time the forwarder took to stop")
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
	Dropped         []stopDrop `json:"dropped,omitempty"`
}

func (s stopStats) report() {
	tlmStopDuration.Set(s.DurationSeconds, strconv.FormatBool(s.TimedOut))
	for _, d := range s.Dropped {
		tlmTxDroppedOnStop.Add(float64(d.Count), d.Endpoint, d.Reason)
	}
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
	if _, err = tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmp.Name())
		return err
	}
	if err = tmp.Close(); err != nil {
		_ = os.Remove(tmp.Name())
		return err
	}
	if err = os.Rename(tmp.Name(), path); err != nil {
		_ = os.Remove(tmp.Name())
		return err
	}
	return nil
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
	if err := json.Unmarshal(data, &s); err != nil {
		return s, false, err
	}
	return s, true, nil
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
	stoppedDomains map[*domainForwarder]struct{}
	sealed         bool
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
	if c.counts == nil {
		c.counts = map[stopDropKey]int{}
	}
	c.counts[stopDropKey{endpoint, reason}] += n
}

// domainStopped counts the transactions df did not persist and marks df as
// stopped, in one step so that sealOnTimeout counts them at most once.
func (c *stopDropCounter) domainStopped(df *domainForwarder, notPersisted []transaction.Transaction) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.sealed {
		return
	}
	for _, t := range notPersisted {
		c.addLocked(t.GetEndpointName(), dropReasonRetryQueueNotPersisted, 1)
	}
	if c.stoppedDomains == nil {
		c.stoppedDomains = map[*domainForwarder]struct{}{}
	}
	c.stoppedDomains[df] = struct{}{}
}

// sealOnTimeout counts the transactions still queued in the domain forwarders
// that have not stopped as one lower-bound stop_timeout drop, then seals. It
// only reads values that are safe to read while domainForwarder.Stop runs.
func (c *stopDropCounter) sealOnTimeout(dfs map[string]*domainForwarder) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stoppedDomains == nil {
		c.stoppedDomains = map[*domainForwarder]struct{}{}
	}
	count := 0
	for _, df := range dfs {
		// Skip stopped domain forwarders, and alternate domains sharing one.
		if _, ok := c.stoppedDomains[df]; ok {
			continue
		}
		c.stoppedDomains[df] = struct{}{}
		// Read the retry queue first: a transaction moving from a channel to the
		// retry queue is then missed rather than counted twice.
		count += df.retryQueue.GetTransactionCount()
		count += len(df.highPrio) + len(df.lowPrio) + len(df.requeuedTransaction)
	}
	c.addLocked("unknown", dropReasonStopTimeout, count)
	c.sealed = true
}

func (c *stopDropCounter) reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.counts = nil
	c.stoppedDomains = nil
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
