// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package trace

import (
	"fmt"
	"maps"
	"sync"

	pb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/trace"
	"github.com/DataDog/datadog-agent/pkg/proto/pbgo/trace/idx"
	"github.com/DataDog/datadog-agent/pkg/trace/agent"
	"github.com/DataDog/datadog-agent/pkg/trace/traceutil"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// SpanModifierSetter is an interface for setting span modifiers
type SpanModifierSetter interface {
	SetSpanModifier(agent.SpanModifierWithV1)
}

// CloudRunJobsSpanModifier reparents user spans under the Cloud Run Job span.
//
// This modifier adopts the TraceID from the first span seen (regardless of ParentID)
// and only reparents root spans (ParentID=0). Child spans are left unmodified to
// preserve the original span hierarchy.
//
// In trace propagation scenarios where all spans have non-zero ParentIDs, the job span
// will be "floating" (unparented) within the trace. This is an acceptable trade-off
// as all spans will still share the same TraceID for log-trace correlation.
type CloudRunJobsSpanModifier struct {
	mu      sync.Mutex // Protects adopted
	adopted bool       // Whether we've adopted a TraceID (stored in jobSpan)
	jobSpan *pb.Span   // Reference to job span (holds adopted TraceID)
}

// NewCloudRunJobsSpanModifier creates a new span modifier for Cloud Run Jobs
func NewCloudRunJobsSpanModifier(jobSpan *pb.Span) *CloudRunJobsSpanModifier {
	return &CloudRunJobsSpanModifier{
		jobSpan: jobSpan,
	}
}

// UpdateJobSpan applies update to the job span while holding the modifier lock
// and returns a copy of the result that is safe to hand to the trace agent.
//
// The job span is shared with ModifySpan, which reads and upgrades its meta from
// the trace agent workers. Mutating it from another goroutine, or letting the
// trace agent normalize it in place, races with those workers and can crash the
// process with a concurrent map access. The returned span owns its own Meta and
// Metrics maps, so the agent can change it freely.
func (m *CloudRunJobsSpanModifier) UpdateJobSpan(update func(*pb.Span)) *pb.Span {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.jobSpan == nil {
		return nil
	}
	if update != nil {
		update(m.jobSpan)
	}
	snapshot := m.jobSpan.ShallowCopy()
	snapshot.Meta = maps.Clone(m.jobSpan.Meta)
	snapshot.Metrics = maps.Clone(m.jobSpan.Metrics)
	return snapshot
}

// ModifySpan reparents user spans under the Cloud Run Job span
func (m *CloudRunJobsSpanModifier) ModifySpan(_ *pb.TraceChunk, span *pb.Span) {
	// Skip job span itself
	if span.Name == "gcp.run.job.task" {
		return
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	// Adopt TraceID from first span seen (regardless of whether it's a root span)
	if !m.adopted {
		m.adopted = true
		if m.jobSpan != nil {
			traceutil.CopyTraceID(m.jobSpan, span)
		}
	}

	// Check full 128-bit trace ID match (low 64 bits + high 64 bits in _dd.p.tid)
	if !traceutil.SameTraceID(m.jobSpan, span) {
		log.Debugf("Cloud Run Job: span has different TraceID (span=%s)", span.Name)
		return
	}

	// Upgrade job span to 128-bit trace ID if we see high bits we didn't have before.
	// This handles the case where a 64-bit span arrives first, then a 128-bit span
	// from the same trace arrives later with _dd.p.tid.
	traceutil.UpgradeTraceID(m.jobSpan, span)

	// Only reparent root spans (ParentID == 0) that match adopted trace
	if span.ParentID == 0 {
		span.ParentID = m.jobSpan.SpanID
	}
}

// ModifySpanV1 is the V1 (idx) equivalent of ModifySpan.
func (m *CloudRunJobsSpanModifier) ModifySpanV1(chunk *idx.InternalTraceChunk, span *idx.InternalSpan) {
	// Skip job span itself
	if span.Name() == "gcp.run.job.task" {
		return
	}
	if chunk == nil {
		return
	}

	traceIDLow := chunk.LegacyTraceID()
	traceIDHigh := chunk.TraceIDHigh()

	m.mu.Lock()
	defer m.mu.Unlock()

	if m.jobSpan == nil {
		return
	}

	// Adopt TraceID from first span seen (regardless of whether it's a root span)
	if !m.adopted {
		m.adopted = true
		m.jobSpan.TraceID = traceIDLow
		if traceIDHigh != 0 {
			traceutil.SetTraceIDHigh(m.jobSpan, fmt.Sprintf("%016x", traceIDHigh))
		}
	}

	// Check full 128-bit trace ID match (low 64 bits + high 64 bits)
	if m.jobSpan.TraceID != traceIDLow {
		log.Debugf("Cloud Run Job: span has different TraceID (span=%s)", span.Name())
		return
	}
	if jobHigh, ok := traceutil.GetTraceIDHigh(m.jobSpan); ok && traceIDHigh != 0 {
		if jobHigh != fmt.Sprintf("%016x", traceIDHigh) {
			log.Debugf("Cloud Run Job: span has different TraceID (span=%s)", span.Name())
			return
		}
	}

	// Upgrade job span to 128-bit trace ID if we see high bits we didn't have before.
	if !traceutil.HasTraceIDHigh(m.jobSpan) && traceIDHigh != 0 {
		traceutil.SetTraceIDHigh(m.jobSpan, fmt.Sprintf("%016x", traceIDHigh))
	}

	// Only reparent root spans (ParentID == 0) that match adopted trace
	if span.ParentID() == 0 {
		span.SetParentID(m.jobSpan.SpanID)
	}
}
