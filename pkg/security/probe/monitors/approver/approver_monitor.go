// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

// Package approver holds approver related files
package approver

import (
	"fmt"

	manager "github.com/DataDog/ebpf-manager"
	lib "github.com/cilium/ebpf"

	"github.com/DataDog/datadog-agent/pkg/security/probe/kfilters"
	"github.com/DataDog/datadog-agent/pkg/security/probe/managerhelper"

	"github.com/DataDog/datadog-go/v5/statsd"

	"github.com/DataDog/datadog-agent/pkg/security/ebpf"
	"github.com/DataDog/datadog-agent/pkg/security/metrics"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
)

// Stats is used to collect kernel space metrics about approvers. Stats about added approvers are sent from userspace.
type Stats struct {
	EventRejected                   uint64
	EventApprovedByPolicy           uint64
	EventApprovedByBasename         uint64
	EventApprovedByFlag             uint64
	EventApprovedByAUID             uint64
	EventApprovedByInUpperLayer     uint64
	EventApprovedByBasenameFlags    uint64
	EventApprovedByAncestor         uint64
	EventApprovedByAncestorFlags    uint64
	EventApprovedByAncestorFallback uint64
}

// Monitor defines an approver monitor
type Monitor struct {
	statsdClient      statsd.ClientInterface
	stats             [2]*lib.Map
	bufferSelector    *lib.Map
	statsZero         []Stats
	activeStatsBuffer uint32
	numCPU            int
}

