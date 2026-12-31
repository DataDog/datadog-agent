// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package metrics

import (
	"sort"
	"time"

	"github.com/benbjohnson/clock"
)

// DropReason says why the Agent gave up on logs it had already read. It is a
// closed set, one value per remediation, so the dropped-logs issue can tell the
// customer what to fix.
type DropReason string

const (
	// DropReasonAuth is an HTTP 401 or 403, or no API key to send with.
	DropReasonAuth DropReason = "auth"
	// DropReasonTooLarge is an HTTP 413, or one message too large for a batch.
	DropReasonTooLarge DropReason = "too_large"
	// DropReasonMalformed is an HTTP 400 bad request (often from a proxy).
	DropReasonMalformed DropReason = "malformed"
	// DropReasonEncodeFailed is a batch the Agent could not serialize or compress.
	DropReasonEncodeFailed DropReason = "encode_failed"
	// DropReasonBufferFull means a destination that was falling behind had no room left.
	DropReasonBufferFull DropReason = "buffer_full"
	// DropReasonSendFailed is any other send error the destination did not retry: any
	// error on a best-effort endpoint, or one a reliable endpoint does not retry.
	DropReasonSendFailed DropReason = "send_failed"
)

// EndpointKind says which configured logs endpoint lost the logs.
type EndpointKind uint8

const (
	// EndpointMain is the main logs endpoint, what the customer's own org reads.
	EndpointMain EndpointKind = iota
	// EndpointBeforeSending is logs dropped before any endpoint got them, such as a
	// line too large for a batch. They count as lost at the main endpoint, but a
	// good send to it says nothing about them.
	EndpointBeforeSending
	// EndpointAdditional is an entry of logs_config.additional_endpoints; Index is
	// its position there.
	EndpointAdditional
	// EndpointOPW is an Observability Pipelines Worker dual-ship endpoint.
	EndpointOPW
	// EndpointMRF is the Multi-Region Failover endpoint.
	EndpointMRF
)

// DropTarget names the endpoint that lost the logs, from its configuration rather
// than its host, so two endpoints on one host stay apart. Host is only for display,
// and is empty before sending.
type DropTarget struct {
	Kind  EndpointKind
	Index int
	Host  string
	// OPW is set when the endpoint is an Observability Pipelines Worker rather than
	// a Datadog intake, so the issue can point at the Worker instead of an API key.
	OPW bool
}

// Main reports whether the main endpoint lost the logs.
func (t DropTarget) Main() bool {
	return t.Kind == EndpointMain || t.Kind == EndpointBeforeSending
}

// IsRefusal reports whether the intake refused the logs for good: a rejected or
// missing API key, a payload too large, or a bad request. The next payload the
// same endpoint accepts ends those incidents.
func IsRefusal(reason DropReason) bool {
	return reason == DropReasonAuth || reason == DropReasonTooLarge || reason == DropReasonMalformed
}

// DropOrigin is the log source and service that dropped log lines came from.
type DropOrigin struct {
	Source  string
	Service string
}

// DropCount is how many log lines, and how many bytes of them, were dropped.
type DropCount struct {
	Logs  int64
	Bytes int64
}

// DroppedLogsSummary is one (source, service, reason, destination) key's ongoing
// incident: when it started, and what it lost since CountsSince. CountsSince is
// StartedAt until the incident outlasts lossMaxIncident, then the last time its
// totals restarted.
type DroppedLogsSummary struct {
	Source      string
	Service     string
	Reason      DropReason
	Target      DropTarget
	Logs        int64
	Bytes       int64
	StartedAt   time.Time
	CountsSince time.Time
	LastDropAt  time.Time
}

// DroppedLogsMaxHostLen bounds an endpoint host: a hostname is at most 253
// characters, anything longer was not one. The issue template bounds to it too.
const DroppedLogsMaxHostLen = 253

