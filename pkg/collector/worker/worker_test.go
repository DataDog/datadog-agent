// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package worker

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"expvar"
	"fmt"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/benbjohnson/clock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"

	"github.com/DataDog/datadog-agent/comp/core/config"
	"github.com/DataDog/datadog-agent/comp/core/hostname/hostnameimpl"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	telemetry "github.com/DataDog/datadog-agent/comp/core/telemetry/def"
	telemetryimpl "github.com/DataDog/datadog-agent/comp/core/telemetry/impl"
	haagent "github.com/DataDog/datadog-agent/comp/haagent/def"
	haagentimpl "github.com/DataDog/datadog-agent/comp/haagent/impl"
	haagentmock "github.com/DataDog/datadog-agent/comp/haagent/mock"
	"github.com/DataDog/datadog-agent/pkg/aggregator"
	"github.com/DataDog/datadog-agent/pkg/aggregator/mocksender"
	"github.com/DataDog/datadog-agent/pkg/aggregator/sender"
	"github.com/DataDog/datadog-agent/pkg/collector/check"
	checkid "github.com/DataDog/datadog-agent/pkg/collector/check/id"
	"github.com/DataDog/datadog-agent/pkg/collector/check/stub"
	"github.com/DataDog/datadog-agent/pkg/collector/runner/expvars"
	"github.com/DataDog/datadog-agent/pkg/collector/runner/tracker"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/metrics/servicecheck"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

type testCheck struct {
	stub.StubCheck
	sync.Mutex
	doErr       bool
	doWarn      bool
	doPanic     bool
	id          string
	longRunning bool
	t           *testing.T
	runFunc     func(id checkid.ID)
	runCount    *atomic.Uint64
}

func (c *testCheck) ID() checkid.ID { return checkid.ID(c.id) }
func (c *testCheck) String() string { return checkid.IDToCheckName(c.ID()) }
func (c *testCheck) RunCount() int  { return int(c.runCount.Load()) }

func (c *testCheck) Interval() time.Duration {
	if c.longRunning {
		return 0
	}

	return 123
}

func (c *testCheck) GetWarnings() []error {
	if c.doWarn {
		return []error{errors.New("Warning")}
	}

	return []error{}
}

func (c *testCheck) Run() error {
	if c.runFunc != nil {
		c.runFunc(c.ID())
	}

	c.runCount.Inc()

	c.Lock()
	defer c.Unlock()

	if c.doPanic {
		panic("simulated third-party library panic")
	}

	if c.doErr {
		return errors.New("myerror")
	}

	return nil
}

// Helpers

// AssertAsyncWorkerCount returns the expvar count of the currently-running
// workers. The function is exported since other tests in this directory use
// it as well.
func AssertAsyncWorkerCount(t *testing.T, count int) {
	for idx := 0; idx < 100; idx++ {
		workers := expvars.GetWorkerCount()
		if workers == count {
			// This may seem superfluous but we want to ensure that at least one
			// assertion runs in all cases
			require.Equal(t, count, workers)
			return
		}

		time.Sleep(10 * time.Millisecond)
	}

	require.Equal(t, count, expvars.GetWorkerCount())
}

func newCheck(t *testing.T, id string, doErr bool, runFunc func(checkid.ID)) *testCheck {
	return &testCheck{
		doErr:    doErr,
		t:        t,
		id:       id,
		runFunc:  runFunc,
		runCount: atomic.NewUint64(0),
	}
}

type testHACheck struct {
	testCheck
}

func (c *testHACheck) IsHASupported() bool {
	return true
}

func newHACheck(t *testing.T, id string, doErr bool, runFunc func(checkid.ID)) *testHACheck {
	return &testHACheck{
		testCheck: testCheck{
			doErr:    doErr,
			t:        t,
			id:       id,
			runFunc:  runFunc,
			runCount: atomic.NewUint64(0),
		},
	}
}

func assertErrorCount(t *testing.T, c check.Check, count int) {
	stats, found := expvars.CheckStats(c.ID())
	require.True(t, found)
	assert.Equal(t, count, int(stats.TotalErrors))
}

// Tests

func TestWorkerInit(t *testing.T) {
	checksTracker := &tracker.RunningChecksTracker{}
	pendingChecksChan := make(chan check.Check, 1)
	mockShouldAddStatsFunc := func(checkid.ID) bool { return true }

	senderManager := aggregator.NewNoOpSenderManager()
	_, err := NewWorker(senderManager, haagentmock.NewMockHaAgent(), 1, 2, nil, checksTracker, mockShouldAddStatsFunc, 0)
	require.NotNil(t, err)

	_, err = NewWorker(senderManager, haagentmock.NewMockHaAgent(), 1, 2, pendingChecksChan, nil, mockShouldAddStatsFunc, 0)
	require.NotNil(t, err)

	_, err = NewWorker(senderManager, haagentmock.NewMockHaAgent(), 1, 2, pendingChecksChan, checksTracker, nil, 0)
	require.NotNil(t, err)

	worker, err := NewWorker(senderManager, haagentmock.NewMockHaAgent(), 1, 2, pendingChecksChan, checksTracker, mockShouldAddStatsFunc, 0)
	assert.Nil(t, err)
	assert.NotNil(t, worker)
}

