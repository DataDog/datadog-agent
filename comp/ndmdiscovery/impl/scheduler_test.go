// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package ndmdiscoveryimpl

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/providers/ndm/credentials"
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
		Defaults:    rangeDefaults{Namespace: "default", IntervalSec: 3600},
		Credentials: store,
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
	synctest.Test(t, func(t *testing.T) {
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

	})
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

// newCredentialWaitScheduler schedules nothing yet, on the synctest clock, for a
// range with ping and one snmp credential the agent does not have.
func newCredentialWaitScheduler(t *testing.T) (*scheduler, *recordingScanner, *recordingReporter, *stubCredentialStore, rangeConfig) {
	t.Helper()
	scanner := answerAll()
	s, reporter, store := newTestScheduler(t, scanner, 10)
	s.sweeper.now = func() int64 { return time.Now().UnixMilli() }
	s.start(t.Context())
	t.Cleanup(s.stop)

	cfg := testRangeConfig("ad-1", "10.0.0.0/26")
	cfg.Probes.Ping = &pingprobe.Options{Count: 1, Interval: time.Second, Timeout: time.Second}
	cfg.Probes.SNMP.CredIDs = []string{"cred-late"}
	return s, scanner, reporter, store, cfg
}

func lateCredential() credentials.Credential {
	return credentials.Credential{ID: "cred-late", Name: "late", SNMPVersion: "2c", CommunityString: "public"}
}

func TestSchedulerWaitsForMissingCredentialsBeforeSweeping(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, scanner, reporter, store, cfg := newCredentialWaitScheduler(t)
		cursors := s.sweeper.cursors.(*memCursorStore)
		previous := cursorState{RunID: "run-old", NextChunk: 1, Scanned: 64, StartedAtMs: 1, EndedAtMs: 2, ConfigDigest: "old"}
		require.NoError(t, cursors.Save("ad-1", previous))

		require.NoError(t, s.set(cfg))
		time.Sleep(credentialWaitTimeout / 2)
		synctest.Wait()

		assert.Empty(t, scanner.recorded(), "a range with none of its snmp credentials waits for them")
		assert.Equal(t, previous, cursors.get("ad-1"), "waiting leaves the cursor alone")
		reporter.mu.Lock()
		assert.Empty(t, reporter.runs, "waiting reports no run")
		reporter.mu.Unlock()
		require.Len(t, s.snapshot(), 1)
		assert.Contains(t, s.snapshot()[0].issues, "waiting for the snmp credentials to reach this agent")

		store.put(lateCredential())
		time.Sleep(credentialRecheckInterval)
		synctest.Wait()

		calls := scanner.recorded()
		require.Len(t, calls, 1, "the range sweeps once the credential arrives, without a restart")
		assert.NotNil(t, calls[0].Options.SNMP)
		assert.NotNil(t, calls[0].Options.Ping)
	})
}

func TestSchedulerSweepsWithoutMissingCredentialsAfterTheTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, scanner, _, store, cfg := newCredentialWaitScheduler(t)

		require.NoError(t, s.set(cfg))
		time.Sleep(credentialWaitTimeout - time.Second)
		synctest.Wait()
		require.Empty(t, scanner.recorded())

		time.Sleep(credentialRecheckInterval)
		synctest.Wait()
		calls := scanner.recorded()
		require.Len(t, calls, 1, "a credential that never arrives does not block the range forever")
		assert.NotNil(t, calls[0].Options.Ping, "one broken probe does not stop the others")
		assert.Nil(t, calls[0].Options.SNMP)

		time.Sleep(10 * credentialRecheckInterval)
		synctest.Wait()
		require.Len(t, scanner.recorded(), 1, "the range is not due again while the credential is still missing")

		store.put(lateCredential())
		time.Sleep(credentialRecheckInterval)
		synctest.Wait()
		calls = scanner.recorded()
		require.Len(t, calls, 2, "a credential arriving after the fallback sweep is picked up before the next interval")
		assert.NotNil(t, calls[1].Options.SNMP)
	})
}

