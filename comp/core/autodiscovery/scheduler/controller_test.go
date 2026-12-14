// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2022-present Datadog, Inc.

package scheduler

import (
	"fmt"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/integration"
	workloadfilter "github.com/DataDog/datadog-agent/comp/core/workloadfilter/def"
)

func makeConfig(name string) integration.Config {
	return integration.Config{
		Name: name,
	}
}

type event struct {
	isSchedule bool
	configName string
}

type scheduler struct {
	events []event
	mutex  sync.Mutex
}

func (s *scheduler) Schedule(configs []integration.Config) {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	for _, config := range configs {
		s.events = append(s.events, event{true, config.Name})
	}
}

func (s *scheduler) Unschedule(configs []integration.Config) bool {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	for _, config := range configs {
		s.events = append(s.events, event{false, config.Name})
	}
	return false
}

func (s *scheduler) Stop() {}

func (s *scheduler) ExclusionScopes() []workloadfilter.Scope {
	return nil
}

func (s *scheduler) reset() {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	s.events = []event{}
}

func TestController(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ms := NewControllerAndStart()

		// schedule some configs before registering
		c1 := makeConfig("one")
		c2 := makeConfig("two")
		ms.ApplyChanges(integration.ConfigChanges{Schedule: []integration.Config{c1, c2}})
		// register a scheduler and see that it gets caught up
		s1 := &scheduler{}
		ms.Register("s1", s1, true)
		// all configs are scheduled once and only once
		assert.EventuallyWithTf(t, func(c *assert.CollectT) {
			s1.mutex.Lock()
			assert.ElementsMatch(c, []event{{true, "one"}, {true, "two"}}, s1.events)
			s1.mutex.Unlock()
		}, 5*time.Second, 100*time.Millisecond, "Failed to process configs before timeout")
		assert.Neverf(t, func() bool {
			s1.mutex.Lock()
			defer s1.mutex.Unlock()
			return len(s1.events) != 2 // no more sch or unsch events should be received
		}, 2*time.Second, 100*time.Millisecond, "Unexpected event received, s1 events = %v", s1.events)
		s1.reset()

		// remove one of those configs and add another
		ms.ApplyChanges(integration.ConfigChanges{Unschedule: []integration.Config{c1}})
		c3 := makeConfig("three")
		ms.ApplyChanges(integration.ConfigChanges{Schedule: []integration.Config{c3}})
		// check s1 was informed about those in order
		assert.EventuallyWithTf(t, func(c *assert.CollectT) {
			s1.mutex.Lock()
			assert.ElementsMatch(c, []event{{false, "one"}, {true, "three"}}, s1.events)
			s1.mutex.Unlock()
		}, 5*time.Second, 100*time.Millisecond, "Failed to process configs before timeout")
		s1.reset()

		// subscribe a new scheduler and see that it does not get c1
		s2 := &scheduler{}
		ms.Register("s2", s2, true)
		assert.Neverf(t, func() bool {
			s2.mutex.Lock()
			defer s2.mutex.Unlock()
			return len(s2.events) != 2
		}, 2*time.Second, 100*time.Millisecond, "Unexpected event received, s2 events = %v", s2.events)
		assert.ElementsMatch(t, []event{{true, "two"}, {true, "three"}}, s2.events)
		s2.reset()

		// unsubscribe s1 and see that it no longer gets events
		ms.Deregister("s1")
		ms.ApplyChanges(integration.ConfigChanges{Unschedule: []integration.Config{c2}})
		assert.Neverf(t, func() bool {
			s1.mutex.Lock()
			defer s1.mutex.Unlock()
			return len(s1.events) > 0
		}, 2*time.Second, 100*time.Millisecond, "Unexpected event received")

		assert.EventuallyWithTf(t, func(c *assert.CollectT) {
			s2.mutex.Lock()
			assert.ElementsMatch(c, []event{{false, "two"}}, s2.events)
			s2.mutex.Unlock()
		}, 5*time.Second, 100*time.Millisecond, "Failed to process configs before timeout")
		s2.reset()

		// verify that replay does not occur if not desired
		s3 := &scheduler{}
		ms.Register("s3", s3, false)
		assert.Neverf(t, func() bool {
			s3.mutex.Lock()
			defer s3.mutex.Unlock()
			return len(s3.events) > 0
		}, 2*time.Second, 100*time.Millisecond, "Unexpected event received")
		ms.Stop()
		synctest.Wait()
		s3.reset()
	})
}

type exclusionAwareScheduler struct {
	scheduler
	scope workloadfilter.Scope
}

func (s *exclusionAwareScheduler) ExclusionScopes() []workloadfilter.Scope {
	return []workloadfilter.Scope{s.scope}
}

