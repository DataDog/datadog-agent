// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package ndmdiscoveryimpl

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/semaphore"

	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	"github.com/DataDog/datadog-agent/pkg/networkdevice/metadata"
	"github.com/DataDog/datadog-agent/pkg/networkdevice/probe"
	"github.com/DataDog/datadog-agent/pkg/networkdevice/probe/pingprobe"
	"github.com/DataDog/datadog-agent/pkg/networkdevice/probe/snmpprobe"
)

// recordingReporter captures everything the sweeper publishes.
type recordingReporter struct {
	mu      sync.Mutex
	devices []metadata.DiscoveredDeviceMetadata
	batches int
	runs    []metadata.AutodiscoveryRunMetadata
	// deviceRuns is the run record that came with each accepted device batch.
	deviceRuns []metadata.AutodiscoveryRunMetadata
	// deviceErr is returned by the next deviceErrLeft calls to ReportDevices.
	deviceErr     error
	deviceErrLeft int
}

// failNextDeviceReports makes the next n ReportDevices calls fail with deviceErr.
func (r *recordingReporter) failNextDeviceReports(n int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.deviceErrLeft = n
}

func (r *recordingReporter) ReportDevices(_ string, run metadata.AutodiscoveryRunMetadata, d []metadata.DiscoveredDeviceMetadata) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.deviceErr != nil && r.deviceErrLeft > 0 {
		r.deviceErrLeft--
		return r.deviceErr
	}
	r.batches++
	r.devices = append(r.devices, d...)
	r.deviceRuns = append(r.deviceRuns, run)
	return nil
}

func (r *recordingReporter) recordedRuns() []metadata.AutodiscoveryRunMetadata {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]metadata.AutodiscoveryRunMetadata(nil), r.runs...)
}

func (r *recordingReporter) ReportRun(_ string, run metadata.AutodiscoveryRunMetadata) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.runs = append(r.runs, run)
	return nil
}

// scanCall is one batch the sweeper handed to the probe package.
type scanCall struct {
	Workers int
	Targets []string
	Options probe.Options
}

// recordingScanner is a scanFunc that records its calls.
type recordingScanner struct {
	mu      sync.Mutex
	calls   []scanCall
	respond func(call scanCall) ([]probe.Result, error)
}

func (r *recordingScanner) scan(_ context.Context, workers int, targets []string, opts probe.Options) ([]probe.Result, error) {
	call := scanCall{Workers: workers, Targets: targets, Options: opts}
	r.mu.Lock()
	r.calls = append(r.calls, call)
	r.mu.Unlock()
	return r.respond(call)
}

func (r *recordingScanner) recorded() []scanCall {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]scanCall(nil), r.calls...)
}

// answerAll marks the first target of each batch as an SNMP success, the rest as failures.
func answerAll() *recordingScanner {
	return &recordingScanner{respond: func(call scanCall) ([]probe.Result, error) {
		results := make([]probe.Result, 0, len(call.Targets))
		for i, ip := range call.Targets {
			r := probe.Result{Target: ip}
			if i == 0 {
				r.SNMP = &snmpprobe.Reading{Success: true, CredID: "cred-a", SysName: "router-" + ip}
			} else {
				r.SNMP = &snmpprobe.Reading{FailureReason: "timeout"}
			}
			results = append(results, r)
		}
		return results, nil
	}}
}

// silentAll reports every target as probed but unreachable.
func silentAll() *recordingScanner {
	return &recordingScanner{respond: func(call scanCall) ([]probe.Result, error) {
		results := make([]probe.Result, 0, len(call.Targets))
		for _, ip := range call.Targets {
			results = append(results, probe.Result{Target: ip})
		}
		return results, nil
	}}
}

func newTestSweeper(t *testing.T, scanner *recordingScanner, reporter discoveryReporter, cursors cursorStore, workers int64) *sweeper {
	t.Helper()
	s := newSweeper(scanner.scan, reporter, cursors, semaphore.NewWeighted(workers), workers, logmock.New(t))
	s.now = func() int64 { return 1700000000000 }
	s.newRunID = func() string { return "run-fixed" }
	s.jitter = func() float64 { return 1 }
	return s
}

// fakeClock is a settable millisecond clock.
type fakeClock struct{ ms atomic.Int64 }

func newFakeClock() *fakeClock {
	c := &fakeClock{}
	c.ms.Store(1700000000000)
	return c
}

func (c *fakeClock) now() int64 { return c.ms.Load() }

func (c *fakeClock) advance(d time.Duration) { c.ms.Add(d.Milliseconds()) }

// timedScanner takes perChunk on clock for every chunk it probes.
func timedScanner(clock *fakeClock, perChunk time.Duration) *recordingScanner {
	return &recordingScanner{respond: func(scanCall) ([]probe.Result, error) {
		clock.advance(perChunk)
		return nil, nil
	}}
}

// progressScanned lists the scanned count of every in_progress report.
func progressScanned(runs []metadata.AutodiscoveryRunMetadata) []int64 {
	var scanned []int64
	for _, run := range runs {
		if run.Status == metadata.AutodiscoveryRunInProgress {
			scanned = append(scanned, run.AddressesScanned)
		}
	}
	return scanned
}

