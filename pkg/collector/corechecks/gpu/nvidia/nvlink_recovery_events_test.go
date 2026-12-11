// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && nvml

package nvidia

import (
	"sync"
	"testing"
	"time"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/gpu/testutil"
	"github.com/DataDog/datadog-agent/pkg/metrics/event"
)

// counters returns the counters of a link. The total is the sum of the results, like it is
// once no recovery is in progress.
func counters(successful, failed uint64) *nvlinkRecoveryCounters {
	return countersWithTotal(successful, failed, successful+failed)
}

func countersWithTotal(successful, failed, total uint64) *nvlinkRecoveryCounters {
	return &nvlinkRecoveryCounters{successful: &successful, failed: &failed, total: &total}
}

func requireRecoveryEvents(t *testing.T, samples []Sample) []*Event {
	t.Helper()
	events := make([]*Event, 0, len(samples))
	for _, s := range samples {
		e, ok := s.(*Event)
		require.True(t, ok, "unexpected sample %T", s)
		require.Equal(t, nvlinkRecoveryEventType, e.event.EventType)
		events = append(events, e)
	}
	return events
}

func TestNVLinkRecoveryTrackerBaselineAndNoChange(t *testing.T) {
	tracker := newNVLinkRecoveryTracker("GPU-1")
	now := time.Now()

	// Lifetime values on the first reading are not recoveries.
	require.Empty(t, tracker.observe(map[int]*nvlinkRecoveryCounters{1: counters(7, 3)}, now))
	require.Empty(t, tracker.observe(map[int]*nvlinkRecoveryCounters{1: counters(7, 3)}, now.Add(time.Minute)))
}

func TestNVLinkRecoveryTrackerFailedRecovery(t *testing.T) {
	tracker := newNVLinkRecoveryTracker("GPU-1")
	now := time.Now()
	tracker.observe(map[int]*nvlinkRecoveryCounters{1: counters(5, 0), 2: counters(5, 0)}, now)

	got := requireRecoveryEvents(t, tracker.observe(map[int]*nvlinkRecoveryCounters{1: counters(6, 1), 2: counters(5, 0)}, now.Add(time.Second)))
	require.Len(t, got, 2, "only the link with new recoveries gets events")
	e := got[0]
	require.Equal(t, event.AlertTypeError, e.event.AlertType)
	require.Equal(t, "GPU-1", e.event.AggregationKey)
	require.Equal(t, []string{"nvlink_port:1", "recovery_outcome:failed"}, e.tags)
	require.Contains(t, e.event.Text, "(1 failed since")
	require.Equal(t, now.Add(time.Second), e.occurredAt)
	require.Contains(t, got[1].tags, "recovery_outcome:succeeded", "the recovery that worked is reported too")
}

func TestNVLinkRecoveryTrackerSuccessfulRecoveries(t *testing.T) {
	tracker := newNVLinkRecoveryTracker("GPU-1")
	now := time.Now()
	tracker.observe(map[int]*nvlinkRecoveryCounters{1: counters(0, 0)}, now)

	// No rate limit: every collection with new recoveries gets an event.
	for i := uint64(1); i <= 3; i++ {
		got := requireRecoveryEvents(t, tracker.observe(map[int]*nvlinkRecoveryCounters{1: counters(i*2, 0)}, now.Add(time.Duration(i)*time.Second)))
		require.Len(t, got, 1)
		require.Equal(t, event.AlertTypeWarning, got[0].event.AlertType)
		require.Equal(t, event.PriorityLow, got[0].event.Priority)
		require.Contains(t, got[0].event.Text, "(2 since")
		require.Contains(t, got[0].tags, "recovery_outcome:succeeded")
	}
}

