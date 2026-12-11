// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package ndmdiscoveryimpl

import (
	"context"
	"errors"
	"math"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sync/semaphore"

	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	"github.com/DataDog/datadog-agent/pkg/networkdevice/metadata"
	"github.com/DataDog/datadog-agent/pkg/networkdevice/probe"
)

// Probe statuses reported per address.
const (
	statusOK          = "ok"
	statusUnreachable = "unreachable"
)

// Progress reporting pace: about progressUpdates reports per sweep, spaced
// between progressMinGap and progressInterval, with progressJitter applied.
const (
	progressInterval = 300 * time.Second
	progressMinGap   = 15 * time.Second
	progressUpdates  = 16
	progressJitter   = 0.2
)

// scanFunc probes a batch of addresses.
type scanFunc func(ctx context.Context, workers int, targets []string, opts probe.Options) ([]probe.Result, error)

// sweepRequest is everything one cycle over one range needs.
type sweepRequest struct {
	Config  rangeConfig
	Options probe.Options
	Plan    *chunkPlan
	Digest  string
	// Interval is how long after this cycle ends the range is next due.
	Interval time.Duration
	// Fresh sweeps the range now under a new run, whatever the cursor holds.
	// A requested sweep sets it, so neither a stale cursor nor a failed write
	// can turn the request into a no-op or a resume.
	Fresh bool
}

// sweeper runs one cycle over one range, chunk by chunk, persisting a resumable cursor.
type sweeper struct {
	scan     scanFunc
	reporter discoveryReporter
	cursors  cursorStore
	sem      *semaphore.Weighted
	// budget is the size of sem.
	budget int64
	// sweeping counts the sweeps in progress, which split the budget between them.
	sweeping atomic.Int64
	log      log.Component
	// progressEvery caps the gap between in_progress reports, and disables them at zero.
	progressEvery     time.Duration
	newProgressTicker func(d time.Duration) (<-chan time.Time, func())
	// jitter returns the factor applied to each progress gap.
	jitter func() float64

	now      func() int64
	newRunID func() string
}

func newSweeper(scan scanFunc, reporter discoveryReporter, cursors cursorStore, sem *semaphore.Weighted, budget int64, logger log.Component) *sweeper {
	if budget < 1 {
		budget = 1
	}
	return &sweeper{
		scan:          scan,
		reporter:      reporter,
		cursors:       cursors,
		sem:           sem,
		budget:        budget,
		log:           logger,
		progressEvery: progressInterval,
		newProgressTicker: func(d time.Duration) (<-chan time.Time, func()) {
			t := time.NewTicker(d)
			return t.C, t.Stop
		},
		jitter: func() float64 {
			return 1 + progressJitter*(2*rand.Float64()-1)
		},
		now:      func() int64 { return time.Now().UnixMilli() },
		newRunID: func() string { return uuid.New().String() },
	}
}

