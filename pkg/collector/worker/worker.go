// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package worker

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/benbjohnson/clock"

	telemetryimpl "github.com/DataDog/datadog-agent/comp/core/telemetry/impl"
	haagent "github.com/DataDog/datadog-agent/comp/haagent/def"
	"github.com/DataDog/datadog-agent/pkg/aggregator/sender"
	"github.com/DataDog/datadog-agent/pkg/collector/check"
	checkid "github.com/DataDog/datadog-agent/pkg/collector/check/id"
	"github.com/DataDog/datadog-agent/pkg/collector/runner/expvars"
	"github.com/DataDog/datadog-agent/pkg/collector/runner/tracker"
	pkgconfigsetup "github.com/DataDog/datadog-agent/pkg/config/setup"
	"github.com/DataDog/datadog-agent/pkg/metrics/servicecheck"
	"github.com/DataDog/datadog-agent/pkg/util/hostname"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	"github.com/DataDog/datadog-agent/pkg/util/utilizationtracker"
)

const (
	serviceCheckStatusKey = "datadog.agent.check_status"

	// Variables for the utilization expvars
	pollingInterval = 15 * time.Second
)

// The worker utilization is also reported via expvars, but it emits one metric
// for each worker, which is a bit inconvenient to use because the number of
// workers might be different on every Agent. With telemetry, we can use a
// single metric and put the worker name in a tag.
var workerUtilization = telemetryimpl.GetCompatComponent().NewGauge(
	"collector",
	"worker_utilization",
	[]string{"worker_name"},
	"Worker utilization. It's a value between 0 and 1 that represents the share of time that the check runner worker is running checks",
)

// checksSkippedAlreadyRunning counts the scheduled executions that were dropped
// because the previous execution of the same check had not finished yet. It is
// a counter, not a gauge, so that skips are not lost between two telemetry
// reports, and a check that is stuck (and so never completes a run) is counted.
var checksSkippedAlreadyRunning = telemetryimpl.GetCompatComponent().NewCounter(
	"checks",
	"skipped_already_running",
	[]string{"check_name"},
	"Number of check executions skipped because the previous execution of the check was still running",
)

// Worker is an object that encapsulates the logic to manage a loop of processing
// checks over the provided `PendingCheckChan`
type Worker struct {
	ID   int
	Name string

	checksTracker           *tracker.RunningChecksTracker
	getDefaultSenderFunc    func() (sender.Sender, error)
	pendingChecksChan       chan check.Check
	runnerID                int
	shouldAddCheckStatsFunc func(id checkid.ID) bool
	utilizationTickInterval time.Duration
	haAgent                 haagent.Component
	watchdogWarningTimeout  time.Duration
	isShadowWorker          bool
	clock                   clock.Clock
}

// NewWorker returns an instance of a `Worker` after parameter sanity checks are passed
func NewWorker(
	senderManager sender.SenderManager,
	haAgent haagent.Component,
	runnerID int,
	ID int,
	pendingChecksChan chan check.Check,
	checksTracker *tracker.RunningChecksTracker,
	shouldAddCheckStatsFunc func(id checkid.ID) bool,
	watchdogWarningTimeout time.Duration,
) (*Worker, error) {

	return newWorkerWithOptions(
		runnerID,
		ID,
		pendingChecksChan,
		checksTracker,
		shouldAddCheckStatsFunc,
		senderManager.GetDefaultSender,
		haAgent,
		pollingInterval,
		watchdogWarningTimeout,
		false,
	)
}

// NewShadowWorker returns a Worker that reads from the shadow check lane.
func NewShadowWorker(
	senderManager sender.SenderManager,
	haAgent haagent.Component,
	runnerID int,
	ID int,
	pendingChecksChan chan check.Check,
	checksTracker *tracker.RunningChecksTracker,
	shouldAddCheckStatsFunc func(id checkid.ID) bool,
	watchdogWarningTimeout time.Duration,
) (*Worker, error) {

	return newWorkerWithOptions(
		runnerID,
		ID,
		pendingChecksChan,
		checksTracker,
		shouldAddCheckStatsFunc,
		senderManager.GetDefaultSender,
		haAgent,
		pollingInterval,
		watchdogWarningTimeout,
		true,
	)
}

