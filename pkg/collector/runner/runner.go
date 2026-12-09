// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package runner implements the runner component of the collector.
package runner

import (
	"context"
	"fmt"

	"sync"
	"time"

	"go.uber.org/atomic"

	telemetryimpl "github.com/DataDog/datadog-agent/comp/core/telemetry/impl"
	haagent "github.com/DataDog/datadog-agent/comp/haagent/def"
	"github.com/DataDog/datadog-agent/pkg/aggregator/sender"
	"github.com/DataDog/datadog-agent/pkg/collector/check"
	checkid "github.com/DataDog/datadog-agent/pkg/collector/check/id"
	"github.com/DataDog/datadog-agent/pkg/collector/runner/tracker"
	"github.com/DataDog/datadog-agent/pkg/collector/scheduler"
	"github.com/DataDog/datadog-agent/pkg/collector/worker"
	pkgconfigsetup "github.com/DataDog/datadog-agent/pkg/config/setup"
	"github.com/DataDog/datadog-agent/pkg/config/setup/constants"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

const (
	// Time to wait for a check to stop
	stopCheckTimeout time.Duration = 500 * time.Millisecond
	// Time to wait for all checks to stop
	stopAllChecksTimeout time.Duration = 2 * time.Second
)

var (
	// Atomic incrementing variables for generating globally unique runner and worker object IDs
	runnerIDGenerator = atomic.NewUint64(0)
	workerIDGenerator = atomic.NewUint64(0)
)

// Pool-wide utilization telemetry. These are deliberately untagged: they are
// aggregates over the whole worker pool, and the per-worker breakdown is
// already available through the collector__worker_utilization gauge and the
// status page. Keeping them untagged also keeps them cheap to ship as agent
// telemetry, where every distinct tag set costs an extra payload.
//
// All three describe the same population: the workers that are actually
// available to schedule checks on. Workers excluded from the aggregate (shadow
// workers, and workers pinned to a long-running check) are not counted.
var (
	workerUtilizationAvg = telemetryimpl.GetCompatComponent().NewGauge(
		"collector",
		"worker_utilization_avg",
		nil,
		"Average utilization across the check runner workers, between 0 and 1",
	)

	workerUtilizationMax = telemetryimpl.GetCompatComponent().NewGauge(
		"collector",
		"worker_utilization_max",
		nil,
		"Utilization of the most loaded check runner worker, between 0 and 1",
	)

	workerCount = telemetryimpl.GetCompatComponent().NewGauge(
		"collector",
		"workers",
		nil,
		"Number of check runner workers available to schedule checks on",
	)
)

// Runner is the object in charge of running all the checks
type Runner struct {
	senderManager       sender.SenderManager
	haAgent             haagent.Component
	isRunning           *atomic.Bool
	id                  int                           // Globally unique identifier for the Runner
	workers             map[int]*worker.Worker        // Workers currrently under this Runner's management
	shadowWorkers       map[int]*worker.Worker        // Shadow workers currently under this Runner's management
	workersLock         sync.Mutex                    // Lock to prevent concurrent worker changes
	minWorkers          int                           // Largest worker count requested so far, restored when workers exit
	isStaticWorkerCount bool                          // Flag indicating if numWorkers is dynamically updated
	pendingChecksChan   chan check.Check              // The channel where checks come from
	shadowChecksChan    chan check.Check              // The channel where shadow checks come from
	checksTracker       *tracker.RunningChecksTracker // Tracker in charge of maintaining the running check list
	scheduler           *scheduler.Scheduler          // Scheduler runner operates on
	schedulerLock       sync.RWMutex                  // Lock around operations on the scheduler
	utilizationMonitor  *worker.UtilizationMonitor    // Monitor in charge of checking the worker utilization
	utilizationLogLimit *log.Limit                    // Log limiter for utilization warnings
	stopWG              sync.WaitGroup                // Goroutines Stop waits for: monitor and checks
	// ctx is cancelled when the runner stops, providing a cancellation signal
	// to any context-aware operation inside workers (e.g. hostname resolution).
	ctx    context.Context
	cancel context.CancelFunc
}

// NewRunner takes the number of desired goroutines processing incoming checks.
func NewRunner(senderManager sender.SenderManager, haAgent haagent.Component) *Runner {
	numWorkers := pkgconfigsetup.Datadog().GetInt("check_runners")

	ctx, cancel := context.WithCancel(context.Background())

	r := &Runner{
		senderManager:       senderManager,
		haAgent:             haAgent,
		id:                  int(runnerIDGenerator.Inc()),
		isRunning:           atomic.NewBool(true),
		workers:             make(map[int]*worker.Worker),
		shadowWorkers:       make(map[int]*worker.Worker),
		isStaticWorkerCount: numWorkers != 0,
		pendingChecksChan:   make(chan check.Check),
		shadowChecksChan:    make(chan check.Check),
		checksTracker:       tracker.NewRunningChecksTracker(),
		utilizationMonitor:  worker.NewUtilizationMonitor(pkgconfigsetup.Datadog().GetFloat64("check_runner_utilization_threshold")),
		utilizationLogLimit: log.NewLogLimit(1, pkgconfigsetup.Datadog().GetDuration("check_runner_utilization_warning_cooldown")),
		ctx:                 ctx,
		cancel:              cancel,
	}

	if !r.isStaticWorkerCount {
		numWorkers = constants.DefaultNumWorkers
	}

	r.ensureMinWorkers(numWorkers)

	// Start monitoring worker utilization
	r.stopWG.Go(r.monitorWorkerUtilization)

	return r
}

// EnsureMinWorkers increases the number of workers to match the
// `desiredNumWorkers` parameter
func (r *Runner) ensureMinWorkers(desiredNumWorkers int) {
	r.workersLock.Lock()
	defer r.workersLock.Unlock()

	r.minWorkers = max(r.minWorkers, desiredNumWorkers)
	r.addMissingWorkersLocked()
}

// addMissingWorkersLocked adds workers until there are at least minWorkers.
// It must be called with workersLock held.
func (r *Runner) addMissingWorkersLocked() {
	currentWorkers := len(r.workers)
	desiredNumWorkers := r.minWorkers

	if desiredNumWorkers <= currentWorkers {
		return
	}

	workersToAdd := desiredNumWorkers - currentWorkers
	for idx := 0; idx < workersToAdd; idx++ {
		worker, err := r.newWorker(r.pendingChecksChan, false)
		if err == nil {
			r.workers[worker.ID] = worker
		}
	}

	log.Infof(
		"Runner %d added %d workers (total: %d)",
		r.id,
		workersToAdd,
		len(r.workers),
	)
}

// AddWorker adds a single worker to the runner.
func (r *Runner) AddWorker() {
	r.workersLock.Lock()
	defer r.workersLock.Unlock()

	worker, err := r.newWorker(r.pendingChecksChan, false)
	if err == nil {
		r.workers[worker.ID] = worker
	}
}

// AddShadowWorker adds a single shadow worker to the runner.
func (r *Runner) AddShadowWorker() {
	r.workersLock.Lock()
	defer r.workersLock.Unlock()

	worker, err := r.newWorker(r.shadowChecksChan, true)
	if err == nil {
		r.shadowWorkers[worker.ID] = worker
	}
}

// newWorker adds a new worker running in a separate goroutine
func (r *Runner) newWorker(pendingChecksChan chan check.Check, isShadowWorker bool) (*worker.Worker, error) {
	watchdogWarningTimeout := pkgconfigsetup.Datadog().GetDuration("check_watchdog_warning_timeout")

	newWorker := worker.NewWorker
	if isShadowWorker {
		newWorker = worker.NewShadowWorker
	}

	worker, err := newWorker(
		r.senderManager,
		r.haAgent,
		r.id,
		int(workerIDGenerator.Inc()),
		pendingChecksChan,
		r.checksTracker,
		r.ShouldAddCheckStats,
		watchdogWarningTimeout,
	)
	if err != nil {
		log.Errorf("Runner %d was unable to instantiate a worker: %s", r.id, err)
		return nil, err
	}

	go func() {
		defer r.removeWorker(worker.ID, isShadowWorker)

		worker.Run(r.ctx)
	}()

	return worker, nil
}

func (r *Runner) removeWorker(id int, isShadowWorker bool) {
	r.workersLock.Lock()
	defer r.workersLock.Unlock()

	if isShadowWorker {
		delete(r.shadowWorkers, id)
		return
	}
	delete(r.workers, id)

	// A worker exits after an interval-zero check. The collector added a worker
	// for that check, but ensureMinWorkers may have counted the busy worker
	// towards the minimum, so restore it. Workers also exit when the runner
	// stops, and must not be replaced then.
	if r.isRunning.Load() {
		r.addMissingWorkersLocked()
	}
}

// UpdateNumWorkers checks if the current number of workers is reasonable,
// and adds more if needed
func (r *Runner) UpdateNumWorkers(numChecks int64) {
	// We don't want to update the worker count when we have a static number defined
	if r.isStaticWorkerCount {
		return
	}

	// Find which range the number of checks we're running falls in
	var desiredNumWorkers int
	switch {
	case numChecks <= 10:
		desiredNumWorkers = 4
	case numChecks <= 15:
		desiredNumWorkers = 10
	case numChecks <= 20:
		desiredNumWorkers = 15
	case numChecks <= 25:
		desiredNumWorkers = 20
	default:
		desiredNumWorkers = constants.MaxNumWorkers
	}

	r.ensureMinWorkers(desiredNumWorkers)
}

// Stop closes the pending channel so all workers will exit their loop and terminate
// All publishers to the pending channel need to have stopped before Stop is called
func (r *Runner) Stop() {
	if !r.isRunning.CompareAndSwap(true, false) {
		log.Debugf("Runner %d already stopped, nothing to do here...", r.id)
		return
	}

	// Cancel the runner context to unblock any context-aware operations in workers
	// (e.g. hostname resolution via EC2 IMDS) that may be waiting on I/O, and to
	// wake up monitorWorkerUtilization immediately instead of on its next tick.
	r.cancel()

	log.Infof("Runner %d is shutting down...", r.id)
	close(r.pendingChecksChan)
	close(r.shadowChecksChan)

	// Stop running checks
	r.checksTracker.WithRunningChecks(func(runningChecks map[checkid.ID]check.Check) {
		// Stop all python subprocesses
		terminateChecksRunningProcesses()

		for _, c := range runningChecks {
			r.stopWG.Go(func() {
				err := r.StopCheck(c.ID())
				if err != nil {
					log.Warnf("Check %v not responding after %v: %s", c, stopCheckTimeout, err)
				}
			})
		}
	})

	globalDone := make(chan struct{})
	go func() {
		log.Debugf("Runner %d waiting for all the workers to exit...", r.id)
		r.stopWG.Wait()

		log.Debugf("All runner %d workers have been shut down", r.id)
		close(globalDone)
	}()

	select {
	case <-globalDone:
		log.Infof("Runner %d shut down", r.id)
	case <-time.After(stopAllChecksTimeout):
		log.Errorf(
			"Some checks on runner %d not responding after %v, timing out...",
			r.id,
			stopAllChecksTimeout,
		)
	}
}

// GetChan returns a write-only version of the pending channel
func (r *Runner) GetChan() chan<- check.Check {
	return r.pendingChecksChan
}

// GetShadowChan returns a write-only version of the pending shadow check channel.
func (r *Runner) GetShadowChan() chan<- check.Check {
	return r.shadowChecksChan
}

// SetScheduler sets the scheduler for the runner
func (r *Runner) SetScheduler(s *scheduler.Scheduler) {
	r.schedulerLock.Lock()
	r.scheduler = s
	r.schedulerLock.Unlock()
}

// getScheduler gets the scheduler set on the runner
func (r *Runner) getScheduler() *scheduler.Scheduler {
	r.schedulerLock.RLock()
	defer r.schedulerLock.RUnlock()

	return r.scheduler
}

// ShouldAddCheckStats returns true if check stats should be preserved or not
func (r *Runner) ShouldAddCheckStats(id checkid.ID) bool {
	r.schedulerLock.RLock()
	defer r.schedulerLock.RUnlock()

	// Access r.scheduler directly; calling getScheduler() here would try to
	// acquire schedulerLock.RLock() a second time on the same goroutine, which
	// deadlocks when a writer is waiting for the lock.
	if r.scheduler == nil || r.scheduler.IsCheckScheduled(id) {
		return true
	}

	return false
}

// StopCheck invokes the `Stop` method on a check if it's running. If the check
// is not running, this is a noop
func (r *Runner) StopCheck(id checkid.ID) error {
	done := make(chan bool)

	stopFunc := func(c check.Check) {
		log.Debugf("Stopping running check %s...", c.ID())
		go func() {
			// Remember that the check was stopped so that even if it runs we can discard its stats
			c.Stop()
			close(done)
		}()
	}

	if !r.checksTracker.WithCheck(id, stopFunc) {
		log.Debugf("Check %s is not running, not stopping it", id)
		return nil
	}

	select {
	case <-done:
		return nil
	case <-time.After(stopCheckTimeout):
		return fmt.Errorf("timeout during stop operation on check id %s", id)
	}
}

func (r *Runner) logWorkerUtilization() {
	overview, err := r.utilizationMonitor.GetWorkerOverview()
	if err != nil {
		log.Warnf("Error getting worker utilization data: %v", err)
		return
	}

	// Report the pool-wide numbers even when there is nothing to average over:
	// a worker count of 0 is what tells a consumer that the utilization values
	// carry no information for this interval.
	workerCount.Set(float64(overview.TotalWorkers))
	workerUtilizationAvg.Set(overview.AverageUtilization)
	workerUtilizationMax.Set(overview.MaxUtilization)

	averageUtilization := fmt.Sprintf("%.3f", overview.AverageUtilization)
	log.Debugf("Average worker utilization: %v", averageUtilization)

	if len(overview.WorkersOverThreshold) > 0 && r.utilizationLogLimit.ShouldLog() {
		log.Warnf("Workers over utilization threshold: %v", overview.WorkersOverThreshold)
	}
}

func (r *Runner) monitorWorkerUtilization() {
	interval := pkgconfigsetup.Datadog().GetDuration("check_runner_utilization_monitor_interval")
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-r.ctx.Done():
			return
		case <-ticker.C:
			r.logWorkerUtilization()
		}
	}
}
