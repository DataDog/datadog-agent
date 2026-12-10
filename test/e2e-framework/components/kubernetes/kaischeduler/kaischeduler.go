// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package kaischeduler deploys the NVIDIA KAI Scheduler (https://github.com/kai-scheduler/KAI-Scheduler)
// and a set of KAI queues on a Kubernetes cluster.
//
// KAI only schedules pods that set `schedulerName: kai-scheduler` and select a leaf queue with the
// QueueLabel label. To schedule GPU workloads on a CPU-only cluster, combine it with the mokka package.
//
// The chart only installs the KAI operator; the operator then creates the queue-controller and its
// Queue admission webhook, after the Helm release is ready. The queues are therefore created after
// a Job that waits for the webhook Service to accept connections, otherwise their creation fails
// with `no endpoints available for service "queue-controller"`.
package kaischeduler

import (
	"fmt"
	"strconv"

	"github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes"
	"github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes/apiextensions"
	batchv1 "github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes/batch/v1"
	corev1 "github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes/core/v1"
	"github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes/helm/v3"
	metav1 "github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes/meta/v1"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"

	"github.com/DataDog/datadog-agent/test/e2e-framework/common"
	"github.com/DataDog/datadog-agent/test/e2e-framework/common/config"
	"github.com/DataDog/datadog-agent/test/e2e-framework/common/utils/kubeutils"
)

const (
	// DefaultChartRepository is the OCI repository of the KAI Scheduler Helm chart.
	DefaultChartRepository = "oci://ghcr.io/kai-scheduler/kai-scheduler"

	// DefaultVersion is the pinned version of the KAI Scheduler Helm chart.
	DefaultVersion = "v0.19.0"
	// DefaultNamespace is the namespace KAI is installed in. KAI must not be used to
	// schedule workloads of its own namespace.
	DefaultNamespace = "kai-scheduler"
	// DefaultRootQueue is the parent of the queues created with WithQueues.
	DefaultRootQueue = "e2e-root"

	// SchedulerName is the schedulerName of the pods scheduled by KAI.
	SchedulerName = "kai-scheduler"
	// QueueLabel is the pod (or pod template) label selecting the KAI queue of a workload.
	QueueLabel = "kai.scheduler/queue"

	// MinDatadogChartVersion is the first Datadog Helm chart version supporting
	// datadog.kaiScheduler. Older charts silently ignore AgentHelmValues.
	MinDatadogChartVersion = "3.267.0"

	// queueWebhookService and queueWebhookPort are the Service the KAI operator creates for the
	// Queue validating webhook (queue-validation.kai.scheduler) and its default port.
	queueWebhookService = "queue-controller"
	queueWebhookPort    = 443
	// queueWebhookWaitSeconds bounds the wait for the Queue webhook.
	queueWebhookWaitSeconds = 600
	// waitImage runs the wait for the Queue webhook. Like the GPU suite's test pods, it is pulled
	// anonymously: the kind nodes route docker.io pulls through a public mirror.
	waitImage = "busybox:1.36"
)

// Params holds the configuration of a KAI Scheduler installation.
type Params struct {
	ChartRepository string
	Version         string
	Namespace       string
	RootQueue       string
	// Queues are the leaf queues created under RootQueue, with unlimited quotas.
	Queues []string
}

// Option configures a KAI Scheduler installation.
type Option = func(*Params) error

// NewParams returns the KAI Scheduler parameters with defaults applied.
func NewParams(options ...Option) (*Params, error) {
	params := &Params{
		ChartRepository: DefaultChartRepository,
		Version:         DefaultVersion,
		Namespace:       DefaultNamespace,
		RootQueue:       DefaultRootQueue,
	}
	return common.ApplyOption(params, options)
}

// WithChartRepository overrides the OCI repository of the KAI Scheduler chart, e.g. to pull it
// through a mirror of ghcr.io. When the repository is on one of the imagePull registries, the
// chart is pulled with their credentials.
func WithChartRepository(repository string) Option {
	return func(p *Params) error {
		p.ChartRepository = repository
		return nil
	}
}

// WithVersion overrides the pinned KAI Scheduler chart version.
func WithVersion(version string) Option {
	return func(p *Params) error {
		p.Version = version
		return nil
	}
}

// WithNamespace sets the namespace KAI is installed in.
func WithNamespace(namespace string) Option {
	return func(p *Params) error {
		p.Namespace = namespace
		return nil
	}
}

// WithQueues creates leaf queues with unlimited quotas under the root queue.
func WithQueues(names ...string) Option {
	return func(p *Params) error {
		p.Queues = append(p.Queues, names...)
		return nil
	}
}

// Component is a KAI Scheduler installation and its queues.
type Component struct {
	pulumi.ResourceState

	Release *helm.Release
}

