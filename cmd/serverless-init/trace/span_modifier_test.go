// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package trace

import (
	"encoding/binary"
	"sync"
	"testing"
	"time"

	pb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/trace"
	"github.com/DataDog/datadog-agent/pkg/proto/pbgo/trace/idx"
	"github.com/DataDog/datadog-agent/pkg/trace/traceutil"
	"github.com/stretchr/testify/assert"
)

// idxTraceID builds a 128-bit trace ID byte slice with the given low 64 bits.
func idxTraceID(low uint64) []byte {
	id := make([]byte, 16)
	binary.BigEndian.PutUint64(id[8:], low)
	return id
}

// newIdxSpan builds an InternalSpan/InternalTraceChunk pair for a given trace/span/parent ID and name.
func newIdxSpan(traceIDLow, spanID, parentID uint64, name string) (*idx.InternalTraceChunk, *idx.InternalSpan) {
	strings := idx.NewStringTable()
	span := idx.NewInternalSpan(strings, &idx.Span{SpanID: spanID, ParentID: parentID})
	span.SetName(name)
	chunk := idx.NewInternalTraceChunk(strings, 0, "", nil, []*idx.InternalSpan{span}, false, idxTraceID(traceIDLow), 0)
	return chunk, span
}

func TestCloudRunJobsSpanModifier_PreservesHierarchy(t *testing.T) {
	// Create job span
	jobSpan := InitSpan("gcp.run.job", "gcp.run.job.task", "my-job", "serverless", time.Now().UnixNano(), map[string]string{})
	modifier := NewCloudRunJobsSpanModifier(jobSpan)

	// Create a hierarchy: root → child → grandchild
	rootSpan := InitSpan("user-service", "root.operation", "root-resource", "web", time.Now().UnixNano(), map[string]string{})
	rootSpan.ParentID = 0 // Explicit root span

	childSpan := InitSpan("user-service", "child.operation", "child-resource", "web", time.Now().UnixNano(), map[string]string{})
	childSpan.ParentID = rootSpan.SpanID

	grandchildSpan := InitSpan("user-service", "grandchild.operation", "grandchild-resource", "web", time.Now().UnixNano(), map[string]string{})
	grandchildSpan.ParentID = childSpan.SpanID

	// Modify spans (order matters: root first, then children)
	modifier.ModifySpan(nil, rootSpan)
	modifier.ModifySpan(nil, childSpan)
	modifier.ModifySpan(nil, grandchildSpan)

	// Verify: only root span reparented, children preserve their hierarchy
	assert.Equal(t, jobSpan.SpanID, rootSpan.ParentID, "Root span should be reparented under job span")
	assert.Equal(t, rootSpan.SpanID, childSpan.ParentID, "Child span should still point to root span")
	assert.Equal(t, childSpan.SpanID, grandchildSpan.ParentID, "Grandchild span should still point to child span")
}

func TestCloudRunJobsSpanModifier_AdoptsFirstTraceID(t *testing.T) {
	// Create job span with its own TraceID
	jobSpan := InitSpan("gcp.run.job", "gcp.run.job.task", "my-job", "serverless", time.Now().UnixNano(), map[string]string{})
	originalJobTraceID := jobSpan.TraceID

	modifier := NewCloudRunJobsSpanModifier(jobSpan)

	// Create user root span with different TraceID
	userSpan := InitSpan("user-service", "user.operation", "user-resource", "web", time.Now().UnixNano(), map[string]string{})
	userSpan.ParentID = 0

	// Verify trace IDs are different before modification
	assert.False(t, traceutil.SameTraceID(jobSpan, userSpan), "Test setup: job and user spans should have different TraceIDs")

	// Modify the user span
	modifier.ModifySpan(nil, userSpan)

	// Verify: job span adopts user's TraceID
	assert.True(t, traceutil.SameTraceID(jobSpan, userSpan), "Job span should adopt user's TraceID")
	assert.NotEqual(t, originalJobTraceID, jobSpan.TraceID, "Job span TraceID should change")
	assert.Equal(t, jobSpan.SpanID, userSpan.ParentID, "User span should be reparented under job span")
}

