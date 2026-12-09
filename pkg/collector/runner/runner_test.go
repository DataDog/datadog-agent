// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package runner

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"

	telemetry "github.com/DataDog/datadog-agent/comp/core/telemetry/def"
	telemetryimpl "github.com/DataDog/datadog-agent/comp/core/telemetry/impl"
	haagentmock "github.com/DataDog/datadog-agent/comp/haagent/mock"
	"github.com/DataDog/datadog-agent/pkg/aggregator"
	"github.com/DataDog/datadog-agent/pkg/collector/check"
	checkid "github.com/DataDog/datadog-agent/pkg/collector/check/id"
	"github.com/DataDog/datadog-agent/pkg/collector/check/stub"
	"github.com/DataDog/datadog-agent/pkg/collector/runner/expvars"
	"github.com/DataDog/datadog-agent/pkg/collector/scheduler"
	"github.com/DataDog/datadog-agent/pkg/collector/worker"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/config/model"
	pkgconfigsetup "github.com/DataDog/datadog-agent/pkg/config/setup"
	"github.com/DataDog/datadog-agent/pkg/config/setup/constants"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

const Epsilon = 0.001 // Used for floating point comparisons

// Fixtures

// bubbleMutex is a mutex whose waiters are durably blocked in a synctest bubble, unlike sync.Mutex.
type bubbleMutex chan struct{}

func (m bubbleMutex) Lock()   { m <- struct{}{} }
func (m bubbleMutex) Unlock() { <-m }

type testCheck struct {
	runCount *atomic.Uint64
	stopped  *atomic.Bool

	stub.StubCheck
	RunLock   bubbleMutex
	StartLock sync.Mutex
	StopLock  bubbleMutex

	doErr       bool
	doWarn      bool
	id          string
	t           *testing.T
	runFunc     func(id checkid.ID)
	startedChan chan struct{}
}

func (c *testCheck) ID() checkid.ID { return checkid.ID(c.id) }
func (c *testCheck) String() string { return checkid.IDToCheckName(c.ID()) }
func (c *testCheck) RunCount() int  { return int(c.runCount.Load()) }
func (c *testCheck) Stop() {
	c.StopLock.Lock()
	defer c.StopLock.Unlock()

	c.stopped.Store(true)
}
func (c *testCheck) IsStopped() bool { return c.stopped.Load() }
func (c *testCheck) StartedChan() chan struct{} {
	c.StartLock.Lock()
	defer c.StartLock.Unlock()

	if c.startedChan == nil {
		c.startedChan = make(chan struct{}, 1)
	}

	return c.startedChan
}

func (c *testCheck) GetWarnings() []error {
	if c.doWarn {
		return []error{errors.New("Warning")}
	}

	return []error{}
}

func (c *testCheck) Run() error {
	c.StartedChan() <- struct{}{}

	// Block if we have a lock set (for testing delayed processing)
	c.RunLock.Lock()
	defer c.RunLock.Unlock()

	if c.runFunc != nil {
		c.runFunc(c.ID())
	}

	c.runCount.Inc()

	if c.doErr {
		return errors.New("myerror")
	}

	return nil
}

// Helpers

func newCheck(t *testing.T, id string, doErr bool, runFunc func(checkid.ID)) *testCheck {
	return &testCheck{
		runCount: atomic.NewUint64(0),
		stopped:  atomic.NewBool(false),
		RunLock:  make(bubbleMutex, 1),
		StopLock: make(bubbleMutex, 1),
		doErr:    doErr,
		t:        t,
		id:       id,
		runFunc:  runFunc,
	}
}

func newScheduler() *scheduler.Scheduler {
	return scheduler.NewScheduler(nil, nil)
}

func assertAsyncWorkerCount(t *testing.T, count int) {
	require.Eventually(t, func() bool {
		return expvars.GetWorkerCount() == count
	}, 750*time.Millisecond, 10*time.Millisecond)
}

func assertAsyncBool(t *testing.T, actualValueFunc func() bool, expectedValue bool) {
	require.Eventually(t, func() bool {
		return actualValueFunc() == expectedValue
	}, 200*time.Millisecond, 10*time.Millisecond)
}