// everyNthChunk is the scanned count after every nth chunk, up to but excluding the last chunk.
func everyNthChunk(n, chunks int) []int64 {
	var scanned []int64
	for k := n; k < chunks; k += n {
		scanned = append(scanned, int64(k*chunkSize))
	}
	return scanned
}

// noTicks disables the progress heartbeat.
func noTicks(time.Duration) (<-chan time.Time, func()) { return nil, func() {} }

func testSNMPOptions() *snmpprobe.Options {
	return &snmpprobe.Options{
		Port:        161,
		Timeout:     2 * time.Second,
		Retries:     1,
		Credentials: []snmpprobe.Credential{{ID: "cred-a", Version: "2c", Community: "public"}},
	}
}

func testSweepRequest(t *testing.T, cidr string, ignored []string) sweepRequest {
	t.Helper()
	return testSweepRequestWithOptions(t, cidr, ignored, probe.Options{SNMP: testSNMPOptions()})
}

func testSweepRequestWithOptions(t *testing.T, cidr string, ignored []string, opts probe.Options) sweepRequest {
	t.Helper()
	cfg := rangeConfig{
		AutodiscoveryID:    "ad-1",
		Namespace:          "default",
		NetworkAddress:     cidr,
		IgnoredIPAddresses: ignored,
	}
	plan, err := newChunkPlan(cidr, ignored)
	require.NoError(t, err)

	return sweepRequest{
		Config:   cfg,
		Options:  opts,
		Plan:     plan,
		Digest:   rangeDigest(cfg, opts.Fingerprints()),
		Interval: 30 * time.Second,
	}
}

func TestSweepDueInCountsFromTheLastCycleEnd(t *testing.T) {
	cursors := newMemCursorStore()
	s := newTestSweeper(t, answerAll(), &recordingReporter{}, cursors, 10)
	req := testSweepRequest(t, "10.0.0.0/26", nil)
	now := s.now()

	tests := map[string]struct {
		state cursorState
		want  time.Duration
	}{
		"no cursor":        {},
		"never ended":      {state: cursorState{ConfigDigest: req.Digest}},
		"another layout":   {state: cursorState{ConfigDigest: "other", EndedAtMs: now - 10_000}},
		"a whole interval": {state: cursorState{ConfigDigest: req.Digest, EndedAtMs: now - 60_000}},
		"a clock jump":     {state: cursorState{ConfigDigest: req.Digest, EndedAtMs: now + 10_000}},
		"mid-interval":     {state: cursorState{ConfigDigest: req.Digest, EndedAtMs: now - 10_000}, want: 20 * time.Second},
		"a failed cycle":   {state: cursorState{ConfigDigest: req.Digest, Failed: true, EndedAtMs: now - 10_000}, want: 20 * time.Second},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			cursors.remove("ad-1")
			if tc.state != (cursorState{}) {
				require.NoError(t, cursors.Save("ad-1", tc.state))
			}

			assert.Equal(t, tc.want, s.dueIn(req))
		})
	}
}

func TestSweepCompletesAndReportsRunLifecycle(t *testing.T) {
	scanner := answerAll()
	reporter := &recordingReporter{}
	cursors := newMemCursorStore()
	s := newTestSweeper(t, scanner, reporter, cursors, 10)

	require.NoError(t, s.sweep(context.Background(), testSweepRequest(t, "10.0.0.0/26", nil)))

	require.Len(t, reporter.runs, 2)
	assert.Equal(t, metadata.AutodiscoveryRunInProgress, reporter.runs[0].Status)
	assert.Equal(t, "run-fixed", reporter.runs[0].RunID)
	assert.Equal(t, "ad-1", reporter.runs[0].AutodiscoveryID)

	final := reporter.runs[1]
	assert.Equal(t, metadata.AutodiscoveryRunCompleted, final.Status)
	assert.Equal(t, int64(64), final.AddressesScanned)
	assert.Equal(t, int64(1700000000000), final.FinishedAtMs)
	assert.Equal(t, int64(1700000030000), final.NextRunAtMs, "the backend learns when the range is next due")
	assert.Empty(t, final.Error)

	// answerAll answers on the first target of each chunk only.
	assert.Len(t, reporter.devices, 1, "a silent address is absent from the run, not reported unreachable")
	saved, ok := cursors.Load("ad-1")
	require.True(t, ok, "a completed cycle keeps its cursor")
	assert.Equal(t, int64(1700000000000), saved.EndedAtMs, "the end of the cycle is what makes the range next due")
}

func TestSweepReportsPerChunkNotAtTheEnd(t *testing.T) {
	scanner := answerAll()
	reporter := &recordingReporter{}
	s := newTestSweeper(t, scanner, reporter, newMemCursorStore(), 10)

	require.NoError(t, s.sweep(context.Background(), testSweepRequest(t, "10.0.0.0/24", nil)))

	assert.Equal(t, 4, reporter.batches, "one report per chunk, so memory stays bounded")
	assert.Len(t, reporter.devices, 4, "one answering address per chunk")
	assert.Len(t, scanner.recorded(), 4)
}