func TestCloudRunJobsSpanModifier_MultipleTraces(t *testing.T) {
	// Create job span
	jobSpan := InitSpan("gcp.run.job", "gcp.run.job.task", "my-job", "serverless", time.Now().UnixNano(), map[string]string{})
	modifier := NewCloudRunJobsSpanModifier(jobSpan)

	// Create first trace's root span
	firstSpan := InitSpan("service-a", "operation-a", "resource-a", "web", time.Now().UnixNano(), map[string]string{})
	firstSpan.ParentID = 0

	// Create second trace's root span (different TraceID)
	secondSpan := InitSpan("service-b", "operation-b", "resource-b", "web", time.Now().UnixNano(), map[string]string{})
	secondSpan.ParentID = 0

	// Ensure they all have different TraceIDs
	assert.False(t, traceutil.SameTraceID(firstSpan, secondSpan), "Test setup: first and second spans should have different TraceIDs")
	assert.False(t, traceutil.SameTraceID(jobSpan, firstSpan), "Test setup: job and first spans should have different TraceIDs")
	assert.False(t, traceutil.SameTraceID(jobSpan, secondSpan), "Test setup: job and second spans should have different TraceIDs")

	// Modify both spans
	modifier.ModifySpan(nil, firstSpan)
	modifier.ModifySpan(nil, secondSpan)

	// Verify: first trace adopted, second trace ignored
	assert.True(t, traceutil.SameTraceID(jobSpan, firstSpan), "Job span should adopt first trace's ID")
	assert.False(t, traceutil.SameTraceID(jobSpan, secondSpan), "Job span should NOT adopt second trace's ID")
	assert.Equal(t, jobSpan.SpanID, firstSpan.ParentID, "First span should be reparented")
	assert.Equal(t, uint64(0), secondSpan.ParentID, "Second span should NOT be reparented (different trace)")
}

func TestCloudRunJobsSpanModifier_NoUserTraces(t *testing.T) {
	// Create job span
	jobSpan := InitSpan("gcp.run.job", "gcp.run.job.task", "my-job", "serverless", time.Now().UnixNano(), map[string]string{})
	originalTraceID := jobSpan.TraceID
	_ = NewCloudRunJobsSpanModifier(jobSpan)

	// Don't send any user spans - just verify job span unchanged
	assert.Equal(t, originalTraceID, jobSpan.TraceID, "Job span should keep its own TraceID when no user traces seen")
}

func TestCloudRunJobsSpanModifier_ConcurrentAccess(t *testing.T) {
	// Create job span
	jobSpan := InitSpan("gcp.run.job", "gcp.run.job.task", "my-job", "serverless", time.Now().UnixNano(), map[string]string{})
	modifier := NewCloudRunJobsSpanModifier(jobSpan)

	// Create multiple root spans
	const numSpans = 100
	spans := make([]*pb.Span, numSpans)
	for i := 0; i < numSpans; i++ {
		spans[i] = InitSpan("user-service", "operation", "resource", "web", time.Now().UnixNano(), map[string]string{})
		spans[i].ParentID = 0
	}

	// Modify spans concurrently
	var wg sync.WaitGroup
	for i := 0; i < numSpans; i++ {
		wg.Add(1)
		go func(span *pb.Span) {
			defer wg.Done()
			modifier.ModifySpan(nil, span)
		}(spans[i])
	}
	wg.Wait()

	// Verify: only one TraceID was adopted, and all matching spans were reparented
	reparentedCount := 0
	for _, span := range spans {
		if traceutil.SameTraceID(jobSpan, span) {
			assert.Equal(t, jobSpan.SpanID, span.ParentID, "Span with adopted TraceID should be reparented")
			reparentedCount++
		} else {
			assert.Equal(t, uint64(0), span.ParentID, "Span with different TraceID should not be reparented")
		}
	}
	assert.Greater(t, reparentedCount, 0, "At least one span should have been reparented")
}