func (s *sweeper) sweep(ctx context.Context, r sweepRequest) error {
	id := r.Config.AutodiscoveryID
	s.sweeping.Add(1)
	defer s.sweeping.Add(-1)
	state, resumed := s.startState(r)
	total := r.Plan.chunkCount()

	if !resumed {
		s.log.Infof("ndmdiscovery: scanning range %s (%s): %d addresses in %d chunks, %d ignored, run %s",
			id, r.Config.NetworkAddress, r.Plan.totalAddresses(), total, r.Plan.ignoredCount(), state.RunID)
		// Saved before the first chunk, so the cursor never shows the previous run.
		s.saveCursor(id, state)
		s.reportRun(r, inProgressRun(id, state.RunID, state.Scanned, state.StartedAtMs))
	} else {
		s.log.Infof("ndmdiscovery: resuming the scan of range %s (%s) at chunk %d of %d, run %s",
			id, r.Config.NetworkAddress, state.NextChunk, total, state.RunID)
	}

	progress, stopProgress := s.startProgress(ctx, r, state)
	defer stopProgress()

	// reported is a lower bound after a restart: a resumed run inherits no count.
	reported := 0
	for state.NextChunk < total {
		chunk := r.Plan.chunk(state.NextChunk)

		devices, err := s.probe(ctx, r, state.RunID, chunk)
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				s.saveCursor(id, state)
				return err
			}
			// Marked failed so the resume opens a new run.
			ended := s.now()
			state.Failed = true
			state.EndedAtMs = ended
			s.saveCursor(id, state)
			stopProgress()
			s.reportRun(r, metadata.AutodiscoveryRunMetadata{
				AutodiscoveryID:  id,
				RunID:            state.RunID,
				Status:           metadata.AutodiscoveryRunFailed,
				AddressesScanned: state.Scanned,
				Error:            err.Error(),
				StartedAtMs:      state.StartedAtMs,
				FinishedAtMs:     ended,
				NextRunAtMs:      s.nextRunAt(r, ended),
			})
			return err
		}

		if len(devices) > 0 {
			run := inProgressRun(id, state.RunID, state.Scanned, state.StartedAtMs)
			if err := s.reporter.ReportDevices(r.Config.Namespace, run, devices); err != nil {
				// A transport failure is not a scan failure.
				s.log.Warnf("ndmdiscovery: failed to report chunk %d of range %s: %v", chunk.Index, id, err)
			} else {
				reported += len(devices)
			}
		}

		state.NextChunk++
		state.Scanned += int64(len(chunk.Targets))
		s.saveCursor(id, state)
		if state.NextChunk < total {
			progress.chunkDone(state.Scanned)
		}
	}

	stopProgress()

	s.log.Infof("ndmdiscovery: completed the scan of range %s (%s): %d addresses scanned, %d devices reported, run %s",
		id, r.Config.NetworkAddress, state.Scanned, reported, state.RunID)
	finished := s.now()
	s.reportRun(r, metadata.AutodiscoveryRunMetadata{
		AutodiscoveryID:  id,
		RunID:            state.RunID,
		Status:           metadata.AutodiscoveryRunCompleted,
		AddressesScanned: state.Scanned,
		StartedAtMs:      state.StartedAtMs,
		FinishedAtMs:     finished,
		NextRunAtMs:      s.nextRunAt(r, finished),
	})

	// Kept rather than cleared, so a restart knows when this range is next due.
	state.EndedAtMs = finished
	s.saveCursor(id, state)
	return nil
}

// dueIn is how long is left before the range is next due, and zero when it is
// due now. A range with no finished cycle on record is always due.
func (s *sweeper) dueIn(r sweepRequest) time.Duration {
	if r.Fresh {
		return 0
	}

	saved, ok := s.cursors.Load(r.Config.AutodiscoveryID)
	if !ok || saved.EndedAtMs == 0 || saved.ConfigDigest != r.Digest {
		return 0
	}

	elapsed := time.Duration(s.now()-saved.EndedAtMs) * time.Millisecond
	if elapsed < 0 || elapsed >= r.Interval {
		return 0
	}
	return r.Interval - elapsed
}

// nextRunAt is the earliest the range is swept again, counting from endedAtMs.
func (s *sweeper) nextRunAt(r sweepRequest, endedAtMs int64) int64 {
	if r.Interval <= 0 {
		return 0
	}
	return endedAtMs + r.Interval.Milliseconds()
}

// startState resumes the persisted cycle when the range and its credentials
// are unchanged, and starts a new one otherwise. It reports whether it resumed.
func (s *sweeper) startState(r sweepRequest) (cursorState, bool) {
	if saved, ok := s.cursors.Load(r.Config.AutodiscoveryID); !r.Fresh && ok &&
		saved.ConfigDigest == r.Digest &&
		(saved.NextChunk > 0 || saved.EndedAtMs == 0) &&
		saved.NextChunk < r.Plan.chunkCount() {
		if !saved.Failed {
			return saved, true
		}

		// The saved run already reported a terminal status, so the remaining
		// chunks continue under a fresh run.
		saved.RunID = s.newRunID()
		saved.StartedAtMs = s.now()
		saved.Failed = false
		s.saveCursor(r.Config.AutodiscoveryID, saved)
		s.reportRun(r, inProgressRun(r.Config.AutodiscoveryID, saved.RunID, saved.Scanned, saved.StartedAtMs))
		return saved, true
	}

	return cursorState{
		RunID:     s.newRunID(),
		NextChunk: 0,
		// Ignored addresses are counted up front so the total is still reached.
		Scanned:      int64(r.Plan.ignoredCount()),
		StartedAtMs:  s.now(),
		ConfigDigest: r.Digest,
	}, false
}