func TestNVLinkRecoveryTrackerFailuresAndSuccessesInOneCollection(t *testing.T) {
	tracker := newNVLinkRecoveryTracker("GPU-1")
	now := time.Now()
	tracker.observe(map[int]*nvlinkRecoveryCounters{1: counters(0, 0)}, now)

	got := requireRecoveryEvents(t, tracker.observe(map[int]*nvlinkRecoveryCounters{1: counters(2, 1)}, now.Add(time.Second)))
	require.Len(t, got, 2, "a failure and the successes in the same poll are both reported")
	require.Contains(t, got[0].tags, "recovery_outcome:failed")
	require.Contains(t, got[0].event.Text, "(1 failed since")
	require.Contains(t, got[1].tags, "recovery_outcome:succeeded")
	require.Contains(t, got[1].event.Text, "(2 since")
}

func TestNVLinkRecoveryTrackerRecoveryInProgress(t *testing.T) {
	tracker := newNVLinkRecoveryTracker("GPU-1")
	now := time.Now()
	tracker.observe(map[int]*nvlinkRecoveryCounters{1: counters(2, 1)}, now)

	// The total grew but the results didn't: the link went into recovery.
	got := requireRecoveryEvents(t, tracker.observe(map[int]*nvlinkRecoveryCounters{1: countersWithTotal(2, 1, 4)}, now.Add(time.Second)))
	require.Len(t, got, 1)
	require.Equal(t, event.AlertTypeInfo, got[0].event.AlertType)
	require.Contains(t, got[0].tags, "recovery_outcome:pending")
	require.Contains(t, got[0].event.Text, "1 time(s)")

	// When the result shows up the total doesn't grow, so there's only the result event.
	got = requireRecoveryEvents(t, tracker.observe(map[int]*nvlinkRecoveryCounters{1: countersWithTotal(3, 1, 4)}, now.Add(2*time.Second)))
	require.Len(t, got, 1)
	require.Contains(t, got[0].tags, "recovery_outcome:succeeded")

	// A recovery that starts and ends between two collections only has the result event.
	got = requireRecoveryEvents(t, tracker.observe(map[int]*nvlinkRecoveryCounters{1: countersWithTotal(3, 2, 5)}, now.Add(3*time.Second)))
	require.Len(t, got, 1)
	require.Contains(t, got[0].tags, "recovery_outcome:failed")
}

func TestNVLinkRecoveryTrackerCounterReset(t *testing.T) {
	tracker := newNVLinkRecoveryTracker("GPU-1")
	now := time.Now()
	tracker.observe(map[int]*nvlinkRecoveryCounters{1: counters(10, 4)}, now)

	// A counter going down (driver reload, GPU reset) is not a recovery.
	require.Empty(t, tracker.observe(map[int]*nvlinkRecoveryCounters{1: counters(0, 0)}, now.Add(time.Second)))
	// New recoveries are detected against the new baseline.
	require.Len(t, tracker.observe(map[int]*nvlinkRecoveryCounters{1: counters(0, 1)}, now.Add(2*time.Second)), 1)
}

func TestNVLinkRecoveryTrackerMissingCounter(t *testing.T) {
	tracker := newNVLinkRecoveryTracker("GPU-1")
	now := time.Now()
	failed := uint64(2)
	tracker.observe(map[int]*nvlinkRecoveryCounters{1: counters(1, 2)}, now)

	// A counter that couldn't be read doesn't count as a reset to zero.
	require.Empty(t, tracker.observe(map[int]*nvlinkRecoveryCounters{1: {failed: &failed}}, now.Add(time.Second)))
	require.Empty(t, tracker.observe(map[int]*nvlinkRecoveryCounters{1: counters(1, 2)}, now.Add(2*time.Second)))
	// A port missing from a collection keeps its baseline.
	require.Empty(t, tracker.observe(map[int]*nvlinkRecoveryCounters{}, now.Add(3*time.Second)))
	require.Len(t, tracker.observe(map[int]*nvlinkRecoveryCounters{1: counters(1, 3)}, now.Add(4*time.Second)), 1)
}

