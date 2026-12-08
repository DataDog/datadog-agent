// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

// Package common provides functions used by several mutating webhooks
package common

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/wI2L/jsondiff"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/dynamic"

	"github.com/DataDog/datadog-agent/comp/core/config"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/admission/metrics"
	"github.com/DataDog/datadog-agent/pkg/ssi"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// K8sAutoscalerSafeToEvictVolumesAnnotation is the annotation used by the
// Kubernetes cluster-autoscaler to mark a volume as safe to evict
const K8sAutoscalerSafeToEvictVolumesAnnotation = "cluster-autoscaler.kubernetes.io/safe-to-evict-local-volumes"

// Mutation errors may contain pod data. Never attach the original error to spans.
var errMutation = errors.New("admission mutation failed")

// Defer this directly so recover observes panics and err is read at function exit.
func finishMutationSpan(span *tracer.Span, err *error) {
	p := recover()
	var spanErr error
	if p != nil || *err != nil {
		spanErr = errMutation
	}
	span.Finish(tracer.WithError(spanErr))
	if p != nil {
		panic(p)
	}
}

// Mutate handles mutating pods and encoding and decoding admission
// requests and responses for the public mutate functions
func Mutate(ctx context.Context, rawPod []byte, ns string, mutationType string, m MutatorFunc, dc dynamic.Interface) (patchJSON []byte, retErr error) {
	span, ctx := tracer.StartSpanFromContext(ctx, "cluster_agent.admission.mutate", tracer.ResourceName(mutationType))
	defer finishMutationSpan(span, &retErr)

	var pod corev1.Pod
	if err := json.Unmarshal(rawPod, &pod); err != nil {
		return nil, fmt.Errorf("failed to decode raw object: %v", err)
	}

	// Diff typed snapshots so fields unknown to the Kubernetes client are left untouched.
	// Capture the baseline before normalization so its corrections are included in the patch.
	beforeJSON, err := json.Marshal(pod)
	if err != nil {
		return nil, fmt.Errorf("failed to encode the original Pod object: %v", err)
	}

	// In rare cases multiple mutation webhooks executed in sequence can cause the spec to be invalid. This was seen
	// when the autoinstrumentation library injection webhook ran before and after GKE Autopilot webhooks.
	// Normalize correctable issues before proceeding so downstream can assume the pod spec is valid.
	if err := NormalizePodSpec(&pod); err != nil {
		// TODO should we return early here?
		span.SetTag("normalization_failed", true)
		log.Warnf("failed to normalize input spec for %s: %v - API Server is likely to reject due to invalid spec", PodString(&pod), err)
	}

	injected, err := func() (_ bool, err error) {
		mutationSpan, _ := tracer.StartSpanFromContext(ctx, "cluster_agent.admission.mutate_pod", tracer.ResourceName(mutationType))
		defer finishMutationSpan(mutationSpan, &err)
		return m(&pod, ns, dc)
	}()
	span.SetTag("injected", injected)
	if err != nil {
		metrics.MutationAttempts.Inc(mutationType, metrics.StatusError, strconv.FormatBool(false), err.Error())
		return nil, fmt.Errorf("failed to mutate pod: %v", err)
	}

	metrics.MutationAttempts.Inc(mutationType, metrics.StatusSuccess, strconv.FormatBool(injected), "")

	patchSpan, _ := tracer.StartSpanFromContext(ctx, "cluster_agent.admission.prepare_patch", tracer.ResourceName(mutationType))
	defer finishMutationSpan(patchSpan, &retErr)
	afterJSON, err := json.Marshal(pod)
	if err != nil {
		return nil, fmt.Errorf("failed to encode the mutated Pod object: %v", err)
	}

	patch, err := jsondiff.CompareJSON(beforeJSON, afterJSON) // TODO: Try to generate the patch at the MutationFunc
	if err != nil {
		return nil, fmt.Errorf("failed to prepare the JSON patch: %v", err)
	}

	// Normalization or a mutator returning false may still produce a patch.
	span.SetTag("patch_present", len(patch) > 0)
	return json.Marshal(patch)
}

// contains returns whether EnvVar slice contains an env var with a given name
func contains(envs []corev1.EnvVar, name string) bool {
	for _, env := range envs {
		if env.Name == name {
			return true
		}
	}
	return false
}

// ContainerFilter returns true for containers eligible for injection. A nil filter includes all containers.
type ContainerFilter func(*corev1.Container) bool