func TestCloudRunJobsSpanModifier_ChildBeforeRoot(t *testing.T) {
	// Create job span
	jobSpan := InitSpan("gcp.run.job", "gcp.run.job.task", "my-job", "serverless", time.Now().UnixNano(), map[string]string{})
	modifier := NewCloudRunJobsSpanModifier(jobSpan)

	// Create root span first (to get its TraceID and SpanID)
	rootSpan := InitSpan("user-service", "root.operation", "root-resource", "web", time.Now().UnixNano(), map[string]string{})
	rootSpan.ParentID = 0

	// Create child span with SAME TraceID as root (realistic scenario)
	childSpan := InitSpan("user-service", "child.operation", "child-resource", "web", time.Now().UnixNano(), map[string]string{})
	traceutil.CopyTraceID(childSpan, rootSpan) // Same trace
	childSpan.ParentID = rootSpan.SpanID

	// Verify trace IDs are different before modification
	assert.False(t, traceutil.SameTraceID(jobSpan, rootSpan), "Test setup: job and root spans should have different TraceIDs")

	// Modify in REVERSE order: child arrives before root
	// With new behavior: child's TraceID is adopted, then root (with same TraceID) is reparented
	modifier.ModifySpan(nil, childSpan)
	modifier.ModifySpan(nil, rootSpan)

	// Verify: child not modified (has ParentID != 0), root reparented
	assert.Equal(t, rootSpan.SpanID, childSpan.ParentID, "Child span should still point to root span")
	assert.Equal(t, jobSpan.SpanID, rootSpan.ParentID, "Root span should be reparented under job span")
	assert.True(t, traceutil.SameTraceID(jobSpan, rootSpan), "Job span should have adopted the trace ID")
}

func TestCloudRunJobsSpanModifier_TracePropagation(t *testing.T) {
	// Test trace propagation scenario: all spans have non-zero ParentIDs
	// This happens when trace context is propagated into the Cloud Run Job
	jobSpan := InitSpan("gcp.run.job", "gcp.run.job.task", "my-job", "serverless", time.Now().UnixNano(), map[string]string{})
	originalJobTraceID := jobSpan.TraceID
	modifier := NewCloudRunJobsSpanModifier(jobSpan)

	// Simulate propagated trace - all spans have ParentID != 0
	// (they're children of spans from the calling service)
	propagatedTraceID := uint64(0xABCD1234ABCD1234)
	externalParentID := uint64(0x9999888877776666)

	span1 := InitSpan("user-service", "operation-1", "resource-1", "web", time.Now().UnixNano(), map[string]string{})
	span1.TraceID = propagatedTraceID
	span1.ParentID = externalParentID // Non-zero - child of external span

	span2 := InitSpan("user-service", "operation-2", "resource-2", "web", time.Now().UnixNano(), map[string]string{})
	span2.TraceID = propagatedTraceID
	span2.ParentID = span1.SpanID // Child of span1

	// Verify trace IDs are different before modification
	assert.False(t, traceutil.SameTraceID(jobSpan, span1), "Test setup: job and propagated spans should have different TraceIDs")

	// Modify spans
	modifier.ModifySpan(nil, span1)
	modifier.ModifySpan(nil, span2)

	// Verify: TraceID is adopted from first span
	assert.True(t, traceutil.SameTraceID(jobSpan, span1), "Job span should adopt propagated TraceID")
	assert.NotEqual(t, originalJobTraceID, jobSpan.TraceID, "Job span TraceID should have changed")

	// Verify: No spans are reparented (none have ParentID == 0)
	assert.Equal(t, externalParentID, span1.ParentID, "Span1 should keep its original parent")
	assert.Equal(t, span1.SpanID, span2.ParentID, "Span2 should keep its original parent")

	// Note: In this scenario, the job span is "floating" (unparented) within the trace.
	// This is the expected trade-off for supporting trace propagation.
}

