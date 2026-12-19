// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package cloudservice

import (
	"errors"
	"fmt"
	"os/exec"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/fx"

	demultiplexer "github.com/DataDog/datadog-agent/comp/aggregator/demultiplexer/def"
	demultiplexerimpl "github.com/DataDog/datadog-agent/comp/aggregator/demultiplexer/impl"
	"github.com/DataDog/datadog-agent/comp/core/hostname/hostnameimpl"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	serverlessdef "github.com/DataDog/datadog-agent/comp/metadata/serverlessinit/def"
	logscompression "github.com/DataDog/datadog-agent/comp/serializer/logscompression/fx-mock"
	metricscompression "github.com/DataDog/datadog-agent/comp/serializer/metricscompression/fx-mock"
	pb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/trace"
	serverlessMetrics "github.com/DataDog/datadog-agent/pkg/serverless/metrics"
	"github.com/DataDog/datadog-agent/pkg/trace/agent"
	"github.com/DataDog/datadog-agent/pkg/trace/api"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
)

// mockTraceProcessor is a mock implementation of the TraceAgent interface for testing
type mockTraceProcessor struct {
	processCalled bool
	lastPayload   *api.Payload
}

func (m *mockTraceProcessor) Process(p *api.Payload) {
	m.processCalled = true
	m.lastPayload = p
}

func (m *mockTraceProcessor) Flush() {
	// no-op for tests
}

func (m *mockTraceProcessor) Stop() {
	// no-op for tests
}

func skipOnWindows(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("Cloud Run Jobs are not supported on Windows")
	}
}

func TestGetCloudRunJobsTagsWithEnvironmentVariables(t *testing.T) {
	skipOnWindows(t)
	service := &CloudRunJobs{}

	metadataHelperFunc = func(*GCPConfig, CloudRunType) map[string]string {
		return map[string]string{
			"container_id": "test_container",
			"location":     "test_region",
			"project_id":   "test_project",
		}
	}

	t.Setenv("CLOUD_RUN_JOB", "test_job")
	t.Setenv("CLOUD_RUN_EXECUTION", "test_execution")
	t.Setenv("CLOUD_RUN_TASK_INDEX", "0")
	t.Setenv("CLOUD_RUN_TASK_ATTEMPT", "1")
	t.Setenv("CLOUD_RUN_TASK_COUNT", "5")

	tags := service.GetTags()

	assert.Equal(t, map[string]string{
		"container_id":        "test_container",
		"location":            "test_region",
		"origin":              "cloudrunjobs",
		"_dd.origin":          "cloudrunjobs",
		"project_id":          "test_project",
		"job_name":            "test_job",
		"gcrj.job_name":       "test_job",
		"gcrj.execution_name": "test_execution",
		"gcrj.task_index":     "0",
		"gcrj.task_attempt":   "1",
		"gcrj.task_count":     "5",
		"gcrj.resource_name":  "projects/test_project/locations/test_region/jobs/test_job",
	}, tags)
}

// TestCloudRunJobsGetMetadataMissingExecution pins that a missing
// CLOUD_RUN_EXECUTION must not degrade the resource_id to the job ID.
func TestCloudRunJobsGetMetadataMissingExecution(t *testing.T) {
	skipOnWindows(t)
	service := &CloudRunJobs{}

	saved := metadataHelperFunc
	t.Cleanup(func() { metadataHelperFunc = saved })
	metadataHelperFunc = func(*GCPConfig, CloudRunType) map[string]string {
		return map[string]string{
			"location":   "test_region",
			"project_id": "test_project",
		}
	}

	t.Setenv("CLOUD_RUN_JOB", "test_job")
	t.Setenv("CLOUD_RUN_EXECUTION", "")

	service.GetTags()
	metadata := service.GetMetadata()

	assert.Empty(t, metadata.ResourceID)
	assert.Equal(t, "//run.googleapis.com/projects/test_project/locations/test_region/jobs/test_job", metadata.ParentResourceID)
}