func TestSweepSendsTheRunWithEveryDeviceBatch(t *testing.T) {
	scanner := answerAll()
	reporter := &recordingReporter{}
	s := newTestSweeper(t, scanner, reporter, newMemCursorStore(), 10)

	require.NoError(t, s.sweep(context.Background(), testSweepRequest(t, "10.0.0.0/24", nil)))

	require.Len(t, reporter.deviceRuns, 4)
	for _, run := range reporter.deviceRuns {
		assert.Equal(t, "ad-1", run.AutodiscoveryID)
		assert.Equal(t, "run-fixed", run.RunID)
		assert.Equal(t, metadata.AutodiscoveryRunInProgress, run.Status)
	}
}

func TestSweepReportsProgressWhileAChunkIsStillRunning(t *testing.T) {
	ticks := make(chan time.Time)
	entered := make(chan struct{})
	release := make(chan struct{})

	calls := &atomic.Int32{}
	scanner := &recordingScanner{respond: func(scanCall) ([]probe.Result, error) {
		if calls.Add(1) == 2 {
			close(entered)
			<-release
		}
		return nil, nil
	}}

	clock := newFakeClock()
	reporter := &recordingReporter{}
	s := newTestSweeper(t, scanner, reporter, newMemCursorStore(), 10)
	s.now = clock.now
	s.newProgressTicker = func(time.Duration) (<-chan time.Time, func()) { return ticks, func() {} }

	swept := make(chan error, 1)
	go func() { swept <- s.sweep(context.Background(), testSweepRequest(t, "10.0.0.0/24", nil)) }()

	<-entered
	clock.advance(progressInterval)
	ticks <- time.Time{}
	// The second send lands only once the first tick has been handled.
	ticks <- time.Time{}
	close(release)
	require.NoError(t, <-swept)

	runs := reporter.recordedRuns()
	require.Len(t, runs, 3, "the second tick follows a report, so it stays quiet")
	assert.Equal(t, metadata.AutodiscoveryRunInProgress, runs[1].Status)
	assert.Equal(t, "run-fixed", runs[1].RunID)
	assert.Equal(t, int64(64), runs[1].AddressesScanned)

	last := runs[len(runs)-1]
	assert.Equal(t, metadata.AutodiscoveryRunCompleted, last.Status)
	assert.Equal(t, int64(256), last.AddressesScanned)
}

func TestSweepReportsNoProgressFasterThanTheMinGap(t *testing.T) {
	reporter := &recordingReporter{}
	s := newTestSweeper(t, answerAll(), reporter, newMemCursorStore(), 10)

	require.NoError(t, s.sweep(context.Background(), testSweepRequest(t, "10.0.0.0/24", nil)))

	require.Len(t, reporter.runs, 2)
	assert.Equal(t, metadata.AutodiscoveryRunInProgress, reporter.runs[0].Status)
	assert.Equal(t, metadata.AutodiscoveryRunCompleted, reporter.runs[1].Status)
}

func TestSweepPacesProgressByRangeSize(t *testing.T) {
	tests := map[string]struct {
		cidr     string
		perChunk time.Duration
		jitter   float64
		want     []int64
	}{
		// The gap is a whole number of chunks here, so a jitter just under 1 keeps it off the boundary.
		"a /24 reports every chunk":           {cidr: "10.0.0.0/24", perChunk: 35 * time.Second, jitter: 0.99, want: everyNthChunk(1, 4)},
		"a /22 reports every chunk":           {cidr: "10.0.0.0/22", perChunk: 35 * time.Second, jitter: 0.99, want: everyNthChunk(1, 16)},
		"a /20 reports 16 times":              {cidr: "10.0.0.0/20", perChunk: 35 * time.Second, jitter: 0.99, want: everyNthChunk(4, 64)},
		"a /16 reports at the ceiling":        {cidr: "10.0.0.0/16", perChunk: 35 * time.Second, jitter: 0.99, want: everyNthChunk(9, 1024)},
		"fast chunks report at the floor":     {cidr: "10.0.0.0/24", perChunk: 5 * time.Second, jitter: 0.99, want: everyNthChunk(3, 4)},
		"the jitter stretches the gap":        {cidr: "10.0.0.0/20", perChunk: 35 * time.Second, jitter: 1.2, want: everyNthChunk(5, 64)},
		"the jitter never goes under a floor": {cidr: "10.0.0.0/24", perChunk: 5 * time.Second, jitter: 0.8, want: everyNthChunk(3, 4)},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			clock := newFakeClock()
			reporter := &recordingReporter{}
			s := newTestSweeper(t, timedScanner(clock, tc.perChunk), reporter, newMemCursorStore(), 10)
			s.now = clock.now
			s.newProgressTicker = noTicks
			s.jitter = func() float64 { return tc.jitter }

			require.NoError(t, s.sweep(context.Background(), testSweepRequest(t, tc.cidr, nil)))

			runs := reporter.recordedRuns()
			require.NotEmpty(t, runs)
			assert.Equal(t, tc.want, progressScanned(runs[1:]), "the first report is the run start")
			assert.Equal(t, metadata.AutodiscoveryRunCompleted, runs[len(runs)-1].Status)
		})
	}
}