func testSetUp(t *testing.T) model.Config {
	mockConfig := configmock.New(t)
	assertAsyncWorkerCount(t, 0)
	expvars.Reset()
	mockConfig.SetInTest("hostname", "myhost")

	// at the end of the test, ensure that the worker count is 0
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if expvars.GetWorkerCount() == 0 {
					return
				}
			}
		}
	})

	return mockConfig
}

// Tests

func TestNewRunner(t *testing.T) {
	synctest.Test(t, syncTestNewRunner)
}

func syncTestNewRunner(t *testing.T) {
	mockConfig := testSetUp(t)
	mockConfig.SetInTest("check_runners", 3)

	r := NewRunner(aggregator.NewNoOpSenderManager(), haagentmock.NewMockHaAgent())
	require.NotNil(t, r)
	defer r.Stop()

	assertAsyncWorkerCount(t, 3)

	assert.NotNil(t, r.GetChan())
	r.GetChan() <- newCheck(t, "mycheck:123", false, nil)
}

func TestRunnerAddWorker(t *testing.T) {
	synctest.Test(t, syncTestRunnerAddWorker)
}

func syncTestRunnerAddWorker(t *testing.T) {
	mockConfig := testSetUp(t)
	mockConfig.SetInTest("check_runners", 1)

	r := NewRunner(aggregator.NewNoOpSenderManager(), haagentmock.NewMockHaAgent())
	require.NotNil(t, r)
	defer r.Stop()

	r.AddWorker()
	r.AddWorker()
	r.AddWorker()

	assertAsyncWorkerCount(t, 4)
}

func TestRunnerStaticUpdateNumWorkers(t *testing.T) {
	synctest.Test(t, syncTestRunnerStaticUpdateNumWorkers)
}

func syncTestRunnerStaticUpdateNumWorkers(t *testing.T) {
	mockConfig := testSetUp(t)
	mockConfig.SetInTest("check_runners", 2)

	r := NewRunner(aggregator.NewNoOpSenderManager(), haagentmock.NewMockHaAgent())
	require.NotNil(t, r)
	defer func() {
		r.Stop()
		assertAsyncWorkerCount(t, 0)
	}()

	// Static check runner count should not change anything
	for checks := 0; checks < 30; checks++ {
		r.UpdateNumWorkers(int64(checks))
	}

	assertAsyncWorkerCount(t, 2)
}

func TestRunnerDynamicUpdateNumWorkers(t *testing.T) {
	synctest.Test(t, syncTestRunnerDynamicUpdateNumWorkers)
}

func syncTestRunnerDynamicUpdateNumWorkers(t *testing.T) {
	mockConfig := testSetUp(t)
	mockConfig.SetInTest("check_runners", 0)

	testCases := [][]int{
		{0, 10, 4},
		{11, 15, 10},
		{16, 20, 15},
		{21, 25, 20},
		{26, 35, constants.MaxNumWorkers},
	}

	for _, testCase := range testCases {
		assertAsyncWorkerCount(t, 0)
		min, max, expectedWorkers := testCase[0], testCase[1], testCase[2]

		r := NewRunner(aggregator.NewNoOpSenderManager(), haagentmock.NewMockHaAgent())
		require.NotNil(t, r)

		for checks := min; checks <= max; checks++ {
			r.UpdateNumWorkers(int64(checks))
			require.True(t, expvars.GetWorkerCount() <= expectedWorkers)
		}

		assertAsyncWorkerCount(t, expectedWorkers)
		r.Stop()
	}
}

func TestRunner(t *testing.T) {
	synctest.Test(t, syncTestRunner)
}

func syncTestRunner(t *testing.T) {
	testSetUp(t)
	numChecks := 10

	checks := make([]*testCheck, numChecks)
	for idx := 0; idx < numChecks; idx++ {
		checks[idx] = newCheck(t, fmt.Sprintf("mycheck_%d:123", idx), false, nil)
	}

	r := NewRunner(aggregator.NewNoOpSenderManager(), haagentmock.NewMockHaAgent())
	require.NotNil(t, r)
	defer r.Stop()

	for idx := 0; idx < numChecks; idx++ {
		r.GetChan() <- checks[idx]
	}

	time.Sleep(150 * time.Millisecond)
	for idx := 0; idx < numChecks; idx++ {
		require.Equal(t, 1, checks[idx].RunCount())
	}
}