func TestCloudRunJobsMetadataSharesTagLookup(t *testing.T) {
	for _, available := range []bool{false, true} {
		t.Run(fmt.Sprintf("metadata=%t", available), func(t *testing.T) {
			t.Setenv(cloudRunJobNameEnvVar, "job")
			t.Setenv(cloudRunExecutionEnvVar, "execution")
			t.Setenv(cloudRunTaskIndexEnvVar, "1")
			t.Setenv(cloudRunTaskAttemptEnvVar, "2")
			t.Setenv(cloudRunTaskCountEnvVar, "3")
			service := &CloudRunJobs{}
			gcpMetadata := map[string]string{projectID: "", location: "", containerID: ""}
			wantMetadata := serverlessdef.CloudServiceMetadata{WorkloadType: workloadTypeCloudRunJob, ResourceName: "job"}
			if available {
				gcpMetadata = map[string]string{projectID: "project", location: "region", containerID: "instance"}
				wantMetadata.ResourceID = "//run.googleapis.com/projects/project/locations/region/executions/execution"
				wantMetadata.ParentResourceID = "//run.googleapis.com/projects/project/locations/region/jobs/job"
				wantMetadata.Region = "region"
				wantMetadata.GCPProjectID = "project"
			}
			saved := metadataHelperFunc
			t.Cleanup(func() { metadataHelperFunc = saved })
			calls := 0
			metadataHelperFunc = func(_ *GCPConfig, kind CloudRunType) map[string]string {
				calls++
				assert.Equal(t, CloudRunJob, kind)
				return gcpMetadata
			}

			assert.Empty(t, service.GetMetadata().ResourceID, "metadata before GetTags has no GCP values")
			assert.Zero(t, calls, "GetMetadata must not fetch GCP metadata")

			first := service.GetTags()
			first[projectID] = "mutated-by-caller"
			second := service.GetTags()
			assert.Equal(t, gcpMetadata[projectID], second[projectID])
			assert.NotContains(t, gcpMetadata, "origin", "tag enrichment must not mutate cached metadata")
			assert.Equal(t, CloudRunJobsOrigin, second["origin"])
			assert.Equal(t, "job", second[cloudRunJobTagPrefix+jobNameTag])
			assert.Equal(t, "execution", second[cloudRunJobTagPrefix+executionNameTag])
			assert.Equal(t, "1", second[cloudRunJobTagPrefix+taskIndexTag])
			assert.Equal(t, "2", second[cloudRunJobTagPrefix+taskAttemptTag])
			assert.Equal(t, "3", second[cloudRunJobTagPrefix+taskCountTag])
			if available {
				assert.Equal(t, "projects/project/locations/region/jobs/job", second[cloudRunJobTagPrefix+resourceNameTag])
			} else {
				assert.NotContains(t, second, cloudRunJobTagPrefix+resourceNameTag)
				assert.Equal(t, "unknown", service.GetEnhancedMetricTags(second).Base[projectID])
			}
			assert.Equal(t, wantMetadata, service.GetMetadata())
			assert.True(t, service.CanCollectMetadata())
			assert.Equal(t, 1, calls, "metadata and telemetry share the cached lookup, including failures")
		})
	}
}

func TestCloudRunJobsGetEnhancedMetricTags(t *testing.T) {
	skipOnWindows(t)
	service := &CloudRunJobs{}
	tags := map[string]string{
		"job_name":     "test-job",
		"location":     "us-central1",
		"origin":       "cloudrunjobs",
		"project_id":   "test-project",
		"container_id": "abc123",
	}
	result := service.GetEnhancedMetricTags(tags)

	assert.Equal(t, map[string]string{
		"job_name":   "test-job",
		"location":   "us-central1",
		"origin":     "cloudrunjobs",
		"project_id": "test-project",
	}, result.Base)

	assert.Equal(t, map[string]string{
		"job_name":   "test-job",
		"location":   "us-central1",
		"origin":     "cloudrunjobs",
		"project_id": "test-project",
		"instance":   "abc123",
	}, result.Usage)
}

func TestCloudRunJobsGetUsageMetricSuffix(t *testing.T) {
	skipOnWindows(t)
	service := &CloudRunJobs{}
	assert.Equal(t, "instance", service.GetUsageMetricSuffix())
}

func TestCloudRunJobsGetOrigin(t *testing.T) {
	skipOnWindows(t)
	service := &CloudRunJobs{}
	assert.Equal(t, "cloudrunjobs", service.GetOrigin())
}

func TestCloudRunJobsInit(t *testing.T) {
	skipOnWindows(t)
	service := &CloudRunJobs{}
	assert.NoError(t, service.Init(nil))
}

func TestIsCloudRunJob(t *testing.T) {
	skipOnWindows(t)
	// Test when environment variable is set
	t.Setenv("CLOUD_RUN_JOB", "test-job")
	assert.True(t, isCloudRunJob())
}

func TestIsCloudRunJobWhenNotSet(t *testing.T) {
	skipOnWindows(t)
	// This test runs in a clean environment where CLOUD_RUN_JOB is not set
	assert.False(t, isCloudRunJob())
}