func TestSweepPacesAResumedRunFromTheResume(t *testing.T) {
	clock := newFakeClock()
	cursors := newMemCursorStore()
	reporter := &recordingReporter{}
	s := newTestSweeper(t, timedScanner(clock, 35*time.Second), reporter, cursors, 10)
	s.now = clock.now
	s.newProgressTicker = noTicks
	s.jitter = func() float64 { return 0.99 }

	req := testSweepRequest(t, "10.0.0.0/20", nil)
	startedAt := clock.now() - (24 * time.Hour).Milliseconds()
	require.NoError(t, cursors.Save("ad-1", cursorState{
		RunID:        "run-old",
		NextChunk:    32,
		Scanned:      32 * chunkSize,
		StartedAtMs:  startedAt,
		ConfigDigest: req.Digest,
	}))

	require.NoError(t, s.sweep(context.Background(), req))

	runs := reporter.recordedRuns()
	require.NotEmpty(t, runs)
	// Counted from the run start, the day of downtime would push every gap to the ceiling.
	assert.Equal(t, []int64{36 * 64, 40 * 64, 44 * 64, 48 * 64, 52 * 64, 56 * 64, 60 * 64}, progressScanned(runs))
	for _, run := range runs {
		assert.Equal(t, "run-old", run.RunID)
		assert.Equal(t, startedAt, run.StartedAtMs)
	}
}

func TestProgressHeartbeatReportsOnlyWhenQuiet(t *testing.T) {
	clock := newFakeClock()
	reporter := &recordingReporter{}
	s := newTestSweeper(t, answerAll(), reporter, newMemCursorStore(), 10)
	s.now = clock.now
	s.newProgressTicker = noTicks

	p, stop := s.startProgress(context.Background(), testSweepRequest(t, "10.0.0.0/16", nil), cursorState{RunID: "run-fixed", StartedAtMs: clock.now()})
	defer stop()

	clock.advance(200 * time.Second)
	p.heartbeat()
	assert.Empty(t, reporter.recordedRuns(), "a report went out 200s ago")

	clock.advance(100 * time.Second)
	p.heartbeat()
	require.Len(t, reporter.recordedRuns(), 1)

	clock.advance(progressInterval - progressMinGap)
	p.heartbeat()
	assert.Len(t, reporter.recordedRuns(), 2, "a tick a little early still reports")
}

func TestSweeperJitterStaysWithinBounds(t *testing.T) {
	s := newSweeper(silentAll().scan, &recordingReporter{}, newMemCursorStore(), semaphore.NewWeighted(1), 1, logmock.New(t))
	for range 1000 {
		f := s.jitter()
		assert.GreaterOrEqual(t, f, 1-progressJitter)
		assert.Less(t, f, 1+progressJitter)
	}
}

func TestSweepCountsIgnoredAddressesTowardsProgress(t *testing.T) {
	reporter := &recordingReporter{}
	s := newTestSweeper(t, answerAll(), reporter, newMemCursorStore(), 10)

	require.NoError(t, s.sweep(context.Background(), testSweepRequest(t, "10.0.0.0/26", []string{"10.0.0.1", "10.0.0.2"})))

	final := reporter.runs[len(reporter.runs)-1]
	assert.Equal(t, int64(64), final.AddressesScanned, "ignored addresses still count, so progress reaches 100%")
	assert.Len(t, reporter.devices, 1, "scanned counts every address; reported counts only the answers")
}

func TestSweepFullyIgnoredChunkHasNoTargets(t *testing.T) {
	ignored := make([]string, 0, 64)
	for i := 0; i < 64; i++ {
		ignored = append(ignored, "10.0.0."+strconv.Itoa(i))
	}

	scanner := answerAll()
	reporter := &recordingReporter{}
	s := newTestSweeper(t, scanner, reporter, newMemCursorStore(), 10)

	require.NoError(t, s.sweep(context.Background(), testSweepRequest(t, "10.0.0.0/26", ignored)))

	final := reporter.runs[len(reporter.runs)-1]
	assert.Equal(t, metadata.AutodiscoveryRunCompleted, final.Status)
	assert.Equal(t, int64(64), final.AddressesScanned)
	assert.Equal(t, 0, reporter.batches, "a chunk with no targets is not probed and reports nothing")
	assert.Empty(t, scanner.recorded(), "the probe package is never called for a fully ignored chunk")
}

func TestSweepResumesFromCursor(t *testing.T) {
	scanner := answerAll()
	reporter := &recordingReporter{}
	cursors := newMemCursorStore()
	s := newTestSweeper(t, scanner, reporter, cursors, 10)

	req := testSweepRequest(t, "10.0.0.0/24", nil)
	require.NoError(t, cursors.Save("ad-1", cursorState{
		RunID:        "run-earlier",
		NextChunk:    2,
		Scanned:      128,
		StartedAtMs:  1699000000000,
		ConfigDigest: req.Digest,
	}))

	require.NoError(t, s.sweep(context.Background(), req))

	assert.Len(t, scanner.recorded(), 2, "the first two chunks were already done")
	final := reporter.runs[len(reporter.runs)-1]
	assert.Equal(t, "run-earlier", final.RunID, "the cycle keeps its original run ID")
	assert.Equal(t, int64(1699000000000), final.StartedAtMs)
	assert.Equal(t, int64(256), final.AddressesScanned)
}