func TestWorkerInitExpvarStats(t *testing.T) {
	// Reset expvars before test
	expvars.Reset()

	checksTracker := &tracker.RunningChecksTracker{}
	pendingChecksChan := make(chan check.Check, 1)
	mockShouldAddStatsFunc := func(checkid.ID) bool { return true }

	var wg sync.WaitGroup

	assert.Equal(t, 0, expvars.GetWorkerCount())

	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()

			worker, err := NewWorker(aggregator.NewNoOpSenderManager(), haagentmock.NewMockHaAgent(), 1, idx, pendingChecksChan, checksTracker, mockShouldAddStatsFunc, 0)
			assert.Nil(t, err)

			worker.Run(context.Background())
		}(i)
	}

	AssertAsyncWorkerCount(t, 20)

	close(pendingChecksChan)
	wg.Wait()

	AssertAsyncWorkerCount(t, 0)
}

// standbyHaAgent is an HA agent that is enabled but not the leader.
type standbyHaAgent struct{ haagent.Component }

func (standbyHaAgent) Enabled() bool  { return true }
func (standbyHaAgent) IsActive() bool { return false }

func hasWorkerUtilizationMetric(t require.TestingT, name string) bool {
	metrics, err := telemetryimpl.GetCompatComponent().Gather(telemetry.NoFilter)
	require.NoError(t, err)
	for _, family := range metrics {
		for _, metric := range family.GetMetric() {
			for _, label := range metric.GetLabel() {
				if label.GetName() == "worker_name" && label.GetValue() == name {
					return true
				}
			}
		}
	}
	return false
}

func TestWorkerExitsAfterIntervalZeroCheck(t *testing.T) {
	newOneShot := func(id string) *testCheck {
		return &testCheck{t: t, id: id, longRunning: true, runCount: atomic.NewUint64(0)}
	}
	panicking := newOneShot("one-shot:panic")
	panicking.doPanic = true
	haCheck := newHACheck(t, "one-shot:ha", false, nil)
	haCheck.longRunning = true

	tests := []struct {
		name  string
		check interface {
			check.Check
			RunCount() int
		}
		haAgent        haagent.Component
		alreadyRunning bool
		expectedRuns   int
	}{
		{"check runs", newOneShot("one-shot:run"), haagentmock.NewMockHaAgent(), false, 1},
		{"check panics", panicking, haagentmock.NewMockHaAgent(), false, 1},
		{"skipped on HA standby", haCheck, standbyHaAgent{}, false, 0},
		{"skipped while already running", newOneShot("one-shot:running"), haagentmock.NewMockHaAgent(), true, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			configmock.New(t).SetInTest("hostname", "myhost")
			expvars.Reset()
			synctest.Test(t, func(t *testing.T) {
				checksTracker := tracker.NewRunningChecksTracker()
				if tt.alreadyRunning {
					require.True(t, checksTracker.AddCheck(tt.check))
				}
				// The channel stays open: the worker must exit on its own and
				// leave the periodic check for another worker.
				periodic := newCheck(t, "periodic:1", false, nil)
				pendingChecksChan := make(chan check.Check, 2)
				pendingChecksChan <- tt.check
				pendingChecksChan <- periodic

				worker, err := NewWorker(aggregator.NewNoOpSenderManager(), tt.haAgent, 100, 200,
					pendingChecksChan, checksTracker, func(checkid.ID) bool { return true }, 0)
				require.NoError(t, err)
				done := make(chan struct{})
				go func() {
					worker.Run(context.Background())
					close(done)
				}()
				select {
				case <-done:
				case <-time.After(5 * time.Second):
					t.Fatal("worker did not exit after its interval-zero check")
				}

				// The utilization updater cleans up after Run returns.
				synctest.Wait()

				assert.Equal(t, tt.expectedRuns, tt.check.RunCount())
				assert.Zero(t, periodic.RunCount())
				assert.Len(t, pendingChecksChan, 1)
				assert.Zero(t, expvars.GetWorkerCount())
				assert.False(t, hasWorkerUtilizationMetric(t, worker.Name))
			})
		})
	}
}

func TestWorkerName(t *testing.T) {
	checksTracker := &tracker.RunningChecksTracker{}
	pendingChecksChan := make(chan check.Check, 1)
	mockShouldAddStatsFunc := func(checkid.ID) bool { return true }

	for _, id := range []int{1, 100, 500} {
		expectedName := fmt.Sprintf("worker_%d", id)
		worker, err := NewWorker(aggregator.NewNoOpSenderManager(), haagentmock.NewMockHaAgent(), 1, id, pendingChecksChan, checksTracker, mockShouldAddStatsFunc, 0)
		assert.Nil(t, err)
		assert.NotNil(t, worker)

		require.Equal(t, worker.Name, expectedName)
	}
}