func newWorkerWithOptions(
	runnerID int,
	ID int,
	pendingChecksChan chan check.Check,
	checksTracker *tracker.RunningChecksTracker,
	shouldAddCheckStatsFunc func(id checkid.ID) bool,
	getDefaultSenderFunc func() (sender.Sender, error),
	haAgent haagent.Component,
	utilizationTickInterval time.Duration,
	watchdogWarningTimeout time.Duration,
	isShadowWorker bool,
) (*Worker, error) {
	if checksTracker == nil {
		return nil, errors.New("worker cannot initialize using a nil checksTracker")
	}

	if pendingChecksChan == nil {
		return nil, errors.New("worker cannot initialize using a nil pendingChecksChan")
	}

	if shouldAddCheckStatsFunc == nil {
		return nil, errors.New("worker cannot initialize using a nil shouldAddCheckStatsFunc")
	}

	if getDefaultSenderFunc == nil {
		return nil, errors.New("worker cannot initialize using a nil getDefaultSenderFunc")
	}

	workerName := fmt.Sprintf("worker_%d", ID)
	if isShadowWorker {
		workerName += " (shadow)"
	}

	return &Worker{
		ID:                      ID,
		Name:                    workerName,
		checksTracker:           checksTracker,
		pendingChecksChan:       pendingChecksChan,
		runnerID:                runnerID,
		shouldAddCheckStatsFunc: shouldAddCheckStatsFunc,
		getDefaultSenderFunc:    getDefaultSenderFunc,
		haAgent:                 haAgent,
		utilizationTickInterval: utilizationTickInterval,
		watchdogWarningTimeout:  watchdogWarningTimeout,
		isShadowWorker:          isShadowWorker,
		clock:                   clock.New(),
	}, nil
}

// Run waits for checks and run them as long as they arrive on the channel.
// The provided ctx is used for cancellable operations such as hostname resolution;
// it should be cancelled when the agent shuts down.
func (w *Worker) Run(ctx context.Context) {
	log.Debugf("Runner %d, worker %d, shadow: %t: Ready to process checks...", w.runnerID, w.ID, w.isShadowWorker)

	alpha := 0.25 // converges to 99.98% of constant input in 30 iterations.
	utilizationTracker := utilizationtracker.NewUtilizationTrackerWithClock(w.utilizationTickInterval, w.clock, alpha)

	utilizationUpdaterDone := startUtilizationUpdater(w, utilizationTracker)
	// Deferred in this order so that, on the way out, the tracker stops (closing
	// its Output channel) before we wait for the updater goroutine to drain it
	// and delete this worker's telemetry/expvar entries.
	defer func() { <-utilizationUpdaterDone }()
	defer utilizationTracker.Stop()

	cancel := startTrackerTicker(utilizationTracker, w.utilizationTickInterval, w.clock)
	defer cancel()

	// The worker exits after an interval-zero check, whether the check ran or
	// was skipped: the collector adds an extra worker for each such check, so
	// exiting returns the pool to its size. exitAfterCheck is set before the
	// skips below, so their `continue` also ends the loop.
	for exitAfterCheck := false; !exitAfterCheck; {
		check, ok := <-w.pendingChecksChan
		if !ok {
			break
		}
		checkLogger := CheckLogger{Check: check}
		longRunning := check.Interval() == 0
		exitAfterCheck = longRunning

		if w.haAgent.Enabled() && check.IsHASupported() && !w.haAgent.IsActive() {
			checkLogger.Debug("Check is an HA integration and current agent is not leader, skipping execution...")
			continue
		}

		// Add check to tracker if it's not already running
		if !w.checksTracker.AddCheck(check) {
			checkLogger.Debug("Check is already running, skipping execution...")
			checksSkippedAlreadyRunning.Inc(check.String())
			continue
		}

		var watchdogCancel chan struct{}
		var watchdogWG sync.WaitGroup
		if w.watchdogWarningTimeout > 0 {
			watchdogCancel = make(chan struct{})
			watchdogWG.Go(func() {
				select {
				case <-time.After(w.watchdogWarningTimeout):
					log.Warnf("Check %s is running for longer than the watchdog warning timeout of %s", check.ID(), w.watchdogWarningTimeout)
				case <-watchdogCancel:
				}
			})
		}

		checkStartTime := time.Now()

		checkLogger.CheckStarted()

		expvars.AddRunningCheckCount(1)
		expvars.SetRunningStats(check.ID(), checkStartTime)

		utilizationTracker.Started(longRunning)

		// Run the check, recovering from any panic so that a single
		// misbehaving check cannot crash the entire agent process.
		var checkErr error
		func() {
			defer func() {
				if r := recover(); r != nil {
					checkErr = fmt.Errorf("check panicked: %v", r)
					log.Errorf("Recovered from panic in check %s: %v", check, r)
				}
			}()
			checkErr = check.Run()
		}()

		utilizationTracker.Finished()

		expvars.DeleteRunningStats(check.ID())

		checkWarnings := check.GetWarnings()

		serviceCheckStatus := servicecheck.ServiceCheckOK

		if len(checkWarnings) != 0 {
			expvars.AddWarningsCount(len(checkWarnings))
			serviceCheckStatus = servicecheck.ServiceCheckWarning
		}

		if checkErr != nil {
			checkLogger.Error(checkErr)
			expvars.AddErrorsCount(1)
			serviceCheckStatus = servicecheck.ServiceCheckCritical
		}

		if !longRunning && !w.isShadowWorker {
			// Use the default sender for the service checks
			sender, err := w.getDefaultSenderFunc()
			if err != nil {
				log.Errorf("Error getting default sender: %v. Not sending status check for %s", err, check)
			}
			if sender != nil {
				serviceCheckTags := []string{"check:" + check.String(), "dd_enable_check_intake:true"}
				hname, _ := hostname.Get(ctx)
				if pkgconfigsetup.Datadog().GetBool("integration_check_status_enabled") {
					sender.ServiceCheck(serviceCheckStatusKey, serviceCheckStatus, hname, serviceCheckTags, "")
				}
				// FIXME(remy): this `Commit()` should be part of the `if` above, we keep
				// it here for now to make sure it's not breaking any historical behavior
				// with the shared default sender.
				sender.Commit()
			}
		}

		// Remove the check from the running list
		w.checksTracker.DeleteCheck(check.ID())

		// Publish statistics about this run
		expvars.AddRunningCheckCount(-1)
		expvars.AddRunsCount(1)

		if !longRunning || len(checkWarnings) != 0 || checkErr != nil {
			// If the scheduler isn't assigned (it should), just add stats
			// otherwise only do so if the check is in the scheduler
			if w.shouldAddCheckStatsFunc(check.ID()) {
				sStats, _ := check.GetSenderStats()
				// Checked again under the stats lock, in case the check was unscheduled since
				expvars.AddCheckStatsIfScheduled(w.shouldAddCheckStatsFunc, check, time.Since(checkStartTime), checkErr, checkWarnings, sStats, w.haAgent)
			}
		}

		checkLogger.CheckFinished()

		if watchdogCancel != nil {
			close(watchdogCancel)
			watchdogWG.Wait()
		}
	}

	log.Debugf("Runner %d, worker %d: Finished processing checks.", w.runnerID, w.ID)
}