func TestSweepDiscardsCursorOnDigestChange(t *testing.T) {
	scanner := answerAll()
	reporter := &recordingReporter{}
	cursors := newMemCursorStore()
	s := newTestSweeper(t, scanner, reporter, cursors, 10)

	req := testSweepRequest(t, "10.0.0.0/24", nil)
	require.NoError(t, cursors.Save("ad-1", cursorState{
		RunID:        "run-earlier",
		NextChunk:    2,
		Scanned:      128,
		ConfigDigest: "a-different-digest",
	}))

	require.NoError(t, s.sweep(context.Background(), req))

	assert.Len(t, scanner.recorded(), 4, "the range changed, so the partial results are void")
	assert.Equal(t, "run-fixed", reporter.runs[0].RunID)
}

func TestSweepFailedChunkKeepsCursor(t *testing.T) {
	calls := 0
	scanner := &recordingScanner{respond: func(call scanCall) ([]probe.Result, error) {
		calls++
		if calls == 3 {
			return nil, errors.New("the scan exploded")
		}
		results := make([]probe.Result, 0, len(call.Targets))
		for _, ip := range call.Targets {
			results = append(results, probe.Result{Target: ip})
		}
		return results, nil
	}}
	reporter := &recordingReporter{}
	cursors := newMemCursorStore()
	s := newTestSweeper(t, scanner, reporter, cursors, 10)

	err := s.sweep(context.Background(), testSweepRequest(t, "10.0.0.0/24", nil))
	require.Error(t, err)

	final := reporter.runs[len(reporter.runs)-1]
	assert.Equal(t, metadata.AutodiscoveryRunFailed, final.Status)
	assert.Contains(t, final.Error, "the scan exploded")
	assert.Equal(t, int64(128), final.AddressesScanned)
	assert.Equal(t, int64(1700000030000), final.NextRunAtMs, "a failed cycle reports the same next due time as a completed one")

	saved, ok := cursors.Load("ad-1")
	require.True(t, ok, "a failed cycle keeps its cursor so the next tick resumes")
	assert.Equal(t, 2, saved.NextChunk)
	assert.Equal(t, "run-fixed", saved.RunID)
	assert.Equal(t, int64(1700000000000), saved.EndedAtMs, "a failed cycle is next due an interval later, like a completed one")
}

func TestSweepCancellationDoesNotReportFailure(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	scanner := &recordingScanner{respond: func(_ scanCall) ([]probe.Result, error) {
		cancel()
		return nil, context.Canceled
	}}
	reporter := &recordingReporter{}
	cursors := newMemCursorStore()
	s := newTestSweeper(t, scanner, reporter, cursors, 10)

	err := s.sweep(ctx, testSweepRequest(t, "10.0.0.0/24", nil))
	require.ErrorIs(t, err, context.Canceled)

	for _, run := range reporter.runs {
		assert.NotEqual(t, metadata.AutodiscoveryRunFailed, run.Status,
			"a stopping agent is not a broken run")
	}
	saved, ok := cursors.Load("ad-1")
	require.True(t, ok, "the cursor is kept, even though it holds no completed chunk yet")
	assert.Equal(t, 0, saved.NextChunk, "the interrupted chunk is not counted as done")
	assert.False(t, saved.Failed, "a stopping agent does not end the run")
	assert.Zero(t, saved.EndedAtMs, "a paused run resumes as soon as the agent is back")
}

func TestSweepCancellationMidRangeResumesWithTheSameRunID(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	calls := 0
	scanner := &recordingScanner{respond: func(call scanCall) ([]probe.Result, error) {
		calls++
		if calls == 3 {
			// Two chunks are already done, so the cursor holds real progress.
			cancel()
			return nil, context.Canceled
		}
		results := make([]probe.Result, 0, len(call.Targets))
		for _, ip := range call.Targets {
			results = append(results, probe.Result{Target: ip})
		}
		return results, nil
	}}
	reporter := &recordingReporter{}
	cursors := newMemCursorStore()
	s := newTestSweeper(t, scanner, reporter, cursors, 10)

	req := testSweepRequest(t, "10.0.0.0/24", nil)
	require.ErrorIs(t, s.sweep(ctx, req), context.Canceled)

	saved, ok := cursors.Load("ad-1")
	require.True(t, ok)
	assert.Equal(t, 2, saved.NextChunk, "the two completed chunks are not re-scanned")
	assert.Equal(t, "run-fixed", saved.RunID)
	assert.False(t, saved.Failed)

	// The next agent start picks the cycle back up where it stopped.
	resumeScanner := answerAll()
	s2 := newTestSweeper(t, resumeScanner, reporter, cursors, 10)
	s2.newRunID = func() string { return "run-should-not-be-used" }
	require.NoError(t, s2.sweep(context.Background(), req))

	assert.Len(t, resumeScanner.recorded(), 2, "only the remaining chunks are swept")
	final := reporter.runs[len(reporter.runs)-1]
	assert.Equal(t, metadata.AutodiscoveryRunCompleted, final.Status)
	assert.Equal(t, "run-fixed", final.RunID, "the resumed cycle keeps its original run ID")
	assert.Equal(t, int64(256), final.AddressesScanned)
	for _, run := range reporter.runs {
		assert.NotEqual(t, "run-should-not-be-used", run.RunID)
	}
	assert.Equal(t, 1, countRunStatus(reporter.runs, metadata.AutodiscoveryRunInProgress),
		"a plain restart mid-run does not duplicate the in_progress record")
}