func (s *sweeper) probe(ctx context.Context, r sweepRequest, runID string, chunk probeChunk) ([]metadata.DiscoveredDeviceMetadata, error) {
	if len(chunk.Targets) == 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return nil, nil
	}

	workers := s.share(len(chunk.Targets))
	if err := s.sem.Acquire(ctx, workers); err != nil {
		return nil, err
	}
	defer s.sem.Release(workers)

	res, err := s.scan(ctx, int(workers), chunk.Targets, r.Options)
	if err != nil {
		return nil, err
	}
	return toDiscoveredDevices(r.Config.AutodiscoveryID, runID, res), nil
}

// share is one chunk's slice of the budget: an even split between the sweeps in
// progress, capped at the chunk's size since a chunk cannot use more workers.
func (s *sweeper) share(targets int) int64 {
	active := max(s.sweeping.Load(), 1)
	return max(min(s.budget/active, int64(targets)), 1)
}

func (s *sweeper) saveCursor(id string, state cursorState) {
	state.UnscheduledAtMs = 0
	if err := s.cursors.Save(id, state); err != nil {
		s.log.Warnf("ndmdiscovery: failed to persist the cursor of range %s: %v", id, err)
	}
}

// clearUnscheduled drops the mark a range's cursor got while the range was outside the configuration.
func (s *sweeper) clearUnscheduled(id string) {
	if saved, ok := s.cursors.Load(id); ok && saved.UnscheduledAtMs != 0 {
		s.saveCursor(id, saved)
	}
}

// progressTracker paces the in_progress reports of one sweep.
type progressTracker struct {
	s           *sweeper
	r           sweepRequest
	runID       string
	startedAtMs int64
	// probed is the number of addresses the sweep probes, ignored ones excluded.
	probed int64

	mu      sync.Mutex
	scanned int64
	lastMs  int64
	factor  float64
	// sessionMs and sessionScanned are where this process picked the run up.
	sessionMs      int64
	sessionScanned int64
}

// startProgress tracks the run's progress until the returned stop is called.
// Stop is idempotent and waits for the reporter to go quiet.
func (s *sweeper) startProgress(ctx context.Context, r sweepRequest, state cursorState) (*progressTracker, func()) {
	now := s.now()
	p := &progressTracker{
		s:              s,
		r:              r,
		runID:          state.RunID,
		startedAtMs:    state.StartedAtMs,
		probed:         max(int64(r.Plan.totalAddresses()-r.Plan.ignoredCount()), 1),
		scanned:        state.Scanned,
		lastMs:         now,
		factor:         s.jitter(),
		sessionMs:      now,
		sessionScanned: state.Scanned,
	}
	if s.progressEvery <= 0 {
		return p, func() {}
	}

	tick, stopTicker := s.newProgressTicker(s.progressEvery)
	done := make(chan struct{})
	finished := make(chan struct{})

	go func() {
		defer close(finished)
		for {
			select {
			case <-ctx.Done():
				return
			case <-done:
				return
			case <-tick:
				p.heartbeat()
			}
		}
	}()

	var once sync.Once
	return p, func() {
		once.Do(func() {
			close(done)
			stopTicker()
		})
		<-finished
	}
}

// chunkDone records the progress after a chunk and reports it once the gap has elapsed.
func (p *progressTracker) chunkDone(scanned int64) {
	if p.s.progressEvery <= 0 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.scanned = scanned
	now := p.s.now()
	if time.Duration(now-p.lastMs)*time.Millisecond >= p.gap(now) {
		p.report(now)
	}
}

