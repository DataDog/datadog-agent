// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && nvml

package nvidia

import (
	"fmt"
	"time"

	"github.com/NVIDIA/go-nvml/pkg/nvml"

	"github.com/DataDog/datadog-agent/pkg/metrics/event"
)

const (
	// nvlinkRecoveryEventType is the event type of the NVLink recovery events.
	nvlinkRecoveryEventType = "gpu_nvlink_recovery"
)

// nvlinkRecoveryFieldIDs are the NVML fields the recovery events are derived from.
var nvlinkRecoveryFieldIDs = map[uint32]struct{}{
	nvml.FI_DEV_NVLINK_COUNT_LINK_RECOVERY_SUCCESSFUL_EVENTS: {},
	nvml.FI_DEV_NVLINK_COUNT_LINK_RECOVERY_FAILED_EVENTS:     {},
	nvml.FI_DEV_NVLINK_COUNT_LINK_RECOVERY_EVENTS:            {},
}

// nvlinkRecoveryCounters are the lifetime recovery counters read for a link. A nil value means
// the counter could not be read.
type nvlinkRecoveryCounters struct {
	successful *uint64
	failed     *uint64
	// total counts every recovery, irrespective of its result.
	total *uint64
}

// counterBaseline is the last value seen of a lifetime counter.
type counterBaseline struct {
	value uint64
	known bool
}

// delta returns how much the counter grew since the previous reading. The first reading, and
// a counter going down (e.g. after a driver reload or a GPU reset), only set the baseline.
func (b *counterBaseline) delta(current *uint64) uint64 {
	if current == nil {
		return 0
	}
	var delta uint64
	if b.known && *current >= b.value {
		delta = *current - b.value
	}
	b.value, b.known = *current, true
	return delta
}

type nvlinkRecoveryPortState struct {
	successful counterBaseline
	failed     counterBaseline
	total      counterBaseline
}

// nvlinkRecoveryTracker turns the NVLink recovery counters of a GPU into events. NVML has no
// event for them, so an event means that the counters grew since the previous collection: it
// is not sent when the transition happened, and one event can cover several recoveries. There
// is at most one event of each kind per link and collection, so no extra rate limit is needed.
type nvlinkRecoveryTracker struct {
	deviceUUID string
	ports      map[int]*nvlinkRecoveryPortState
}

func newNVLinkRecoveryTracker(deviceUUID string) *nvlinkRecoveryTracker {
	return &nvlinkRecoveryTracker{deviceUUID: deviceUUID, ports: map[int]*nvlinkRecoveryPortState{}}
}

// observe takes the current counters of the links, by 1-based port, and returns the events for
// the recoveries since the last call.
func (t *nvlinkRecoveryTracker) observe(counters map[int]*nvlinkRecoveryCounters, now time.Time) []Sample {
	var events []Sample
	for port, current := range counters {
		state, ok := t.ports[port]
		if !ok {
			state = &nvlinkRecoveryPortState{}
			t.ports[port] = state
		}

		successful := state.successful.delta(current.successful)
		failed := state.failed.delta(current.failed)
		total := state.total.delta(current.total)

		if failed > 0 {
			events = append(events, nvlinkRecoveryFailedEvent(t.deviceUUID, port, failed, successful, now))
		} else if successful > 0 {
			events = append(events, nvlinkRecoverySucceededEvent(t.deviceUUID, port, successful, now))
		}

		// The total counts the recoveries irrespective of their result. If it grew more than
		// the results did, a link went into recovery and it hasn't finished (or didn't report
		// a result) yet.
		if started := total - min(total, successful+failed); started > 0 {
			events = append(events, nvlinkRecoveryStartedEvent(t.deviceUUID, port, started, now))
		}
	}
	return events
}

func nvlinkRecoveryFailedEvent(deviceUUID string, port int, failed, successful uint64, now time.Time) Sample {
	text := fmt.Sprintf("NVLink port %d on GPU %s went into recovery and the link was declared down (%d failed", port, deviceUUID, failed)
	if successful > 0 {
		text += fmt.Sprintf(", %d recovered", successful)
	}
	text += " since the previous check). Check the link state for whether it is still down."

	return NewEvent(event.Event{
		Title:          "GPU NVLink port recovery failed",
		Text:           text,
		Priority:       event.PriorityNormal,
		AlertType:      event.AlertTypeError,
		SourceTypeName: "gpu",
		EventType:      nvlinkRecoveryEventType,
		AggregationKey: deviceUUID,
	}, now, Medium, []string{nvlinkPortTag(port), "recovery_outcome:failed"}, nil)
}

func nvlinkRecoveryStartedEvent(deviceUUID string, port int, started uint64, now time.Time) Sample {
	return NewEvent(event.Event{
		Title: "GPU NVLink port went into recovery",
		Text: fmt.Sprintf("NVLink port %d on GPU %s went into recovery %d time(s) since the previous check and has no result yet.",
			port, deviceUUID, started),
		Priority:       event.PriorityLow,
		AlertType:      event.AlertTypeInfo,
		SourceTypeName: "gpu",
		EventType:      nvlinkRecoveryEventType,
		AggregationKey: deviceUUID,
	}, now, Medium, []string{nvlinkPortTag(port), "recovery_outcome:pending"}, nil)
}

func nvlinkRecoverySucceededEvent(deviceUUID string, port int, successful uint64, now time.Time) Sample {
	return NewEvent(event.Event{
		Title: "GPU NVLink port recovered",
		Text: fmt.Sprintf("NVLink port %d on GPU %s went into recovery and the link came back up (%d since the previous check).",
			port, deviceUUID, successful),
		Priority:       event.PriorityLow,
		AlertType:      event.AlertTypeWarning,
		SourceTypeName: "gpu",
		EventType:      nvlinkRecoveryEventType,
		AggregationKey: deviceUUID,
	}, now, Medium, []string{nvlinkPortTag(port), "recovery_outcome:succeeded"}, nil)
}