func TestWorker(t *testing.T) {
	mockConfig := configmock.New(t)
	expvars.Reset()
	mockConfig.SetInTest("hostname", "myhost")

	var wg sync.WaitGroup

	checksTracker := tracker.NewRunningChecksTracker()
	pendingChecksChan := make(chan check.Check, 10)
	mockShouldAddStatsFunc := func(checkid.ID) bool { return true }

	testCheck1 := newCheck(t, "testing:123", false, nil)
	testCheck2 := newCheck(t, "testing2:234", false, nil)

	upperTimeStatLimit := time.Now().Add(-1 * time.Second)

	// This closure ensures that the mid-run worker state is correct too
	observerAssertFunc := func(id checkid.ID) {
		assert.Equal(t, 2, testCheck1.RunCount())
		assert.Equal(t, 1, testCheck2.RunCount())

		assert.Equal(t, 2, len(expvars.GetCheckStats()))
		_, found := expvars.CheckStats(id)
		assert.False(t, found)

		assert.Equal(t, 1, expvars.GetWorkerCount())

		assert.Equal(t, 1, int(expvars.GetRunningCheckCount()))
		assert.Equal(t, 1, len(checksTracker.RunningChecks()))
		assert.NotNil(t, checksTracker.RunningChecks()[id])

		assert.False(t, expvars.GetRunningStats(id).IsZero())
		assert.True(t, expvars.GetRunningStats(id).After(upperTimeStatLimit))
		assert.True(t, expvars.GetRunningStats(id).Before(time.Now().Add(1*time.Second)))
	}
	observerTestCheck := newCheck(t, "observer:123", false, observerAssertFunc)

	pendingChecksChan <- testCheck1
	pendingChecksChan <- testCheck2
	pendingChecksChan <- testCheck1
	pendingChecksChan <- observerTestCheck
	pendingChecksChan <- testCheck2
	pendingChecksChan <- testCheck1
	close(pendingChecksChan)

	worker, err := NewWorker(aggregator.NewNoOpSenderManager(), haagentmock.NewMockHaAgent(), 100, 200, pendingChecksChan, checksTracker, mockShouldAddStatsFunc, 0)
	require.Nil(t, err)

	wg.Add(1)
	go func() {
		defer wg.Done()
		worker.Run(context.Background())
	}()

	wg.Wait()

	assert.Equal(t, 3, testCheck1.RunCount())
	assert.Equal(t, 2, testCheck2.RunCount())
	assert.Equal(t, 1, observerTestCheck.RunCount())

	assert.Equal(t, 3, len(expvars.GetCheckStats()))
	for _, expectedCheck := range []check.Check{
		testCheck1,
		testCheck2,
		observerTestCheck,
	} {
		_, found := expvars.CheckStats(expectedCheck.ID())
		assert.True(t, found)

		assert.True(t, expvars.GetRunningStats(expectedCheck.ID()).IsZero())
	}

	assert.Equal(t, 0, int(expvars.GetRunningCheckCount()))
	assert.Equal(t, 0, len(checksTracker.RunningChecks()))
	AssertAsyncWorkerCount(t, 0)
}

func TestWorkerUtilizationExpvars(t *testing.T) {
	mockConfig := configmock.New(t)
	expvars.Reset()
	mockConfig.SetInTest("hostname", "myhost")

	var wg sync.WaitGroup

	checksTracker := tracker.NewRunningChecksTracker()
	pendingChecksChan := make(chan check.Check, 10)
	mockShouldAddStatsFunc := func(checkid.ID) bool { return true }

	blockingCheck := newCheck(t, "testing:123", false, nil)
	longRunningCheck := &testCheck{
		t:           t,
		id:          "mycheck",
		longRunning: true,
		runCount:    atomic.NewUint64(0),
	}

	blockingCheck.Lock()
	longRunningCheck.Lock()

	const tickInterval = 100 * time.Millisecond
	clk := clock.NewMock()

	worker, err := newWorkerWithOptions(
		1,
		2,
		pendingChecksChan,
		checksTracker,
		mockShouldAddStatsFunc,
		func() (sender.Sender, error) { return nil, nil },
		haagentmock.NewMockHaAgent(),
		tickInterval,
		10*time.Second,
		false,
	)
	require.Nil(t, err)
	worker.clock = clk

	wg.Add(1)
	go func() {
		defer wg.Done()
		worker.Run(context.Background())
	}()

	// Clean things up
	defer func() {
		close(pendingChecksChan)
		wg.Wait()

		AssertAsyncWorkerCount(t, 0)
		assertWorkerUtilizationGaugeAbsent(t, "worker_2")
	}()

	// No tasks should equal no utilization
	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.InDelta(c, getWorkerUtilizationExpvar(c, "worker_2"), 0, 0)
	}, 500*time.Millisecond, 100*time.Millisecond)

	// High util checks should be reflected in expvars, but a regular blocking
	// check should not exclude the worker from the aggregate utilization stats.

	pendingChecksChan <- blockingCheck

	// Wait for the worker to have picked up the check (and so, called
	// utilizationTracker.Started) before advancing the clock, so that every
	// tick we feed the tracker counts towards busy time.
	require.Eventually(t, func() bool { return blockingCheck.RunCount() == 1 }, time.Second, time.Millisecond)
	advanceUtilizationTicks(clk, tickInterval, 40) // alpha=0.25 converges to 99.98% in 30 iterations

	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.InDelta(c, getWorkerUtilizationExpvar(c, "worker_2"), 1, 0.05)
		assert.False(c, getWorkerExcludedExpvar(c, "worker_2"))
	}, time.Second, 10*time.Millisecond)

	monitor := NewUtilizationMonitor(0.8)
	utilizations, err := monitor.GetAllWorkerUtilizations()
	require.NoError(t, err)
	assert.Contains(t, utilizations, "worker_2")

	blockingCheck.Unlock()

	// Long running checks should also be counted as high utilization in the
	// per-worker expvars, but the worker should now be excluded from the
	// aggregate utilization stats since it's now dedicated to that check.

	pendingChecksChan <- longRunningCheck

	require.Eventually(t, func() bool { return longRunningCheck.RunCount() == 1 }, time.Second, time.Millisecond)
	advanceUtilizationTicks(clk, tickInterval, 40)

	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.InDelta(c, getWorkerUtilizationExpvar(c, "worker_2"), 1, 0.05)
		assert.True(c, getWorkerExcludedExpvar(c, "worker_2"))
	}, time.Second, 10*time.Millisecond)

	utilizations, err = monitor.GetAllWorkerUtilizations()
	require.NoError(t, err)
	assert.NotContains(t, utilizations, "worker_2")

	longRunningCheck.Unlock()
}

