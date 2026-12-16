// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package sender

import (
	"github.com/DataDog/datadog-agent/comp/logs-library/client"
	"github.com/DataDog/datadog-agent/comp/logs-library/client/droppedlogs"
	"github.com/DataDog/datadog-agent/comp/logs-library/metrics"
	"github.com/DataDog/datadog-agent/pkg/logs/message"
)

// dropTargeter is a destination that knows how the dropped-logs issue names it.
// HTTP and TCP destinations do; package client cannot say so in its interface,
// because it must not import the telemetry behind metrics.
type dropTargeter interface {
	DropTarget() metrics.DropTarget
}

// workerDropTargets names each destination for the dropped-logs health issue, in
// the order the worker iterates them. A destination that cannot name itself gets
// nil: guessing a name from its list position could collide with a real
// additional endpoint, so its drops are not recorded.
func workerDropTargets(destinations []client.Destination) []*metrics.DropTarget {
	targets := make([]*metrics.DropTarget, len(destinations))
	for i, destination := range destinations {
		if d, ok := destination.(dropTargeter); ok {
			target := d.DropTarget()
			targets[i] = &target
		}
	}
	return targets
}

// recordBufferFull records a payload a destination's full buffer refused, when
// the destination can name itself.
func recordBufferFull(payload *message.Payload, target *metrics.DropTarget) {
	if target != nil {
		droppedlogs.RecordPayload(payload, metrics.DropReasonBufferFull, *target)
	}
}