func TestCloudRunJobsSpanModifier_JobSpanNeverModified(t *testing.T) {
	// Create job span
	jobSpan := InitSpan("gcp.run.job", "gcp.run.job.task", "my-job", "serverless", time.Now().UnixNano(), map[string]string{})
	originalTraceID := jobSpan.TraceID
	originalSpanID := jobSpan.SpanID
	originalParentID := jobSpan.ParentID

	modifier := NewCloudRunJobsSpanModifier(jobSpan)

	// Try to modify the job span itself
	modifier.ModifySpan(nil, jobSpan)

	// Verify: job span's ParentID and SpanID unchanged
	assert.Equal(t, originalSpanID, jobSpan.SpanID, "Job span's SpanID should not change")
	assert.Equal(t, originalParentID, jobSpan.ParentID, "Job span's ParentID should not change")
	// Note: TraceID can change when adopting, but only when processing USER spans, not the job span itself
	assert.Equal(t, originalTraceID, jobSpan.TraceID, "Job span's TraceID should not change when processing itself")
}

func TestCloudRunJobsSpanModifier_128BitTraceID(t *testing.T) {
	// Create job span
	jobSpan := InitSpan("gcp.run.job", "gcp.run.job.task", "my-job", "serverless", time.Now().UnixNano(), map[string]string{})
	modifier := NewCloudRunJobsSpanModifier(jobSpan)

	// Create a root span with a 128-bit trace ID (simulating a tracer that uses 128-bit IDs)
	rootSpan := InitSpan("user-service", "root.operation", "root-resource", "web", time.Now().UnixNano(), map[string]string{})
	rootSpan.ParentID = 0
	traceutil.SetTraceIDHigh(rootSpan, "6958127700000000")

	// Verify trace IDs are different before modification
	assert.False(t, traceutil.SameTraceID(jobSpan, rootSpan), "Test setup: job and root spans should have different TraceIDs")

	// Modify the root span
	modifier.ModifySpan(nil, rootSpan)

	// Verify: job span adopted both low and high 64 bits
	assert.True(t, traceutil.SameTraceID(jobSpan, rootSpan), "Job span should adopt full 128-bit TraceID")
	assert.Equal(t, jobSpan.SpanID, rootSpan.ParentID, "Root span should be reparented under job span")
}

func TestCloudRunJobsSpanModifier_128BitTraceID_NoHighBits(t *testing.T) {
	// Create job span
	jobSpan := InitSpan("gcp.run.job", "gcp.run.job.task", "my-job", "serverless", time.Now().UnixNano(), map[string]string{})
	modifier := NewCloudRunJobsSpanModifier(jobSpan)

	// Create a root span WITHOUT high bits (64-bit trace ID only)
	rootSpan := InitSpan("user-service", "root.operation", "root-resource", "web", time.Now().UnixNano(), map[string]string{})
	rootSpan.ParentID = 0
	// No _dd.p.tid tag

	// Verify trace IDs are different before modification
	assert.False(t, traceutil.SameTraceID(jobSpan, rootSpan), "Test setup: job and root spans should have different TraceIDs")

	// Modify the root span
	modifier.ModifySpan(nil, rootSpan)

	// Verify: job span adopted the 64-bit trace ID
	assert.True(t, traceutil.SameTraceID(jobSpan, rootSpan), "Job span should adopt TraceID")
	assert.Equal(t, jobSpan.SpanID, rootSpan.ParentID, "Root span should be reparented under job span")
}