func TestControllerExclusionChange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ms := NewControllerAndStart()

		metrics := &exclusionAwareScheduler{scope: workloadfilter.MetricsFilter}
		logs := &exclusionAwareScheduler{scope: workloadfilter.LogsFilter}
		plain := &scheduler{}
		ms.Register("metrics", metrics, false)
		ms.Register("logs", logs, false)
		ms.Register("plain", plain, false)

		included := makeConfig("one")
		ms.ApplyChanges(integration.ConfigChanges{Schedule: []integration.Config{included}})
		synctest.Wait()
		metrics.reset()
		logs.reset()
		plain.reset()

		excluded := included
		excluded.MetricsExcluded = true
		ms.ApplyChanges(integration.ConfigChanges{
			Unschedule: []integration.Config{included},
			Schedule:   []integration.Config{excluded},
		})
		synctest.Wait()

		assert.Equal(t, []event{{false, "one"}}, metrics.events)
		assert.Empty(t, logs.events)
		assert.Empty(t, plain.events)

		// Replay skips the excluded config for metrics and includes it for logs.
		late := &exclusionAwareScheduler{scope: workloadfilter.MetricsFilter}
		ms.Register("late", late, true)
		assert.Empty(t, late.events)
		lateLogs := &exclusionAwareScheduler{scope: workloadfilter.LogsFilter}
		ms.Register("late-logs", lateLogs, true)
		assert.Equal(t, []event{{true, "one"}}, lateLogs.events)

		ms.ApplyChanges(integration.ConfigChanges{Unschedule: []integration.Config{excluded}})
		synctest.Wait()
		assert.Equal(t, []event{{false, "one"}}, metrics.events)
		assert.Empty(t, late.events)
		assert.Equal(t, []event{{true, "one"}, {false, "one"}}, lateLogs.events)

		ms.Stop()
	})
}

type pendingStopScheduler struct {
	exclusionAwareScheduler
	unscheduled []integration.Config
}

func (s *pendingStopScheduler) Unschedule(configs []integration.Config) bool {
	s.unscheduled = append(s.unscheduled, configs...)
	s.exclusionAwareScheduler.Unschedule(configs)
	return len(s.unscheduled) == 1
}

func TestControllerRetriesOnlyPendingUnschedules(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		controller := NewControllerAndStart()
		defer controller.Stop()

		retry := &pendingStopScheduler{exclusionAwareScheduler: exclusionAwareScheduler{scope: workloadfilter.MetricsFilter}}
		success := &exclusionAwareScheduler{scope: workloadfilter.MetricsFilter}
		logs := &exclusionAwareScheduler{scope: workloadfilter.LogsFilter}
		controller.Register("retry", retry, false)
		controller.Register("success", success, false)
		controller.Register("logs", logs, false)

		included := makeConfig("one")
		alwaysExcluded := makeConfig("two")
		alwaysExcluded.MetricsExcluded = true
		controller.ApplyChanges(integration.ConfigChanges{Schedule: []integration.Config{included, alwaysExcluded}})
		synctest.Wait()

		excluded := included
		excluded.MetricsExcluded = true
		controller.ApplyChanges(integration.ConfigChanges{
			Unschedule: []integration.Config{included},
			Schedule:   []integration.Config{excluded},
		})
		synctest.Wait()
		assert.Equal(t, []integration.Config{included}, retry.unscheduled)

		late := &pendingStopScheduler{exclusionAwareScheduler: exclusionAwareScheduler{scope: workloadfilter.MetricsFilter}}
		controller.Register("late", late, true)
		controller.ApplyChanges(integration.ConfigChanges{Unschedule: []integration.Config{excluded, alwaysExcluded}})
		synctest.Wait()

		assert.Equal(t, []integration.Config{included, included}, retry.unscheduled)
		assert.Equal(t, []event{{true, "one"}, {false, "one"}}, success.events)
		assert.Empty(t, late.events)
		assert.ElementsMatch(t, []event{{true, "one"}, {true, "two"}, {false, "one"}, {false, "two"}}, logs.events)
	})
}

func TestControllerExclusionChangeAfterStop(t *testing.T) {
	ms := NewController()
	sch := &exclusionAwareScheduler{scope: workloadfilter.MetricsFilter}
	ms.Register("metrics", sch, false)

	included := makeConfig("one")
	ms.ApplyChanges(integration.ConfigChanges{Schedule: []integration.Config{included}})
	ms.processNextWorkItem()

	excluded := included
	excluded.MetricsExcluded = true
	ms.ApplyChanges(integration.ConfigChanges{Schedule: []integration.Config{excluded}})
	ms.Stop()

	assert.False(t, ms.processNextWorkItem())
	assert.Equal(t, []event{{true, "one"}}, sch.events)
}