func TestCloudRunJobsShutdownAddsExitCodeTag(t *testing.T) {
	skipOnWindows(t)
	demux := createDemultiplexer(t)
	agent := &serverlessMetrics.ServerlessMetricAgent{Demux: demux}

	jobs := &CloudRunJobs{startTime: time.Now().Add(-time.Second)}
	shutdownMetricName := "gcp.run.job.enhanced.task.ended"

	cmd := exec.Command("bash", "-c", "exit 1")
	err := cmd.Run()
	require.Error(t, err)
	jobs.Shutdown(agent, true, err)

	generatedMetrics, timedMetrics := demux.WaitForSamples(100 * time.Millisecond)
	assert.Empty(t, timedMetrics)
	assert.Len(t, generatedMetrics, 2)

	foundShutdown := false
	for _, sample := range generatedMetrics {
		if sample.Name == shutdownMetricName {
			require.Contains(t, sample.Tags, "succeeded:false")
			foundShutdown = true
		}
	}
	assert.True(t, foundShutdown, "shutdown metric not emitted")
}

func TestCloudRunJobsShutdownExitCodeZeroOnSuccess(t *testing.T) {
	skipOnWindows(t)
	demux := createDemultiplexer(t)
	agent := &serverlessMetrics.ServerlessMetricAgent{Demux: demux}

	jobs := &CloudRunJobs{startTime: time.Now().Add(-time.Second)}
	shutdownMetricName := "gcp.run.job.enhanced.task.ended"

	jobs.Shutdown(agent, true, nil)

	generatedMetrics, _ := demux.WaitForSamples(100 * time.Millisecond)

	foundShutdown := false
	for _, sample := range generatedMetrics {
		if sample.Name == shutdownMetricName {
			require.Contains(t, sample.Tags, "succeeded:true")
			foundShutdown = true
		}
	}
	assert.True(t, foundShutdown, "shutdown metric not emitted")
}

func TestCloudRunJobsSpanCreation(t *testing.T) {
	skipOnWindows(t)
	t.Setenv("CLOUD_RUN_JOB", "my-test-job")

	// spanTags simulates the combined tags passed from main.go
	spanTags := map[string]string{
		"project_id": "test-project",
		"location":   "us-central1",
		"job_name":   "my-test-job",
		"origin":     "cloudrunjobs",
		"_dd.origin": "cloudrunjobs",
	}

	jobs := &CloudRunJobs{}
	jobs.Init(&TracingContext{SpanTags: spanTags})

	// Verify span was created
	assert.NotNil(t, jobs.jobSpan)
	if jobs.jobSpan != nil {
		// Service should fallback to job name since DD_SERVICE is not in tags
		assert.Equal(t, "my-test-job", jobs.jobSpan.Service)
		assert.Equal(t, "gcp.run.job.task", jobs.jobSpan.Name)
		assert.Equal(t, "my-test-job", jobs.jobSpan.Resource)
		assert.NotZero(t, jobs.jobSpan.TraceID)
		assert.NotZero(t, jobs.jobSpan.SpanID)
		assert.Equal(t, uint64(0), jobs.jobSpan.ParentID)
		assert.NotNil(t, jobs.jobSpan.Meta)
		assert.Equal(t, "cloudrunjobs", jobs.jobSpan.Meta["origin"])
		// Verify _dd.measured=1 is set for stats computation
		assert.Equal(t, float64(1), jobs.jobSpan.Metrics["_dd.measured"])
	}
}

func TestCloudRunJobsSpanServiceNameFallbackToJobName(t *testing.T) {
	skipOnWindows(t)
	t.Setenv("CLOUD_RUN_JOB", "my-job-name")

	// spanTags without "service" tag - should fallback to job name
	spanTags := map[string]string{
		"project_id": "test-project",
		"location":   "us-central1",
		"job_name":   "my-job-name",
		"origin":     "cloudrunjobs",
	}

	jobs := &CloudRunJobs{}
	jobs.Init(&TracingContext{SpanTags: spanTags})

	// Verify span falls back to job name for service name
	require.NotNil(t, jobs.jobSpan)
	assert.Equal(t, "my-job-name", jobs.jobSpan.Service)
	assert.Equal(t, "my-job-name", jobs.jobSpan.Resource)
}

func TestCloudRunJobsSpanServiceNameFromDDService(t *testing.T) {
	skipOnWindows(t)
	// spanTags with "service" tag set (from DD_SERVICE env var)
	spanTags := map[string]string{
		"project_id": "test-project",
		"location":   "us-central1",
		"job_name":   "my-job-name",
		"service":    "my-custom-service", // Set via DD_SERVICE in main.go
		"origin":     "cloudrunjobs",
	}

	jobs := &CloudRunJobs{}
	jobs.Init(&TracingContext{SpanTags: spanTags})

	// Verify span uses the DD_SERVICE value
	require.NotNil(t, jobs.jobSpan)
	assert.Equal(t, "my-custom-service", jobs.jobSpan.Service)
	// Resource should still use the job name
	assert.Equal(t, "my-job-name", jobs.jobSpan.Resource)
}