func TestRunnerShadowWorkerUsesShadowChannel(t *testing.T) {
	synctest.Test(t, syncTestRunnerShadowWorkerUsesShadowChannel)
}

func syncTestRunnerShadowWorkerUsesShadowChannel(t *testing.T) {
	mockConfig := testSetUp(t)
	mockConfig.SetInTest("check_runners", 1)

	inner := newCheck(t, "mycheck:123", false, nil)
	shadow := check.NewShadowCheck(inner, time.Second)

	r := NewRunner(aggregator.NewNoOpSenderManager(), haagentmock.NewMockHaAgent())
	require.NotNil(t, r)
	defer r.Stop()

	assertAsyncWorkerCount(t, 1)
	require.Len(t, r.workers, 1)
	require.Empty(t, r.shadowWorkers)

	r.AddShadowWorker()
	assertAsyncWorkerCount(t, 2)
	require.Len(t, r.workers, 1)
	require.Len(t, r.shadowWorkers, 1)

	r.GetShadowChan() <- shadow
	require.Eventually(t, func() bool {
		return inner.RunCount() == 1
	}, 750*time.Millisecond, 10*time.Millisecond)
}

func TestRunnerStopStopsShadowWorkers(t *testing.T) {
	synctest.Test(t, syncTestRunnerStopStopsShadowWorkers)
}

func syncTestRunnerStopStopsShadowWorkers(t *testing.T) {
	mockConfig := testSetUp(t)
	mockConfig.SetInTest("check_runners", 0)

	inner := newCheck(t, "mycheck:123", false, nil)
	inner.RunLock.Lock()
	shadow := check.NewShadowCheck(inner, time.Second)

	r := NewRunner(aggregator.NewNoOpSenderManager(), haagentmock.NewMockHaAgent())
	require.NotNil(t, r)

	r.AddShadowWorker()
	assertAsyncWorkerCount(t, 5)
	require.Len(t, r.workers, 4)
	require.Len(t, r.shadowWorkers, 1)

	r.GetShadowChan() <- shadow
	<-inner.StartedChan()

	stopDone := make(chan struct{})
	go func() {
		r.Stop()
		close(stopDone)
	}()

	assertAsyncBool(t, inner.IsStopped, true)
	inner.RunLock.Unlock()

	select {
	case <-stopDone:
	case <-time.After(750 * time.Millisecond):
		t.Fatal("timed out waiting for runner stop")
	}

	require.Eventually(t, func() bool {
		r.workersLock.Lock()
		defer r.workersLock.Unlock()
		return len(r.workers) == 0 && len(r.shadowWorkers) == 0
	}, 750*time.Millisecond, 10*time.Millisecond)
	assertAsyncWorkerCount(t, 0)

	// Calling Stop on a stopped runner should be a noop.
	r.Stop()

	// Ensure that the shadow channel can't be written to anymore.
	defer func() {
		require.NotNil(t, recover())
	}()
	r.GetShadowChan() <- shadow
}

func TestRunnerStop(t *testing.T) {
	synctest.Test(t, syncTestRunnerStop)
}

func syncTestRunnerStop(t *testing.T) {
	mockConfig := testSetUp(t)

	mockConfig.SetInTest("check_runners", 10)
	numChecks := 8

	checks := make([]*testCheck, numChecks)
	for idx := 0; idx < numChecks; idx++ {
		checks[idx] = newCheck(t, fmt.Sprintf("mycheck_%d:123", idx), false, nil)

		// Make sure they aren't cleared from the running list
		checks[idx].RunLock.Lock()
	}

	r := NewRunner(aggregator.NewNoOpSenderManager(), haagentmock.NewMockHaAgent())
	require.NotNil(t, r)
	defer r.Stop()

	assertAsyncWorkerCount(t, 10)

	// Queue the checks up
	for idx := 0; idx < numChecks; idx++ {
		r.GetChan() <- checks[idx]
	}

	// Wait until all are "running"
	for idx := 0; idx < numChecks; idx++ {
		<-checks[idx].StartedChan()
	}

	go r.Stop()

	for _, c := range checks {
		assertAsyncBool(t, c.IsStopped, true)
		c.RunLock.Unlock()
	}

	_, ok := <-r.pendingChecksChan
	assert.False(t, ok)

	// Calling Stop on a stopped runner should be a noop
	r.Stop()

	// Ensure that the channel can't be written to anymore
	defer func() {
		require.NotNil(t, recover())
	}()
	r.GetChan() <- newCheck(t, "mycheck:123", false, nil)

	// Ensure that the worker counts are updated
	assertAsyncWorkerCount(t, 0)
}

