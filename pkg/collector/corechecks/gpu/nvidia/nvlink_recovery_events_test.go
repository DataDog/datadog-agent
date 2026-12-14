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

// recoveryCounters returns the counters of a link. The total is the sum of the results, like it is
// once no recovery is in progress.
func recoveryCounters(successful, failed uint64) *nvlinkRecoveryCounters {
	return recoveryCountersWithTotal(successful, failed, successful+failed)
}

func recoveryCountersWithTotal(successful, failed, total uint64) *nvlinkRecoveryCounters {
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
	require.Empty(t, tracker.observe(map[int]*nvlinkRecoveryCounters{1: recoveryCounters(7, 3)}, now))
	require.Empty(t, tracker.observe(map[int]*nvlinkRecoveryCounters{1: recoveryCounters(7, 3)}, now.Add(time.Minute)))
}

func TestNVLinkRecoveryTrackerFailedRecovery(t *testing.T) {
	tracker := newNVLinkRecoveryTracker("GPU-1")
	now := time.Now()
	tracker.observe(map[int]*nvlinkRecoveryCounters{1: recoveryCounters(5, 0), 2: recoveryCounters(5, 0)}, now)

	got := requireRecoveryEvents(t, tracker.observe(map[int]*nvlinkRecoveryCounters{1: recoveryCounters(5, 1), 2: recoveryCounters(5, 0)}, now.Add(time.Second)))
	require.Len(t, got, 1, "only the link with new recoveries gets an event")
	e := got[0]
	require.Equal(t, event.AlertTypeError, e.event.AlertType)
	require.Equal(t, "GPU-1", e.event.AggregationKey)
	require.Equal(t, []string{"nvlink_port:1", "recovery_outcome:failed"}, e.tags)
	require.Contains(t, e.event.Text, "(1 failed since")
	require.Equal(t, now.Add(time.Second), e.occurredAt)
}

func TestNVLinkRecoveryTrackerSuccessfulRecoveries(t *testing.T) {
	tracker := newNVLinkRecoveryTracker("GPU-1")
	now := time.Now()
	tracker.observe(map[int]*nvlinkRecoveryCounters{1: recoveryCounters(0, 0)}, now)

	// No rate limit: every poll with new recoveries gets an event.
	for i := uint64(1); i <= 3; i++ {
		got := requireRecoveryEvents(t, tracker.observe(map[int]*nvlinkRecoveryCounters{1: recoveryCounters(i*2, 0)}, now.Add(time.Duration(i)*time.Second)))
		require.Len(t, got, 1)
		require.Equal(t, event.AlertTypeWarning, got[0].event.AlertType)
		require.Equal(t, event.PriorityLow, got[0].event.Priority)
		require.Contains(t, got[0].event.Text, "(2 since")
		require.Contains(t, got[0].tags, "recovery_outcome:succeeded")
	}
}

func TestNVLinkRecoveryTrackerFailuresAndSuccessesInOnePoll(t *testing.T) {
	tracker := newNVLinkRecoveryTracker("GPU-1")
	now := time.Now()
	tracker.observe(map[int]*nvlinkRecoveryCounters{1: recoveryCounters(0, 0)}, now)

	got := requireRecoveryEvents(t, tracker.observe(map[int]*nvlinkRecoveryCounters{1: recoveryCounters(2, 1)}, now.Add(time.Second)))
	require.Len(t, got, 2, "a failure and the successes in the same poll are both reported")
	require.Contains(t, got[0].tags, "recovery_outcome:failed")
	require.Contains(t, got[0].event.Text, "(1 failed since")
	require.Contains(t, got[1].tags, "recovery_outcome:succeeded")
	require.Contains(t, got[1].event.Text, "(2 since")
}

func TestNVLinkRecoveryTrackerRecoveryInProgress(t *testing.T) {
	tracker := newNVLinkRecoveryTracker("GPU-1")
	now := time.Now()
	tracker.observe(map[int]*nvlinkRecoveryCounters{1: recoveryCounters(2, 1)}, now)

	// The total grew but the results didn't: the link went into recovery.
	got := requireRecoveryEvents(t, tracker.observe(map[int]*nvlinkRecoveryCounters{1: recoveryCountersWithTotal(2, 1, 4)}, now.Add(time.Second)))
	require.Len(t, got, 1)
	require.Equal(t, event.AlertTypeInfo, got[0].event.AlertType)
	require.Contains(t, got[0].tags, "recovery_outcome:pending")
	require.Contains(t, got[0].event.Text, "1 time(s)")

	// When the result shows up the total doesn't grow, so there's only the result event.
	got = requireRecoveryEvents(t, tracker.observe(map[int]*nvlinkRecoveryCounters{1: recoveryCountersWithTotal(3, 1, 4)}, now.Add(2*time.Second)))
	require.Len(t, got, 1)
	require.Contains(t, got[0].tags, "recovery_outcome:succeeded")

	// A recovery that starts and ends between two polls only has the result event.
	got = requireRecoveryEvents(t, tracker.observe(map[int]*nvlinkRecoveryCounters{1: recoveryCountersWithTotal(3, 2, 5)}, now.Add(3*time.Second)))
	require.Len(t, got, 1)
	require.Contains(t, got[0].tags, "recovery_outcome:failed")
}