func TestWorkerErrorAndWarningHandling(t *testing.T) {
	mockConfig := configmock.New(t)
	expvars.Reset()
	mockConfig.SetInTest("hostname", "myhost")

	var wg sync.WaitGroup

	checksTracker := tracker.NewRunningChecksTracker()
	pendingChecksChan := make(chan check.Check, 10)
	mockShouldAddStatsFunc := func(checkid.ID) bool { return true }
	mockConfig = configmock.New(t)

	mockConfig.SetInTest("hostname", "myhost")

	testCheck1 := newCheck(t, "testing:123", true, nil)
	testCheck2 := newCheck(t, "testing2:234", true, nil)
	testCheck3 := newCheck(t, "testing3:345", false, nil)

	for _, c := range []check.Check{
		testCheck1,
		testCheck2,
		testCheck3,
		testCheck3,
		testCheck1,
		testCheck1,
	} {
		pendingChecksChan <- c
	}
	close(pendingChecksChan)

	worker, err := NewWorker(aggregator.NewNoOpSenderManager(), haagentmock.NewMockHaAgent(), 100, 200, pendingChecksChan, checksTracker, mockShouldAddStatsFunc, 0)
	require.Nil(t, err)
	AssertAsyncWorkerCount(t, 0)

	wg.Add(1)
	go func() {
		defer wg.Done()
		worker.Run(context.Background())
	}()

	wg.Wait()

	assert.Equal(t, 3, testCheck1.RunCount())
	assert.Equal(t, 1, testCheck2.RunCount())
	assert.Equal(t, 2, testCheck3.RunCount())

	assertErrorCount(t, testCheck1, 3)
	assertErrorCount(t, testCheck2, 1)
	assertErrorCount(t, testCheck3, 0)

	assert.Equal(t, 6, int(expvars.GetRunsCount()))
	assert.Equal(t, 4, int(expvars.GetErrorsCount()))
	assert.Equal(t, 0, int(expvars.GetWarningsCount()))

	AssertAsyncWorkerCount(t, 0)
}

func TestWorkerConcurrentCheckScheduling(t *testing.T) {
	mockConfig := configmock.New(t)
	expvars.Reset()
	mockConfig.SetInTest("hostname", "myhost")

	checksTracker := tracker.NewRunningChecksTracker()
	pendingChecksChan := make(chan check.Check, 10)
	mockShouldAddStatsFunc := func(checkid.ID) bool { return true }
	mockConfig = configmock.New(t)

	mockConfig.SetInTest("hostname", "myhost")

	testCheck := newCheck(t, "testing:123", true, nil)

	// Make it appear as though the check is already running
	checksTracker.AddCheck(testCheck)

	pendingChecksChan <- testCheck
	close(pendingChecksChan)

	worker, err := NewWorker(aggregator.NewNoOpSenderManager(), haagentmock.NewMockHaAgent(), 100, 200, pendingChecksChan, checksTracker, mockShouldAddStatsFunc, 0)
	require.Nil(t, err)

	before := skippedAlreadyRunningCount(t, testCheck.String())

	worker.Run(context.Background())

	assert.Equal(t, 0, testCheck.RunCount())
	assert.Equal(t, 0, int(expvars.GetRunsCount()))
	assert.Equal(t, 0, int(expvars.GetErrorsCount()))
	assert.Equal(t, 0, int(expvars.GetWarningsCount()))
	assert.Equal(t, before+1, skippedAlreadyRunningCount(t, testCheck.String()))
}

// skippedAlreadyRunningCount returns the current value of the
// checks.skipped_already_running counter for the given check name.
func skippedAlreadyRunningCount(t *testing.T, checkName string) float64 {
	t.Helper()

	families, err := telemetryimpl.GetCompatComponent().Gather(telemetry.NoFilter)
	require.NoError(t, err)

	for _, family := range families {
		if family.GetName() != "checks__skipped_already_running" {
			continue
		}
		for _, metric := range family.GetMetric() {
			for _, label := range metric.GetLabel() {
				if label.GetName() == "check_name" && label.GetValue() == checkName {
					return metric.GetCounter().GetValue()
				}
			}
		}
	}
	return 0
}