func TestStateChangesNVLinkRecoveries(t *testing.T) {
	var mu sync.Mutex
	// counters by link, as successful, failed, total
	counterValues := map[uint32][3]uint64{0: {4, 0, 4}, 1: {4, 0, 4}}

	_, device, g := setupStateChangesTest(t, 2, testutil.WithCustomHook(func(d *testutil.MockDevice) {
		getFieldValues := d.GetFieldValuesFunc
		d.GetFieldValuesFunc = func(values []nvml.FieldValue) nvml.Return {
			ret := getFieldValues(values)
			mu.Lock()
			defer mu.Unlock()
			for i := range values {
				c, ok := counterValues[values[i].ScopeId]
				if !ok {
					continue
				}
				switch values[i].FieldId {
				case nvml.FI_DEV_NVLINK_COUNT_LINK_RECOVERY_SUCCESSFUL_EVENTS:
					testutil.ApplyMockFieldValue(&values[i], testutil.NewFieldValue(c[0]))
				case nvml.FI_DEV_NVLINK_COUNT_LINK_RECOVERY_FAILED_EVENTS:
					testutil.ApplyMockFieldValue(&values[i], testutil.NewFieldValue(c[1]))
				case nvml.FI_DEV_NVLINK_COUNT_LINK_RECOVERY_EVENTS:
					testutil.ApplyMockFieldValue(&values[i], testutil.NewFieldValue(c[2]))
				}
			}
			return ret
		}
	}))
	uuid := device.GetDeviceInfo().UUID
	now := time.Unix(1, 0)
	setCounters := func(link uint32, successful, failed, total uint64) {
		mu.Lock()
		defer mu.Unlock()
		counterValues[link] = [3]uint64{successful, failed, total}
	}
	poll := func() []*Event {
		now = now.Add(time.Second)
		g.pollAll(now)
		var events []*Event
		for _, s := range g.takeEvents(uuid) {
			events = append(events, s.(*Event))
		}
		return events
	}

	// The first poll is the baseline.
	require.Empty(t, poll())
	require.Empty(t, poll())

	// Link 2 (scope 1) goes into recovery, and then it fails.
	setCounters(1, 4, 0, 5)
	events := poll()
	require.Len(t, events, 1)
	require.Equal(t, []string{"nvlink_port:2", "recovery_outcome:pending"}, events[0].Tags())
	require.Equal(t, now, events[0].occurredAt)

	setCounters(1, 4, 1, 5)
	events = poll()
	require.Len(t, events, 1)
	require.Equal(t, event.AlertTypeError, events[0].event.AlertType)
	require.Equal(t, []string{"nvlink_port:2", "recovery_outcome:failed"}, events[0].Tags())
	require.Empty(t, poll())
}

func TestStateChangesNVLinkRecoveriesUnsupported(t *testing.T) {
	reads := 0
	var mu sync.Mutex
	_, device, g := setupStateChangesTest(t, 2, testutil.WithCustomHook(func(d *testutil.MockDevice) {
		getFieldValues := d.GetFieldValuesFunc
		d.GetFieldValuesFunc = func(values []nvml.FieldValue) nvml.Return {
			ret := getFieldValues(values)
			for i := range values {
				switch values[i].FieldId {
				case nvml.FI_DEV_NVLINK_COUNT_LINK_RECOVERY_SUCCESSFUL_EVENTS, nvml.FI_DEV_NVLINK_COUNT_LINK_RECOVERY_FAILED_EVENTS, nvml.FI_DEV_NVLINK_COUNT_LINK_RECOVERY_EVENTS:
					mu.Lock()
					reads++
					mu.Unlock()
					values[i].NvmlReturn = uint32(nvml.ERROR_NOT_SUPPORTED)
				}
			}
			return ret
		}
	}))

	g.pollAll(time.Unix(1, 0))
	g.pollAll(time.Unix(2, 0))
	require.Empty(t, g.takeEvents(device.GetDeviceInfo().UUID))

	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, 6, reads, "an unsupported GPU is only read once")
}