// NewInstallation installs the KAI Scheduler and its queues on the cluster behind kubeProvider.
func NewInstallation(e config.Env, params *Params, kubeProvider *kubernetes.Provider, opts ...pulumi.ResourceOption) (*Component, error) {
	comp := &Component{}
	if err := e.Ctx().RegisterComponentResource("dd:kaischeduler", "kai-scheduler", comp, opts...); err != nil {
		return nil, err
	}
	opts = append(opts, pulumi.Parent(comp), pulumi.Provider(kubeProvider), pulumi.DeletedWith(kubeProvider))

	chart := params.ChartRepository + "/kai-scheduler"
	var err error
	comp.Release, err = helm.NewRelease(e.Ctx(), e.CommonNamer().ResourceName("kai-scheduler"), &helm.ReleaseArgs{
		Name:            pulumi.String("kai-scheduler"),
		Namespace:       pulumi.String(params.Namespace),
		CreateNamespace: pulumi.Bool(true),
		Chart:           pulumi.String(chart),
		RepositoryOpts:  kubeutils.HelmOCIRepositoryOpts(e, chart),
		Version:         pulumi.String(params.Version),
		Timeout:         pulumi.Int(600),
	}, opts...)
	if err != nil {
		return nil, fmt.Errorf("kaischeduler: release: %w", err)
	}

	// Queues are custom resources, whose CRDs come with the chart. Creating them goes through the
	// Queue webhook, which the operator only starts after the release is ready.
	webhookReady, err := newQueueWebhookWait(e, params.Namespace, withDependencies(opts, comp.Release)...)
	if err != nil {
		return nil, err
	}
	root, err := newQueue(e, params.RootQueue, "", withDependencies(opts, comp.Release, webhookReady)...)
	if err != nil {
		return nil, err
	}
	leafOpts := withDependencies(opts, comp.Release, webhookReady, root)
	for _, name := range params.Queues {
		if _, err := newQueue(e, name, params.RootQueue, leafOpts...); err != nil {
			return nil, err
		}
	}

	if err := e.Ctx().RegisterResourceOutputs(comp, pulumi.Map{"releaseStatus": comp.Release.Status}); err != nil {
		return nil, err
	}
	return comp, nil
}

// withDependencies returns a copy of opts that also depends on deps, without aliasing opts.
func withDependencies(opts []pulumi.ResourceOption, deps ...pulumi.Resource) []pulumi.ResourceOption {
	out := make([]pulumi.ResourceOption, 0, len(opts)+1)
	out = append(out, opts...)
	return append(out, pulumi.DependsOn(deps))
}

// newQueueWebhookWait creates a Job that completes once the Queue webhook Service accepts TCP
// connections, that is once a ready queue-controller pod backs it. Pulumi waits for a Job to
// complete before creating the resources that depend on it, and fails if the Job fails.
func newQueueWebhookWait(e config.Env, namespace string, opts ...pulumi.ResourceOption) (*batchv1.Job, error) {
	address := queueWebhookService + "." + namespace + ".svc"
	script := "until nc -z -w 2 " + address + " " + strconv.Itoa(queueWebhookPort) + "; do " +
		"echo waiting for the KAI Queue webhook " + address + "; sleep 2; done"

	job, err := batchv1.NewJob(e.Ctx(), e.CommonNamer().ResourceName("kai-queue-webhook-wait"), &batchv1.JobArgs{
		Metadata: metav1.ObjectMetaArgs{
			Name:      pulumi.String("kai-queue-webhook-wait"),
			Namespace: pulumi.String(namespace),
		},
		Spec: batchv1.JobSpecArgs{
			ActiveDeadlineSeconds: pulumi.IntPtr(queueWebhookWaitSeconds),
			BackoffLimit:          pulumi.IntPtr(0),
			Template: corev1.PodTemplateSpecArgs{
				Spec: corev1.PodSpecArgs{
					RestartPolicy: pulumi.String("Never"),
					Containers: corev1.ContainerArray{
						corev1.ContainerArgs{
							Name:    pulumi.String("wait"),
							Image:   pulumi.String(waitImage),
							Command: pulumi.StringArray{pulumi.String("sh"), pulumi.String("-c"), pulumi.String(script)},
						},
					},
				},
			},
		},
	}, opts...)
	if err != nil {
		return nil, fmt.Errorf("kaischeduler: queue webhook wait: %w", err)
	}
	return job, nil
}

// newQueue creates a cluster-scoped KAI queue with unlimited quotas.
func newQueue(e config.Env, name, parent string, opts ...pulumi.ResourceOption) (*apiextensions.CustomResource, error) {
	unlimited := pulumi.Map{"quota": pulumi.Int(-1), "limit": pulumi.Int(-1), "overQuotaWeight": pulumi.Int(1)}
	spec := pulumi.Map{
		"resources": pulumi.Map{"cpu": unlimited, "gpu": unlimited, "memory": unlimited},
	}
	if parent != "" {
		spec["parentQueue"] = pulumi.String(parent)
	}

	queue, err := apiextensions.NewCustomResource(e.Ctx(), e.CommonNamer().ResourceName("kai-queue", name), &apiextensions.CustomResourceArgs{
		ApiVersion: pulumi.String("scheduling.run.ai/v2"),
		Kind:       pulumi.String("Queue"),
		Metadata:   metav1.ObjectMetaArgs{Name: pulumi.String(name)},
		OtherFields: map[string]interface{}{
			"spec": spec,
		},
	}, opts...)
	if err != nil {
		return nil, fmt.Errorf("kaischeduler: queue %s: %w", name, err)
	}
	return queue, nil
}

// AgentHelmValues returns the Datadog Helm chart values enabling the KAI integration: the Cluster
// Agent collects KAI PodGroups (with the RBAC it needs) and the node Agents tag pods with them.
// They require a Datadog chart version of at least MinDatadogChartVersion.
func AgentHelmValues() string {
	return `datadog:
  kaiScheduler:
    enabled: true
`
}