func TestNVLinkRecoveryTrackerNoPendingAfterUnreadableTotal(t *testing.T) {
	tracker := newNVLinkRecoveryTracker("GPU-1")
	now := time.Now()
	tracker.observe(map[int]*nvlinkRecoveryCounters{1: recoveryCounters(2, 1)}, now)

	// A recovery succeeds while the total can't be read: the success is reported.
	successful, failed := uint64(3), uint64(1)
	got := requireRecoveryEvents(t, tracker.observe(map[int]*nvlinkRecoveryCounters{1: {successful: &successful, failed: &failed}}, now.Add(time.Second)))
	require.Len(t, got, 1)
	require.Contains(t, got[0].tags, "recovery_outcome:succeeded")

	// The total is readable again and includes that success. It is not a pending recovery.
	require.Empty(t, tracker.observe(map[int]*nvlinkRecoveryCounters{1: recoveryCountersWithTotal(3, 1, 5)}, now.Add(2*time.Second)))

	// Once the intervals match again, pending detection works.
	got = requireRecoveryEvents(t, tracker.observe(map[int]*nvlinkRecoveryCounters{1: recoveryCountersWithTotal(3, 1, 6)}, now.Add(3*time.Second)))
	require.Len(t, got, 1)
	require.Contains(t, got[0].tags, "recovery_outcome:pending")
}

func TestNVLinkRecoveryTrackerCounterReset(t *testing.T) {
	tracker := newNVLinkRecoveryTracker("GPU-1")
	now := time.Now()
	tracker.observe(map[int]*nvlinkRecoveryCounters{1: recoveryCounters(10, 4)}, now)

	// A counter going down (driver reload, GPU reset) is not a recovery.
	require.Empty(t, tracker.observe(map[int]*nvlinkRecoveryCounters{1: recoveryCounters(0, 0)}, now.Add(time.Second)))
	// New recoveries are detected against the new baseline.
	require.Len(t, tracker.observe(map[int]*nvlinkRecoveryCounters{1: recoveryCounters(0, 1)}, now.Add(2*time.Second)), 1)
}

func TestNVLinkRecoveryTrackerMissingCounter(t *testing.T) {
	tracker := newNVLinkRecoveryTracker("GPU-1")
	now := time.Now()
	failed := uint64(2)
	tracker.observe(map[int]*nvlinkRecoveryCounters{1: recoveryCounters(1, 2)}, now)

	// A counter that couldn't be read doesn't count as a reset to zero.
	require.Empty(t, tracker.observe(map[int]*nvlinkRecoveryCounters{1: {failed: &failed}}, now.Add(time.Second)))
	require.Empty(t, tracker.observe(map[int]*nvlinkRecoveryCounters{1: recoveryCounters(1, 2)}, now.Add(2*time.Second)))
	// A port missing from a poll keeps its baseline.
	require.Empty(t, tracker.observe(map[int]*nvlinkRecoveryCounters{}, now.Add(3*time.Second)))
	require.Len(t, tracker.observe(map[int]*nvlinkRecoveryCounters{1: recoveryCounters(1, 3)}, now.Add(4*time.Second)), 1)
}

// recoveryTestGPU is a mock GPU whose NVLink recovery counters change while the test runs.
type recoveryTestGPU struct {
	mu          sync.Mutex
	counters    map[uint32][3]uint64 // by link scope: successful, failed, total
	unsupported map[uint32]bool      // field IDs that are not supported
	ret         nvml.Return          // return code of the field values call
	reads       int                  // recovery fields read
}

func (g *recoveryTestGPU) setCounters(link uint32, successful, failed, total uint64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.counters[link] = [3]uint64{successful, failed, total}
}

func (g *recoveryTestGPU) recoveryReads() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.reads
}