func TestRunnerConfigurableValues(t *testing.T) {
	synctest.Test(t, syncTestRunnerConfigurableValues)
}

func syncTestRunnerConfigurableValues(t *testing.T) {
	mockConfig := testSetUp(t)

	// Test custom utilization threshold
	mockConfig.SetInTest("check_runner_utilization_threshold", 0.85)
	mockConfig.SetInTest("check_runner_utilization_monitor_interval", "30s")
	mockConfig.SetInTest("check_runner_utilization_warning_cooldown", "5m")
	mockConfig.SetInTest("check_runners", 1)

	r := NewRunner(aggregator.NewNoOpSenderManager(), haagentmock.NewMockHaAgent())
	require.NotNil(t, r)
	defer r.Stop()

	// Verify that the utilization monitor was created with the custom threshold
	require.NotNil(t, r.utilizationMonitor)
	require.InEpsilon(t, 0.85, r.utilizationMonitor.Threshold, Epsilon)

	// Verify that the log limiter was created
	require.NotNil(t, r.utilizationLogLimit)

	// Test that the configuration values are being read correctly
	assert.InEpsilon(t, 0.85, pkgconfigsetup.Datadog().GetFloat64("check_runner_utilization_threshold"), Epsilon)
	assert.Equal(t, 30*time.Second, pkgconfigsetup.Datadog().GetDuration("check_runner_utilization_monitor_interval"))
	assert.Equal(t, 5*time.Minute, pkgconfigsetup.Datadog().GetDuration("check_runner_utilization_warning_cooldown"))
}

func TestRunnerDefaultConfigurableValues(t *testing.T) {
	synctest.Test(t, syncTestRunnerDefaultConfigurableValues)
}

func syncTestRunnerDefaultConfigurableValues(t *testing.T) {
	mockConfig := testSetUp(t)
	mockConfig.SetInTest("check_runners", 1)

	// Set default values for the mock config
	mockConfig.SetInTest("check_runner_utilization_threshold", 0.95)
	mockConfig.SetInTest("check_runner_utilization_monitor_interval", "60s")
	mockConfig.SetInTest("check_runner_utilization_warning_cooldown", "10m")

	r := NewRunner(aggregator.NewNoOpSenderManager(), haagentmock.NewMockHaAgent())
	require.NotNil(t, r)
	defer r.Stop()

	// Verify that the utilization monitor was created with default values
	require.NotNil(t, r.utilizationMonitor)
	require.InEpsilon(t, 0.95, r.utilizationMonitor.Threshold, Epsilon)

	// Verify that the log limiter was created
	require.NotNil(t, r.utilizationLogLimit)

	// Test that the default configuration values are being read correctly
	assert.InEpsilon(t, 0.95, pkgconfigsetup.Datadog().GetFloat64("check_runner_utilization_threshold"), Epsilon)
	assert.Equal(t, 60*time.Second, pkgconfigsetup.Datadog().GetDuration("check_runner_utilization_monitor_interval"))
	assert.Equal(t, 10*time.Minute, pkgconfigsetup.Datadog().GetDuration("check_runner_utilization_warning_cooldown"))
}

func TestRunnerStopWithStuckCheck(t *testing.T) {
	synctest.Test(t, syncTestRunnerStopWithStuckCheck)
}