// NewContainerFilter builds an exact-name filter from the admission controller configuration.
func NewContainerFilter(datadogConfig config.Component) ContainerFilter {
	excluded := make(map[string]struct{})
	for _, name := range datadogConfig.GetStringSlice("admission_controller.excluded_containers") {
		excluded[name] = struct{}{}
	}
	return func(c *corev1.Container) bool {
		_, found := excluded[c.Name]
		return !found
	}
}

func matchesContainerFilters(c *corev1.Container, filters []ContainerFilter) bool {
	for _, filter := range filters {
		if filter != nil && !filter(c) {
			return false
		}
	}
	return true
}

// IsDatadogAPMInitContainer identifies the file-copy and preload helpers created
// by APM library injection. Only use this for init containers: application
// containers with the same names must still receive instrumentation.
func IsDatadogAPMInitContainer(name string) bool {
	if name == "datadog-init-apm-inject" || name == "datadog-apm-inject-preload" {
		return true
	}
	language, ok := strings.CutPrefix(name, "datadog-lib-")
	if !ok {
		return false
	}
	language, ok = strings.CutSuffix(language, "-init")
	return ok && ssi.IsLanguageSupported(language)
}

// InjectEnv injects an env var into containers matching all supplied filters.
// Datadog APM helper init containers are always skipped.
func InjectEnv(pod *corev1.Pod, env corev1.EnvVar, filters ...ContainerFilter) (injected bool) {
	log.Debugf("Injecting env var '%s' into pod %s", env.Name, PodString(pod))

	return InjectDynamicEnv(pod, func(_ *corev1.Container, _ bool) (corev1.EnvVar, error) {
		return env, nil
	}, filters...)
}

// AddAnnotation adds an annotation to a pod if it doesn't already exist.
func AddAnnotation(pod *corev1.Pod, key string, value string) (injected bool) {
	if pod.Annotations == nil {
		pod.Annotations = make(map[string]string)
	}

	if _, ok := pod.Annotations[key]; ok {
		log.Debugf("Ignoring annotation '%s' for %s as it already exists", PodString(pod), key)
		return false
	}

	pod.Annotations[key] = value
	return true
}

// injectEnvInContainer injects an env var into a container if it doesn't exist.
func injectEnvInContainer(container *corev1.Container, env corev1.EnvVar) (injected bool) {
	if contains(container.Env, env.Name) {
		log.Debugf("Ignoring container '%s': env var '%s' already exist", container.Name, env.Name)
		return
	}

	// Prepend rather than append the new variables so that they precede the previous ones in the final list,
	// allowing them to be referenced in other environment variables downstream.
	// (See: https://kubernetes.io/docs/tasks/inject-data-application/define-interdependent-environment-variables)
	container.Env = append([]corev1.EnvVar{env}, container.Env...)
	return true
}

// BuildEnvVarFunc is a function that builds a dynamic env var.
type BuildEnvVarFunc func(container *corev1.Container, init bool) (corev1.EnvVar, error)

// InjectDynamicEnv injects a dynamic env var into application and init containers matching all supplied filters.
// Datadog APM helper init containers are always skipped.
func InjectDynamicEnv(pod *corev1.Pod, fn BuildEnvVarFunc, filters ...ContainerFilter) (injected bool) {
	log.Debugf("Injecting env var into pod %s", PodString(pod))
	injected = injectDynamicEnvInContainers(pod.Spec.Containers, fn, false, filters...)
	injected = injectDynamicEnvInContainers(pod.Spec.InitContainers, fn, true, filters...) || injected
	return
}

// injectDynamicEnvInContainers injects a dynamic env var into a list of containers.
func injectDynamicEnvInContainers(containers []corev1.Container, fn BuildEnvVarFunc, init bool, filters ...ContainerFilter) (injected bool) {
	for i := range containers {
		if (init && IsDatadogAPMInitContainer(containers[i].Name)) || !matchesContainerFilters(&containers[i], filters) {
			continue
		}
		env, err := fn(&containers[i], init)
		if err != nil {
			log.Errorf("Error building env var: %v", err)
			continue
		}
		injected = injectEnvInContainer(&containers[i], env) || injected
	}

	return injected
}

