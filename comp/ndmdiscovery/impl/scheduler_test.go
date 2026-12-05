// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package ndmdiscoveryimpl

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	"github.com/DataDog/datadog-agent/pkg/networkdevice/probe"
	"github.com/DataDog/datadog-agent/pkg/networkdevice/probe/pingprobe"
)

func testRangeConfig(id, cidr string) rangeConfig {
	return rangeConfig{
		AutodiscoveryID: id,
		Namespace:       "default",
		NetworkAddress:  cidr,
		IntervalSec:     3600,
		Probes: probeParams{SNMP: &snmpParams{
			Port:    161,
			Timeout: 2 * time.Second,
			Retries: 1,
			CredIDs: []string{"cred-a"},
		}},
	}
}

func testSchedulerStore() *stubCredentialStore {
	s := v2cStore()
	s.creds["cred-a"] = s.creds["cred-1"]
	return s
}

func newTestScheduler(t *testing.T, scanner *recordingScanner, workers int64) (*scheduler, *recordingReporter, *stubCredentialStore) {
	t.Helper()
	reporter := &recordingReporter{}
	store := testSchedulerStore()
	sw := newTestSweeper(t, scanner, reporter, newMemCursorStore(), workers)

	s := newScheduler(sw, logmock.New(t), schedulerOptions{
		MaxAddresses: 65536,
		Defaults:     rangeDefaults{Namespace: "default", IntervalSec: 3600, MaxAddresses: 65536},
		Credentials:  store,
	})
	return s, reporter, store
}

func TestSchedulerSweepsOnAdd(t *testing.T) {
	scanner := answerAll()
	s, reporter, _ := newTestScheduler(t, scanner, 10)

	s.start(context.Background())
	defer s.stop()

	require.NoError(t, s.set(testRangeConfig("ad-1", "10.0.0.0/26")))
	assert.Equal(t, 1, s.count())

	require.Eventually(t, func() bool { return len(scanner.recorded()) == 1 }, 5*time.Second, 10*time.Millisecond,
		"a newly configured range is swept immediately, not at the next interval")

	require.Eventually(t, func() bool {
		reporter.mu.Lock()
		defer reporter.mu.Unlock()
		return len(reporter.runs) == 2
	}, 5*time.Second, 10*time.Millisecond)
}

func TestSchedulerKeepsARangeWhoseProbeCannotBeResolved(t *testing.T) {
	scanner := answerAll()
	s, _, _ := newTestScheduler(t, scanner, 10)
	s.start(context.Background())
	defer s.stop()

	cfg := testRangeConfig("ad-1", "10.0.0.0/26")
	cfg.Probes.SNMP.CredIDs = []string{"cred-missing"}

	require.NoError(t, s.set(cfg), "a missing credential no longer rejects the range")
	assert.Equal(t, 1, s.count(), "the range keeps its schedule and self-heals when the credential arrives")
	require.Never(t, func() bool { return len(scanner.recorded()) > 0 }, 200*time.Millisecond, 10*time.Millisecond,
		"a cycle with no usable probe sweeps nothing")
}

func TestSchedulerResolvesEveryProbeEachCycle(t *testing.T) {
	scanner := answerAll()
	s, _, _ := newTestScheduler(t, scanner, 10)
	s.start(context.Background())
	defer s.stop()

	cfg := testRangeConfig("ad-1", "10.0.0.0/26")
	cfg.Probes.Ping = &pingprobe.Options{Count: 1, Interval: time.Second, Timeout: time.Second}
	require.NoError(t, s.set(cfg))

	require.Eventually(t, func() bool { return len(scanner.recorded()) == 1 }, 5*time.Second, 10*time.Millisecond)
	opts := scanner.recorded()[0].Options
	assert.NotNil(t, opts.Ping)
	assert.NotNil(t, opts.SNMP)
}

func newCredentialTestScheduler(t *testing.T, scanner *recordingScanner, cursors *memCursorStore, store *stubCredentialStore) (*scheduler, *manualTimers) {
	t.Helper()
	sw := newTestSweeper(t, scanner, &recordingReporter{}, cursors, 10)
	s := newScheduler(sw, logmock.New(t), schedulerOptions{
		MaxAddresses: 65536,
		Defaults:     rangeDefaults{Namespace: "default", IntervalSec: 3600, MaxAddresses: 65536},
		Credentials:  store,
	})
	return s, useManualTimers(s)
}

// manualTimers replaces the scheduler's timers with ones the test fires.
type manualTimers struct {
	armed chan time.Duration
	tick  chan time.Time
}

func useManualTimers(s *scheduler) *manualTimers {
	m := &manualTimers{armed: make(chan time.Duration, 8), tick: make(chan time.Time)}
	s.newTimer = func(d time.Duration) (<-chan time.Time, func()) {
		m.armed <- d
		return m.tick, func() {}
	}
	return m
}

