// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package droppedlogs attributes logs a destination or sender gave up on to their
// source and service, for the dropped-logs Agent Health issue. It lives apart from
// package client so importers of client (the OTel logs exporter among them) do not
// pull in the telemetry stack.
package droppedlogs

import (
	"sync"
	"sync/atomic"

	"github.com/DataDog/datadog-agent/comp/logs-library/metrics"
	"github.com/DataDog/datadog-agent/comp/logs/agent/config"
	"github.com/DataDog/datadog-agent/pkg/logs/message"
)

const unknownOrigin = "unknown"

// TargetFor is the one rule for naming an endpoint in the dropped-logs issue: it
// reads what the endpoint is from its configuration, not from where its
// destination sits in a list.
func TargetFor(endpoint *config.Endpoint) metrics.DropTarget {
	target := metrics.DropTarget{Kind: metrics.EndpointMain, Host: endpoint.Host, OPW: endpoint.IsObsPipelineWorker()}
	if index, ok := endpoint.AdditionalEndpointIndex(); ok {
		target.Kind, target.Index = metrics.EndpointAdditional, index
	}
	if endpoint.IsObsPipelineWorkerDualShip() {
		target.Kind = metrics.EndpointOPW
	}
	if endpoint.IsMRF {
		target.Kind = metrics.EndpointMRF
	}
	return target
}

// BeforeSending names logs dropped before any destination got them. They are
// lost to the main endpoint too.
func BeforeSending() metrics.DropTarget {
	return metrics.DropTarget{Kind: metrics.EndpointBeforeSending}
}

// Recorder records what one destination drops, and ends its endpoint's refusal
// incidents the first time any destination of that endpoint delivers a payload
// after one. Safe for concurrent use.
type Recorder struct {
	target metrics.DropTarget
	// refusalOpen is set once a refusal is recorded, so a delivered payload costs one
	// atomic load until then. Every destination of the endpoint shares it.
	refusalOpen *atomic.Bool
}

// refusalFlags holds one refusal flag per endpoint. Refusal incidents are per
// endpoint, but each logs pipeline has its own destination for it: a 2xx on any of
// them must end an incident another one opened.
var refusalFlags sync.Map // metrics.DropTarget -> *atomic.Bool

// NewRecorder returns a Recorder for the destination target names.
func NewRecorder(target metrics.DropTarget) *Recorder {
	flag, _ := refusalFlags.LoadOrStore(target, new(atomic.Bool))
	return &Recorder{target: target, refusalOpen: flag.(*atomic.Bool)}
}

// Target names the destination in the dropped-logs issue.
func (r *Recorder) Target() metrics.DropTarget {
	return r.target
}

// Drop records a payload the destination gave up on. Only a refusal that recorded
// at least one log line arms the recorder: an event platform destination (DBM,
// NDM, ...) also names the main endpoint, and its next good send must not end the
// logs intake's refusal incidents.
func (r *Recorder) Drop(payload *message.Payload, reason metrics.DropReason) {
	if RecordPayload(payload, reason, r.target) > 0 && metrics.IsRefusal(reason) {
		r.refusalOpen.Store(true)
	}
}

// Delivered tells the recorder the endpoint accepted a payload. After a refusal,
// that proves the cause is fixed, so the endpoint's refusal incidents end at once
// instead of after the quiet period.
func (r *Recorder) Delivered() {
	if r.refusalOpen.Load() && r.refusalOpen.CompareAndSwap(true, false) {
		metrics.EndDroppedLogsRefusals(r.target)
	}
}

// RecordPayload attributes every log line of a dropped payload to its source
// and service for the dropped-logs health issue. It does not touch the COAT counters:
// callers keep incrementing TlmLogsDropped exactly as before. It returns how many
// log lines it recorded.
func RecordPayload(payload *message.Payload, reason metrics.DropReason, target metrics.DropTarget) int {
	if payload == nil {
		return 0
	}
	return RecordMessages(payload.MessageMetas, reason, target)
}

// RecordMessages is RecordPayload for messages not yet in a payload.
//
// Only log lines count. The event platform forwarder (DBM, NDM, network path, ...)
// shares these senders and destinations, but its messages carry no Origin, so they
// are skipped here and never surface as lost logs. It returns how many log lines
// it recorded.
func RecordMessages(metas []*message.MessageMetadata, reason metrics.DropReason, target metrics.DropTarget) int {
	var drops map[metrics.DropOrigin]metrics.DropCount
	recorded := 0
	for _, meta := range metas {
		if meta == nil || meta.Origin == nil || meta.Origin.LogSource == nil || meta.Origin.LogSource.Config == nil {
			continue
		}
		if drops == nil {
			drops = make(map[metrics.DropOrigin]metrics.DropCount)
		}
		origin := dropOrigin(meta.Origin)
		count := drops[origin]
		count.Logs++
		count.Bytes += int64(meta.RawDataLen)
		drops[origin] = count
		recorded++
	}
	metrics.RecordDroppedLogs(reason, target, drops)
	return recorded
}

// dropOrigin mirrors the rotation-loss identity (pkg/logs/tailers/file): a config
// naming only an integration reports under it rather than "unknown", and the
// service falls back to the source.
func dropOrigin(o *message.Origin) metrics.DropOrigin {
	source := o.Source()
	if source == "" {
		source = o.LogSource.Config.IntegrationName
	}
	service := o.Service()
	if service == "" {
		service = source
	}
	if source == "" {
		source = unknownOrigin
	}
	if service == "" {
		service = unknownOrigin
	}
	return metrics.DropOrigin{Source: source, Service: service}
}
