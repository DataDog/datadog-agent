// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package cloudservice

import (
	"fmt"
	"maps"
	"os"
	"strconv"
	"time"

	"github.com/DataDog/datadog-agent/cmd/serverless-init/exitcode"
	serverlessInitLog "github.com/DataDog/datadog-agent/cmd/serverless-init/log"
	"github.com/DataDog/datadog-agent/cmd/serverless-init/mode"
	serverlessInitTrace "github.com/DataDog/datadog-agent/cmd/serverless-init/trace"
	serverlessdef "github.com/DataDog/datadog-agent/comp/metadata/serverlessinit/def"
	pkgconfigsetup "github.com/DataDog/datadog-agent/pkg/config/setup"
	"github.com/DataDog/datadog-agent/pkg/metrics"
	pb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/trace"
	serverlessMetrics "github.com/DataDog/datadog-agent/pkg/serverless/metrics"
	"github.com/DataDog/datadog-agent/pkg/trace/traceutil"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// CloudRunJobsOrigin origin tag value
const CloudRunJobsOrigin = "cloudrunjobs"

const (
	cloudRunJobNameEnvVar     = "CLOUD_RUN_JOB"
	cloudRunExecutionEnvVar   = "CLOUD_RUN_EXECUTION"
	cloudRunTaskIndexEnvVar   = "CLOUD_RUN_TASK_INDEX"
	cloudRunTaskAttemptEnvVar = "CLOUD_RUN_TASK_ATTEMPT"
	cloudRunTaskCountEnvVar   = "CLOUD_RUN_TASK_COUNT"
)

const (
	cloudRunJobTagPrefix = "gcrj."
	// Low cardinality (include with metrics)
	jobNameTag      = "job_name"
	resourceNameTag = "resource_name"
	// High cardinality (avoid adding to metrics)
	executionNameTag = "execution_name"
	taskIndexTag     = "task_index"
	taskAttemptTag   = "task_attempt"
	taskCountTag     = "task_count" // not really high cardinality, but not necessary for metrics

	cloudRunJobsDurationMetricName = "gcp.run.job.enhanced.task.duration"
	cloudRunJobsStartMetricName    = "gcp.run.job.enhanced.task.started"
	cloudRunJobsShutdownMetricName = "gcp.run.job.enhanced.task.ended"

	workloadTypeCloudRunJob = "cloud_run_job"
)

// CloudRunJobs has helper functions for getting Google Cloud Run data
type CloudRunJobs struct {
	startTime  time.Time
	jobSpan    *pb.Span
	modifier   *serverlessInitTrace.CloudRunJobsSpanModifier // guards jobSpan once the trace agent is running
	traceAgent TraceAgent
	spanTags   map[string]string // tags used for span creation (unified service tags + configured tags + cloud provider metadata)

	gcpMetadata gcpMetadataCache
}

// GetTags returns a map of gcp-related tags for Cloud Run Jobs.
func (c *CloudRunJobs) GetTags() map[string]string {
	tags := c.gcpMetadata.tags(CloudRunJob)
	tags["origin"] = CloudRunJobsOrigin
	tags["_dd.origin"] = CloudRunJobsOrigin

	jobNameVal := os.Getenv(cloudRunJobNameEnvVar)
	executionNameVal := os.Getenv(cloudRunExecutionEnvVar)
	taskIndexVal := os.Getenv(cloudRunTaskIndexEnvVar)
	taskAttemptVal := os.Getenv(cloudRunTaskAttemptEnvVar)
	taskCountVal := os.Getenv(cloudRunTaskCountEnvVar)

	if jobNameVal != "" {
		tags[cloudRunJobTagPrefix+jobNameTag] = jobNameVal
		tags[jobNameTag] = jobNameVal
	}

	if executionNameVal != "" {
		tags[cloudRunJobTagPrefix+executionNameTag] = executionNameVal
	}

	if taskIndexVal != "" {
		tags[cloudRunJobTagPrefix+taskIndexTag] = taskIndexVal
	}

	if taskAttemptVal != "" {
		tags[cloudRunJobTagPrefix+taskAttemptTag] = taskAttemptVal
	}

	if taskCountVal != "" {
		tags[cloudRunJobTagPrefix+taskCountTag] = taskCountVal
	}

	if id := cloudRunJobCCRID(tags[projectID], tags[location], jobNameVal); id != "" {
		tags[cloudRunJobTagPrefix+resourceNameTag] = id
	}
	return tags
}

// cloudRunJobCCRID builds the job-level Canonical Cloud Resource ID.
func cloudRunJobCCRID(project, region, job string) string {
	if project == "" || region == "" || job == "" {
		return ""
	}
	return fmt.Sprintf("projects/%s/locations/%s/jobs/%s", project, region, job)
}

// cloudRunJobExecutionCCRID builds the regional execution identity. The job is
// required even though it is not part of the execution path. Tasks and
// attempts of one execution share this ID.
func cloudRunJobExecutionCCRID(project, region, job, execution string) string {
	if project == "" || region == "" || job == "" || execution == "" {
		return ""
	}
	return fmt.Sprintf("projects/%s/locations/%s/executions/%s", project, region, execution)
}

func (c *CloudRunJobs) CanCollectMetadata() bool { return true }

// GetMetadata derives the metadata fields for Cloud Run Jobs from the GCP
// metadata cached by GetTags. The execution is the resource ID and the job is
// its semantic parent, whose ID is not a prefix of the execution ID.
func (c *CloudRunJobs) GetMetadata() serverlessdef.CloudServiceMetadata {
	gcpMetadata := c.gcpMetadata.cached()
	project := gcpMetadata[projectID]
	region := gcpMetadata[location]
	job := os.Getenv(cloudRunJobNameEnvVar)
	execution := os.Getenv(cloudRunExecutionEnvVar)

	return serverlessdef.CloudServiceMetadata{
		WorkloadType:     workloadTypeCloudRunJob,
		ResourceID:       cloudRunMetadataID(cloudRunJobExecutionCCRID(project, region, job, execution)),
		ParentResourceID: cloudRunMetadataID(cloudRunJobCCRID(project, region, job)),
		ResourceName:     job,
		Region:           region,
		GCPProjectID:     project,
	}
}

func (c *CloudRunJobs) GetEnhancedMetricTags(tags map[string]string) EnhancedMetricTags {
	baseTags := map[string]string{
		"job_name":   tagValueOrUnknown(tags["job_name"]),
		"location":   tagValueOrUnknown(tags["location"]),
		"origin":     tagValueOrUnknown(tags["origin"]),
		"project_id": tagValueOrUnknown(tags["project_id"]),
	}

	usageTags := maps.Clone(baseTags)
	usageTags["instance"] = tagValueOrUnknown(tags["container_id"])

	return EnhancedMetricTags{Base: baseTags, Usage: usageTags}
}

// GetDefaultLogsSource returns the default logs source if `DD_SOURCE` is not set
func (c *CloudRunJobs) GetDefaultLogsSource() string {
	// Use the default log pipeline for Cloud Run.
	return CloudRunOrigin
}

func (c *CloudRunJobs) GetMetricPrefix() string {
	// Use cloud run prefix for metrics common to cloud run and cloud run jobs
	return cloudRunPrefix
}

func (c *CloudRunJobs) GetUsageMetricSuffix() string {
	return cloudRunUsageMetricSuffix
}

// GetOrigin returns the `origin` attribute type for the given cloud service.
func (c *CloudRunJobs) GetOrigin() string {
	return CloudRunJobsOrigin
}

// GetSource returns the metrics source
func (c *CloudRunJobs) GetSource() metrics.MetricSource {
	return metrics.MetricSourceGoogleCloudRunEnhanced
}

// Run uses the default run behaviour for CloudRunJobs.
func (c *CloudRunJobs) Run(modeConf mode.Conf, logConfig *serverlessInitLog.Config) error {
	return defaultRun(modeConf, logConfig)
}

// Init records the start time for CloudRunJobs and initializes the job span
func (c *CloudRunJobs) Init(ctx *TracingContext) error {
	c.startTime = time.Now()
	if ctx != nil {
		c.traceAgent = ctx.TraceAgent
		c.spanTags = ctx.SpanTags
	}
	if pkgconfigsetup.Datadog().GetBool("apm_config.enabled") && pkgconfigsetup.Datadog().GetBool("serverless.trace_enabled") {
		c.initJobSpan()
		c.setSpanModifier()
	}
	return nil
}

// Shutdown submits the task duration and shutdown metrics for CloudRunJobs,
// and completes and submits the job span.
func (c *CloudRunJobs) Shutdown(metricAgent *serverlessMetrics.ServerlessMetricAgent, enhancedMetricsEnabled bool, runErr error) {
	if metricAgent != nil && enhancedMetricsEnabled {
		duration := float64(time.Since(c.startTime).Milliseconds())
		metricAgent.AddEnhancedMetric(cloudRunJobsDurationMetricName, duration, c.GetSource(), 0)

		exitCode := exitcode.From(runErr)
		succeededTag := "succeeded:true"
		if exitCode != 0 {
			succeededTag = "succeeded:false"
		}
		metricAgent.AddEnhancedMetric(cloudRunJobsShutdownMetricName, 1.0, c.GetSource(), 0, succeededTag)
	}

	c.completeAndSubmitJobSpan(runErr)
}

func (c *CloudRunJobs) AddStartMetric(metricAgent *serverlessMetrics.ServerlessMetricAgent) {
	metricAgent.AddEnhancedMetric(cloudRunJobsStartMetricName, 1.0, c.GetSource(), 0)
}

func isCloudRunJob() bool {
	_, exists := os.LookupEnv(cloudRunJobNameEnvVar)
	return exists
}

// initJobSpan creates and initializes the job span with Cloud Run Job metadata
func (c *CloudRunJobs) initJobSpan() {
	tags := c.spanTags
	jobNameVal := tags[jobNameTag]

	// Use DD_SERVICE for the service name, fallback to job name, then "gcp.run.job"
	serviceName := tags["service"]
	if serviceName == "" {
		serviceName = jobNameVal
	}
	if serviceName == "" {
		serviceName = "gcp.run.job"
	}
	log.Debugf("Cloud Run Job: using service name %q (tags[service]=%q, job_name=%q)", serviceName, tags["service"], jobNameVal)

	// Use job name for resource, fallback
	resourceName := jobNameVal
	if resourceName == "" {
		resourceName = "gcp.run.job"
	}

	c.jobSpan = serverlessInitTrace.InitSpan(
		serviceName,
		"gcp.run.job.task",
		resourceName,
		"", // TODO add custom 'job' span type (requires UI changes)
		c.startTime.UnixNano(),
		tags,
	)
	traceutil.SetMeasured(c.jobSpan, true)
}

// setSpanModifier sets up the span modifier to reparent user spans under the job span
func (c *CloudRunJobs) setSpanModifier() {
	if c.traceAgent == nil || c.jobSpan == nil {
		return
	}

	modifier := serverlessInitTrace.NewCloudRunJobsSpanModifier(c.jobSpan)
	c.modifier = modifier
	if ta, ok := c.traceAgent.(serverlessInitTrace.SpanModifierSetter); ok {
		ta.SetSpanModifier(modifier)
	}
}

// completeAndSubmitJobSpan finalizes the span with duration and error status, then submits it
func (c *CloudRunJobs) completeAndSubmitJobSpan(runErr error) {
	if c.jobSpan == nil {
		return
	}

	finalize := func(span *pb.Span) {
		span.Duration = time.Since(c.startTime).Nanoseconds()

		if runErr != nil {
			span.Error = 1
			span.Meta["error.msg"] = runErr.Error()
			exitCode := exitcode.From(runErr)
			span.Meta["exit_code"] = strconv.Itoa(exitCode)
		}
	}

	// The span modifier reads the job span from the trace agent workers, so the
	// final update has to go through it and the agent gets its own copy.
	submitted := c.jobSpan
	if c.modifier != nil {
		submitted = c.modifier.UpdateJobSpan(finalize)
	} else {
		finalize(c.jobSpan)
	}

	serverlessInitTrace.SubmitSpan(submitted, CloudRunJobsOrigin, c.traceAgent)
}