func TestSweepResumesARunInterruptedBeforeItsFirstChunk(t *testing.T) {
	scanner := answerAll()
	reporter := &recordingReporter{}
	cursors := newMemCursorStore()
	s := newTestSweeper(t, scanner, reporter, cursors, 10)
	s.newRunID = func() string { return "run-should-not-be-used" }

	req := testSweepRequest(t, "10.0.0.0/25", nil)
	require.NoError(t, cursors.Save("ad-1", cursorState{
		RunID:        "run-earlier",
		NextChunk:    0,
		StartedAtMs:  1699000000000,
		ConfigDigest: req.Digest,
	}))

	require.NoError(t, s.sweep(context.Background(), req))

	runs := reporter.recordedRuns()
	for _, run := range runs {
		assert.Equal(t, "run-earlier", run.RunID)
	}
	assert.Zero(t, countRunStatus(runs, metadata.AutodiscoveryRunInProgress),
		"the run already reported in_progress before the interruption")
	final := runs[len(runs)-1]
	assert.Equal(t, metadata.AutodiscoveryRunCompleted, final.Status)
	assert.Equal(t, int64(1699000000000), final.StartedAtMs)
	assert.Len(t, scanner.recorded(), 2)
}

func TestSweepStartsANewRunAfterACompletedOne(t *testing.T) {
	scanner := answerAll()
	reporter := &recordingReporter{}
	cursors := newMemCursorStore()
	s := newTestSweeper(t, scanner, reporter, cursors, 10)

	req := testSweepRequest(t, "10.0.0.0/25", nil)
	require.NoError(t, cursors.Save("ad-1", cursorState{
		RunID:        "run-earlier",
		NextChunk:    2,
		Scanned:      128,
		StartedAtMs:  1699000000000,
		EndedAtMs:    1699000060000,
		ConfigDigest: req.Digest,
	}))

	require.NoError(t, s.sweep(context.Background(), req))

	runs := reporter.recordedRuns()
	assert.Equal(t, 1, countRunStatus(runs, metadata.AutodiscoveryRunInProgress))
	assert.Equal(t, "run-fixed", runs[len(runs)-1].RunID)
}

func TestSweepResumeAfterFailureOpensANewRun(t *testing.T) {
	calls := 0
	scanner := &recordingScanner{respond: func(call scanCall) ([]probe.Result, error) {
		calls++
		if calls == 3 {
			return nil, errors.New("the scan exploded")
		}
		results := make([]probe.Result, 0, len(call.Targets))
		for _, ip := range call.Targets {
			results = append(results, probe.Result{Target: ip})
		}
		return results, nil
	}}
	reporter := &recordingReporter{}
	cursors := newMemCursorStore()
	s := newTestSweeper(t, scanner, reporter, cursors, 10)

	req := testSweepRequest(t, "10.0.0.0/24", nil)
	require.Error(t, s.sweep(context.Background(), req))

	saved, ok := cursors.Load("ad-1")
	require.True(t, ok)
	assert.True(t, saved.Failed, "the terminal failed record is remembered on the cursor")

	// The next tick resumes the remaining chunks.
	s2 := newTestSweeper(t, answerAll(), reporter, cursors, 10)
	s2.newRunID = func() string { return "run-second" }
	require.NoError(t, s2.sweep(context.Background(), req))

	byRun := map[string][]metadata.AutodiscoveryRunStatus{}
	for _, run := range reporter.runs {
		byRun[run.RunID] = append(byRun[run.RunID], run.Status)
	}
	assert.Equal(t, []metadata.AutodiscoveryRunStatus{metadata.AutodiscoveryRunInProgress, metadata.AutodiscoveryRunFailed}, byRun["run-fixed"],
		"the failed run gets exactly one terminal record")
	assert.Equal(t, []metadata.AutodiscoveryRunStatus{metadata.AutodiscoveryRunInProgress, metadata.AutodiscoveryRunCompleted}, byRun["run-second"],
		"the remaining work runs under a new run ID with its own lifecycle")

	final := reporter.runs[len(reporter.runs)-1]
	assert.Equal(t, int64(256), final.AddressesScanned, "progress made before the failure is preserved")

	saved, ok = cursors.Load("ad-1")
	require.True(t, ok)
	assert.NotZero(t, saved.EndedAtMs, "the completed cycle records when it finished")
	assert.False(t, saved.Failed)
}

