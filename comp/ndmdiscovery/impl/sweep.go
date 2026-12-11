// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package ndmdiscoveryimpl

import (
	"context"
	"errors"
	"math"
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

// progressInterval is how often a running sweep reports its progress.
const progressInterval = 300 * time.Second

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
	// progressEvery paces the in_progress reports, and disables them at zero.
	progressEvery     time.Duration
	newProgressTicker func(d time.Duration) (<-chan time.Time, func())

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

	scanned := &atomic.Int64{}
	scanned.Store(state.Scanned)
	stopProgress := s.startProgress(ctx, r, state, scanned)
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
		scanned.Store(state.Scanned)
		s.saveCursor(id, state)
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

// startProgress reports the run's progress every progressEvery until the returned
// stop is called. Stop is idempotent and waits for the reporter to go quiet.
func (s *sweeper) startProgress(ctx context.Context, r sweepRequest, state cursorState, scanned *atomic.Int64) func() {
	if s.progressEvery <= 0 {
		return func() {}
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
				s.reportRun(r, inProgressRun(r.Config.AutodiscoveryID, state.RunID, scanned.Load(), state.StartedAtMs))
			}
		}
	}()

	var once sync.Once
	return func() {
		once.Do(func() {
			close(done)
			stopTicker()
		})
		<-finished
	}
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