func TestControllerExclusionTransitions(t *testing.T) {
	setExcluded := func(cfg *integration.Config, scope workloadfilter.Scope, excluded bool) {
		if scope == workloadfilter.MetricsFilter {
			cfg.MetricsExcluded = excluded
		} else {
			cfg.LogsExcluded = excluded
		}
	}

	for _, scope := range []workloadfilter.Scope{workloadfilter.MetricsFilter, workloadfilter.LogsFilter} {
		for _, fromExcluded := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/from_excluded=%t", scope, fromExcluded), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					ms := NewControllerAndStart()
					defer ms.Stop()

					metrics := &exclusionAwareScheduler{scope: workloadfilter.MetricsFilter}
					logs := &exclusionAwareScheduler{scope: workloadfilter.LogsFilter}
					ms.Register("metrics", metrics, false)
					ms.Register("logs", logs, false)

					before := makeConfig("one")
					setExcluded(&before, scope, fromExcluded)
					ms.ApplyChanges(integration.ConfigChanges{Schedule: []integration.Config{before}})
					synctest.Wait()
					target, other := metrics, logs
					if scope == workloadfilter.LogsFilter {
						target, other = logs, metrics
					}
					if fromExcluded {
						assert.Empty(t, target.events)
					} else {
						assert.Equal(t, []event{{true, "one"}}, target.events)
					}
					assert.Equal(t, []event{{true, "one"}}, other.events)
					target.reset()
					other.reset()

					after := before
					setExcluded(&after, scope, !fromExcluded)
					ms.ApplyChanges(integration.ConfigChanges{
						Unschedule: []integration.Config{before},
						Schedule:   []integration.Config{after},
					})
					synctest.Wait()

					assert.Equal(t, []event{{fromExcluded, "one"}}, target.events)
					assert.Empty(t, other.events)
				})
			})
		}
	}
}

type trackingScheduler struct {
	scope        workloadfilter.Scope
	active       map[string]bool
	onUnschedule func()
}

func (s *trackingScheduler) Schedule(configs []integration.Config) {
	for _, c := range configs {
		s.active[c.Name] = true
	}
}

func (s *trackingScheduler) Unschedule(configs []integration.Config) bool {
	for _, c := range configs {
		delete(s.active, c.Name)
	}
	if s.onUnschedule != nil {
		s.onUnschedule()
	}
	return false
}

func (s *trackingScheduler) Stop() {}

func (s *trackingScheduler) ExclusionScopes() []workloadfilter.Scope {
	return []workloadfilter.Scope{s.scope}
}

func TestControllerDeletionDuringExclusionChange(t *testing.T) {
	ms := NewController()
	defer ms.Stop()
	sch := &trackingScheduler{scope: workloadfilter.MetricsFilter, active: map[string]bool{}}
	ms.Register("metrics", sch, false)

	included := makeConfig("one")
	ms.ApplyChanges(integration.ConfigChanges{Schedule: []integration.Config{included}})
	ms.processNextWorkItem()
	assert.True(t, sch.active["one"])

	excluded := included
	excluded.MetricsExcluded = true
	sch.onUnschedule = func() {
		sch.onUnschedule = nil
		ms.ApplyChanges(integration.ConfigChanges{Unschedule: []integration.Config{excluded}})
	}
	ms.ApplyChanges(integration.ConfigChanges{
		Unschedule: []integration.Config{included},
		Schedule:   []integration.Config{excluded},
	})
	ms.processNextWorkItem() // exclusion change; the deletion lands meanwhile
	ms.processNextWorkItem() // the deletion

	assert.Empty(t, ms.scheduledConfigs)
	assert.Equal(t, 0, ms.queue.Len())
}

func TestControllerDeletionSupersedesPendingLogsExclusion(t *testing.T) {
	ms := NewController()
	defer ms.Stop()
	logs := &trackingScheduler{scope: workloadfilter.LogsFilter, active: map[string]bool{}}
	ms.Register("logs", logs, false)

	included := makeConfig("one")
	ms.ApplyChanges(integration.ConfigChanges{Schedule: []integration.Config{included}})
	ms.processNextWorkItem()
	assert.True(t, logs.active["one"])

	excluded := included
	excluded.LogsExcluded = true
	ms.ApplyChanges(integration.ConfigChanges{
		Unschedule: []integration.Config{included},
		Schedule:   []integration.Config{excluded},
	})
	ms.ApplyChanges(integration.ConfigChanges{Unschedule: []integration.Config{excluded}})
	ms.processNextWorkItem()

	assert.Empty(t, logs.active)
	assert.Empty(t, ms.scheduledConfigs)
}