func syncTestRunnerStopWithStuckCheck(t *testing.T) {
	mockConfig := testSetUp(t)

	mockConfig.SetInTest("check_runners", 10)
	numChecks := 8

	checks := make([]*testCheck, numChecks)
	for idx := 0; idx < numChecks; idx++ {
		checks[idx] = newCheck(t, fmt.Sprintf("mycheck_%d:123", idx), false, nil)

		// Make sure they aren't cleared from the running list
		checks[idx].RunLock.Lock()
	}

	// Create a check that will block stopping
	blockedCheck := newCheck(t, "blockedcheck:123", false, nil)
	blockedCheck.RunLock.Lock()
	blockedCheck.StopLock.Lock()

	r := NewRunner(aggregator.NewNoOpSenderManager(), haagentmock.NewMockHaAgent())
	require.NotNil(t, r)
	defer r.Stop()

	assertAsyncWorkerCount(t, 10)

	// Queue the checks up
	for idx := 0; idx < numChecks; idx++ {
		r.GetChan() <- checks[idx]
	}
	r.GetChan() <- blockedCheck

	// Wait until all are "running"
	for idx := 0; idx < numChecks; idx++ {
		<-checks[idx].StartedChan()
	}
	<-blockedCheck.StartedChan()

	r.Stop()

	for _, c := range checks {
		assertAsyncBool(t, c.IsStopped, true)
		c.RunLock.Unlock()
	}

	assertAsyncBool(t, blockedCheck.IsStopped, false)

	// Calling Stop on a stopped runner should be a noop
	r.Stop()

	assertAsyncWorkerCount(t, 1)

	// Release the last worker by letting the blocked check stop
	blockedCheck.StopLock.Unlock()
	blockedCheck.RunLock.Unlock()
	assertAsyncWorkerCount(t, 0)
}

func TestRunnerStopCheck(t *testing.T) {
	synctest.Test(t, syncTestRunnerStopCheck)
}

func syncTestRunnerStopCheck(t *testing.T) {
	mockConfig := testSetUp(t)
	mockConfig.SetInTest("check_runners", 3)

	testCheck := newCheck(t, "mycheck:123", false, nil)
	blockedCheck := newCheck(t, "mycheck2:123", false, nil)

	testCheck.RunLock.Lock()
	blockedCheck.RunLock.Lock()
	blockedCheck.StopLock.Lock()

	r := NewRunner(aggregator.NewNoOpSenderManager(), haagentmock.NewMockHaAgent())
	require.NotNil(t, r)
	defer func() {
		r.Stop()
		assertAsyncWorkerCount(t, 0)
	}()

	r.GetChan() <- testCheck
	r.GetChan() <- blockedCheck

	<-testCheck.StartedChan()
	<-blockedCheck.StartedChan()

	require.False(t, testCheck.IsStopped())
	require.False(t, blockedCheck.IsStopped())

	err := r.StopCheck(checkid.ID("missingid"))
	require.Nil(t, err)

	err = r.StopCheck(testCheck.ID())
	require.Nil(t, err)
	testCheck.RunLock.Unlock()
	assertAsyncBool(t, testCheck.IsStopped, true)

	err = r.StopCheck(blockedCheck.ID())
	require.NotNil(t, err)
	assertAsyncBool(t, blockedCheck.IsStopped, false)

	blockedCheck.RunLock.Unlock()
	blockedCheck.StopLock.Unlock()
	assertAsyncBool(t, blockedCheck.IsStopped, true)

	// Implicit check. Ensure that we can try to stop a stopped check again
	err = r.StopCheck(testCheck.ID())
	require.Nil(t, err)
}

func TestRunnerScheduler(t *testing.T) {
	synctest.Test(t, syncTestRunnerScheduler)
}

func syncTestRunnerScheduler(t *testing.T) {
	mockConfig := testSetUp(t)
	mockConfig.SetInTest("check_runners", 3)

	sched1 := newScheduler()
	sched2 := newScheduler()

	r := NewRunner(aggregator.NewNoOpSenderManager(), haagentmock.NewMockHaAgent())
	require.NotNil(t, r)
	defer r.Stop()

	require.Nil(t, r.getScheduler())

	r.SetScheduler(sched1)
	require.Equal(t, sched1, r.getScheduler())

	r.SetScheduler(sched2)
	require.Equal(t, sched2, r.getScheduler())
}

func TestRunnerShouldAddCheckStats(t *testing.T) {
	synctest.Test(t, syncTestRunnerShouldAddCheckStats)
}