// awaitArmed waits for a cycle to finish and returns the wait it armed.
func (m *manualTimers) awaitArmed(t *testing.T) time.Duration {
	t.Helper()
	select {
	case d := <-m.armed:
		return d
	case <-time.After(5 * time.Second):
		t.Fatal("the scheduler never finished a cycle")
		return 0
	}
}

func (m *manualTimers) fire() { m.tick <- time.Now() }

func pingAndSNMPRange() rangeConfig {
	cfg := testRangeConfig("ad-1", "10.0.0.0/26")
	cfg.Probes.Ping = &pingprobe.Options{Count: 1, Interval: time.Second, Timeout: time.Second}
	return cfg
}

func TestSchedulerHoldsARangeUntilItsSNMPCredentialsResolve(t *testing.T) {
	scanner := answerAll()
	store := testSchedulerStore()
	creds := store.creds
	store.set(nil, nil)
	cursors := newMemCursorStore()
	s, timers := newCredentialTestScheduler(t, scanner, cursors, store)
	s.start(context.Background())
	defer s.stop()

	require.NoError(t, s.set(pingAndSNMPRange()))

	assert.Equal(t, credentialRetryInterval, timers.awaitArmed(t), "a held range retries well before its interval")
	assert.Empty(t, scanner.recorded(), "no ping-only sweep while the snmp credentials are missing")
	cursors.mu.Lock()
	assert.Zero(t, cursors.saves)
	cursors.mu.Unlock()
	require.Len(t, s.snapshot(), 1)
	assert.Contains(t, strings.Join(s.snapshot()[0].issues, "; "), "cred-a")

	timers.fire()
	assert.Equal(t, credentialRetryInterval, timers.awaitArmed(t), "the range stays held while the credentials are missing")
	assert.Empty(t, scanner.recorded())

	store.set(creds, nil)
	timers.fire()

	assert.Equal(t, time.Hour, timers.awaitArmed(t))
	require.Len(t, scanner.recorded(), 1)
	opts := scanner.recorded()[0].Options
	assert.NotNil(t, opts.Ping)
	assert.NotNil(t, opts.SNMP)
	assert.Empty(t, s.snapshot()[0].issues)
}

func TestSchedulerHoldsARangeWhenTheCredentialFileFailsToLoad(t *testing.T) {
	scanner := answerAll()
	store := testSchedulerStore()
	store.set(nil, errors.New("failed to parse the credentials file"))
	s, timers := newCredentialTestScheduler(t, scanner, newMemCursorStore(), store)
	s.start(context.Background())
	defer s.stop()

	require.NoError(t, s.set(pingAndSNMPRange()))

	assert.Equal(t, credentialRetryInterval, timers.awaitArmed(t))
	assert.Empty(t, scanner.recorded(), "no ping-only sweep while the snmp credentials are missing")
}

func TestSchedulerDoesNotResweepWhenTheCredentialsComeBack(t *testing.T) {
	scanner := answerAll()
	store := testSchedulerStore()
	creds := store.creds
	cursors := newMemCursorStore()

	cfg := pingAndSNMPRange()
	opts, _, err := cfg.Probes.resolve(store)
	require.NoError(t, err)
	completed := cursorState{
		RunID:        "run-completed",
		NextChunk:    1,
		Scanned:      64,
		StartedAtMs:  1700000000000,
		EndedAtMs:    1700000000000,
		ConfigDigest: rangeDigest(cfg, opts.Fingerprints()),
	}
	require.NoError(t, cursors.Save("ad-1", completed))

	store.set(nil, nil)
	s, timers := newCredentialTestScheduler(t, scanner, cursors, store)
	s.start(context.Background())
	defer s.stop()
	require.NoError(t, s.set(cfg))
	assert.Equal(t, credentialRetryInterval, timers.awaitArmed(t))
	assert.Empty(t, scanner.recorded(), "no ping-only sweep while the snmp credentials are missing")

	store.set(creds, nil)
	timers.fire()

	assert.Equal(t, time.Hour, timers.awaitArmed(t), "the recovered range waits out the interval of its last sweep")
	assert.Empty(t, scanner.recorded())
	saved, ok := cursors.Load("ad-1")
	require.True(t, ok)
	assert.Equal(t, completed, saved)
}