func TestSchedulerDoesNotWaitAgainAfterSweepingWithoutCredentials(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, scanner, _, _, cfg := newCredentialWaitScheduler(t)

		require.NoError(t, s.set(cfg))
		time.Sleep(credentialWaitTimeout + credentialRecheckInterval)
		synctest.Wait()
		require.Len(t, scanner.recorded(), 1)

		s.remove(cfg.AutodiscoveryID)
		synctest.Wait()
		require.NoError(t, s.set(cfg))
		time.Sleep(credentialWaitTimeout + credentialRecheckInterval)
		synctest.Wait()
		assert.Len(t, scanner.recorded(), 1, "a range rescheduled with the same missing credentials keeps its schedule")
	})
}

func TestSchedulerSweepsAtOnceWhenSomeCredentialsArePresent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, scanner, _, _, cfg := newCredentialWaitScheduler(t)
		cfg.Probes.SNMP.CredIDs = []string{"cred-late", "cred-a"}

		require.NoError(t, s.set(cfg))
		synctest.Wait()

		calls := scanner.recorded()
		require.Len(t, calls, 1, "a range with some of its credentials sweeps as before")
		require.NotNil(t, calls[0].Options.SNMP)
		require.Len(t, calls[0].Options.SNMP.Credentials, 1)
		assert.Equal(t, "cred-a", calls[0].Options.SNMP.Credentials[0].ID)
	})
}