func setupRecoveryTest(t *testing.T, links int) (*recoveryTestGPU, string, func() []*Event) {
	t.Helper()
	gpu := &recoveryTestGPU{counters: map[uint32][3]uint64{}, unsupported: map[uint32]bool{}, ret: nvml.SUCCESS}
	for link := range links {
		gpu.counters[uint32(link)] = [3]uint64{4, 0, 4}
	}

	_, device, g := setupStateChangesTest(t, links, testutil.WithCustomHook(func(d *testutil.MockDevice) {
		getFieldValues := d.GetFieldValuesFunc
		d.GetFieldValuesFunc = func(values []nvml.FieldValue) nvml.Return {
			ret := getFieldValues(values)
			gpu.mu.Lock()
			defer gpu.mu.Unlock()
			for i := range values {
				c := gpu.counters[values[i].ScopeId]
				var value uint64
				switch values[i].FieldId {
				case nvml.FI_DEV_NVLINK_COUNT_LINK_RECOVERY_SUCCESSFUL_EVENTS:
					value = c[0]
				case nvml.FI_DEV_NVLINK_COUNT_LINK_RECOVERY_FAILED_EVENTS:
					value = c[1]
				case nvml.FI_DEV_NVLINK_COUNT_LINK_RECOVERY_EVENTS:
					value = c[2]
				default:
					continue
				}
				gpu.reads++
				if gpu.ret != nvml.SUCCESS {
					return gpu.ret
				}
				if gpu.unsupported[values[i].FieldId] {
					testutil.ApplyMockFieldValue(&values[i], testutil.FieldError(nvml.ERROR_NOT_SUPPORTED))
					continue
				}
				testutil.ApplyMockFieldValue(&values[i], testutil.NewFieldValue(value))
			}
			return ret
		}
	}))

	uuid := device.GetDeviceInfo().UUID
	now := time.Unix(1, 0)
	poll := func() []*Event {
		now = now.Add(time.Second)
		g.pollAll(now)
		var events []*Event
		for _, s := range g.takeEvents(uuid) {
			events = append(events, s.(*Event))
		}
		return events
	}
	return gpu, uuid, poll
}

func TestStateChangesNVLinkRecoveries(t *testing.T) {
	gpu, uuid, poll := setupRecoveryTest(t, 2)

	// The first poll is the baseline.
	require.Empty(t, poll())
	require.Empty(t, poll())

	// Link 2 (scope 1) goes into recovery, and then it fails.
	gpu.setCounters(1, 4, 0, 5)
	events := poll()
	require.Len(t, events, 1)
	require.Equal(t, []string{"nvlink_port:2", "recovery_outcome:pending"}, events[0].Tags())
	require.Equal(t, uuid, events[0].event.AggregationKey)

	gpu.setCounters(1, 4, 1, 5)
	events = poll()
	require.Len(t, events, 1)
	require.Equal(t, event.AlertTypeError, events[0].event.AlertType)
	require.Equal(t, []string{"nvlink_port:2", "recovery_outcome:failed"}, events[0].Tags())
	require.Empty(t, poll())
}

func TestStateChangesNVLinkRecoveriesWithoutTotal(t *testing.T) {
	// A driver with the results but not the total: no pending events, but the results work.
	gpu, _, poll := setupRecoveryTest(t, 2)
	gpu.unsupported[nvml.FI_DEV_NVLINK_COUNT_LINK_RECOVERY_EVENTS] = true

	require.Empty(t, poll())
	gpu.setCounters(0, 4, 1, 5)
	events := poll()
	require.Len(t, events, 1)
	require.Equal(t, []string{"nvlink_port:1", "recovery_outcome:failed"}, events[0].Tags())
}

func TestStateChangesNVLinkRecoveriesReadError(t *testing.T) {
	gpu, _, poll := setupRecoveryTest(t, 1)
	require.Empty(t, poll())

	// A failed read is skipped and retried, and the baseline is kept: the recoveries that
	// happened meanwhile are reported once the counters can be read again.
	gpu.mu.Lock()
	gpu.ret = nvml.ERROR_UNKNOWN
	gpu.mu.Unlock()
	gpu.setCounters(0, 4, 1, 5)
	require.Empty(t, poll())
	readsAfterError := gpu.recoveryReads()

	gpu.mu.Lock()
	gpu.ret = nvml.SUCCESS
	gpu.mu.Unlock()
	events := poll()
	require.Greater(t, gpu.recoveryReads(), readsAfterError, "a transient error doesn't stop the reads")
	require.Len(t, events, 1)
	require.Equal(t, []string{"nvlink_port:1", "recovery_outcome:failed"}, events[0].Tags())
}

func TestStateChangesNVLinkRecoveriesUnsupported(t *testing.T) {
	gpu, _, poll := setupRecoveryTest(t, 2)
	for _, fieldID := range nvlinkRecoveryFieldIDs {
		gpu.unsupported[fieldID] = true
	}

	require.Empty(t, poll())
	require.Empty(t, poll())
	require.Equal(t, 6, gpu.recoveryReads(), "an unsupported GPU is only read once: 2 links x 3 fields")
}