func TestWorkerStatsAddition(t *testing.T) {
	mockConfig := configmock.New(t)
	expvars.Reset()
	mockConfig.SetInTest("hostname", "myhost")

	checksTracker := tracker.NewRunningChecksTracker()

	shouldAddStatsFunc := func(id checkid.ID) bool {
		return string(id) != "squelched:123"
	}
	mockConfig = configmock.New(t)

	mockConfig.SetInTest("hostname", "myhost")

	longRunningCheckNoErrorNoWarning := &testCheck{
		t:           t,
		id:          "mycheck_noerr_nowarn",
		longRunning: true,
		runCount:    atomic.NewUint64(0),
	}

	longRunningCheckWithError := &testCheck{
		t:           t,
		id:          "mycheck_witherr",
		longRunning: true,
		doErr:       true,
		runCount:    atomic.NewUint64(0),
	}

	longRunningCheckWithWarnings := &testCheck{
		t:           t,
		id:          "mycheck_withwarn",
		longRunning: true,
		doWarn:      true,
		runCount:    atomic.NewUint64(0),
	}
	squelchedStatsCheck := newCheck(t, "squelched:123", false, nil)

	// A worker exits after an interval-zero check, so each check gets its own.
	for _, c := range []check.Check{longRunningCheckNoErrorNoWarning, longRunningCheckWithError, longRunningCheckWithWarnings, squelchedStatsCheck} {
		pendingChecksChan := make(chan check.Check, 1)
		pendingChecksChan <- c
		close(pendingChecksChan)

		worker, err := NewWorker(aggregator.NewNoOpSenderManager(), haagentmock.NewMockHaAgent(), 100, 200, pendingChecksChan, checksTracker, shouldAddStatsFunc, 0)
		require.Nil(t, err)

		worker.Run(context.Background())
	}

	for c, statsExpected := range map[check.Check]bool{
		longRunningCheckNoErrorNoWarning: false,
		longRunningCheckWithError:        true,
		longRunningCheckWithWarnings:     true,
		squelchedStatsCheck:              false,
	} {
		_, found := expvars.CheckStats(c.ID())
		assert.True(t, found == statsExpected)
	}
}

func TestWorkerServiceCheckSending(t *testing.T) {
	expvars.Reset()
	mockConfig := configmock.New(t)
	mockConfig.SetInTest("hostname", "myhost")
	mockConfig.SetInTest("integration_check_status_enabled", true)

	var wg sync.WaitGroup

	checksTracker := tracker.NewRunningChecksTracker()
	pendingChecksChan := make(chan check.Check, 10)
	mockShouldAddStatsFunc := func(checkid.ID) bool { return true }

	goodCheck := newCheck(t, "goodcheck:123", false, nil)
	checkWithError := newCheck(t, "check_witherr:123", true, nil)
	checkWithWarnings := &testCheck{
		t:        t,
		id:       "check_withwarn:123",
		doWarn:   true,
		runCount: atomic.NewUint64(0),
	}

	pendingChecksChan <- goodCheck
	pendingChecksChan <- checkWithWarnings
	pendingChecksChan <- checkWithError
	close(pendingChecksChan)

	mockSender := mocksender.NewMockSender(t, "")

	worker, err := newWorkerWithOptions(
		100,
		200,
		pendingChecksChan,
		checksTracker,
		mockShouldAddStatsFunc,
		func() (sender.Sender, error) {
			return mockSender, nil
		},
		haagentmock.NewMockHaAgent(),
		pollingInterval,
		10*time.Second,
		false,
	)
	require.Nil(t, err)

	mockSender.On("Commit").Return().Times(3)
	mockSender.On(
		"ServiceCheck",
		serviceCheckStatusKey,
		servicecheck.ServiceCheckOK,
		"myhost",
		[]string{"check:goodcheck", "dd_enable_check_intake:true"},
		"",
	).Return().Times(1)

	mockSender.On(
		"ServiceCheck",
		serviceCheckStatusKey,
		servicecheck.ServiceCheckWarning,
		"myhost",
		[]string{"check:check_withwarn", "dd_enable_check_intake:true"},
		"",
	).Return().Times(1)

	mockSender.On(
		"ServiceCheck",
		serviceCheckStatusKey,
		servicecheck.ServiceCheckCritical,
		"myhost",
		[]string{"check:check_witherr", "dd_enable_check_intake:true"},
		"",
	).Return().Times(1)

	// Run the worker
	wg.Add(1)
	go func() {
		defer wg.Done()
		worker.Run(context.Background())
	}()

	wg.Wait()

	// Quick sanity check
	assert.Equal(t, 3, int(expvars.GetRunsCount()))

	// Go through the expectations
	mockSender.AssertExpectations(t)
	mockSender.AssertNumberOfCalls(t, "Commit", 3)
	mockSender.AssertNumberOfCalls(t, "ServiceCheck", 3)
}

func TestShadowWorkerDoesNotSendServiceCheck(t *testing.T) {
	expvars.Reset()
	mockConfig := configmock.New(t)
	mockConfig.SetInTest("hostname", "myhost")
	mockConfig.SetInTest("integration_check_status_enabled", true)

	checksTracker := tracker.NewRunningChecksTracker()
	pendingChecksChan := make(chan check.Check, 1)
	mockShouldAddStatsFunc := func(checkid.ID) bool { return true }

	pendingChecksChan <- newCheck(t, "shadowcheck:123:shadow", false, nil)
	close(pendingChecksChan)

	mockSender := mocksender.NewMockSender(t, "")

	worker, err := newWorkerWithOptions(
		100,
		200,
		pendingChecksChan,
		checksTracker,
		mockShouldAddStatsFunc,
		func() (sender.Sender, error) {
			return mockSender, nil
		},
		haagentmock.NewMockHaAgent(),
		pollingInterval,
		10*time.Second,
		true,
	)
	require.NoError(t, err)

	worker.Run(context.Background())

	assert.Equal(t, 1, int(expvars.GetRunsCount()))
	mockSender.AssertNumberOfCalls(t, "Commit", 0)
	mockSender.AssertNumberOfCalls(t, "ServiceCheck", 0)
}