func TestSchedulerRejectsInvalidRange(t *testing.T) {
	s, _, _ := newTestScheduler(t, answerAll(), 10)
	s.start(context.Background())
	defer s.stop()

	err := s.set(testRangeConfig("ad-1", "2001:db8::/64"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "IPv4")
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

func TestSchedulerRemoveKeepsTheCursor(t *testing.T) {
	scanner := answerAll()
	s, _, _ := newTestScheduler(t, scanner, 10)
	s.start(context.Background())
	defer s.stop()

	cfg := testRangeConfig("ad-1", "10.0.0.0/26")
	require.NoError(t, s.set(cfg))
	require.Eventually(t, func() bool {
		saved, ok := s.sweeper.cursors.Load("ad-1")
		return ok && saved.EndedAtMs != 0
	}, 5*time.Second, 10*time.Millisecond)

	s.remove("ad-1")
	_, ok := s.sweeper.cursors.Load("ad-1")
	assert.True(t, ok, "an unscheduled range keeps its cursor")

	require.NoError(t, s.set(cfg))
	require.Never(t, func() bool { return len(scanner.recorded()) > 1 }, 200*time.Millisecond, 10*time.Millisecond,
		"a range scheduled again resumes its schedule instead of sweeping from scratch")
}

func TestSchedulerMarksACursorOutsideTheConfigurationBeforeDeletingIt(t *testing.T) {
	s, _, _ := newTestScheduler(t, answerAll(), 10)
	cursors := s.sweeper.cursors.(*memCursorStore)
	start := time.UnixMilli(1700000000000)
	clock := start
	s.now = func() time.Time { return clock }
	require.NoError(t, cursors.Save("gone", cursorState{RunID: "gone", EndedAtMs: start.Add(-30 * 24 * time.Hour).UnixMilli()}))
	keep := map[string]struct{}{"kept": {}}

	s.retireCursors(keep)
	require.True(t, cursors.has("gone"), "a cursor first seen outside the configuration is kept, however old its last sweep")
	assert.Equal(t, start.UnixMilli(), cursors.get("gone").UnscheduledAtMs)

	clock = start.Add(cursorRetention - time.Hour)
	s.retireCursors(keep)
	assert.True(t, cursors.has("gone"))
	assert.Equal(t, start.UnixMilli(), cursors.get("gone").UnscheduledAtMs, "a later check keeps the first mark")

	clock = start.Add(cursorRetention)
	s.retireCursors(keep)
	assert.False(t, cursors.has("gone"))
}

func TestSchedulerMarksAnUnreadableCursorBeforeDeletingIt(t *testing.T) {
	s, _, _ := newTestScheduler(t, answerAll(), 10)
	cursors := s.sweeper.cursors.(*memCursorStore)
	start := time.UnixMilli(1700000000000)
	s.now = func() time.Time { return start }
	cursors.states["cleared"] = cursorState{}

	s.retireCursors(map[string]struct{}{"kept": {}})

	assert.Equal(t, start.UnixMilli(), cursors.get("cleared").UnscheduledAtMs)
}

func TestSchedulerKeepsTheCursorOfARangeBrieflyMissingAfterARestart(t *testing.T) {
	scanner := answerAll()
	s, _, _ := newTestScheduler(t, scanner, 10)
	cursors := s.sweeper.cursors.(*memCursorStore)
	cfg := testRangeConfig("ad-1", "10.0.0.0/26")
	opts, _, _ := cfg.Probes.resolve(s.opts.Credentials)
	require.NoError(t, cursors.Save("ad-1", cursorState{
		RunID:        "run-completed",
		NextChunk:    1,
		Scanned:      64,
		StartedAtMs:  1700000000000,
		EndedAtMs:    1700000000000,
		ConfigDigest: rangeDigest(cfg, opts.Fingerprints()),
	}))
	s.start(context.Background())
	defer s.stop()

	s.retireCursors(map[string]struct{}{"other": {}})
	require.NotZero(t, cursors.get("ad-1").UnscheduledAtMs)

	require.NoError(t, s.set(cfg))

	require.Eventually(t, func() bool { return cursors.get("ad-1").UnscheduledAtMs == 0 }, 5*time.Second, 10*time.Millisecond,
		"a range back in the configuration drops its mark")
	assert.Equal(t, "run-completed", cursors.get("ad-1").RunID)
	assert.Empty(t, scanner.recorded(), "the range resumes its schedule instead of sweeping from scratch")
}

func TestSchedulerDoesNotRetireTheCursorOfARangeStillUnwinding(t *testing.T) {
	s, _, _ := newTestScheduler(t, answerAll(), 10)
	cursors := s.sweeper.cursors.(*memCursorStore)
	start := time.UnixMilli(1700000000000)
	clock := start
	s.now = func() time.Time { return clock }
	require.NoError(t, cursors.Save("gone", cursorState{RunID: "gone"}))
	s.cycles["gone"] = make(chan struct{})
	keep := map[string]struct{}{"kept": {}}

	s.retireCursors(keep)
	assert.Zero(t, cursors.get("gone").UnscheduledAtMs, "a canceled sweep may still save over the cursor")

	delete(s.cycles, "gone")
	clock = start.Add(time.Hour)
	s.retireCursors(keep)
	assert.Equal(t, clock.UnixMilli(), cursors.get("gone").UnscheduledAtMs)
}

func TestSchedulerRetiresCursorsAtMostHourly(t *testing.T) {
	s, _, _ := newTestScheduler(t, answerAll(), 10)
	cursors := s.sweeper.cursors.(*memCursorStore)
	start := time.UnixMilli(1700000000000)
	clock := start
	s.now = func() time.Time { return clock }
	expired := start.Add(-cursorRetention).UnixMilli()
	require.NoError(t, cursors.Save("gone-1", cursorState{RunID: "gone-1", UnscheduledAtMs: expired}))
	keep := map[string]struct{}{"kept": {}}

	s.retireCursors(keep)
	assert.False(t, cursors.has("gone-1"))

	require.NoError(t, cursors.Save("gone-2", cursorState{RunID: "gone-2", UnscheduledAtMs: expired}))
	clock = start.Add(30 * time.Minute)
	s.retireCursors(keep)
	assert.True(t, cursors.has("gone-2"), "a second check within the hour is skipped")

	clock = start.Add(time.Hour)
	s.retireCursors(keep)
	assert.False(t, cursors.has("gone-2"))
}

func TestSchedulerRetiresNoCursorForAnEmptySnapshot(t *testing.T) {
	s, _, _ := newTestScheduler(t, answerAll(), 10)
	cursors := s.sweeper.cursors.(*memCursorStore)
	require.NoError(t, cursors.Save("ad-1", cursorState{RunID: "ad-1"}))

	s.retireCursors(nil)

	assert.Zero(t, cursors.get("ad-1").UnscheduledAtMs, "an empty snapshot is more likely a bad update than every range removed")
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
	synctest.Test(t, func(t *testing.T) {
		scanner := newBlockingScanner()
		// Room for two full chunks, so overlapping cycles could not hide behind the semaphore.
		sw := newTestSweeper(t, &scanner.recordingScanner, &recordingReporter{}, newMemCursorStore(), 256)
		s := newScheduler(sw, logmock.New(t), schedulerOptions{
			Defaults:    rangeDefaults{Namespace: "default", IntervalSec: 3600},
			Credentials: testSchedulerStore(),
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

	})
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
