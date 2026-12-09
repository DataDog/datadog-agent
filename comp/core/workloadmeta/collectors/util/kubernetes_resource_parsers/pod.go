// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package kubernetesresourceparsers

import (
	"regexp"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"

	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/util/gpu"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes"
)

type podParser struct {
	annotationsFilter []*regexp.Regexp
	options           PodParserOptions
}

// PodParserOptions are the optional data the pod parsers collect
type PodParserOptions struct {
	// GPUTopology collects what the gpu_topology check needs: the GPU requests
	// of every container and init container (ContainerResources.GPURequests).
	// Off, the pod entities are unchanged, at no cost for the other pod store
	// users.
	GPUTopology bool
}

// SetGPURequests sets the GPU requests of a container with the GPUTopology
// option.
func (o PodParserOptions) SetGPURequests(c *workloadmeta.OrchestratorContainer, resources corev1.ResourceRequirements) {
	if o.GPUTopology {
		c.Resources.GPURequests = ContainerGPURequests(resources)
	}
}

// NewPodParser creates and returns a pod parser based on annotations exclusion list
func NewPodParser(annotationsExclude []string) (ObjectParser, error) {
	return NewPodParserWithOptions(annotationsExclude, PodParserOptions{})
}

// NewPodParserWithOptions creates and returns a pod parser based on
// annotations exclusion list, that also collects the optional data enabled in
// options.
func NewPodParserWithOptions(annotationsExclude []string, options PodParserOptions) (ObjectParser, error) {
	filters, err := ParseFilters(annotationsExclude)
	if err != nil {
		return nil, err
	}

	return podParser{annotationsFilter: filters, options: options}, nil
}

// ResizePolicyFromContainerResizePolicy converts a container's resize policy rules to the
// workloadmeta representation.
func ResizePolicyFromContainerResizePolicy(rules []corev1.ContainerResizePolicy) workloadmeta.ContainerResizePolicy {
	policy := workloadmeta.ContainerResizePolicy{}
	for _, rule := range rules {
		switch rule.ResourceName {
		case corev1.ResourceCPU:
			policy.CPURestartPolicy = string(rule.RestartPolicy)
		case corev1.ResourceMemory:
			policy.MemoryRestartPolicy = string(rule.RestartPolicy)
		}
	}
	return policy
}

// ResizeConditionsFromPodConditions converts the in-place resize conditions
// (PodResizePending, PodResizeInProgress) of a pod to the workloadmeta representation.
// Other conditions are dropped to keep pod entities small in the cluster-agent.
// Returns nil when the pod has no resize condition.
func ResizeConditionsFromPodConditions(conditions []corev1.PodCondition) []workloadmeta.KubernetesPodCondition {
	var result []workloadmeta.KubernetesPodCondition
	for _, c := range conditions {
		switch c.Type {
		case corev1.PodResizePending, corev1.PodResizeInProgress:
			result = append(result, workloadmeta.KubernetesPodCondition{
				Type:               string(c.Type),
				Status:             string(c.Status),
				Reason:             c.Reason,
				LastTransitionTime: c.LastTransitionTime.Time,
			})
		}
	}
	return result
}

func (p podParser) Parse(obj interface{}) workloadmeta.Entity {
	pod := obj.(*corev1.Pod)
	owners := make([]workloadmeta.KubernetesPodOwner, 0, len(pod.OwnerReferences))
	for _, o := range pod.OwnerReferences {
		gv, _ := schema.ParseGroupVersion(o.APIVersion)
		owners = append(owners, workloadmeta.KubernetesPodOwner{
			Kind:  o.Kind,
			Name:  o.Name,
			ID:    string(o.UID),
			Group: gv.Group,
		})
	}

	var ready bool
	var readyTimestamp *time.Time
	for _, condition := range pod.Status.Conditions {
		if condition.Type == corev1.PodReady {
			if condition.Status == corev1.ConditionTrue {
				ready = true
				// Leave readyTimestamp nil when the transition time is unknown (omitted/zero),
				// so the warmup gate treats the readiness time as unknown rather than year 1.
				if !condition.LastTransitionTime.IsZero() {
					t := condition.LastTransitionTime.Time
					readyTimestamp = &t
				}
			}
			break
		}
	}

	// DeletionTimestamp is set once the pod is terminating; cluster-agent workload autoscaling
	// uses it to exclude terminating pods from its replica calculation (matching the HPA).
	var deletionTimestamp *time.Time
	if pod.DeletionTimestamp != nil {
		t := pod.DeletionTimestamp.Time
		deletionTimestamp = &t
	}

	var pvcNames []string
	for _, volume := range pod.Spec.Volumes {
		if volume.PersistentVolumeClaim != nil {
			pvcNames = append(pvcNames, volume.PersistentVolumeClaim.ClaimName)
		}
	}

	var rtcName string
	if pod.Spec.RuntimeClassName != nil {
		rtcName = *pod.Spec.RuntimeClassName
	}

	var gpuVendorList []string
	uniqueGPUVendor := make(map[string]struct{})
	for _, container := range pod.Spec.Containers {
		for resourceName := range container.Resources.Limits {
			gpuName, found := gpu.ExtractSimpleGPUName(gpu.ResourceGPU(resourceName))
			if found {
				uniqueGPUVendor[gpuName] = struct{}{}
			}
		}
	}
	for gpuVendor := range uniqueGPUVendor {
		gpuVendorList = append(gpuVendorList, gpuVendor)
	}

	containersList := p.parseCoreContainers(pod.Spec.Containers, pod.Status.ContainerStatuses)
	var initContainersList []workloadmeta.OrchestratorContainer
	if len(pod.Spec.InitContainers) > 0 {
		initContainersList = p.parseCoreContainers(pod.Spec.InitContainers, pod.Status.InitContainerStatuses)
	}

	conditions := ResizeConditionsFromPodConditions(pod.Status.Conditions)

	return &workloadmeta.KubernetesPod{
		Kind:                       workloadmeta.KindKubernetesPod,
		ID:                         string(pod.UID),
		Name:                       pod.Name,
		Namespace:                  pod.Namespace,
		Annotations:                FilterMapStringKey(pod.Annotations, p.annotationsFilter),
		Labels:                     pod.Labels,
		Phase:                      string(pod.Status.Phase),
		Owners:                     owners,
		PersistentVolumeClaimNames: pvcNames,
		Ready:                      ready,
		IP:                         pod.Status.PodIP,
		PriorityClass:              pod.Spec.PriorityClassName,
		QOSClass:                   string(pod.Status.QOSClass),
		RuntimeClass:               rtcName,
		GPUVendorList:              gpuVendorList,
		InitContainers:             initContainersList,
		Containers:                 containersList,
		Conditions:                 conditions,
		CreationTimestamp:          pod.CreationTimestamp.Time,
		ReadyTimestamp:             readyTimestamp,
		DeletionTimestamp:          deletionTimestamp,
		NodeName:                   pod.Spec.NodeName,
	}
}