func syncTestRunnerShouldAddCheckStats(t *testing.T) {
	mockConfig := testSetUp(t)
	mockConfig.SetInTest("check_runners", 3)

	testCheck := newCheck(t, "test", false, nil)
	sched := newScheduler()
	sched.Run()        // otherwise Stop would be a no-op
	defer sched.Stop() // ends the queue goroutine that Enter starts below

	r := NewRunner(aggregator.NewNoOpSenderManager(), haagentmock.NewMockHaAgent())
	require.NotNil(t, r)
	defer r.Stop()

	require.Nil(t, r.getScheduler())

	// Unconditionally, if there's no scheduler, we should add the stats
	require.True(t, r.ShouldAddCheckStats(testCheck.ID()))

	r.SetScheduler(sched)
	require.Equal(t, sched, r.getScheduler())

	// If there's a scheduler but the check isn't scheduled, don't add the stats
	require.False(t, r.ShouldAddCheckStats(testCheck.ID()))

	sched.Enter(testCheck)
	// If there's a scheduler with scheduled check, add the stats
	require.True(t, r.ShouldAddCheckStats(testCheck.ID()))
}

// getUntaggedGaugeValue returns the value of an untagged telemetry gauge, and
// fails the test if no series has been published for it yet.
func getUntaggedGaugeValue(t *testing.T, metricName string) float64 {
	t.Helper()

	families, err := telemetryimpl.GetCompatComponent().Gather(telemetry.NoFilter)
	require.NoError(t, err)

	for _, family := range families {
		if family.GetName() != metricName {
			continue
		}

		metrics := family.GetMetric()
		require.Len(t, metrics, 1, "expected a single untagged series for %s", metricName)

		return metrics[0].GetGauge().GetValue()
	}

	require.Fail(t, "no telemetry series found", "metric: %s", metricName)
	return 0
}

func TestRunnerLogWorkerUtilizationPublishesTelemetry(t *testing.T) {
	testSetUp(t)
	expvars.Reset()

	// logWorkerUtilization only reaches for these two fields, so build the
	// Runner directly rather than standing up real workers that would publish
	// over the expvars seeded below.
	r := &Runner{
		utilizationMonitor:  worker.NewUtilizationMonitor(0.8),
		utilizationLogLimit: log.NewLogLimit(1, time.Minute),
	}

	// Two schedulable workers plus one excluded worker pinned at full
	// utilization, which must not reach any of the three gauges.
	expvars.SetWorkerStats("worker_1", &expvars.WorkerStats{Utilization: 0.2})
	expvars.SetWorkerStats("worker_2", &expvars.WorkerStats{Utilization: 0.6})
	expvars.SetWorkerStats("worker_3", &expvars.WorkerStats{Utilization: 1.0, Excluded: true})

	r.logWorkerUtilization()

	// The metric names are spelled out rather than derived, because they are
	// half of a coupling that nothing else checks: agent telemetry ships these
	// under the names listed in comp/core/agenttelemetry/impl/defaultProfiles.yaml,
	// which normalizes "collector__worker_utilization_avg" to the profile's
	// "collector.worker_utilization_avg". Renaming a gauge without renaming its
	// profile entry drops it from the payload silently, so both ends are pinned
	// (see TestCollectorWorkersProfile for the other end).
	assert.InEpsilon(t, 2, getUntaggedGaugeValue(t, "collector__workers"), Epsilon)
	assert.InEpsilon(t, 0.4, getUntaggedGaugeValue(t, "collector__worker_utilization_avg"), Epsilon)
	assert.InEpsilon(t, 0.6, getUntaggedGaugeValue(t, "collector__worker_utilization_max"), Epsilon)

	// With nothing left to average over, the utilization gauges must fall back
	// to zero rather than holding the previous interval's values, and the
	// worker count is what marks them as uninformative.
	expvars.Reset()
	expvars.SetWorkerStats("worker_1", &expvars.WorkerStats{Utilization: 1.0, Excluded: true})

	r.logWorkerUtilization()

	assert.Zero(t, getUntaggedGaugeValue(t, "collector__workers"))
	assert.Zero(t, getUntaggedGaugeValue(t, "collector__worker_utilization_avg"))
	assert.Zero(t, getUntaggedGaugeValue(t, "collector__worker_utilization_max"))
}