func TestShadowWorkerExcludedFromUtilizationAggregate(t *testing.T) {
	expvars.Reset()
	mockConfig := configmock.New(t)
	mockConfig.SetInTest("hostname", "myhost")

	checksTracker := tracker.NewRunningChecksTracker()
	pendingChecksChan := make(chan check.Check, 10)
	mockShouldAddStatsFunc := func(checkid.ID) bool { return true }

	blockingCheck := newCheck(t, "testing:123", false, nil)
	blockingCheck.Lock()

	const tickInterval = 100 * time.Millisecond
	clk := clock.NewMock()

	worker, err := newWorkerWithOptions(
		1,
		2,
		pendingChecksChan,
		checksTracker,
		mockShouldAddStatsFunc,
		func() (sender.Sender, error) { return nil, nil },
		haagentmock.NewMockHaAgent(),
		tickInterval,
		10*time.Second,
		true, // isShadowWorker
	)
	require.NoError(t, err)
	worker.clock = clk

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		worker.Run(context.Background())
	}()

	defer func() {
		close(pendingChecksChan)
		wg.Wait()

		assertWorkerUtilizationGaugeAbsent(t, worker.Name)
	}()

	pendingChecksChan <- blockingCheck

	// Wait for the worker to have picked up the check (and so, called
	// utilizationTracker.Started) before advancing the clock, so that every
	// tick we feed the tracker counts towards busy time.
	require.Eventually(t, func() bool { return blockingCheck.RunCount() == 1 }, time.Second, time.Millisecond)
	advanceUtilizationTicks(clk, tickInterval, 40) // alpha=0.25 converges to 99.98% in 30 iterations

	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.InDelta(c, getWorkerUtilizationExpvar(c, worker.Name), 1, 0.05)
		assert.True(c, getWorkerExcludedExpvar(c, worker.Name))
	}, time.Second, 10*time.Millisecond)

	monitor := NewUtilizationMonitor(0.8)
	utilizations, err := monitor.GetAllWorkerUtilizations()
	require.NoError(t, err)
	assert.NotContains(t, utilizations, worker.Name)

	blockingCheck.Unlock()
}

func TestWorkerSenderNil(t *testing.T) {
	mockConfig := configmock.New(t)
	expvars.Reset()
	mockConfig.SetInTest("hostname", "myhost")

	checksTracker := tracker.NewRunningChecksTracker()
	pendingChecksChan := make(chan check.Check, 10)
	mockShouldAddStatsFunc := func(checkid.ID) bool { return true }

	pendingChecksChan <- newCheck(t, "goodcheck:123", false, nil)
	close(pendingChecksChan)

	worker, err := newWorkerWithOptions(
		100,
		200,
		pendingChecksChan,
		checksTracker,
		mockShouldAddStatsFunc,
		func() (sender.Sender, error) {
			return nil, errors.New("testerr")
		},
		haagentmock.NewMockHaAgent(),
		pollingInterval,
		10*time.Second,
		false,
	)
	require.Nil(t, err)

	// Implicit assertion that we don't panic
	worker.Run(context.Background())

	// Quick sanity check
	assert.Equal(t, 1, int(expvars.GetRunsCount()))
}

func TestWorkerServiceCheckSendingLongRunningTasks(t *testing.T) {
	mockConfig := configmock.New(t)
	expvars.Reset()
	mockConfig.SetInTest("hostname", "myhost")

	checksTracker := tracker.NewRunningChecksTracker()
	pendingChecksChan := make(chan check.Check, 10)
	mockShouldAddStatsFunc := func(checkid.ID) bool { return true }

	longRunningCheck := &testCheck{
		t:           t,
		id:          "mycheck",
		longRunning: true,
		runCount:    atomic.NewUint64(0),
	}

	pendingChecksChan <- longRunningCheck
	close(pendingChecksChan)

	mockSender := mocksender.NewMockSender(t, "")

	worker, err := newWorkerWithOptions(
		100,
		200,
		pendingChecksChan,
		checksTracker,
		mockShouldAddStatsFunc,
		func() (sender.Sender, error) {
			return mockSender, nil
		},
		haagentmock.NewMockHaAgent(),
		pollingInterval,
		10*time.Second,
		false,
	)
	require.Nil(t, err)

	worker.Run(context.Background())

	// Quick sanity check
	assert.Equal(t, 1, int(expvars.GetRunsCount()))

	mockSender.AssertNumberOfCalls(t, "Commit", 0)
	mockSender.AssertNumberOfCalls(t, "ServiceCheck", 0)
}