// SendStats send stats
func (d *Monitor) SendStats() error {
	buffer := d.stats[1-d.activeStatsBuffer]
	iterator := buffer.Iterate()
	statsAcrossAllCPUs := make([]Stats, d.numCPU)
	statsByEventType := make([]Stats, model.LastApproverEventType+1)

	var eventType uint32
	for iterator.Next(&eventType, &statsAcrossAllCPUs) {
		if int(eventType) >= cap(statsByEventType) {
			// this should never happen
			continue
		}

		// aggregate all cpu stats
		for _, stat := range statsAcrossAllCPUs {
			statsByEventType[eventType].EventRejected += stat.EventRejected
			statsByEventType[eventType].EventApprovedByPolicy += stat.EventApprovedByPolicy
			statsByEventType[eventType].EventApprovedByBasename += stat.EventApprovedByBasename
			statsByEventType[eventType].EventApprovedByFlag += stat.EventApprovedByFlag
			statsByEventType[eventType].EventApprovedByAUID += stat.EventApprovedByAUID
			statsByEventType[eventType].EventApprovedByInUpperLayer += stat.EventApprovedByInUpperLayer
			statsByEventType[eventType].EventApprovedByBasenameFlags += stat.EventApprovedByBasenameFlags
			statsByEventType[eventType].EventApprovedByAncestor += stat.EventApprovedByAncestor
			statsByEventType[eventType].EventApprovedByAncestorFlags += stat.EventApprovedByAncestorFlags
			statsByEventType[eventType].EventApprovedByAncestorFallback += stat.EventApprovedByAncestorFallback
		}
	}

	for eventType, stats := range statsByEventType {
		eventTypeTag := "event_type:" + model.EventType(eventType).String()
		categoryTag := "category:" + model.GetEventTypeCategory(model.EventType(eventType).String()).String()
		if stats.EventRejected != 0 {
			tagsForRejectedEvents := []string{
				eventTypeTag,
				categoryTag,
			}
			_ = d.statsdClient.Count(metrics.MetricEventRejected, int64(stats.EventRejected), tagsForRejectedEvents, 1.0)
		}

		if stats.EventApprovedByPolicy != 0 {
			tagsForPolicyApprovedEvents := []string{
				"approver_type:" + kfilters.PolicyApproverType,
				eventTypeTag,
				categoryTag,
			}
			_ = d.statsdClient.Count(metrics.MetricEventApproved, int64(stats.EventApprovedByPolicy), tagsForPolicyApprovedEvents, 1.0)
		}

		if stats.EventApprovedByBasename != 0 {
			tagsForBasenameApprovedEvents := []string{
				"approver_type:" + kfilters.BasenameApproverType,
				eventTypeTag,
				categoryTag,
			}
			_ = d.statsdClient.Count(metrics.MetricEventApproved, int64(stats.EventApprovedByBasename), tagsForBasenameApprovedEvents, 1.0)
		}

		if stats.EventApprovedByFlag != 0 {
			tagsForFlagApprovedEvents := []string{
				"approver_type:" + kfilters.FlagApproverType,
				eventTypeTag,
				categoryTag,
			}
			_ = d.statsdClient.Count(metrics.MetricEventApproved, int64(stats.EventApprovedByFlag), tagsForFlagApprovedEvents, 1.0)
		}

		if stats.EventApprovedByAUID != 0 {
			tagsForAUIDApprovedEvents := []string{
				"approver_type:" + kfilters.AUIDApproverType,
				eventTypeTag,
				categoryTag,
			}
			_ = d.statsdClient.Count(metrics.MetricEventApproved, int64(stats.EventApprovedByAUID), tagsForAUIDApprovedEvents, 1.0)
		}

		if stats.EventApprovedByInUpperLayer != 0 {
			tagsForInUpperLayerApprovedEvents := []string{
				"approver_type:" + kfilters.InUpperLayerApproverType,
				eventTypeTag,
				categoryTag,
			}
			_ = d.statsdClient.Count(metrics.MetricEventApproved, int64(stats.EventApprovedByInUpperLayer), tagsForInUpperLayerApprovedEvents, 1.0)
		}

		if stats.EventApprovedByBasenameFlags != 0 {
			tagsForBasenameFlagsApprovedEvents := []string{
				"approver_type:" + kfilters.BasenameFlagsApproverType,
				eventTypeTag,
				categoryTag,
			}
			_ = d.statsdClient.Count(metrics.MetricEventApproved, int64(stats.EventApprovedByBasenameFlags), tagsForBasenameFlagsApprovedEvents, 1.0)
		}

		for _, approved := range []struct {
			approverType string
			count        uint64
		}{
			{kfilters.AncestorApproverType, stats.EventApprovedByAncestor},
			{kfilters.AncestorFlagsApproverType, stats.EventApprovedByAncestorFlags},
			{kfilters.AncestorFallbackApproverType, stats.EventApprovedByAncestorFallback},
		} {
			if approved.count != 0 {
				tags := []string{"approver_type:" + approved.approverType, eventTypeTag, categoryTag}
				_ = d.statsdClient.Count(metrics.MetricEventApproved, int64(approved.count), tags, 1.0)
			}
		}
	}
	for i := uint32(0); i <= uint32(model.LastApproverEventType); i++ {
		_ = buffer.Put(i, d.statsZero)
	}

	d.activeStatsBuffer = 1 - d.activeStatsBuffer
	return d.bufferSelector.Put(ebpf.BufferSelectorApproverMonitorKey, d.activeStatsBuffer)
}

// NewApproverMonitor returns a new Monitor
func NewApproverMonitor(manager *manager.Manager, statsdClient statsd.ClientInterface) (*Monitor, error) {
	numCPU, err := lib.PossibleCPU()
	if err != nil {
		return nil, fmt.Errorf("couldn't fetch the possible CPU count: %w", err)
	}

	monitor := &Monitor{
		statsdClient: statsdClient,
		statsZero:    make([]Stats, numCPU),
		numCPU:       numCPU,
	}

	statsFrontBuffer, err := managerhelper.Map(manager, "fb_approver_stats")
	if err != nil {
		return nil, err
	}
	monitor.stats[0] = statsFrontBuffer

	statsBackBuffer, err := managerhelper.Map(manager, "bb_approver_stats")
	if err != nil {
		return nil, err
	}
	monitor.stats[1] = statsBackBuffer

	bufferSelector, err := managerhelper.Map(manager, "buffer_selector")
	if err != nil {
		return nil, err
	}
	monitor.bufferSelector = bufferSelector

	return monitor, nil
}