func TestCloudRunJobsSpanServiceNameFallbackToDefault(t *testing.T) {
	skipOnWindows(t)
	// spanTags without "service" tag and without "job_name" - should fallback to default
	spanTags := map[string]string{
		"project_id": "test-project",
		"location":   "us-central1",
		"origin":     "cloudrunjobs",
		// No "service" tag, no "job_name" tag
	}

	jobs := &CloudRunJobs{}
	jobs.Init(&TracingContext{SpanTags: spanTags})

	// Verify span falls back to default "gcp.run.job"
	require.NotNil(t, jobs.jobSpan)
	assert.Equal(t, "gcp.run.job", jobs.jobSpan.Service)
	assert.Equal(t, "gcp.run.job", jobs.jobSpan.Resource)
}

func TestCloudRunJobsCompleteAndSubmitJobSpanWithError(t *testing.T) {
	skipOnWindows(t)
	t.Setenv("CLOUD_RUN_JOB", "test-job")

	spanTags := map[string]string{
		"project_id": "test-project",
		"location":   "us-central1",
		"job_name":   "test-job",
		"origin":     "cloudrunjobs",
	}

	mockAgent := &mockTraceProcessor{}
	jobs := &CloudRunJobs{}
	jobs.Init(&TracingContext{TraceAgent: mockAgent, SpanTags: spanTags})

	// Simulate an error
	testErr := errors.New("task failed")
	jobs.Shutdown(nil, true, testErr)

	// Verify the span was submitted
	assert.True(t, mockAgent.processCalled)
	assert.NotNil(t, mockAgent.lastPayload)

	// Verify span has error information
	require.NotNil(t, jobs.jobSpan)
	assert.Equal(t, int32(1), jobs.jobSpan.Error)
	assert.Equal(t, "task failed", jobs.jobSpan.Meta["error.msg"])
	assert.Equal(t, "1", jobs.jobSpan.Meta["exit_code"])
	assert.NotZero(t, jobs.jobSpan.Duration)
}

func TestCloudRunJobsCompleteAndSubmitJobSpanSuccess(t *testing.T) {
	skipOnWindows(t)
	t.Setenv("CLOUD_RUN_JOB", "success-job")

	spanTags := map[string]string{
		"project_id": "test-project",
		"location":   "us-central1",
		"job_name":   "success-job",
		"origin":     "cloudrunjobs",
	}

	mockAgent := &mockTraceProcessor{}
	jobs := &CloudRunJobs{}
	jobs.Init(&TracingContext{TraceAgent: mockAgent, SpanTags: spanTags})

	// Simulate success (no error)
	jobs.Shutdown(nil, true, nil)

	// Verify the span was submitted
	assert.True(t, mockAgent.processCalled)
	assert.NotNil(t, mockAgent.lastPayload)

	// Verify span has no error
	require.NotNil(t, jobs.jobSpan)
	assert.Equal(t, int32(0), jobs.jobSpan.Error)
	assert.NotContains(t, jobs.jobSpan.Meta, "error.msg")
	assert.NotZero(t, jobs.jobSpan.Duration)
}

func TestCloudRunJobsCompleteAndSubmitJobSpanWithNilSpan(t *testing.T) {
	skipOnWindows(t)
	mockAgent := &mockTraceProcessor{}
	jobs := &CloudRunJobs{}
	// Don't call Init, so jobSpan remains nil

	// Should not panic
	jobs.Shutdown(nil, true, nil)

	// Should not submit anything
	assert.False(t, mockAgent.processCalled)
}

// convertingAgent behaves like the trace agent on the V1 path: it converts the
// submitted payload, which reads every map on the submitted span.
type convertingAgent struct {
	mockTraceProcessor
	modifier agent.SpanModifierWithV1
}

func (a *convertingAgent) SetSpanModifier(m agent.SpanModifierWithV1) { a.modifier = m }

func (a *convertingAgent) Process(p *api.Payload) {
	api.ConvertToIdx(p.TracerPayload, "")
	a.mockTraceProcessor.Process(p)
}