func TestCloudRunJobsSpanModifier_MixedTraceIDBitWidths_128BitFirst(t *testing.T) {
	// Test backward compatibility: spans from the same trace may have different
	// bit widths (some with _dd.p.tid, some without). Per Datadog documentation,
	// these should be treated as matching if the low 64 bits match.
	// https://docs.datadoghq.com/tracing/guide/span_and_trace_id_format/

	jobSpan := InitSpan("gcp.run.job", "gcp.run.job.task", "my-job", "serverless", time.Now().UnixNano(), map[string]string{})
	modifier := NewCloudRunJobsSpanModifier(jobSpan)

	// First span arrives with 128-bit trace ID (has high bits)
	rootSpan := InitSpan("user-service", "root.operation", "root-resource", "web", time.Now().UnixNano(), map[string]string{})
	rootSpan.ParentID = 0
	traceutil.SetTraceIDHigh(rootSpan, "6958127700000000")

	// Second span from same trace arrives with only 64-bit trace ID (no high bits)
	// This can happen when mixing tracers with different 128-bit support
	childSpan := InitSpan("user-service", "child.operation", "child-resource", "web", time.Now().UnixNano(), map[string]string{})
	childSpan.TraceID = rootSpan.TraceID // Same low 64 bits
	childSpan.ParentID = rootSpan.SpanID
	// No high bits - simulates a tracer that doesn't support 128-bit IDs

	// Modify both spans
	modifier.ModifySpan(nil, rootSpan)
	modifier.ModifySpan(nil, childSpan)

	// Verify: job span adopted the full 128-bit trace ID from root
	assert.True(t, traceutil.SameTraceID(jobSpan, rootSpan), "Job span should match root span")

	// Verify: child span (64-bit only) is still recognized as same trace
	// because SameTraceID only compares low 64 bits when one span lacks high bits
	assert.True(t, traceutil.SameTraceID(jobSpan, childSpan), "Job span should match child span despite missing high bits")

	// Verify hierarchy preserved
	assert.Equal(t, jobSpan.SpanID, rootSpan.ParentID, "Root span should be reparented under job span")
	assert.Equal(t, rootSpan.SpanID, childSpan.ParentID, "Child span should keep its original parent")
}

func TestCloudRunJobsSpanModifier_MixedTraceIDBitWidths_64BitFirst(t *testing.T) {
	// Test the reverse case: 64-bit trace ID span arrives before 128-bit span.
	// The job span adopts the 64-bit ID first, then a 128-bit span from the
	// same trace arrives. The job span should be upgraded to 128-bit.
	// https://docs.datadoghq.com/tracing/guide/span_and_trace_id_format/

	jobSpan := InitSpan("gcp.run.job", "gcp.run.job.task", "my-job", "serverless", time.Now().UnixNano(), map[string]string{})
	modifier := NewCloudRunJobsSpanModifier(jobSpan)

	// First span arrives with only 64-bit trace ID (no high bits)
	rootSpan := InitSpan("user-service", "root.operation", "root-resource", "web", time.Now().UnixNano(), map[string]string{})
	rootSpan.ParentID = 0
	// No high bits

	// Second span from same trace arrives with 128-bit trace ID (has high bits)
	childSpan := InitSpan("user-service", "child.operation", "child-resource", "web", time.Now().UnixNano(), map[string]string{})
	childSpan.TraceID = rootSpan.TraceID // Same low 64 bits
	childSpan.ParentID = rootSpan.SpanID
	traceutil.SetTraceIDHigh(childSpan, "6958127700000000")

	// Modify both spans (64-bit first, then 128-bit)
	modifier.ModifySpan(nil, rootSpan)

	// After first span: job span should NOT have high bits yet
	assert.False(t, traceutil.HasTraceIDHigh(jobSpan), "Job span should not have high bits after 64-bit span")

	modifier.ModifySpan(nil, childSpan)

	// After second span: job span should be upgraded to 128-bit
	tidHigh, ok := traceutil.GetTraceIDHigh(jobSpan)
	assert.True(t, ok, "Job span should have high bits after upgrade")
	assert.Equal(t, "6958127700000000", tidHigh,
		"Job span should be upgraded to 128-bit when we see high bits later")

	// Verify: job span matches both spans
	assert.True(t, traceutil.SameTraceID(jobSpan, rootSpan), "Job span should match root span")
	assert.True(t, traceutil.SameTraceID(jobSpan, childSpan), "Job span should match child span")

	// Verify hierarchy preserved
	assert.Equal(t, jobSpan.SpanID, rootSpan.ParentID, "Root span should be reparented under job span")
	assert.Equal(t, rootSpan.SpanID, childSpan.ParentID, "Child span should keep its original parent")
}