func TestWorker_HaIntegration(t *testing.T) {
	testHostname := "myhost"

	tests := []struct {
		name                         string
		haAgentEnabled               bool
		setLeaderValue               string
		expectedSnmpCheckRunCount    int
		expectedUnknownCheckRunCount int
	}{
		{
			name: "ha-agent enabled and is leader",
			// should run HA-integrations
			// should run "non HA integrations"
			haAgentEnabled:               true,
			setLeaderValue:               testHostname,
			expectedSnmpCheckRunCount:    1,
			expectedUnknownCheckRunCount: 1,
		},
		{
			name: "ha-agent enabled and not leader",
			// should skip HA-integrations
			// should run "non HA integrations"
			haAgentEnabled:               true,
			setLeaderValue:               "leader-is-another-agent",
			expectedSnmpCheckRunCount:    0,
			expectedUnknownCheckRunCount: 1,
		},
		{
			name: "ha-agent disabled",
			// When ha-agent is disabled, the agent behave as standalone agent (non HA) and will always run all integrations.
			// should run all integrations
			haAgentEnabled:               false,
			setLeaderValue:               "",
			expectedSnmpCheckRunCount:    1,
			expectedUnknownCheckRunCount: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			expvars.Reset()

			var wg sync.WaitGroup

			checksTracker := tracker.NewRunningChecksTracker()
			pendingChecksChan := make(chan check.Check, 10)
			mockShouldAddStatsFunc := func(checkid.ID) bool { return true }

			snmpCheck := newHACheck(t, "snmp:123", false, nil)
			unknownCheck := newCheck(t, "unknown-check:123", false, nil)

			pendingChecksChan <- snmpCheck
			pendingChecksChan <- unknownCheck
			close(pendingChecksChan)

			agentConfigs := map[string]interface{}{
				"hostname":         testHostname,
				"ha_agent.enabled": tt.haAgentEnabled,
				"config_id":        "my-config-01",
			}
			logComponent := logmock.New(t)
			agentConfigComponent := config.NewMockWithOverrides(t, agentConfigs)
			requires := haagentimpl.Requires{
				Logger:      logComponent,
				AgentConfig: agentConfigComponent,
				Hostname:    hostnameimpl.NewHostnameService(),
			}
			haagentcomp, _ := haagentimpl.NewComponent(requires)
			haagentcomp.Comp.SetLeader(tt.setLeaderValue)

			worker, err := NewWorker(aggregator.NewNoOpSenderManager(), haagentcomp.Comp, 100, 200, pendingChecksChan, checksTracker, mockShouldAddStatsFunc, 0)
			require.Nil(t, err)

			wg.Add(1)
			go func() {
				defer wg.Done()
				worker.Run(context.Background())
			}()

			wg.Wait()

			assert.Equal(t, tt.expectedSnmpCheckRunCount, snmpCheck.RunCount())
			assert.Equal(t, tt.expectedUnknownCheckRunCount, unknownCheck.RunCount())

			// make sure the check is deleted from checksTracker
			assert.Equal(t, 0, len(checksTracker.RunningChecks()))
		})
	}
}

// getWorkerUtilizationExpvar returns the utilization as presented by expvars
// for a named worker.
func getWorkerUtilizationExpvar(c *assert.CollectT, name string) float64 {
	runnerMapExpvar := expvar.Get("runner")
	require.NotNil(c, runnerMapExpvar)

	workersExpvar := runnerMapExpvar.(*expvar.Map).Get("Workers")
	require.NotNil(c, workersExpvar)

	instancesExpvar := workersExpvar.(*expvar.Map).Get("Instances")
	require.NotNil(c, instancesExpvar)

	workerStatsExpvar := instancesExpvar.(*expvar.Map).Get(name)
	require.NotNil(c, workerStatsExpvar)

	workerStats := workerStatsExpvar.(*expvars.WorkerStats)
	require.NotNil(c, workerStats)

	return workerStats.Utilization
}

// getWorkerExcludedExpvar returns the Excluded flag as presented by expvars
// for a named worker.
func getWorkerExcludedExpvar(c *assert.CollectT, name string) bool {
	instancesExpvar := expvars.GetWorkerInstances()
	require.NotNil(c, instancesExpvar)

	workerStatsExpvar := instancesExpvar.Get(name)
	require.NotNil(c, workerStatsExpvar)

	workerStats := workerStatsExpvar.(*expvars.WorkerStats)
	require.NotNil(c, workerStats)

	return workerStats.Excluded
}

// workerUtilizationGaugeMetricName is the fully-qualified prometheus name for
// the workerUtilization gauge defined in worker.go (subsystem "collector",
// name "worker_utilization").
const workerUtilizationGaugeMetricName = "collector__worker_utilization"

// assertWorkerUtilizationGaugeAbsent fails the test if the workerUtilization
// telemetry gauge still has a series for the given worker name, which would
// mean startUtilizationUpdater's cleanup goroutine leaked it past the
// worker's shutdown.
func assertWorkerUtilizationGaugeAbsent(t *testing.T, workerName string) {
	t.Helper()

	families, err := telemetryimpl.GetCompatComponent().Gather(telemetry.NoFilter)
	require.NoError(t, err)

	for _, family := range families {
		if family.GetName() != workerUtilizationGaugeMetricName {
			continue
		}

		for _, metric := range family.GetMetric() {
			for _, label := range metric.GetLabel() {
				if label.GetName() == "worker_name" && label.GetValue() == workerName {
					require.Fail(t, "worker utilization gauge was not deleted on worker shutdown", "worker: %s", workerName)
				}
			}
		}
	}
}