func TestSchedulerRejectsOversizedRange(t *testing.T) {
	s, _, _ := newTestScheduler(t, answerAll(), 10)
	s.start(context.Background())
	defer s.stop()

	err := s.set(testRangeConfig("ad-1", "10.0.0.0/12"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "exceeds the maximum")
	assert.Equal(t, 0, s.count())
}

func TestSchedulerSetBeforeStartIsRejected(t *testing.T) {
	s, _, _ := newTestScheduler(t, answerAll(), 10)

	err := s.set(testRangeConfig("ad-1", "10.0.0.0/26"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not running")
	assert.Equal(t, 0, s.count())
}

func TestSchedulerRemoveStopsTheRange(t *testing.T) {
	scanner := answerAll()
	s, _, _ := newTestScheduler(t, scanner, 10)
	s.start(context.Background())
	defer s.stop()

	require.NoError(t, s.set(testRangeConfig("ad-1", "10.0.0.0/26")))
	require.Eventually(t, func() bool { return len(scanner.recorded()) == 1 }, 5*time.Second, 10*time.Millisecond)

	s.remove("ad-1")
	assert.Equal(t, 0, s.count())

	// Removing a range that was never scheduled is a no-op.
	s.remove("never-existed")
	assert.Equal(t, 0, s.count())
}

func TestSchedulerRemoveClearsTheCursor(t *testing.T) {
	scanner := answerAll()
	s, _, _ := newTestScheduler(t, scanner, 10)
	s.start(context.Background())
	defer s.stop()

	require.NoError(t, s.set(testRangeConfig("ad-1", "10.0.0.0/26")))
	require.Eventually(t, func() bool {
		_, ok := s.sweeper.cursors.Load("ad-1")
		return ok
	}, 5*time.Second, 10*time.Millisecond)

	s.remove("ad-1")

	require.Eventually(t, func() bool {
		_, ok := s.sweeper.cursors.Load("ad-1")
		return !ok
	}, 5*time.Second, 10*time.Millisecond, "a removed range leaves no cursor behind")
}

func TestSchedulerReplacesRangeOnUpdate(t *testing.T) {
	scanner := answerAll()
	s, _, _ := newTestScheduler(t, scanner, 10)
	s.start(context.Background())
	defer s.stop()

	require.NoError(t, s.set(testRangeConfig("ad-1", "10.0.0.0/26")))
	require.Eventually(t, func() bool { return len(scanner.recorded()) == 1 }, 5*time.Second, 10*time.Millisecond)

	require.NoError(t, s.set(testRangeConfig("ad-1", "10.0.1.0/26")))
	assert.Equal(t, 1, s.count(), "the same autodiscovery ID replaces its range rather than adding one")

	require.Eventually(t, func() bool {
		for _, call := range scanner.recorded() {
			if len(call.Targets) > 0 && call.Targets[0] == "10.0.1.0" {
				return true
			}
		}
		return false
	}, 5*time.Second, 10*time.Millisecond)
}

func TestSchedulerStopIsIdempotentAndDrains(t *testing.T) {
	scanner := answerAll()
	s, _, _ := newTestScheduler(t, scanner, 10)
	s.start(context.Background())

	require.NoError(t, s.set(testRangeConfig("ad-1", "10.0.0.0/26")))
	require.Eventually(t, func() bool { return len(scanner.recorded()) >= 1 }, 5*time.Second, 10*time.Millisecond)

	s.stop()
	s.stop()
	assert.Equal(t, 0, s.count())
}

func TestSchedulerResolvesTheProbesPerCycle(t *testing.T) {
	scanner := answerAll()
	s, _, store := newTestScheduler(t, scanner, 10)
	s.start(context.Background())
	defer s.stop()

	require.NoError(t, s.set(testRangeConfig("ad-1", "10.0.0.0/26")))

	require.Eventually(t, func() bool { return len(scanner.recorded()) == 1 }, 5*time.Second, 10*time.Millisecond)
	assert.GreaterOrEqual(t, store.loadCount(), 1,
		"credentials are re-read each cycle so a Fleet rotation lands without a restart")
}

func TestSchedulerFloorsIntervalsBelowTheMinimum(t *testing.T) {
	scanner := answerAll()
	s, _, _ := newTestScheduler(t, scanner, 10)

	intervals := make(chan time.Duration, 4)
	s.newTimer = func(d time.Duration) (<-chan time.Time, func()) {
		intervals <- d
		timer := time.NewTimer(d)
		return timer.C, func() { timer.Stop() }
	}

	s.start(context.Background())
	defer s.stop()

	floor := time.Duration(minIntervalSec) * time.Second

	zero := testRangeConfig("ad-zero", "10.0.0.0/26")
	zero.IntervalSec = 0
	require.NoError(t, s.set(zero))
	assert.Equal(t, floor, <-intervals, "a zero interval waits the floor instead of spinning")

	negative := testRangeConfig("ad-negative", "10.0.1.0/26")
	negative.IntervalSec = -5
	require.NoError(t, s.set(negative))
	assert.Equal(t, floor, <-intervals, "a negative interval waits the floor instead of spinning")

	tooFast := testRangeConfig("ad-too-fast", "10.0.2.0/26")
	tooFast.IntervalSec = 1
	require.NoError(t, s.set(tooFast))
	assert.Equal(t, floor, <-intervals, "an interval below the floor is raised to it")

	require.Eventually(t, func() bool { return len(scanner.recorded()) == 3 }, 5*time.Second, 10*time.Millisecond,
		"every range is still swept once immediately")
}

// blockingScanner holds every scan until release is closed, recording peak concurrency.
type blockingScanner struct {
	recordingScanner
	entered     chan struct{}
	release     chan struct{}
	inFlight    atomic.Int32
	maxInFlight atomic.Int32
}

func newBlockingScanner() *blockingScanner {
	c := &blockingScanner{
		entered: make(chan struct{}, 16),
		release: make(chan struct{}),
	}
	answers := answerAll()
	c.respond = func(call scanCall) ([]probe.Result, error) {
		n := c.inFlight.Add(1)
		for {
			seen := c.maxInFlight.Load()
			if n <= seen || c.maxInFlight.CompareAndSwap(seen, n) {
				break
			}
		}
		c.entered <- struct{}{}
		<-c.release
		c.inFlight.Add(-1)
		return answers.respond(call)
	}
	return c
}

func (c *blockingScanner) sawTarget(ip string) bool {
	for _, call := range c.recorded() {
		if len(call.Targets) > 0 && call.Targets[0] == ip {
			return true
		}
	}
	return false
}

func TestSchedulerDoesNotOverlapCyclesForOneRange(t *testing.T) {
	scanner := newBlockingScanner()
	// Room for two full chunks, so overlapping cycles could not hide behind the semaphore.
	sw := newTestSweeper(t, &scanner.recordingScanner, &recordingReporter{}, newMemCursorStore(), 256)
	s := newScheduler(sw, logmock.New(t), schedulerOptions{
		MaxAddresses: 65536,
		Defaults:     rangeDefaults{Namespace: "default", IntervalSec: 3600, MaxAddresses: 65536},
		Credentials:  testSchedulerStore(),
	})
	s.start(context.Background())
	defer s.stop()

	require.NoError(t, s.set(testRangeConfig("ad-1", "10.0.0.0/26")))
	<-scanner.entered

	require.NoError(t, s.set(testRangeConfig("ad-1", "10.0.1.0/26")))
	require.Never(t, func() bool { return scanner.sawTarget("10.0.1.0") }, 200*time.Millisecond, 10*time.Millisecond,
		"the replacement cycle waits for the cancelled one to unwind")

	// A third replacement, while the first cycle is stuck and the second waits.
	require.NoError(t, s.set(testRangeConfig("ad-1", "10.0.2.0/26")))
	require.Never(t, func() bool { return scanner.sawTarget("10.0.2.0") }, 200*time.Millisecond, 10*time.Millisecond,
		"the newest cycle waits for the whole chain ahead of it, not just its immediate predecessor")

	close(scanner.release)
	require.Eventually(t, func() bool { return scanner.sawTarget("10.0.2.0") }, 5*time.Second, 10*time.Millisecond)
	assert.False(t, scanner.sawTarget("10.0.1.0"), "a cycle cancelled before its turn never probes")
	assert.Equal(t, int32(1), scanner.maxInFlight.Load(), "one range never has two cycles in flight")
}

func TestSchedulerKeepsAnUnchangedRangeRunning(t *testing.T) {
	s, _, _ := newTestScheduler(t, answerAll(), 10)
	s.start(context.Background())
	defer s.stop()

	scheduled := func() *scheduledRange {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.ranges["ad-1"]
	}

	require.NoError(t, s.set(testRangeConfig("ad-1", "10.0.0.0/26")))
	first := scheduled()

	require.NoError(t, s.set(testRangeConfig("ad-1", "10.0.0.0/26")))
	assert.Same(t, first, scheduled(), "an unchanged range keeps its running cycle")

	require.NoError(t, s.set(testRangeConfig("ad-1", "10.0.1.0/26")))
	assert.NotSame(t, first, scheduled(), "a changed range is replaced")
}

func TestSchedulerRemoveDuringACycleDrainsOnStop(t *testing.T) {
	scanner := newBlockingScanner()
	s, _, _ := newTestScheduler(t, &scanner.recordingScanner, 10)
	s.start(context.Background())

	require.NoError(t, s.set(testRangeConfig("ad-1", "10.0.0.0/26")))
	<-scanner.entered

	s.remove("ad-1")
	assert.Equal(t, 0, s.count())

	close(scanner.release)
	// stop returns only once the cancelled cycle has finished unwinding.
	s.stop()
	assert.Equal(t, 0, s.count())
}