func TestSweepAloneUsesTheWholeBudget(t *testing.T) {
	scanner := answerAll()
	s := newTestSweeper(t, scanner, &recordingReporter{}, newMemCursorStore(), 10)

	require.NoError(t, s.sweep(context.Background(), testSweepRequest(t, "10.0.0.0/26", nil)))

	sent := scanner.recorded()
	require.Len(t, sent, 1)
	assert.Equal(t, 10, sent[0].Workers)
}

func TestSweepShareIsCappedAtTheChunkSize(t *testing.T) {
	scanner := answerAll()
	s := newTestSweeper(t, scanner, &recordingReporter{}, newMemCursorStore(), 100)

	require.NoError(t, s.sweep(context.Background(), testSweepRequest(t, "10.0.0.0/30", nil)))

	sent := scanner.recorded()
	require.Len(t, sent, 1)
	assert.Equal(t, 4, sent[0].Workers)
}

func TestSweepShareSplitsTheBudgetBetweenSweepsInProgress(t *testing.T) {
	s := newTestSweeper(t, answerAll(), &recordingReporter{}, newMemCursorStore(), 10)

	s.sweeping.Store(1)
	assert.Equal(t, int64(10), s.share(64))
	s.sweeping.Store(3)
	assert.Equal(t, int64(3), s.share(64))
	s.sweeping.Store(20)
	assert.Equal(t, int64(1), s.share(64), "the share never drops below one worker")
	s.sweeping.Store(0)
	assert.Equal(t, int64(10), s.share(64), "no sweep counted yet still gets the budget")
}

func TestSweepCountsItselfOnlyWhileSweeping(t *testing.T) {
	scanner := newBlockingScanner()
	s := newTestSweeper(t, &scanner.recordingScanner, &recordingReporter{}, newMemCursorStore(), 10)

	req := testSweepRequest(t, "10.0.0.0/26", nil)
	done := make(chan error, 1)
	go func() { done <- s.sweep(context.Background(), req) }()
	<-scanner.entered
	assert.Equal(t, int64(1), s.sweeping.Load())

	close(scanner.release)
	require.NoError(t, <-done)
	assert.Zero(t, s.sweeping.Load())
}

func TestSweepContinuesWhenAChunkReportFails(t *testing.T) {
	reporter := &recordingReporter{deviceErr: errors.New("intake unavailable")}
	cursors := newMemCursorStore()
	s := newTestSweeper(t, answerAll(), reporter, cursors, 10)

	req := testSweepRequest(t, "10.0.0.0/24", nil)
	reporter.failNextDeviceReports(1)
	require.NoError(t, s.sweep(context.Background(), req))

	final := reporter.runs[len(reporter.runs)-1]
	assert.Equal(t, metadata.AutodiscoveryRunCompleted, final.Status)
	assert.Equal(t, int64(256), final.AddressesScanned, "the unreported chunk still counts as swept")
	assert.Equal(t, 3, reporter.batches, "the three chunks after it are reported normally")
	saved, ok := cursors.Load("ad-1")
	require.True(t, ok)
	assert.NotZero(t, saved.EndedAtMs, "the cursor advanced past the failed report and the cycle completed")
}

func countRunStatus(runs []metadata.AutodiscoveryRunMetadata, status metadata.AutodiscoveryRunStatus) int {
	n := 0
	for _, run := range runs {
		if run.Status == status {
			n++
		}
	}
	return n
}

func TestSweepPassesTheResolvedOptionsToTheScanner(t *testing.T) {
	scanner := answerAll()
	s := newTestSweeper(t, scanner, &recordingReporter{}, newMemCursorStore(), 10)

	req := testSweepRequestWithOptions(t, "10.0.0.0/26", nil, probe.Options{
		Ping: &pingprobe.Options{Count: 1, Interval: time.Second, Timeout: time.Second},
		SNMP: testSNMPOptions(),
	})
	require.NoError(t, s.sweep(context.Background(), req))

	sent := scanner.recorded()
	require.Len(t, sent, 1)
	require.NotNil(t, sent[0].Options.Ping)
	require.NotNil(t, sent[0].Options.SNMP)
	assert.Len(t, sent[0].Targets, 64)
}

func TestSweepReportsNothingWhenNoAddressAnswers(t *testing.T) {
	reporter := &recordingReporter{}
	s := newTestSweeper(t, silentAll(), reporter, newMemCursorStore(), 10)

	require.NoError(t, s.sweep(context.Background(), testSweepRequest(t, "10.0.0.0/26", nil)))

	assert.Empty(t, reporter.devices)
	assert.Equal(t, 0, reporter.batches)
}

func ms(v int64) *int64 { return &v }