// advanceUtilizationTicks feeds n ticks of the given interval to a mock clock,
// one at a time, so that the utilization tracker's ticker goroutine has a
// chance to drain each one before the next is generated.
func advanceUtilizationTicks(clk *clock.Mock, interval time.Duration, n int) {
	for i := 0; i < n; i++ {
		clk.Add(interval)
	}
}

func TestWorkerWatchdogWarningLog(t *testing.T) {
	tests := []struct {
		name             string
		watchdogTimeout  time.Duration
		checkDuration    time.Duration
		expectWarningLog bool
	}{
		{
			name:             "logs warning when check exceeds timeout",
			watchdogTimeout:  50 * time.Millisecond,
			checkDuration:    100 * time.Millisecond,
			expectWarningLog: true,
		},
		{
			name:             "no warning when timeout is not configured",
			watchdogTimeout:  0,
			checkDuration:    100 * time.Millisecond,
			expectWarningLog: false,
		},
		{
			name:             "no warning when check completes before timeout",
			watchdogTimeout:  200 * time.Millisecond,
			checkDuration:    10 * time.Millisecond,
			expectWarningLog: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			expvars.Reset()
			mockConfig := configmock.New(t)
			mockConfig.SetInTest("hostname", "myhost")

			var logBuffer bytes.Buffer
			logWriter := bufio.NewWriter(&logBuffer)
			l, err := log.LoggerFromWriterWithMinLevelAndLvlFuncMsgFormat(logWriter, log.WarnLvl)
			require.NoError(t, err)
			log.SetupLogger(l, "warn")

			checksTracker := tracker.NewRunningChecksTracker()
			pendingChecksChan := make(chan check.Check, 1)

			slowCheck := newCheck(t, "slow_check:123", false, nil)
			slowCheck.Lock()
			pendingChecksChan <- slowCheck

			worker, err := newWorkerWithOptions(
				1, 2,
				pendingChecksChan,
				checksTracker,
				func(checkid.ID) bool { return true },
				func() (sender.Sender, error) { return nil, nil },
				haagentmock.NewMockHaAgent(),
				100*time.Millisecond,
				tt.watchdogTimeout,
				false,
			)
			require.NoError(t, err)

			var wg sync.WaitGroup
			wg.Add(1)
			go func() {
				defer wg.Done()
				worker.Run(context.Background())
			}()

			time.Sleep(tt.checkDuration)
			slowCheck.Unlock()
			close(pendingChecksChan)
			wg.Wait()

			logWriter.Flush()
			logOutput := logBuffer.String()

			if tt.expectWarningLog {
				assert.Contains(t, logOutput, "slow_check:123")
				assert.Contains(t, logOutput, "running for longer than the watchdog warning timeout")
			} else {
				assert.NotContains(t, logOutput, "running for longer than the watchdog warning timeout")
			}
		})
	}
}

func TestWorkerRecoverFromCheckPanic(t *testing.T) {
	mockConfig := configmock.New(t)
	expvars.Reset()
	mockConfig.SetInTest("hostname", "myhost")

	var wg sync.WaitGroup

	checksTracker := tracker.NewRunningChecksTracker()
	pendingChecksChan := make(chan check.Check, 10)
	mockShouldAddStatsFunc := func(checkid.ID) bool { return true }

	panicCheck := &testCheck{
		doPanic:  true,
		id:       "panicking_check:123",
		t:        t,
		runCount: atomic.NewUint64(0),
	}
	normalCheck := newCheck(t, "normal_check:456", false, nil)
	errorCheck := newCheck(t, "error_check:789", true, nil)

	// Schedule: panic, normal, panic again, error, normal
	// The worker must survive the panics and run all checks.
	pendingChecksChan <- panicCheck
	pendingChecksChan <- normalCheck
	pendingChecksChan <- panicCheck
	pendingChecksChan <- errorCheck
	pendingChecksChan <- normalCheck
	close(pendingChecksChan)

	worker, err := NewWorker(
		aggregator.NewNoOpSenderManager(),
		haagentmock.NewMockHaAgent(),
		100, 200,
		pendingChecksChan,
		checksTracker,
		mockShouldAddStatsFunc,
		0,
	)
	require.NoError(t, err)

	wg.Add(1)
	go func() {
		defer wg.Done()
		worker.Run(context.Background())
	}()

	wg.Wait()

	// All checks ran despite the panics
	assert.Equal(t, 2, panicCheck.RunCount(), "panicking check should have run twice")
	assert.Equal(t, 2, normalCheck.RunCount(), "normal check should have run twice")
	assert.Equal(t, 1, errorCheck.RunCount(), "error check should have run once")

	// Panics count as errors
	assertErrorCount(t, panicCheck, 2)
	assertErrorCount(t, errorCheck, 1)
	assertErrorCount(t, normalCheck, 0)

	// Total: 5 runs, 3 errors (2 panics + 1 doErr)
	assert.Equal(t, 5, int(expvars.GetRunsCount()))
	assert.Equal(t, 3, int(expvars.GetErrorsCount()))

	AssertAsyncWorkerCount(t, 0)
}