// droppedLogsOverflow folds the source and service of a key past the cap but keeps
// why and where it was dropped: remediation depends on those. Reasons and
// configured endpoints are small fixed sets, so the overflow keys are too.
func droppedLogsOverflow(k lossKey) lossKey {
	k.source, k.service = OverflowLabel, OverflowLabel
	return k
}

func newDroppedLogsTracker(clk clock.Clock) *lossTracker {
	return newLossTracker(clk, droppedLogsOverflow)
}

// Process-wide because runner.HealthCheckFunc takes no arguments. Like TlmLogsDropped.
var droppedLogs = newDroppedLogsTracker(clock.New())

// RecordDroppedLogs records log lines the Agent read but will never deliver to
// target. Callers aggregate a payload per origin first so the tracker is locked once.
func RecordDroppedLogs(reason DropReason, target DropTarget, drops map[DropOrigin]DropCount) {
	recordDroppedLogs(droppedLogs, reason, target, drops)
}

func recordDroppedLogs(t *lossTracker, reason DropReason, target DropTarget, drops map[DropOrigin]DropCount) {
	if len(drops) == 0 {
		return
	}
	host := boundNameTo(target.Host, DroppedLogsMaxHostLen)
	losses := make(map[lossKey]lossCounts, len(drops))
	for origin, count := range drops {
		key := lossKey{
			source:   boundNameTo(origin.Source, lossMaxNameLen),
			service:  boundNameTo(origin.Service, lossMaxNameLen),
			reason:   reason,
			endpoint: lossEndpoint{kind: target.Kind, index: target.Index, opw: target.OPW},
		}
		// Two origins can share a bounded prefix; add rather than overwrite.
		c := losses[key]
		c.count += count.Logs
		c.bytes += count.Bytes
		losses[key] = c
	}
	t.addAll(losses, host)
}

// EndDroppedLogsRefusals ends target's refusal incidents: the endpoint just
// accepted a payload, so whatever made it refuse logs is fixed. Logs dropped before
// sending are never a refusal by an endpoint, so nothing ends them here.
func EndDroppedLogsRefusals(target DropTarget) {
	endRefusals(droppedLogs, target)
}

func endRefusals(t *lossTracker, target DropTarget) {
	endpoint := lossEndpoint{kind: target.Kind, index: target.Index, opw: target.OPW}
	t.endWhere(func(k lossKey) bool { return k.endpoint == endpoint && IsRefusal(k.reason) })
}

// DroppedLogsSnapshot returns ongoing incidents, largest first, ties broken on the
// key so repeated checks render identically.
func DroppedLogsSnapshot() []DroppedLogsSummary {
	return droppedLogsSnapshot(droppedLogs)
}

func droppedLogsSnapshot(t *lossTracker) []DroppedLogsSummary {
	raw := t.collectAndPrune()
	summaries := make([]DroppedLogsSummary, 0, len(raw))
	for _, s := range raw {
		summaries = append(summaries, DroppedLogsSummary{
			Source:      s.key.source,
			Service:     s.key.service,
			Reason:      s.key.reason,
			Target:      DropTarget{Kind: s.key.endpoint.kind, Index: s.key.endpoint.index, Host: s.host, OPW: s.key.endpoint.opw},
			Logs:        s.counts.count,
			Bytes:       s.counts.bytes,
			StartedAt:   s.startedAt,
			CountsSince: s.countsSince,
			LastDropAt:  s.lastLossAt,
		})
	}
	sort.Slice(summaries, func(i, j int) bool {
		a, b := summaries[i], summaries[j]
		if a.Logs != b.Logs {
			return a.Logs > b.Logs
		}
		if a.Source != b.Source {
			return a.Source < b.Source
		}
		if a.Service != b.Service {
			return a.Service < b.Service
		}
		if a.Reason != b.Reason {
			return a.Reason < b.Reason
		}
		if a.Target.Kind != b.Target.Kind {
			return a.Target.Kind < b.Target.Kind
		}
		return a.Target.Index < b.Target.Index
	})
	return summaries
}