func TestCloudRunJobsSpanModifier_NoUpgradeFromDifferentTrace(t *testing.T) {
	// Test that we don't accidentally upgrade the job span's trace ID with high bits
	// from a completely different trace.

	jobSpan := InitSpan("gcp.run.job", "gcp.run.job.task", "my-job", "serverless", time.Now().UnixNano(), map[string]string{})
	modifier := NewCloudRunJobsSpanModifier(jobSpan)

	// First span: 64-bit trace ID (trace A)
	traceASpan := InitSpan("user-service", "operation-a", "resource-a", "web", time.Now().UnixNano(), map[string]string{})
	traceASpan.ParentID = 0
	// No high bits

	// Second span: 128-bit trace ID from a DIFFERENT trace (trace B)
	traceBSpan := InitSpan("user-service", "operation-b", "resource-b", "web", time.Now().UnixNano(), map[string]string{})
	traceBSpan.ParentID = 0
	traceutil.SetTraceIDHigh(traceBSpan, "6958127700000000")

	// Ensure they have different low 64 bits
	assert.NotEqual(t, traceASpan.TraceID, traceBSpan.TraceID, "Test setup: traces should have different low 64 bits")

	// Modify both spans
	modifier.ModifySpan(nil, traceASpan)
	modifier.ModifySpan(nil, traceBSpan)

	// Verify: job span adopted trace A's ID and was NOT upgraded with trace B's high bits
	assert.Equal(t, traceASpan.TraceID, jobSpan.TraceID, "Job span should have trace A's low 64 bits")
	assert.False(t, traceutil.HasTraceIDHigh(jobSpan), "Job span should NOT have high bits from trace B")

	// Verify: only trace A span was reparented
	assert.Equal(t, jobSpan.SpanID, traceASpan.ParentID, "Trace A span should be reparented")
	assert.Equal(t, uint64(0), traceBSpan.ParentID, "Trace B span should NOT be reparented")
}

func TestCloudRunJobsSpanModifier_V1_PreservesHierarchy(t *testing.T) {
	jobSpan := InitSpan("gcp.run.job", "gcp.run.job.task", "my-job", "serverless", time.Now().UnixNano(), map[string]string{})
	modifier := NewCloudRunJobsSpanModifier(jobSpan)

	rootChunk, rootSpan := newIdxSpan(0xAAAA, 100, 0, "root.operation")
	_, childSpan := newIdxSpan(0xAAAA, 200, 100, "child.operation")

	modifier.ModifySpanV1(rootChunk, rootSpan)
	modifier.ModifySpanV1(rootChunk, childSpan)

	assert.Equal(t, jobSpan.SpanID, rootSpan.ParentID(), "Root span should be reparented under job span")
	assert.Equal(t, uint64(100), childSpan.ParentID(), "Child span should still point to root span")
}