// InjectVolume mounts a volume in application and init containers matching all supplied filters.
// Datadog APM helper init containers are always skipped.
// It adds the pod volume only when a mount was added and the volume does not already exist.
// Returns 2 boolean flags respectively indicating if a volume was injected and whether a volume mount was added
func InjectVolume(pod *corev1.Pod, volume corev1.Volume, volumeMount corev1.VolumeMount, filters ...ContainerFilter) (volumeInjected bool, volumeMountsInjected bool) {
	podStr := PodString(pod)

	injectedVolumeMount := false

	for i, container := range pod.Spec.Containers {
		if !matchesContainerFilters(&container, filters) {
			continue
		}
		if containsVolumeMount(container.VolumeMounts, volumeMount) {
			// Ensure volume mount name and path uniqueness
			log.Debugf("Ignoring container %q in pod %q: a volume mount with name %q or path %q already exists", container.Name, podStr, volumeMount.Name, volumeMount.MountPath)
			continue
		}
		pod.Spec.Containers[i].VolumeMounts = append(pod.Spec.Containers[i].VolumeMounts, volumeMount)
		injectedVolumeMount = true
	}
	for i, container := range pod.Spec.InitContainers {
		if IsDatadogAPMInitContainer(container.Name) || !matchesContainerFilters(&container, filters) {
			continue
		}
		if containsVolumeMount(container.VolumeMounts, volumeMount) {
			// Ensure volume mount name and path uniqueness
			log.Debugf("Ignoring init container %q in pod %q: a volume mount with name %q or path %q already exists", container.Name, podStr, volumeMount.Name, volumeMount.MountPath)
			continue
		}
		pod.Spec.InitContainers[i].VolumeMounts = append(pod.Spec.InitContainers[i].VolumeMounts, volumeMount)
		injectedVolumeMount = true
	}

	volumeAlreadyExists := false
	for _, vol := range pod.Spec.Volumes {
		if vol.Name == volume.Name {
			log.Debugf("Pod %q: Volume %q already exists. Not adding again", podStr, vol.Name)
			volumeAlreadyExists = true
		}
	}

	shouldInjectVolume := !volumeAlreadyExists && injectedVolumeMount

	if shouldInjectVolume {
		pod.Spec.Volumes = append(pod.Spec.Volumes, volume)
	}

	return shouldInjectVolume, injectedVolumeMount
}

// PodString returns a string that helps identify the pod
func PodString(pod *corev1.Pod) string {
	if pod.GetNamespace() == "" || pod.GetName() == "" {
		return "with generate name " + pod.GetGenerateName()
	}
	return pod.GetNamespace() + "/" + pod.GetName()
}

// containsVolumeMount returns whether a list of volume mounts contains
// at least one volume mount with a given name or mount path
func containsVolumeMount(volumeMounts []corev1.VolumeMount, element corev1.VolumeMount) bool {
	for _, volumeMount := range volumeMounts {
		if volumeMount.Name == element.Name {
			return true
		}
		if volumeMount.MountPath == element.MountPath {
			return true
		}
	}
	return false
}

// ContainerRegistry gets the container registry config using the specified
// config option, and falls back to the default container registry if no
// webhook-specific container registry is set.
func ContainerRegistry(datadogConfig config.Component, specificConfigOpt string) string {
	if datadogConfig.IsConfigured(specificConfigOpt) {
		return datadogConfig.GetString(specificConfigOpt)
	}

	return datadogConfig.GetString("admission_controller.container_registry")
}

// MarkVolumeAsSafeToEvictForAutoscaler adds the Kubernetes cluster-autoscaler
// annotation to the given pod, marking the specified local volume as safe to
// evict. This annotation allows the cluster-autoscaler to evict pods with the
// local volume mounted, enabling the node to scale down if necessary.
// This function will not add the volume to the annotation if it is already
// there.
// Ref: https://github.com/kubernetes/autoscaler/blob/cluster-autoscaler-release-1.31/cluster-autoscaler/FAQ.md#what-types-of-pods-can-prevent-ca-from-removing-a-node
func MarkVolumeAsSafeToEvictForAutoscaler(pod *corev1.Pod, volumeNameToAdd string) {
	if pod.Annotations == nil {
		pod.Annotations = make(map[string]string)
	}

	currentVolumes := pod.Annotations[K8sAutoscalerSafeToEvictVolumesAnnotation]
	var volumeList []string
	if currentVolumes != "" {
		volumeList = strings.Split(currentVolumes, ",")
	}

	if slices.Contains(volumeList, volumeNameToAdd) {
		return // Volume already in the list, no need to add
	}

	volumeList = append(volumeList, volumeNameToAdd)
	pod.Annotations[K8sAutoscalerSafeToEvictVolumesAnnotation] = strings.Join(volumeList, ",")
}