func (p podParser) parseCoreContainers(containers []corev1.Container, statuses []corev1.ContainerStatus) []workloadmeta.OrchestratorContainer {
	list := make([]workloadmeta.OrchestratorContainer, 0, len(containers))
	for i := range containers {
		c := &containers[i]
		finishedAt, lastTerminatedReason := lastTerminatedFrom(statuses, c.Name)
		container := NewOrchestratorContainer(c.Name, c.Image, c.Resources, c.ResizePolicy, c.RestartPolicy, finishedAt, lastTerminatedReason)
		p.options.SetGPURequests(&container, c.Resources)
		list = append(list, container)
	}
	return list
}

// lastTerminatedFrom returns when the previous instance of the container called name terminated, and why,
// from the last termination state of its [corev1.ContainerStatus] in statuses.
// Both are zero when the container has no status or never terminated.
func lastTerminatedFrom(statuses []corev1.ContainerStatus, name string) (finishedAt time.Time, reason string) {
	i := slices.IndexFunc(statuses, func(s corev1.ContainerStatus) bool { return s.Name == name })
	if i < 0 {
		return time.Time{}, ""
	}
	if t := statuses[i].LastTerminationState.Terminated; t != nil {
		return t.FinishedAt.Time, t.Reason
	}
	return time.Time{}, ""
}

// restartsOnResize reports whether a resize of CPU or memory restarts a container with the resize policy.
func restartsOnResize(policy workloadmeta.ContainerResizePolicy) bool {
	return policy.CPURestartPolicy == string(corev1.RestartContainer) || policy.MemoryRestartPolicy == string(corev1.RestartContainer)
}

// NewOrchestratorContainer builds the workloadmeta view of a pod container. It takes the fields one by one
// so that both [corev1.Container] and lighter container types can use it.
// lastTerminatedFinishedAt and lastTerminatedReason come from the last termination state of the [corev1.ContainerStatus]
// of the container, and are zero when it never terminated. They are recorded only for a container that restarts
// when it is resized.
func NewOrchestratorContainer(
	name, image string,
	resources corev1.ResourceRequirements,
	resizePolicy []corev1.ContainerResizePolicy,
	restartPolicy *corev1.ContainerRestartPolicy,
	lastTerminatedFinishedAt time.Time,
	lastTerminatedReason string,
) workloadmeta.OrchestratorContainer {
	containerImage, _ := workloadmeta.NewContainerImage("", image)
	c := workloadmeta.OrchestratorContainer{
		Name:         name,
		Image:        containerImage,
		ResizePolicy: ResizePolicyFromContainerResizePolicy(resizePolicy),
	}
	if cpuReq, found := resources.Requests[corev1.ResourceCPU]; found {
		c.Resources.CPURequest = kubernetes.FormatCPURequests(cpuReq)
	}
	if memoryReq, found := resources.Requests[corev1.ResourceMemory]; found {
		c.Resources.MemoryRequest = kubernetes.FormatMemoryRequests(memoryReq)
	}
	if cpuLimit, found := resources.Limits[corev1.ResourceCPU]; found {
		c.Resources.CPULimit = kubernetes.FormatCPURequests(cpuLimit)
	}
	if memoryLimit, found := resources.Limits[corev1.ResourceMemory]; found {
		c.Resources.MemoryLimit = kubernetes.FormatMemoryRequests(memoryLimit)
	}
	if restartPolicy != nil {
		c.RestartPolicy = string(*restartPolicy)
	}
	if restartsOnResize(c.ResizePolicy) {
		c.LastTerminatedFinishedAt = lastTerminatedFinishedAt
		c.LastTerminatedReason = lastTerminatedReason
	}
	return c
}