func TestCloudRunJobsSpanModifier_V1_AdoptsFirstTraceID(t *testing.T) {
	jobSpan := InitSpan("gcp.run.job", "gcp.run.job.task", "my-job", "serverless", time.Now().UnixNano(), map[string]string{})
	originalJobTraceID := jobSpan.TraceID

	modifier := NewCloudRunJobsSpanModifier(jobSpan)

	chunk, userSpan := newIdxSpan(0xBEEF, 42, 0, "user.operation")

	modifier.ModifySpanV1(chunk, userSpan)

	assert.Equal(t, uint64(0xBEEF), jobSpan.TraceID, "Job span should adopt user's TraceID")
	assert.NotEqual(t, originalJobTraceID, jobSpan.TraceID, "Job span TraceID should change")
	assert.Equal(t, jobSpan.SpanID, userSpan.ParentID(), "User span should be reparented under job span")
}

func TestCloudRunJobsSpanModifier_V1_MultipleTraces(t *testing.T) {
	jobSpan := InitSpan("gcp.run.job", "gcp.run.job.task", "my-job", "serverless", time.Now().UnixNano(), map[string]string{})
	modifier := NewCloudRunJobsSpanModifier(jobSpan)

	firstChunk, firstSpan := newIdxSpan(0x1111, 1, 0, "operation-a")
	secondChunk, secondSpan := newIdxSpan(0x2222, 2, 0, "operation-b")

	modifier.ModifySpanV1(firstChunk, firstSpan)
	modifier.ModifySpanV1(secondChunk, secondSpan)

	assert.Equal(t, uint64(0x1111), jobSpan.TraceID, "Job span should adopt first trace's ID")
	assert.Equal(t, jobSpan.SpanID, firstSpan.ParentID(), "First span should be reparented")
	assert.Equal(t, uint64(0), secondSpan.ParentID(), "Second span should NOT be reparented (different trace)")
}

func TestCloudRunJobsSpanModifier_V1_JobSpanNeverModified(t *testing.T) {
	jobSpan := InitSpan("gcp.run.job", "gcp.run.job.task", "my-job", "serverless", time.Now().UnixNano(), map[string]string{})
	originalTraceID := jobSpan.TraceID
	originalSpanID := jobSpan.SpanID
	originalParentID := jobSpan.ParentID

	modifier := NewCloudRunJobsSpanModifier(jobSpan)

	chunk, jobSpanV1 := newIdxSpan(0x3333, jobSpan.SpanID, 0, "gcp.run.job.task")
	modifier.ModifySpanV1(chunk, jobSpanV1)

	assert.Equal(t, originalSpanID, jobSpan.SpanID, "Job span's SpanID should not change")
	assert.Equal(t, originalParentID, jobSpan.ParentID, "Job span's ParentID should not change")
	assert.Equal(t, originalTraceID, jobSpan.TraceID, "Job span's TraceID should not change when processing itself")
	assert.Equal(t, uint64(0), jobSpanV1.ParentID(), "Job span itself should not be reparented")
}

func TestCloudRunJobsSpanModifier_V1_NilChunk(t *testing.T) {
	jobSpan := InitSpan("gcp.run.job", "gcp.run.job.task", "my-job", "serverless", time.Now().UnixNano(), map[string]string{})
	modifier := NewCloudRunJobsSpanModifier(jobSpan)

	strings := idx.NewStringTable()
	span := idx.NewInternalSpan(strings, &idx.Span{SpanID: 1, ParentID: 0})
	span.SetName("user.operation")

	assert.NotPanics(t, func() { modifier.ModifySpanV1(nil, span) })
	assert.Equal(t, uint64(0), span.ParentID(), "Span should not be reparented when chunk is nil")
}