// Run with -race: V1 spans are reparented through ModifySpanV1 on other
// goroutines while Shutdown finalizes the job span and the agent converts the
// submitted copy.
func TestCloudRunJobsShutdownWhileV1SpansAreModified(t *testing.T) {
	skipOnWindows(t)
	t.Setenv("CLOUD_RUN_JOB", "race-job-v1")

	mockAgent := &convertingAgent{}
	jobs := &CloudRunJobs{}
	jobs.Init(&TracingContext{TraceAgent: mockAgent, SpanTags: map[string]string{"job_name": "race-job-v1"}})
	require.NotNil(t, mockAgent.modifier)
	modifier := mockAgent.modifier

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				legacy := &pb.TracerPayload{Chunks: []*pb.TraceChunk{{Spans: []*pb.Span{{
					Name:    "user.operation",
					TraceID: 1,
					SpanID:  uint64(j + 1),
					Meta:    map[string]string{"_dd.p.tid": "0000000000000001"},
				}}}}}
				chunk := api.ConvertToIdx(legacy, "").Chunks[0]
				modifier.ModifySpanV1(chunk, chunk.Spans[0])
			}
		}()
	}

	jobs.Shutdown(nil, true, errors.New("task failed"))
	wg.Wait()

	require.NotNil(t, mockAgent.lastPayload)
	submitted := mockAgent.lastPayload.TracerPayload.Chunks[0].Spans[0]
	assert.Equal(t, "task failed", submitted.Meta["error.msg"])
	assert.Equal(t, int32(1), submitted.Error)
}

func createDemultiplexer(t *testing.T) demultiplexer.FakeSamplerMock {
	return fxutil.Test[demultiplexer.FakeSamplerMock](t,
		fx.Provide(func() log.Component { return logmock.New(t) }),
		logscompression.MockModule(),
		metricscompression.MockModule(),
		demultiplexerimpl.FakeSamplerMockModule(),
		hostnameimpl.MockModule(),
	)
}

// modifierCapturingAgent behaves like the trace agent for the job span: it hands
// back the span modifier it was given and changes submitted spans in place.
type modifierCapturingAgent struct {
	mockTraceProcessor
	modifier agent.SpanModifierWithV1
}

func (a *modifierCapturingAgent) SetSpanModifier(m agent.SpanModifierWithV1) { a.modifier = m }

func (a *modifierCapturingAgent) Process(p *api.Payload) {
	a.mockTraceProcessor.Process(p)
	for _, chunk := range p.TracerPayload.Chunks {
		for _, span := range chunk.Spans {
			span.Meta["_dd.agent.normalized"] = "true"
		}
	}
}

func TestCloudRunJobsSubmitsCopyOfJobSpan(t *testing.T) {
	skipOnWindows(t)
	t.Setenv("CLOUD_RUN_JOB", "copy-job")

	mockAgent := &modifierCapturingAgent{}
	jobs := &CloudRunJobs{}
	jobs.Init(&TracingContext{TraceAgent: mockAgent, SpanTags: map[string]string{"job_name": "copy-job"}})
	require.NotNil(t, mockAgent.modifier)

	jobs.Shutdown(nil, true, errors.New("task failed"))

	require.NotNil(t, mockAgent.lastPayload)
	submitted := mockAgent.lastPayload.TracerPayload.Chunks[0].Spans[0]
	assert.NotSame(t, jobs.jobSpan, submitted)
	assert.Equal(t, "task failed", submitted.Meta["error.msg"])
	assert.Equal(t, int32(1), submitted.Error)
	assert.Equal(t, "true", submitted.Meta["_dd.agent.normalized"])
	// What the agent does to the submitted span must not reach the span the
	// modifier keeps reading for the rest of the run.
	assert.NotContains(t, jobs.jobSpan.Meta, "_dd.agent.normalized")
}

// Run with -race: user spans that are still being flushed after the user process
// exits go through the modifier on other goroutines while Shutdown submits the
// job span.
func TestCloudRunJobsShutdownWhileSpansAreModified(t *testing.T) {
	skipOnWindows(t)
	t.Setenv("CLOUD_RUN_JOB", "race-job")

	mockAgent := &modifierCapturingAgent{}
	jobs := &CloudRunJobs{}
	jobs.Init(&TracingContext{TraceAgent: mockAgent, SpanTags: map[string]string{"job_name": "race-job"}})
	require.NotNil(t, mockAgent.modifier)
	modifier := mockAgent.modifier
	traceID := jobs.jobSpan.TraceID

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				span := &pb.Span{
					Name:    "user.operation",
					TraceID: traceID,
					SpanID:  uint64(j + 1),
					Meta:    map[string]string{"_dd.p.tid": "0123456789abcdef"},
				}
				modifier.ModifySpan(nil, span)
			}
		}()
	}

	jobs.Shutdown(nil, true, errors.New("task failed"))
	wg.Wait()
}