// startUtilizationUpdater starts a goroutine that publishes utilization
// readings until ut.Output closes, then deletes this worker's telemetry and
// expvar entries. The returned channel is closed once that cleanup has run,
// so callers can wait for it instead of racing with it.
func startUtilizationUpdater(w *Worker, ut *utilizationtracker.UtilizationTracker) <-chan struct{} {
	name := w.Name

	expvars.SetWorkerStats(name, &expvars.WorkerStats{
		Utilization: 0.0,
		Excluded:    w.isShadowWorker, // isShadowWorker is known for the lifetime of the worker
	})

	workerUtilization.Set(0, name)

	done := make(chan struct{})
	go func() {
		defer close(done)
		for value := range ut.Output {
			expvars.SetWorkerStats(name, &expvars.WorkerStats{
				Utilization: value.Utilization,
				Excluded:    w.isShadowWorker || value.Excluded,
			})

			workerUtilization.Set(value.Utilization, name)
		}
		expvars.DeleteWorkerStats(name)
		// Workers exit after interval-zero checks while the Agent runs, and
		// worker names are never reused, so remove the series with the worker.
		workerUtilization.Delete(name)
	}()

	return done
}

func startTrackerTicker(ut *utilizationtracker.UtilizationTracker, interval time.Duration, clk clock.Clock) func() {
	ticker := clk.Ticker(interval)
	cancel := make(chan struct{}, 1)
	done := make(chan struct{})
	go func() {
		defer ticker.Stop()
		defer close(done)
		for {
			select {
			case <-ticker.C:
				ut.Tick()
			case <-cancel:
				return
			}
		}
	}()

	return func() {
		cancel <- struct{}{}
		<-done // make sure Tick will not be called after we return.
	}
}