func TestToDiscoveredDevices(t *testing.T) {
	results := []probe.Result{
		{
			Target: "10.0.0.1",
			Ping:   &pingprobe.Reading{Success: true, RTT: 3 * time.Millisecond},
			SNMP:   &snmpprobe.Reading{Success: true, RTT: 7 * time.Millisecond, CredID: "cred-a", SysName: "router-1"},
		},
		{
			Target: "10.0.0.2",
			Ping:   &pingprobe.Reading{FailureReason: "timeout"},
			SNMP:   &snmpprobe.Reading{FailureReason: "timeout"},
		},
		{Target: "10.0.0.3"},
		{},
	}

	got := toDiscoveredDevices("ad-1", "run-1", results)
	require.Len(t, got, 1, "only addresses that answered a probe are reported")

	assert.Equal(t, metadata.DiscoveredDeviceMetadata{
		AutodiscoveryID: "ad-1", RunID: "run-1", IPAddress: "10.0.0.1", Name: "router-1",
		ProbeResults: []metadata.ProbeResult{
			{Kind: kindPing, Status: statusOK, RttMs: ms(3)},
			{Kind: kindSNMP, Status: statusOK, CredID: "cred-a", RttMs: ms(7)},
		},
	}, got[0])
}

func TestToDiscoveredDevicesRoundsTheRoundTripToTheNearestMillisecond(t *testing.T) {
	results := []probe.Result{{
		Target: "10.0.0.1",
		Ping:   &pingprobe.Reading{Success: true, RTT: 600 * time.Microsecond},
		SNMP:   &snmpprobe.Reading{Success: true, RTT: 1540 * time.Microsecond, CredID: "cred-a"},
	}}

	got := toDiscoveredDevices("ad-1", "run-1", results)
	require.Len(t, got, 1)
	assert.Equal(t, []metadata.ProbeResult{
		{Kind: kindPing, Status: statusOK, RttMs: ms(1)},
		{Kind: kindSNMP, Status: statusOK, CredID: "cred-a", RttMs: ms(2)},
	}, got[0].ProbeResults)
}

func TestToDiscoveredDevicesReportsAddressesThatAnswerOnlyOneProbe(t *testing.T) {
	results := []probe.Result{
		{
			// A device is there, but the range's credentials do not open it.
			Target: "10.0.0.1",
			Ping:   &pingprobe.Reading{Success: true},
			SNMP:   &snmpprobe.Reading{FailureReason: "authentication_error"},
		},
		{
			Target: "10.0.0.2",
			Ping:   &pingprobe.Reading{FailureReason: "timeout"},
			SNMP:   &snmpprobe.Reading{Success: true, CredID: "cred-a", SysName: "switch-1"},
		},
	}

	got := toDiscoveredDevices("ad-1", "run-1", results)
	require.Len(t, got, 2)

	assert.Equal(t, metadata.DiscoveredDeviceMetadata{
		AutodiscoveryID: "ad-1", RunID: "run-1", IPAddress: "10.0.0.1",
		ProbeResults: []metadata.ProbeResult{
			{Kind: kindPing, Status: statusOK, RttMs: ms(0)},
			{Kind: kindSNMP, Status: statusUnreachable, FailureReason: "authentication_error"},
		},
	}, got[0])

	assert.Equal(t, metadata.DiscoveredDeviceMetadata{
		AutodiscoveryID: "ad-1", RunID: "run-1", IPAddress: "10.0.0.2", Name: "switch-1",
		ProbeResults: []metadata.ProbeResult{
			{Kind: kindPing, Status: statusUnreachable, FailureReason: "timeout"},
			{Kind: kindSNMP, Status: statusOK, CredID: "cred-a", RttMs: ms(0)},
		},
	}, got[1])
}

func TestToDiscoveredDevicesSkipsAProbeThatDidNotRun(t *testing.T) {
	results := []probe.Result{{Target: "10.0.0.1", Ping: &pingprobe.Reading{Success: true}}}

	got := toDiscoveredDevices("ad-1", "run-1", results)
	require.Len(t, got, 1)
	assert.Equal(t, []metadata.ProbeResult{{Kind: kindPing, Status: statusOK, RttMs: ms(0)}}, got[0].ProbeResults,
		"a probe that did not run contributes no result entry")
}

func TestToDiscoveredDevicesReportsTheKindsInProbeOrder(t *testing.T) {
	results := []probe.Result{{
		Target: "10.0.0.1",
		Ping:   &pingprobe.Reading{Success: true},
		SNMP:   &snmpprobe.Reading{Success: true, SysName: "from-snmp"},
	}}

	got := toDiscoveredDevices("ad-1", "run-1", results)
	require.Len(t, got, 1)
	assert.Equal(t, "from-snmp", got[0].Name)
	assert.Equal(t, []string{kindPing, kindSNMP},
		[]string{got[0].ProbeResults[0].Kind, got[0].ProbeResults[1].Kind})
}

func TestSweepClearsTheUnscheduledMark(t *testing.T) {
	cursors := newMemCursorStore()
	s := newTestSweeper(t, answerAll(), &recordingReporter{}, cursors, 10)
	require.NoError(t, cursors.Save("ad-1", cursorState{RunID: "run-1", UnscheduledAtMs: 1}))

	s.clearUnscheduled("ad-1")
	s.clearUnscheduled("never-saved")

	assert.Zero(t, cursors.get("ad-1").UnscheduledAtMs)
	assert.Equal(t, "run-1", cursors.get("ad-1").RunID)
	assert.False(t, cursors.has("never-saved"))
}
