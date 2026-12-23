// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package gpu

import (
	"context"
	"strings"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"

	"github.com/DataDog/datadog-agent/comp/core/tagger/tags"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/e2e"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/environments"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/utils/common"
	"github.com/DataDog/datadog-agent/test/fakeintake/aggregator"
	"github.com/DataDog/datadog-agent/test/fakeintake/client"
)

// schedulerGPUJob describes a one-GPU Job submitted to a batch scheduler (KAI, Kueue...).
type schedulerGPUJob struct {
	namespace string
	// jobLabels are set on the Job itself (e.g. the Kueue queue name).
	jobLabels map[string]string
	// podLabels are set on the pod template (e.g. the KAI queue).
	podLabels map[string]string
	// schedulerName is the pod schedulerName, empty for the default scheduler.
	schedulerName string
}

// schedulerGPUJobRun is a running schedulerGPUJob.
type schedulerGPUJobRun struct {
	podName string
	// allocatedGPU is the UUID (lowercase, as in the gpu_uuid tag) of the GPU the device plugin
	// gave to the pod, read from the container independently of the Agent.
	allocatedGPU string
	// runningSince is the Unix time at which the container started, on the VM clock.
	runningSince int64
}

// runSchedulerGPUJob creates the Job (and its namespace, if the scheduler component did not),
// waits until its pod runs on a GPU (like startGPUPod, through waitForRunningContainer) and returns
// the pod and its GPU. The Job is deleted at the end
// of the test; the namespace is kept, so that a retried test finds it.
func runSchedulerGPUJob(s *e2e.BaseSuite[environments.Kubernetes], job schedulerGPUJob) schedulerGPUJobRun {
	ctx := context.Background()
	kubeClient := s.Env().KubernetesCluster.Client()

	_, err := kubeClient.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: job.namespace}}, metav1.CreateOptions{})
	if err != nil && !apierrors.IsAlreadyExists(err) {
		s.Require().NoError(err, "failed to create the workload namespace")
	}

	jobName := strings.ToLower("gpu-job-" + common.RandString(5))
	backoffLimit := int32(0)
	spec := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: jobName, Namespace: job.namespace, Labels: job.jobLabels},
		Spec: batchv1.JobSpec{
			BackoffLimit: &backoffLimit,
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: job.podLabels},
				Spec: corev1.PodSpec{
					SchedulerName: job.schedulerName,
					RestartPolicy: corev1.RestartPolicyNever,
					Containers: []corev1.Container{{
						Name: "work",
						// Not pause: the Agent excludes pause containers from container metrics.
						// busybox is statically linked, so the LD_PRELOAD Mokka injects does not affect it.
						Image:   busyboxImage,
						Command: []string{"sleep", "3600"},
						Resources: corev1.ResourceRequirements{
							// Explicit requests, so that quota-based schedulers can admit the Job.
							Requests: corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("10m"),
								corev1.ResourceMemory: resource.MustParse("16Mi"),
							},
							Limits: corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")},
						},
					}},
				},
			},
		},
	}
	_, err = kubeClient.BatchV1().Jobs(job.namespace).Create(ctx, spec, metav1.CreateOptions{})
	s.Require().NoError(err, "failed to create the GPU job")
	s.T().Cleanup(func() {
		propagation := metav1.DeletePropagationBackground
		_ = kubeClient.BatchV1().Jobs(job.namespace).Delete(context.Background(), jobName, metav1.DeleteOptions{PropagationPolicy: &propagation})
	})

	podName, runningSince := waitForRunningContainer(s, func(c *assert.CollectT) *corev1.Pod {
		pods, err := kubeClient.CoreV1().Pods(job.namespace).List(ctx, metav1.ListOptions{
			LabelSelector: fields.OneTermEqualSelector("job-name", jobName).String(),
		})
		require.NoError(c, err)
		require.Len(c, pods.Items, 1, "job pod not created yet")
		return &pods.Items[0]
	}, 5*time.Minute, "the scheduler did not run the job on a mock GPU")

	allocatedGPU := readAllocatedGPU(s, job.namespace, podName, "work")
	return schedulerGPUJobRun{podName: podName, allocatedGPU: allocatedGPU, runningSince: runningSince}
}

// readAllocatedGPU returns the UUID (lowercase, as in the gpu_uuid tag) of the one GPU the device
// plugin allocated to the container, read from NVIDIA_VISIBLE_DEVICES independently of the Agent,
// which maps GPUs to pods through the kubelet pod-resources API.
func readAllocatedGPU(s *e2e.BaseSuite[environments.Kubernetes], namespace, podName, container string) string {
	stdout, stderr, err := s.Env().KubernetesCluster.KubernetesClient.PodExec(namespace, podName, container, []string{"printenv", "NVIDIA_VISIBLE_DEVICES"})
	s.Require().NoError(err, "failed to read the allocated GPU: %s", stderr)
	allocatedGPU := strings.ToLower(strings.TrimSpace(stdout))
	s.Require().NotEmpty(allocatedGPU, "the device plugin did not set NVIDIA_VISIBLE_DEVICES")
	s.Require().NotContains(allocatedGPU, ",", "the pod requested one GPU but got %s", allocatedGPU)
	s.T().Logf("GPU allocated to %s: %s", podName, allocatedGPU)
	return allocatedGPU
}