// heartbeat reports the progress when nothing was reported for about progressEvery.
func (p *progressTracker) heartbeat() {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.s.now()
	if time.Duration(now-p.lastMs)*time.Millisecond >= p.s.progressEvery-progressMinGap {
		p.report(now)
	}
}

// gap is the wait before the next chunk report: a share of the estimated sweep duration.
func (p *progressTracker) gap(now int64) time.Duration {
	done := p.scanned - p.sessionScanned
	elapsed := time.Duration(now-p.sessionMs) * time.Millisecond
	if done <= 0 || elapsed <= 0 {
		return p.s.progressEvery
	}
	estimate := float64(elapsed) * float64(p.probed) / float64(done)
	gap := estimate / progressUpdates * p.factor
	return time.Duration(min(max(gap, float64(progressMinGap)), float64(p.s.progressEvery)))
}

func (p *progressTracker) report(now int64) {
	p.s.reportRun(p.r, inProgressRun(p.r.Config.AutodiscoveryID, p.runID, p.scanned, p.startedAtMs))
	p.lastMs = now
	p.factor = p.s.jitter()
}

// inProgressRun is the record a cycle reports while it is still scanning, and
// that travels with every device batch it publishes.
func inProgressRun(autodiscoveryID, runID string, scanned, startedAtMs int64) metadata.AutodiscoveryRunMetadata {
	return metadata.AutodiscoveryRunMetadata{
		AutodiscoveryID:  autodiscoveryID,
		RunID:            runID,
		Status:           metadata.AutodiscoveryRunInProgress,
		AddressesScanned: scanned,
		StartedAtMs:      startedAtMs,
	}
}

func (s *sweeper) reportRun(r sweepRequest, run metadata.AutodiscoveryRunMetadata) {
	if err := s.reporter.ReportRun(r.Config.Namespace, run); err != nil {
		s.log.Warnf("ndmdiscovery: failed to report the run status of range %s: %v", r.Config.AutodiscoveryID, err)
	}
}

// toDiscoveredDevices converts one chunk's probe results into report documents,
// skipping the addresses that answered no probe.
func toDiscoveredDevices(autodiscoveryID, runID string, results []probe.Result) []metadata.DiscoveredDeviceMetadata {
	devices := make([]metadata.DiscoveredDeviceMetadata, 0, len(results))
	for _, r := range results {
		if r.Target == "" {
			continue
		}

		device := metadata.DiscoveredDeviceMetadata{
			AutodiscoveryID: autodiscoveryID,
			RunID:           runID,
			IPAddress:       r.Target,
		}
		answered := false

		if p := r.Ping; p != nil {
			result := metadata.ProbeResult{
				Kind:   kindPing,
				Status: statusString(p.Success),
				RttMs:  rttMs(p.Success, p.RTT),
			}
			if p.Success {
				answered = true
			} else {
				result.FailureReason = p.FailureReason
			}
			device.ProbeResults = append(device.ProbeResults, result)
		}

		if sn := r.SNMP; sn != nil {
			result := metadata.ProbeResult{
				Kind:   kindSNMP,
				Status: statusString(sn.Success),
				RttMs:  rttMs(sn.Success, sn.RTT),
			}
			if sn.Success {
				answered = true
				result.CredID = sn.CredID
				if device.Name == "" {
					device.Name = sn.SysName
				}
			} else {
				result.FailureReason = sn.FailureReason
			}
			device.ProbeResults = append(device.ProbeResults, result)
		}

		if !answered {
			continue
		}
		devices = append(devices, device)
	}
	return devices
}

func statusString(success bool) string {
	if success {
		return statusOK
	}
	return statusUnreachable
}

// rttMs is the round-trip time in milliseconds, set only when the probe answered.
func rttMs(success bool, rtt time.Duration) *int64 {
	if !success {
		return nil
	}
	ms := int64(math.Round(float64(rtt) / float64(time.Millisecond)))
	return &ms
}