func TestCloudRunJobsSpanModifier_V1_128BitTraceID(t *testing.T) {
	jobSpan := InitSpan("gcp.run.job", "gcp.run.job.task", "my-job", "serverless", time.Now().UnixNano(), map[string]string{})
	modifier := NewCloudRunJobsSpanModifier(jobSpan)

	traceID := idxTraceID(0x1111)
	binary.BigEndian.PutUint64(traceID[:8], 0x6958127700000000)

	strings := idx.NewStringTable()
	rootSpan := idx.NewInternalSpan(strings, &idx.Span{SpanID: 55, ParentID: 0})
	rootSpan.SetName("root.operation")
	chunk := idx.NewInternalTraceChunk(strings, 0, "", nil, []*idx.InternalSpan{rootSpan}, false, traceID, 0)

	modifier.ModifySpanV1(chunk, rootSpan)

	tidHigh, ok := traceutil.GetTraceIDHigh(jobSpan)
	assert.True(t, ok, "Job span should adopt the high 64 bits")
	assert.Equal(t, "6958127700000000", tidHigh)
	assert.Equal(t, jobSpan.SpanID, rootSpan.ParentID(), "Root span should be reparented under job span")
}

func TestCloudRunJobsSpanModifier_UpdateJobSpan_ReturnsIndependentCopy(t *testing.T) {
	jobSpan := InitSpan("gcp.run.job", "gcp.run.job.task", "my-job", "", time.Now().UnixNano(), map[string]string{"origin": "cloudrunjobs"})
	jobSpan.Metrics = map[string]float64{"_dd.measured": 1}
	modifier := NewCloudRunJobsSpanModifier(jobSpan)

	submitted := modifier.UpdateJobSpan(func(s *pb.Span) {
		s.Duration = 42
		s.Error = 1
		s.Meta["exit_code"] = "3"
	})

	// The update is applied to the job span the modifier keeps using.
	assert.Equal(t, int64(42), jobSpan.Duration)
	assert.Equal(t, "3", jobSpan.Meta["exit_code"])

	// The returned span carries the update but shares no maps with the job span,
	// so the trace agent can normalize it while workers keep reading the job span.
	assert.NotSame(t, jobSpan, submitted)
	assert.Equal(t, int64(42), submitted.Duration)
	assert.Equal(t, int32(1), submitted.Error)
	assert.Equal(t, "3", submitted.Meta["exit_code"])
	assert.Equal(t, jobSpan.SpanID, submitted.SpanID)
	assert.Equal(t, jobSpan.TraceID, submitted.TraceID)

	submitted.Meta["added.by.agent"] = "x"
	submitted.Metrics["added.by.agent"] = 1
	assert.NotContains(t, jobSpan.Meta, "added.by.agent")
	assert.NotContains(t, jobSpan.Metrics, "added.by.agent")
}

func TestCloudRunJobsSpanModifier_UpdateJobSpan_NilJobSpan(t *testing.T) {
	modifier := NewCloudRunJobsSpanModifier(nil)
	called := false
	assert.Nil(t, modifier.UpdateJobSpan(func(*pb.Span) { called = true }))
	assert.False(t, called)
}

// Run with -race: the job span is read and upgraded by ModifySpan on the trace
// agent workers while the final update is applied.
func TestCloudRunJobsSpanModifier_UpdateJobSpan_ConcurrentWithModifySpan(t *testing.T) {
	jobSpan := InitSpan("gcp.run.job", "gcp.run.job.task", "my-job", "", time.Now().UnixNano(), map[string]string{})
	modifier := NewCloudRunJobsSpanModifier(jobSpan)

	// Adopt a trace ID up front so the workers below only need to read it.
	first := InitSpan("user-service", "operation", "resource", "web", time.Now().UnixNano(), map[string]string{})
	modifier.ModifySpan(nil, first)
	traceID := first.TraceID

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				span := InitSpan("user-service", "operation", "resource", "web", time.Now().UnixNano(), map[string]string{})
				span.TraceID = traceID
				traceutil.SetTraceIDHigh(span, "0123456789abcdef")
				modifier.ModifySpan(nil, span)
			}
		}()
	}

	for j := 0; j < 200; j++ {
		submitted := modifier.UpdateJobSpan(func(s *pb.Span) { s.Meta["exit_code"] = "1" })
		submitted.Meta["added.by.agent"] = "x"
	}
	wg.Wait()
}