// allocatedGPUSeries returns the series of the allocated GPU that carry podTags, and fails the
// attempt if podTags are on the series of another GPU. Every GPU must have reported since the pod
// started, so that a missing series of another GPU can't hide misplaced pod tags. Series without
// gpu_uuid are not real GPUs and are ignored.
func allocatedGPUSeries(c *assert.CollectT, metrics []*aggregator.MetricSeries, allocatedGPU string, since int64, podTags []string) []*aggregator.MetricSeries {
	reportedUUIDs := make(map[string]struct{})
	var allocated []*aggregator.MetricSeries
	for _, metric := range metrics {
		uuid := tagValue(metric.GetTags(), tags.KubeGPUUUID)
		if uuid == "" || !hasPointSince(metric, since) {
			continue
		}
		reportedUUIDs[uuid] = struct{}{}
		if !hasTags(metric.GetTags(), podTags) {
			continue
		}
		require.Equal(c, allocatedGPU, uuid, "the pod tags are on a GPU that was not allocated to it: %v", metric.GetTags())
		allocated = append(allocated, metric)
	}
	require.Len(c, reportedUUIDs, mokkaT4GPUCount, "not every GPU reported since the pod started: %v", reportedUUIDs)
	require.NotEmpty(c, allocated, "no series of the allocated GPU %s with the pod tags %v", allocatedGPU, podTags)
	return allocated
}

// assertSchedulerTags checks that expectedTags are on both the container metrics of the job and
// the metrics of the GPU allocated to it (and on no other GPU), and that the generic scheduler
// workload tag and the scheduler-specific workloadTagKey are set and name the same workload.
//
// Tags are eventually consistent: until the Cluster Agent streams the scheduler workload object
// to the node, pods only get the tags derived from their own labels (e.g. the queue). fakeintake
// keeps every series of the run, so the checks look for series that already carry the workload.
func assertSchedulerTags(s *e2e.BaseSuite[environments.Kubernetes], run schedulerGPUJobRun, expectedTags []string, workloadTagKey string) {
	s.Run("container metrics", func() {
		s.EventuallyWithT(func(c *assert.CollectT) {
			metrics, err := s.Env().FakeIntake.Client().FilterMetrics("container.memory.usage", client.WithTags[*aggregator.MetricSeries](expectedTags))
			require.NoError(c, err)
			require.NotEmpty(c, metrics, "no container.memory.usage with tags %v", expectedTags)
			require.NotEmpty(c, withSameTagValue(metrics, tags.SchedulerWorkload, workloadTagKey),
				"no container.memory.usage with matching "+tags.SchedulerWorkload+" and %s tags, got: %v", workloadTagKey, tagSets(metrics))
		}, 5*time.Minute, 10*time.Second)
	})

	s.Run("allocated GPU metrics", func() {
		s.EventuallyWithT(func(c *assert.CollectT) {
			metrics, err := s.Env().FakeIntake.Client().FilterMetrics("gpu.core.limit")
			require.NoError(c, err)
			// Any series tagged with the job pod, even before the scheduler tags arrive, must be of
			// the allocated GPU.
			allocated := allocatedGPUSeries(c, metrics, run.allocatedGPU, run.runningSince, []string{"pod_name:" + run.podName})
			var withTags []*aggregator.MetricSeries
			for _, metric := range allocated {
				if hasTags(metric.GetTags(), expectedTags) {
					withTags = append(withTags, metric)
				}
			}
			require.NotEmpty(c, withTags, "no gpu.core.limit of the allocated GPU %s with tags %v", run.allocatedGPU, expectedTags)
			require.NotEmpty(c, withSameTagValue(withTags, tags.SchedulerWorkload, workloadTagKey),
				"no gpu.core.limit of the allocated GPU with matching "+tags.SchedulerWorkload+" and %s tags, got: %v", workloadTagKey, tagSets(withTags))
		}, 5*time.Minute, 10*time.Second)
	})
}

// withSameTagValue returns the series whose tags keyA and keyB are both set, with the same value.
func withSameTagValue(metrics []*aggregator.MetricSeries, keyA, keyB string) []*aggregator.MetricSeries {
	var out []*aggregator.MetricSeries
	for _, metric := range metrics {
		var valueA, valueB string
		for _, tag := range metric.GetTags() {
			if v, ok := strings.CutPrefix(tag, keyA+":"); ok {
				valueA = v
			}
			if v, ok := strings.CutPrefix(tag, keyB+":"); ok {
				valueB = v
			}
		}
		if valueA != "" && valueA == valueB {
			out = append(out, metric)
		}
	}
	return out
}

// tagSets returns the tags of each series, for failure messages.
func tagSets(metrics []*aggregator.MetricSeries) [][]string {
	out := make([][]string, 0, len(metrics))
	for _, metric := range metrics {
		out = append(out, metric.GetTags())
	}
	return out
}
