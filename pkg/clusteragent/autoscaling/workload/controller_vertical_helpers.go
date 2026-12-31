// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package workload

import (
	"fmt"
	"iter"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	datadoghqcommon "github.com/DataDog/datadog-operator/api/datadoghq/common"
	datadoghq "github.com/DataDog/datadog-operator/api/datadoghq/v1alpha2"

	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/autoscaling"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/autoscaling/workload/model"
	workloadpatcher "github.com/DataDog/datadog-agent/pkg/clusteragent/patcher"
	pkgconfigsetup "github.com/DataDog/datadog-agent/pkg/config/setup"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

const (
	// controllerRevisionHashLabel is the label used by Kubernetes to track pod template revisions
	// for StatefulSets and DaemonSets. This is managed by Kubernetes itself and changes whenever
	// any part of the pod template changes.
	controllerRevisionHashLabel = "controller-revision-hash"

	// defaultResizePendingPeriod is the default delay for the resize pending period in seconds
	defaultResizePendingPeriod int32 = 600

	// defaultRolloutFallbackDelay is the default delay for the rollout fallback in seconds
	defaultRolloutFallbackDelay int32 = 1200
)

const inPlaceResizeSupportedCacheTTL = 15 * time.Minute

// removeLimitSentinel is a sentinel quantity stored in ContainerResources.Limits to
// signal that an existing limit must be actively deleted from the live pod. Negative
// quantities are never valid Kubernetes resource values, making the intent unambiguous.
var removeLimitSentinel = resource.MustParse("-1")

// isRemoveLimit reports whether q is removeLimitSentinel.
func isRemoveLimit(q resource.Quantity) bool {
	return q.Cmp(removeLimitSentinel) == 0
}

// isInPlaceResizeSupported checks whether the API server exposes the pods/resize
// subresource, which requires InPlacePodVerticalScaling to be enabled. The result
// is cached for 15 minutes.
func (u *verticalController) isInPlaceResizeSupported() bool {
	u.inPlaceResizeMu.Lock()
	defer u.inPlaceResizeMu.Unlock()

	if u.inPlaceResizeSupported != nil && u.clock.Since(u.inPlaceResizeSupportedTime) < inPlaceResizeSupportedCacheTTL {
		return *u.inPlaceResizeSupported
	}
	if u.client == nil {
		return false
	}
	resources, err := u.client.Discovery().ServerResourcesForGroupVersion("v1")
	supported := err == nil && func() bool {
		for _, r := range resources.APIResources {
			if r.Name == "pods/resize" {
				return true
			}
		}
		return false
	}()
	u.inPlaceResizeSupported = &supported
	u.inPlaceResizeSupportedTime = u.clock.Now()
	return supported
}

// Pod resize condition types and reasons sourced directly from k8s.io/api/core/v1.
// See https://kubernetes.io/docs/tasks/configure-pod-container/resize-container-resources/#pod-resize-status
const (
	kubePodConditionResizePending                 = string(corev1.PodResizePending)
	kubePodConditionResizePendingReasonInfeasible = corev1.PodReasonInfeasible
	kubePodConditionResizePendingReasonDeferred   = corev1.PodReasonDeferred

	kubePodConditionResizeInProgress            = string(corev1.PodResizeInProgress)
	kubePodConditionResizeInProgressReasonError = corev1.PodReasonError
)

type PodResizeStatus int

const (
	PodResizeStatusNeedsPatch PodResizeStatus = iota
	PodResizeStatusCompleted
	PodResizeStatusInProgress
	PodResizeStatusError
	PodResizeStatusInfeasible
	PodResizeStatusDeferred
	// PodResizeStatusEvicting marks pods with an accepted eviction pending termination.
	PodResizeStatusEvicting
)

// classifiedPod pairs a pod with the LastTransitionTime of the condition that
// determined its resize status. For statuses with no relevant condition
// (NeedsPatch, Completed), LastTransitionTime is the zero value.
type classifiedPod struct {
	pod                *workloadmeta.KubernetesPod
	lastTransitionTime time.Time
}

// getVerticalPatchingStrategy applied policies to determine effective patching strategy.
// Return (strategy, reason). Reason is only returned when chosen strategy disables vertical patching.
func getVerticalPatchingStrategy(autoscalerInternal *model.PodAutoscalerInternal) (datadoghqcommon.DatadogPodAutoscalerUpdateStrategy, string) {
	// If we don't have spec, we cannot take decisions, should not happen.
	if autoscalerInternal.Spec() == nil {
		return datadoghqcommon.DatadogPodAutoscalerDisabledUpdateStrategy, "pod autoscaling hasn't been initialized yet"
	}

	// If we don't have a ScalingValue, we cannot take decisions, should not happen.
	if autoscalerInternal.ScalingValues().Vertical == nil {
		return datadoghqcommon.DatadogPodAutoscalerDisabledUpdateStrategy, "no scaling values available"
	}

	if autoscalerInternal.IsPaused() {
		return datadoghqcommon.DatadogPodAutoscalerDisabledUpdateStrategy, "vertical scaling disabled: autoscaling locally paused by the " + model.PauseAnnotationKey + " annotation"
	}

	// By default, policy is to allow all
	if autoscalerInternal.Spec().ApplyPolicy == nil {
		return datadoghqcommon.DatadogPodAutoscalerAutoUpdateStrategy, ""
	}

	// We do have policies, checking if they allow this source
	if !model.ApplyModeAllowSource(autoscalerInternal.Spec().ApplyPolicy.Mode, autoscalerInternal.ScalingValues().Vertical.Source) {
		return datadoghqcommon.DatadogPodAutoscalerDisabledUpdateStrategy, fmt.Sprintf("vertical scaling disabled due to applyMode: %s not allowing recommendations from source: %s", autoscalerInternal.Spec().ApplyPolicy.Mode, autoscalerInternal.ScalingValues().Vertical.Source)
	}

	if autoscalerInternal.Spec().ApplyPolicy.Update != nil {
		if autoscalerInternal.Spec().ApplyPolicy.Update.Strategy == datadoghqcommon.DatadogPodAutoscalerDisabledUpdateStrategy {
			return datadoghqcommon.DatadogPodAutoscalerDisabledUpdateStrategy, "vertical scaling disabled due to update strategy set to disabled"
		}

		return autoscalerInternal.Spec().ApplyPolicy.Update.Strategy, ""
	}

	// No update strategy defined, defaulting to auto
	return datadoghqcommon.DatadogPodAutoscalerAutoUpdateStrategy, ""
}

// isRecommendationRolloutComplete checks if the current recommendation is entirely rolled out.
// Returns true if all pods have the given recommendation ID.
func isRecommendationRolloutComplete(recommendationID string, pods []*workloadmeta.KubernetesPod, podsPerRecommendationID map[string]int32) bool {
	// currently basic check with 100% match expected.
	// TODO: Refine the logic and add backoff for stuck PODs.
	return podsPerRecommendationID[recommendationID] == int32(len(pods))
}

// isStatefulSetRolloutInProgress checks if a StatefulSet rollout is currently in progress
// by examining the controller-revision-hash labels on pods. If pods have different revision
// hashes, it indicates that Kubernetes is in the process of rolling out a new pod template.
// This detects ANY ongoing rollout, not just ones triggered by us.
func isStatefulSetRolloutInProgress(pods []*workloadmeta.KubernetesPod) bool {
	if len(pods) <= 1 {
		return false
	}

	var firstRevision string
	for _, pod := range pods {
		revision := pod.Labels[controllerRevisionHashLabel]
		if revision == "" {
			// Pod doesn't have the label yet, might be initializing
			continue
		}
		if firstRevision == "" {
			firstRevision = revision
		} else if revision != firstRevision {
			// Pods have different revisions - rollout in progress
			return true
		}
	}
	return false
}

// rolloutDecision represents the decision on whether to trigger a rollout
type rolloutDecision int

const (
	// rolloutDecisionComplete indicates the rollout is complete (all pods have current recommendation)
	rolloutDecisionComplete rolloutDecision = iota
	// rolloutDecisionWait indicates we should wait (either already triggered or ongoing rollout without bypass)
	rolloutDecisionWait
	// rolloutDecisionTrigger indicates we should trigger a new rollout
	rolloutDecisionTrigger
)

// shouldTriggerRollout determines whether a rollout should be triggered based on current state.
// This function encapsulates the common decision logic used by all workload types:
//  1. If all pods have the current recommendation, rollout is complete
//  2. If we already triggered for this recommendation, wait for completion
//  3. If there's an ongoing rollout:
//     - Check if bypass is allowed (new recommendation increases limits, or resources are forced
//     by annotation)
//     - Check rate limiting for bypass
//
// 4. Otherwise, trigger the rollout
func shouldTriggerRollout(
	recommendationID string,
	pods []*workloadmeta.KubernetesPod,
	podsPerRecommendationID map[string]int32,
	lastAction *datadoghqcommon.DatadogPodAutoscalerVerticalAction,
	rolloutInProgress bool,
	recommendation *model.VerticalScalingValues,
	currentTime time.Time,
	minDelayBetweenRollouts time.Duration,
	autoscalerID string,
	forcedResources bool,
) rolloutDecision {
	// Step 1: Check if rollout is complete for current recommendation
	if isRecommendationRolloutComplete(recommendationID, pods, podsPerRecommendationID) {
		return rolloutDecisionComplete
	}

	// Step 2: Check if we already triggered a rollout for THIS recommendation
	if lastAction != nil && lastAction.Type == datadoghqcommon.DatadogPodAutoscalerRolloutTriggeredVerticalActionType && lastAction.Version == recommendationID {
		log.Debugf("Rollout already triggered for recommendation %s on autoscaler %s, waiting for completion",
			recommendationID, autoscalerID)
		return rolloutDecisionWait
	}

	// Step 3: This is a NEW recommendation (different from what we last triggered)
	// Check if there's an ongoing rollout from a previous recommendation
	if rolloutInProgress {
		// Check if the new recommendation increases limits, or carries resources forced by annotation
		// (a break-glass change) - if so, we may bypass the rollout check to help recover from stuck
		// rollouts caused by insufficient resources.
		if forcedResources || hasLimitIncrease(recommendation, pods, recommendationID) {
			// Apply rate limiting to prevent rollout thrashing from rapid new recommendations
			if lastAction != nil && lastAction.Time.Add(minDelayBetweenRollouts).After(currentTime) {
				log.Debugf("Rollout in progress for autoscaler: %s with new recommendation increasing limits, "+
					"but last action was less than %s ago, waiting", autoscalerID, minDelayBetweenRollouts)
				return rolloutDecisionWait
			}
			log.Infof("Rollout in progress for autoscaler: %s, but new recommendation increases limits - bypassing check to help recovery",
				autoscalerID)
			// Fall through to trigger rollout
		} else {
			log.Debugf("Rollout already ongoing for autoscaler: %s, waiting for completion before applying new recommendation",
				autoscalerID)
			return rolloutDecisionWait
		}
	}

	// Step 4: No ongoing rollout (or bypassing due to limit increase) - trigger rollout
	return rolloutDecisionTrigger
}

// hasLimitIncrease checks if the new recommendation increases any limit compared to existing patched pods.
// It only compares against pods that have an OLD RecommendationIDAnnotation set (i.e., pods that were
// previously patched but don't have the current recommendation). This is used to bypass the
// rollout-in-progress check when a new recommendation would increase limits, which could help fix
// a stuck rollout caused by insufficient resources.
// Returns true if ANY container has a limit increase for CPU or Memory.
// A limit is considered "increased" if:
// - The new limit is higher than the current limit
// - The pod has a limit but the recommendation removes it (no limit = unlimited)
//
// recommendation must be the constrained values, so that apply-time transformations (e.g. burstable
// CPU limit removal) are accounted for before comparing against pod limits.
//
// Performance: Uses early exit - returns as soon as any pod with lower limits is found.
// Only processes pods with old recommendations (not already on current recommendation).
func hasLimitIncrease(
	recommendation *model.VerticalScalingValues,
	pods []*workloadmeta.KubernetesPod,
	currentRecommendationID string,
) bool {
	if recommendation == nil || len(recommendation.ContainerResources) == 0 {
		return false
	}

	// recommendationLimits holds pre-computed limits from a recommendation for efficient comparison.
	// An omitted limit leaves the pod limit unchanged, so it stays 0 and never counts as an increase.
	// removeLimitSentinel removes the limit, which is stored as the maximum value: no limit means
	// unlimited, which is greater than any finite limit.
	type recommendationLimits struct {
		cpuLimit    float64 // Percentage (100 = 1 core)
		memoryLimit uint64  // Bytes
	}

	// Pre-compute recommendation limits once.
	recoLimits := make(map[string]recommendationLimits, len(recommendation.ContainerResources))
	for _, recoContainer := range recommendation.ContainerResources {
		limits := recommendationLimits{}
		if cpuLimit, ok := recoContainer.Limits[corev1.ResourceCPU]; ok {
			if isRemoveLimit(cpuLimit) {
				limits.cpuLimit = math.Inf(1)
			} else if cpuLimit.Sign() > 0 {
				limits.cpuLimit = cpuLimit.AsApproximateFloat64() * 100 // Convert to percentage
			}
		}
		if memLimit, ok := recoContainer.Limits[corev1.ResourceMemory]; ok {
			if isRemoveLimit(memLimit) {
				limits.memoryLimit = math.MaxUint64
			} else if memLimit.Sign() > 0 {
				limits.memoryLimit = uint64(memLimit.Value())
			}
		}
		recoLimits[recoContainer.Name] = limits
	}

	// Check each pod - early exit as soon as we find any limit increase
	for _, pod := range pods {
		podRecoID := pod.Annotations[model.RecommendationIDAnnotation]
		// Skip pods without recommendation annotation (never patched)
		// Skip pods already on current recommendation (already have new limits)
		if podRecoID == "" || podRecoID == currentRecommendationID {
			continue
		}

		// Check regular containers and sidecar init containers in this pod.
		for container := range resizableContainers(pod) {
			reco, ok := recoLimits[container.Name]
			if !ok {
				continue
			}

			// The recommendation sets a higher limit than the pod's, or removes it.
			if container.Resources.CPULimit != nil && reco.cpuLimit > *container.Resources.CPULimit {
				return true
			}
			if container.Resources.MemoryLimit != nil && reco.memoryLimit > *container.Resources.MemoryLimit {
				return true
			}
		}
	}

	return false
}

// applyVerticalConstraints applies the container constraints from the PodAutoscaler spec to the
// recommendations. When the CPU limit must be removed from the live pod — autoscaler-wide in
// burstable mode, or per-container when ControlledValues is CPURequestsRemoveLimitsMemoryRequestsAndLimits —
// it stores removeLimitSentinel (-1) on that container's CPU limit so that:
//   - the ResourcesHash changes when the removal is toggled (triggering pod re-patches)
//   - hasLimitIncrease sees the sentinel and correctly identifies the transition as a limit increase
//   - patchContainerResources removes the CPU limit from the pod when it encounters the sentinel
func applyVerticalConstraints(verticalRecs *model.VerticalScalingValues, constraints *datadoghqcommon.DatadogPodAutoscalerConstraints, burstable bool) (limitErr, err error) {
	if verticalRecs == nil {
		return nil, nil
	}
	hasConstraints := constraints != nil && len(constraints.Containers) > 0
	if !hasConstraints && !burstable {
		return nil, nil
	}

	// Build constraint lookup and validate uniqueness (may be empty when constraints == nil).
	constraintsByName := make(map[string]*datadoghqcommon.DatadogPodAutoscalerContainerConstraints)
	var wildcardConstraint *datadoghqcommon.DatadogPodAutoscalerContainerConstraints
	if constraints != nil {
		for i := range constraints.Containers {
			c := &constraints.Containers[i]
			if c.Name == "*" {
				if wildcardConstraint != nil {
					return nil, autoscaling.NewConditionErrorf(autoscaling.ConditionReasonInvalidSpec, "duplicate wildcard (*) constraint in containers list")
				}
				wildcardConstraint = c
			} else {
				if _, exists := constraintsByName[c.Name]; exists {
					return nil, autoscaling.NewConditionErrorf(autoscaling.ConditionReasonInvalidSpec, "duplicate constraint for container %q", c.Name)
				}
				constraintsByName[c.Name] = c
			}
		}
	}

	modified := false
	var clampedContainers []string
	kept := make([]datadoghqcommon.DatadogPodAutoscalerContainerResources, 0, len(verticalRecs.ContainerResources))

	for _, cr := range verticalRecs.ContainerResources {
		// Resolve constraint: specific name > wildcard > none
		constraint, found := constraintsByName[cr.Name]
		if !found {
			constraint = wildcardConstraint
		}

		// removeCPULimit is true when the CPU limit must be deleted from the live pod.
		// It applies autoscaler-wide in burstable mode, and per-container when the
		// constraint's ControlledValues requests CPU-limit removal (resolved below).
		// The actual stamping happens once, after constraint processing.
		removeCPULimit := burstable

		if constraint != nil {
			// Enabled=false: drop this container's recommendations entirely
			if constraint.Enabled != nil && !*constraint.Enabled {
				modified = true
				continue
			}

			// Resolve which resources are controlled.
			// nil defaults to [cpu, memory]; empty list is equivalent to Enabled=false.
			controlled := constraint.ControlledResources
			if controlled == nil {
				controlled = []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory}
			}
			if len(controlled) == 0 {
				modified = true
				continue
			}

			// Remove resources not in the controlled list from requests and limits
			for name := range cr.Requests {
				if !slices.Contains(controlled, name) {
					delete(cr.Requests, name)
					modified = true
				}
			}
			for name := range cr.Limits {
				if !slices.Contains(controlled, name) {
					delete(cr.Limits, name)
					modified = true
				}
			}

			// ControlledValues=RequestsOnly: strip all limits
			if constraint.ControlledValues != nil && *constraint.ControlledValues == datadoghqcommon.DatadogPodAutoscalerContainerControlledValuesRequestsOnly {
				if len(cr.Limits) > 0 {
					cr.Limits = nil
					modified = true
				}
			}

			// ControlledValues=CPURequestsRemoveLimitsMemoryRequestsAndLimits: like burstable,
			// the CPU limit must be removed from the live pod (handled by the shared stamping below).
			if constraint.ControlledValues != nil &&
				*constraint.ControlledValues == datadoghqcommon.DatadogPodAutoscalerContainerControlledValuesCPURequestsRemoveLimitsMemoryRequestsAndLimits {
				removeCPULimit = true
			}

			// Resolve min/max bounds for clamping.
			// New top-level MinAllowed/MaxAllowed apply to both requests and limits.
			// Deprecated Requests.MinAllowed/MaxAllowed apply to requests only.
			reqMin, reqMax, limMin, limMax := resolveMinMaxBounds(constraint)

			// Clamp existing requests and limits to their respective bounds.
			// Track which containers were clamped for the VerticalScalingLimited condition.
			requestsClamped := clampResourceList(cr.Requests, reqMin, reqMax)
			limitsClamped := clampResourceList(cr.Limits, limMin, limMax)
			if requestsClamped || limitsClamped {
				clampedContainers = append(clampedContainers, cr.Name)
				modified = true
			}

			// Maintain invariant: limits >= requests for all resources where both exist.
			// Skip sentinel limits (negative) — they are internal markers, not values.
			for resourceName, reqQty := range cr.Requests {
				if limQty, hasLimit := cr.Limits[resourceName]; hasLimit && limQty.Sign() >= 0 && limQty.Cmp(reqQty) < 0 {
					cr.Limits[resourceName] = reqQty.DeepCopy()
					modified = true
				}
			}
		}

		// Stamp the CPU limit with removeLimitSentinel (-1) when it must be removed from the
		// live pod. Done after clamping/invariant so the sentinel value is never altered (both
		// skip negative quantities). This has three effects:
		//   1. The ResourcesHash changes when removal is toggled (pods get re-patched).
		//   2. hasLimitIncrease sees the sentinel, correctly identifying the transition
		//      to "no limit" as a limit increase (unlimited > any finite limit).
		//   3. patchContainerResources and buildContainerResourcePatch see the sentinel and remove
		//      the CPU limit from the pod instead of setting it (an absent entry would mean "leave untouched").
		if removeCPULimit {
			if cr.Limits == nil {
				cr.Limits = corev1.ResourceList{}
			}
			cr.Limits[corev1.ResourceCPU] = removeLimitSentinel.DeepCopy()
			modified = true
		}

		kept = append(kept, cr)
	}

	verticalRecs.ContainerResources = kept

	if modified {
		newHash, hashErr := autoscaling.ObjectHash(verticalRecs.ContainerResources)
		if hashErr != nil {
			return nil, autoscaling.NewConditionError(autoscaling.ConditionReasonRecommendationError,
				fmt.Errorf("failed to recompute resources hash after applying constraints: %w", hashErr))
		}
		verticalRecs.ResourcesHash = newHash
	}

	if len(clampedContainers) > 0 {
		limitErr = autoscaling.NewConditionErrorf(autoscaling.ConditionReasonLimitedByConstraint,
			"recommendation clamped to min/max bounds for containers: %s", strings.Join(clampedContainers, ", "))
	}

	return limitErr, nil
}

// applyForcedResources overlays the resources forced by the force-resources annotation on vertical
// values, before the constraints are applied: forced values are bounded by them like recommended ones.
// Only the forced requests and limits change; a forced container without a recommendation is added
// with its forced values only. The annotation is not validated when parsed, so only the usable values
// are overlaid: named containers, cpu and memory, strictly positive quantities. When a forced value
// conflicts with a recommended one, the forced value wins and the recommended one is adjusted so that
// the request never exceeds the limit. It returns the VerticalScalingLimited reason when something is
// forced.
func applyForcedResources(verticalRecs *model.VerticalScalingValues, forced []datadoghqcommon.DatadogPodAutoscalerContainerResources) (limitErr, err error) {
	if verticalRecs == nil {
		return nil, nil
	}

	var overridden []string
	for _, entry := range forced {
		forcedContainer, usable := usableForcedResources(entry)
		if !usable {
			continue
		}
		index := slices.IndexFunc(verticalRecs.ContainerResources, func(cr datadoghqcommon.DatadogPodAutoscalerContainerResources) bool {
			return cr.Name == forcedContainer.Name
		})
		if index < 0 {
			verticalRecs.ContainerResources = append(verticalRecs.ContainerResources, datadoghqcommon.DatadogPodAutoscalerContainerResources{Name: forcedContainer.Name})
			index = len(verticalRecs.ContainerResources) - 1
		}
		overlayResourceList(&verticalRecs.ContainerResources[index], forcedContainer)
		overridden = append(overridden, forcedContainer.Name)
	}
	if len(overridden) == 0 {
		return nil, nil
	}

	newHash, hashErr := autoscaling.ObjectHash(verticalRecs.ContainerResources)
	if hashErr != nil {
		return nil, autoscaling.NewConditionError(autoscaling.ConditionReasonRecommendationError,
			fmt.Errorf("failed to recompute resources hash after applying forced resources: %w", hashErr))
	}
	verticalRecs.ResourcesHash = newHash

	return autoscaling.NewConditionErrorf(autoscaling.ConditionReasonForcedByAnnotation,
		"resources overridden for containers %s by the %s annotation", strings.Join(overridden, ", "), model.ForceResourcesAnnotationKey), nil
}

// usableForcedResources keeps the forced values of one entry that can be overlaid: cpu and memory with
// a strictly positive quantity (a negative limit is the remove-limit sentinel). It reports false for an
// entry without a name or without any usable value.
func usableForcedResources(entry datadoghqcommon.DatadogPodAutoscalerContainerResources) (datadoghqcommon.DatadogPodAutoscalerContainerResources, bool) {
	usable := datadoghqcommon.DatadogPodAutoscalerContainerResources{Name: entry.Name}
	keep := func(list corev1.ResourceList) corev1.ResourceList {
		var kept corev1.ResourceList
		for name, qty := range list {
			if (name == corev1.ResourceCPU || name == corev1.ResourceMemory) && qty.Sign() > 0 {
				if kept == nil {
					kept = corev1.ResourceList{}
				}
				kept[name] = qty
			}
		}
		return kept
	}
	usable.Requests = keep(entry.Requests)
	usable.Limits = keep(entry.Limits)
	return usable, usable.Name != "" && (len(usable.Requests) > 0 || len(usable.Limits) > 0)
}

// overlayResourceList sets the forced requests and limits of one container on it, keeping the request
// below the limit: the forced side wins, the recommended side is adjusted.
func overlayResourceList(cr *datadoghqcommon.DatadogPodAutoscalerContainerResources, forced datadoghqcommon.DatadogPodAutoscalerContainerResources) {
	for name, qty := range forced.Requests {
		if cr.Requests == nil {
			cr.Requests = corev1.ResourceList{}
		}
		cr.Requests[name] = qty.DeepCopy()
	}
	for name, qty := range forced.Limits {
		if cr.Limits == nil {
			cr.Limits = corev1.ResourceList{}
		}
		cr.Limits[name] = qty.DeepCopy()
	}

	for name, req := range cr.Requests {
		lim, hasLimit := cr.Limits[name]
		// A negative limit is the remove-limit sentinel, meaning no limit at all.
		if !hasLimit || lim.Sign() < 0 || req.Cmp(lim) <= 0 {
			continue
		}
		if _, limitForced := forced.Limits[name]; limitForced {
			cr.Requests[name] = lim.DeepCopy()
		} else if _, requestForced := forced.Requests[name]; requestForced {
			cr.Limits[name] = req.DeepCopy()
		}
	}
}

// cappedRequest is a request that was above the limit its container ends up with.
type cappedRequest struct {
	resource corev1.ResourceName
	request  resource.Quantity
	limit    resource.Quantity
}

// capRequestsToLimits returns reco with its requests capped so that applying it to a container that has
// the current resources never leaves a request above its limit: Kubernetes rejects such a pod.
// applyVerticalConstraints cannot do it, as a recommendation without a limit (e.g.
// ControlledValues=RequestsOnly) keeps the limit of the container, which only the pod knows.
// Only the resources present in reco are checked. reco is not modified: its maps can be shared with the
// store. The capped requests are returned sorted by resource name.
func capRequestsToLimits(reco datadoghqcommon.DatadogPodAutoscalerContainerResources, current corev1.ResourceRequirements) (datadoghqcommon.DatadogPodAutoscalerContainerResources, []cappedRequest) {
	names := make([]corev1.ResourceName, 0, len(reco.Requests)+len(reco.Limits))
	for name := range reco.Requests {
		names = append(names, name)
	}
	for name := range reco.Limits {
		names = append(names, name)
	}
	slices.Sort(names)

	var capped []cappedRequest
	for _, name := range slices.Compact(names) {
		limit, hasLimit := reco.Limits[name]
		if !hasLimit {
			limit, hasLimit = current.Limits[name]
		}
		request, hasRequest := reco.Requests[name]
		if !hasRequest {
			request, hasRequest = current.Requests[name]
		}
		// A negative limit is the remove-limit sentinel, meaning no limit at all.
		if !hasLimit || !hasRequest || limit.Sign() < 0 || request.Cmp(limit) <= 0 {
			continue
		}
		capped = append(capped, cappedRequest{resource: name, request: request, limit: limit})
	}
	if len(capped) == 0 {
		return reco, nil
	}

	requests := make(corev1.ResourceList, len(reco.Requests)+len(capped))
	maps.Copy(requests, reco.Requests)
	for _, c := range capped {
		requests[c.resource] = c.limit.DeepCopy()
	}
	reco.Requests = requests
	return reco, capped
}

// containerResourceRequirements converts the CPU and memory of a workloadmeta container to Kubernetes
// resource requirements.
func containerResourceRequirements(r workloadmeta.ContainerResources) corev1.ResourceRequirements {
	toList := func(cpuPercent *float64, memoryBytes *uint64) corev1.ResourceList {
		list := corev1.ResourceList{}
		if cpuPercent != nil {
			// CPU is stored as a percentage of 1 CPU: 1% is 10 millicores.
			list[corev1.ResourceCPU] = *resource.NewMilliQuantity(int64(math.Round(*cpuPercent*10)), resource.DecimalSI)
		}
		if memoryBytes != nil {
			list[corev1.ResourceMemory] = *resource.NewQuantity(int64(*memoryBytes), resource.BinarySI)
		}
		return list
	}
	return corev1.ResourceRequirements{
		Requests: toList(r.CPURequest, r.MemoryRequest),
		Limits:   toList(r.CPULimit, r.MemoryLimit),
	}
}

// requestsAboveLimitsReason returns the VerticalScalingLimited reason when requests are capped to the
// limits of the containers of at least one pod, nil otherwise. When pods differ, the lowest limit is
// reported, then the highest request, so that the message does not depend on the order of the pods.
func requestsAboveLimitsReason(recommendation *model.VerticalScalingValues, pods []*workloadmeta.KubernetesPod) error {
	var details []string
	for _, reco := range recommendation.ContainerResources {
		lowest := map[corev1.ResourceName]cappedRequest{}
		for _, pod := range pods {
			if pod.DeletionTimestamp != nil {
				continue
			}
			// Non-sidecar init containers are included: the admission webhook patches them too.
			for _, containers := range [...][]workloadmeta.OrchestratorContainer{pod.Containers, pod.InitContainers} {
				for i := range containers {
					if containers[i].Name != reco.Name {
						continue
					}
					_, capped := capRequestsToLimits(reco, containerResourceRequirements(containers[i].Resources))
					for _, r := range capped {
						previous, found := lowest[r.resource]
						order := r.limit.Cmp(previous.limit)
						if !found || order < 0 || (order == 0 && r.request.Cmp(previous.request) > 0) {
							lowest[r.resource] = r
						}
					}
				}
			}
		}
		for _, name := range slices.Sorted(maps.Keys(lowest)) {
			r := lowest[name]
			details = append(details, fmt.Sprintf("%s (%s request %s, limit %s)", reco.Name, name, r.request.String(), r.limit.String()))
		}
	}
	if len(details) == 0 {
		return nil
	}
	return autoscaling.NewConditionErrorf(autoscaling.ConditionReasonLimitedByContainerLimit,
		"requests above the container limits are capped to the limits for containers: %s", strings.Join(details, ", "))
}

// resolveMinMaxBounds returns the effective min/max bounds for requests and limits.
// New top-level MinAllowed/MaxAllowed apply to both; deprecated Requests field applies to requests only.
func resolveMinMaxBounds(c *datadoghqcommon.DatadogPodAutoscalerContainerConstraints) (reqMin, reqMax, limMin, limMax corev1.ResourceList) {
	if len(c.MinAllowed) > 0 {
		reqMin = c.MinAllowed
		limMin = c.MinAllowed
	} else if c.Requests != nil {
		reqMin = c.Requests.MinAllowed
	}

	if len(c.MaxAllowed) > 0 {
		reqMax = c.MaxAllowed
		limMax = c.MaxAllowed
	} else if c.Requests != nil {
		reqMax = c.Requests.MaxAllowed
	}

	return
}

// clampResourceList clamps each resource quantity in the list to [min, max].
// Returns true if any values were modified.
// removeLimitSentinel entries are skipped: they are internal markers for downstream
// consumers (signalling "delete this limit from the pod") and must survive clamping.
func clampResourceList(rl corev1.ResourceList, minAllowed, maxAllowed corev1.ResourceList) bool {
	if rl == nil {
		return false
	}
	modified := false
	for name, qty := range rl {
		if isRemoveLimit(qty) { // preserve the remove-limit sentinel as-is
			continue
		}
		clamped := false
		if minQty, ok := minAllowed[name]; ok && qty.Cmp(minQty) < 0 {
			qty = minQty.DeepCopy()
			clamped = true
		}
		if maxQty, ok := maxAllowed[name]; ok && qty.Cmp(maxQty) > 0 {
			qty = maxQty.DeepCopy()
			clamped = true
		}
		if clamped {
			rl[name] = qty
			modified = true
		}
	}
	return modified
}

// shouldEvictDeferred returns true if the time since the last action is greater than the resize pending period, false otherwise
func shouldEvictDeferred(podAutoscaler *datadoghq.DatadogPodAutoscaler, now time.Time) bool {
	period := defaultResizePendingPeriod
	// If the DPA has a configured resize pending period, use that instead of the default
	if podAutoscaler.Spec.ApplyPolicy != nil && podAutoscaler.Spec.ApplyPolicy.Update != nil && podAutoscaler.Spec.ApplyPolicy.Update.ResizePendingPeriod > 0 {
		period = podAutoscaler.Spec.ApplyPolicy.Update.ResizePendingPeriod
	}

	if podAutoscaler.Status.Vertical == nil || podAutoscaler.Status.Vertical.LastAction == nil {
		return false
	}

	return now.Sub(podAutoscaler.Status.Vertical.LastAction.Time.Time) > time.Duration(period)*time.Second
}

// shouldFallbackToRollout returns true if a rollout should be triggered instead
// of continuing to attempt in-place resizing.
func shouldFallbackToRollout(toEvict []classifiedPod, hasInfeasible bool, podAutoscaler *datadoghq.DatadogPodAutoscaler, now time.Time, patchForbidden bool) bool {
	if patchForbidden || hasInfeasible {
		return true
	}

	delay := defaultRolloutFallbackDelay
	// If the DPA has a configured rollout fallback delay, use that instead of the default
	if podAutoscaler.Spec.ApplyPolicy != nil && podAutoscaler.Spec.ApplyPolicy.Update != nil && podAutoscaler.Spec.ApplyPolicy.Update.RolloutFallbackDelay > 0 {
		delay = podAutoscaler.Spec.ApplyPolicy.Update.RolloutFallbackDelay
	}

	threshold := time.Duration(delay) * time.Second
	for _, cp := range toEvict {
		if !cp.lastTransitionTime.IsZero() && now.Sub(cp.lastTransitionTime) > threshold {
			return true
		}
	}
	return false
}

// isRolloutRequired checks if a rollout is required for the podAutoscaler.
// A rollout is required when:
//
//	a) The global config flag (autoscaling.workload.in_place_vertical_scaling.enabled) is disabled, or
//	b) The DPA explicitly sets Strategy: TriggerRollout, or
//	c) Any runtime value is recommended for a container but not yet applied to all running pods
//
// pods is the current live pod list for the workload, used to check whether runtime values are already
// applied so we avoid triggering unnecessary rollouts (e.g. when only CPU changed).
func isRolloutRequired(autoscalerInternal *model.PodAutoscalerInternal, pods []*workloadmeta.KubernetesPod) bool {
	if !pkgconfigsetup.Datadog().GetBool("autoscaling.workload.in_place_vertical_scaling.enabled") {
		return true
	}
	// Runtime values are env vars that can only be applied to new pods via the
	// admission webhook — they cannot be updated on a running container via pods/resize.
	// Force the rollout path only when the recommended value differs from what is already on the pods.
	if sv := autoscalerInternal.ScalingValues(); sv.Vertical != nil {
		if hash, hasRuntime := computeRuntimeRecommendationID(sv.Vertical.ContainerResources); hasRuntime {
			if !runtimeRecommendationIDApplied(hash, pods) {
				return true
			}
		}
	}
	spec := autoscalerInternal.Spec()
	if spec == nil || spec.ApplyPolicy == nil || spec.ApplyPolicy.Update == nil {
		return false
	}
	return spec.ApplyPolicy.Update.Strategy == datadoghqcommon.DatadogPodAutoscalerTriggerRolloutUpdateStrategy
}

// computeRuntimeRecommendationID collects all non-nil Runtime values across container resources
// and returns a deterministic hash of the combined map, suitable for use as the runtime-rec-id
// annotation. Returns ("", false) when no container has runtime values.
func computeRuntimeRecommendationID(containerResources []datadoghqcommon.DatadogPodAutoscalerContainerResources) (string, bool) {
	runtimeValues := make(map[string]datadoghqcommon.DatadogPodAutoscalerContainerRuntimeValues)
	for _, cr := range containerResources {
		if cr.Runtime != nil {
			runtimeValues[cr.Name] = *cr.Runtime
		}
	}
	if len(runtimeValues) == 0 {
		return "", false
	}
	hash, err := autoscaling.ObjectHash(runtimeValues)
	if err != nil {
		log.Debugf("Failed to compute runtime recommendation ID hash: %v", err)
		return "", false
	}
	return hash, true
}

// runtimeRecommendationIDApplied returns true if all non-terminating pods already carry the expected
// runtime-rec-id annotation. Returns false if any pod is missing the annotation or has a different hash.
func runtimeRecommendationIDApplied(expectedHash string, pods []*workloadmeta.KubernetesPod) bool {
	if len(pods) == 0 {
		return false
	}
	for _, pod := range pods {
		if pod.DeletionTimestamp != nil {
			continue
		}
		if pod.Annotations[model.RuntimeRecommendationIDAnnotation] != expectedHash {
			return false
		}
	}
	return true
}

// getPodResizeStatus returns the resize status of pod and the LastTransitionTime
// of the condition that produced that status (zero if not condition-based).
func getPodResizeStatus(pod *workloadmeta.KubernetesPod, recommendationID string) (PodResizeStatus, time.Time) {
	if pod.Annotations[model.RecommendationIDAnnotation] != recommendationID {
		return PodResizeStatusNeedsPatch, time.Time{}
	}

	// A pod having the conditions PodResizePending and PodResizeInProgress are not mutually exclusive,
	// but usually a condition of PodResizeInProgress without an error reason means the pod is actively being resized.
	// Therefore we check for the PodResizeInProgress condition first, and if it's not present, we check for the PodResizePending condition.
	for _, condition := range pod.Conditions {
		if condition.Type == kubePodConditionResizeInProgress {
			if condition.Reason == kubePodConditionResizeInProgressReasonError {
				return PodResizeStatusError, condition.LastTransitionTime
			}
			return PodResizeStatusInProgress, condition.LastTransitionTime
		}
	}

	for _, condition := range pod.Conditions {
		if condition.Type == kubePodConditionResizePending {
			if condition.Reason == kubePodConditionResizePendingReasonInfeasible {
				return PodResizeStatusInfeasible, condition.LastTransitionTime
			}
			// If the reason is not Infeasible, it must be Deferred (ref: https://github.com/kubernetes/kubernetes/blob/42eb93b12fa6e9fd0e0da852cc01f13850ac5258/pkg/kubelet/status/status_manager.go#L289-L291)
			return PodResizeStatusDeferred, condition.LastTransitionTime
		}
	}

	return PodResizeStatusCompleted, time.Time{}
}

// isDisruptiveResize reports whether the recommendation changes a resource whose RestartContainer
// policy restarts a regular or sidecar init container. Other resizes happen in place and are not throttled.
func isDisruptiveResize(pod *workloadmeta.KubernetesPod, recommendation *model.VerticalScalingValues) bool {
	if recommendation == nil {
		return false
	}
	recoByName := recommendationsByContainer(recommendation)
	for c := range resizableContainers(pod) {
		cr, ok := recoByName[c.Name]
		if !ok {
			continue
		}
		cr, _ = capRequestsToLimits(cr, containerResourceRequirements(c.Resources))
		if c.ResizePolicy.CPURestartPolicy == string(corev1.RestartContainer) && cpuChanging(c.Resources, cr) {
			return true
		}
		if c.ResizePolicy.MemoryRestartPolicy == string(corev1.RestartContainer) && memoryChanging(c.Resources, cr) {
			return true
		}
	}
	return false
}

// recommendationsByContainer indexes the [datadoghqcommon.DatadogPodAutoscalerContainerResources] of a
// [model.VerticalScalingValues] by container name.
func recommendationsByContainer(recommendation *model.VerticalScalingValues) map[string]datadoghqcommon.DatadogPodAutoscalerContainerResources {
	recoByName := make(map[string]datadoghqcommon.DatadogPodAutoscalerContainerResources, len(recommendation.ContainerResources))
	for _, cr := range recommendation.ContainerResources {
		recoByName[cr.Name] = cr
	}
	return recoByName
}

// disruptionStabilizationPeriod returns how long after a container restarted a resize may restart it again. Zero disables the delay.
// It is the setting autoscaling.workload.in_place_vertical_scaling.disruption_stabilization_period.
func disruptionStabilizationPeriod() time.Duration {
	return pkgconfigsetup.Datadog().GetDuration("autoscaling.workload.in_place_vertical_scaling.disruption_stabilization_period")
}

// restartingResizeDelay returns how long the resize of the pod must wait, so that a container is restarted
// by a resize at most once per period and the kubelet does not back off its restarts.
//
// A container waits for the period after its previous instance terminated. A container that never terminated does not wait:
// the kubelet backs off only the restarts that follow a termination, so the first one is cheap.
// The status of a container lags behind a resize that restarts it, so a resize that is in progress counts as a termination.
// A container does not wait either when it was OOMKilled and the resize raises its memory.
func restartingResizeDelay(pod *workloadmeta.KubernetesPod, recommendation *model.VerticalScalingValues, now time.Time, period time.Duration) time.Duration {
	recoByName := recommendationsByContainer(recommendation)
	resizeStartedAt := resizeInProgressSince(pod)
	var delay time.Duration
	for c := range resizableContainers(pod) {
		cr, ok := recoByName[c.Name]
		if !ok {
			continue
		}
		restartedAt := c.LastTerminatedFinishedAt
		if resizeStartedAt.After(restartedAt) {
			restartedAt = resizeStartedAt
		}
		if restartedAt.IsZero() {
			continue
		}
		// Decide on the resources that the patch sends, not on the recommended ones.
		cr, _ = capRequestsToLimits(cr, containerResourceRequirements(c.Resources))
		cpuRestarts := c.ResizePolicy.CPURestartPolicy == string(corev1.RestartContainer) && cpuChanging(c.Resources, cr)
		memoryRestarts := c.ResizePolicy.MemoryRestartPolicy == string(corev1.RestartContainer) && memoryChanging(c.Resources, cr)
		if !cpuRestarts && !memoryRestarts {
			continue
		}
		// The recommendation that raises the memory of an OOMKilled container is the answer to the kill, so it does not wait.
		// It does not matter whether the memory or the CPU restarts the container: the raise is in the same resize.
		// The kill must not predate the resize in progress: that resize is already the answer to it.
		oomIsLatest := !c.LastTerminatedFinishedAt.Before(resizeStartedAt)
		if c.LastTerminatedReason == "OOMKilled" && oomIsLatest && memoryIncreasing(c.Resources, cr) {
			continue
		}
		delay = max(delay, restartedAt.Add(period).Sub(now))
	}
	return delay
}

// resizeInProgressSince returns when the kubelet began the resize of the pod that is in progress, or zero when there is none.
// A resize that failed is not in progress.
// The kubelet sets one condition, but the API server does not forbid more: the latest one counts.
func resizeInProgressSince(pod *workloadmeta.KubernetesPod) time.Time {
	var since time.Time
	for _, condition := range pod.Conditions {
		if condition.Type == kubePodConditionResizeInProgress && condition.Reason != kubePodConditionResizeInProgressReasonError &&
			condition.LastTransitionTime.After(since) {
			since = condition.LastTransitionTime
		}
	}
	return since
}

// memoryIncreasing reports whether reco raises the container's memory request or limit.
//
// Either counts, and not only the limit, because the kernel kills a container with the reason OOMKilled in two cases:
// when it uses more memory than its limit, and when the node runs out of memory, whatever its limit is.
// A higher limit answers the first, and a higher request answers the second, as the kernel is less likely to kill
// a container the more memory that it requests. The status of the container does not say which of them killed it,
// so each of them lets the resize go ahead.
func memoryIncreasing(current workloadmeta.ContainerResources, reco datadoghqcommon.DatadogPodAutoscalerContainerResources) bool {
	raised := func(currentBytes *uint64, recoBytes int64) bool {
		return currentBytes != nil && recoBytes > int64(*currentBytes)
	}
	// A container without a memory request has none to raise, but a request is more memory than none: the kernel kills
	// first the containers that request the least. A container without a limit is not limited, so a limit is less memory.
	if q, ok := reco.Requests[corev1.ResourceMemory]; ok && (raised(current.MemoryRequest, q.Value()) || (current.MemoryRequest == nil && q.Sign() > 0)) {
		return true
	}
	if q, ok := reco.Limits[corev1.ResourceMemory]; ok && raised(current.MemoryLimit, q.Value()) {
		return true
	}
	return false
}

// cpuChanging reports whether reco changes the container's CPU request or limit, compared in
// millicores to avoid float equality across the two code paths.
func cpuChanging(current workloadmeta.ContainerResources, reco datadoghqcommon.DatadogPodAutoscalerContainerResources) bool {
	// CPURequest/CPULimit are stored as percentage of 1 CPU (0–100*numCPU); multiply by 10 to get millicores.
	cpuMilliChanged := func(currentCPUPercent *float64, recoMillis int64) bool {
		if currentCPUPercent == nil {
			return true
		}
		return int64(*currentCPUPercent*10+0.5) != recoMillis
	}
	if q, ok := reco.Requests[corev1.ResourceCPU]; ok && cpuMilliChanged(current.CPURequest, q.MilliValue()) {
		return true
	}
	if q, ok := reco.Limits[corev1.ResourceCPU]; ok && cpuMilliChanged(current.CPULimit, q.MilliValue()) {
		return true
	}
	return false
}

// memoryChanging reports whether reco changes the container's memory request or limit.
func memoryChanging(current workloadmeta.ContainerResources, reco datadoghqcommon.DatadogPodAutoscalerContainerResources) bool {
	memBytesChanged := func(currentBytes *uint64, recoBytes int64) bool {
		if currentBytes == nil {
			return true
		}
		return int64(*currentBytes) != recoBytes
	}
	if q, ok := reco.Requests[corev1.ResourceMemory]; ok && memBytesChanged(current.MemoryRequest, q.Value()) {
		return true
	}
	if q, ok := reco.Limits[corev1.ResourceMemory]; ok && memBytesChanged(current.MemoryLimit, q.Value()) {
		return true
	}
	return false
}

// countDisruptedPods counts pods that are unavailable or mid-resize. In-flight resizes count even
// while Ready, since a RestartContainer resize stays Ready while Deferred/InProgress.
func countDisruptedPods(podsByResizeStatus map[PodResizeStatus][]classifiedPod) int {
	disrupted := 0
	for status, cps := range podsByResizeStatus {
		for _, cp := range cps {
			if (status == PodResizeStatusNeedsPatch || status == PodResizeStatusCompleted) && cp.pod.Ready {
				continue
			}
			disrupted++
		}
	}
	return disrupted
}

// allowedDisruptions returns how many more pods may be disrupted this sync to stay within budget.
func allowedDisruptions(configured int, alreadyDisrupted int) int {
	pct := pkgconfigsetup.Datadog().GetInt("autoscaling.workload.in_place_vertical_scaling.disruption_tolerance_percent")
	tolerance := int(float64(configured) * float64(pct) / 100.0)
	// Allow one disruption when a healthy workload's tolerance truncates to 0, so low-replica
	// workloads can still make progress.
	if tolerance == 0 && alreadyDisrupted == 0 && configured > 0 {
		return 1
	}
	return max(0, tolerance-alreadyDisrupted)
}

func fromAutoscalerToContainerResourcePatches(
	autoscalerInternal *model.PodAutoscalerInternal,
	pod *workloadmeta.KubernetesPod,
) (containers []workloadpatcher.ContainerResourcePatch, initContainers []workloadpatcher.ContainerResourcePatch) {
	containersResources := autoscalerInternal.ScalingValues().Vertical.ContainerResources

	// Build a map from container name to container resources.
	recoByName := make(map[string]datadoghqcommon.DatadogPodAutoscalerContainerResources, len(containersResources))
	for _, cr := range containersResources {
		recoByName[cr.Name] = cr
	}

	// Build regular container patches in API server pod container order.
	containers = make([]workloadpatcher.ContainerResourcePatch, 0, len(pod.Containers))
	for _, c := range pod.Containers {
		cr, ok := recoByName[c.Name]
		if !ok {
			continue
		}
		cr, _ = capRequestsToLimits(cr, containerResourceRequirements(c.Resources))
		containers = append(containers, buildContainerResourcePatch(cr))
	}

	// Build sidecar init container patches in API server pod initContainer order.
	// Skip non-sidecar init containers because they do not run after pod startup.
	for _, c := range pod.InitContainers {
		if !isSidecarInitContainer(c) {
			continue
		}
		cr, ok := recoByName[c.Name]
		if !ok {
			continue
		}
		cr, _ = capRequestsToLimits(cr, containerResourceRequirements(c.Resources))
		initContainers = append(initContainers, buildContainerResourcePatch(cr))
	}

	return containers, initContainers
}

// buildContainerResourcePatch converts constrained container resources to a pods/resize patch.
// Burstable mode needs no special case: applyVerticalConstraints already stamped removeLimitSentinel
// on the CPU limit.
func buildContainerResourcePatch(cr datadoghqcommon.DatadogPodAutoscalerContainerResources) workloadpatcher.ContainerResourcePatch {
	patch := workloadpatcher.ContainerResourcePatch{
		Name:     cr.Name,
		Requests: resourceListToStringMap(cr.Requests),
		Limits:   resourceListToStringMap(cr.Limits),
	}
	// pods/resize rejects removeLimitSentinel (-1), so it is sent as a deletion.
	for name, qty := range cr.Limits {
		if isRemoveLimit(qty) {
			delete(patch.Limits, string(name))
			patch.LimitsToDelete = append(patch.LimitsToDelete, string(name))
		}
	}
	return patch
}

// resourceListToStringMap converts a corev1.ResourceList to the string map expected by
// ContainerResourcePatch, including only resources that are actually set.
func resourceListToStringMap(rl corev1.ResourceList) map[string]string {
	if len(rl) == 0 {
		return nil
	}
	m := make(map[string]string, len(rl))
	for name, qty := range rl {
		m[string(name)] = qty.String()
	}
	return m
}

// resizableContainers yields the pod's regular containers, then its sidecar init containers:
// the containers that keep running after startup and can be resized in place.
func resizableContainers(pod *workloadmeta.KubernetesPod) iter.Seq[workloadmeta.OrchestratorContainer] {
	return func(yield func(workloadmeta.OrchestratorContainer) bool) {
		for _, c := range pod.Containers {
			if !yield(c) {
				return
			}
		}
		for _, c := range pod.InitContainers {
			if isSidecarInitContainer(c) && !yield(c) {
				return
			}
		}
	}
}

func isSidecarInitContainer(c workloadmeta.OrchestratorContainer) bool {
	return c.RestartPolicy == string(corev1.ContainerRestartPolicyAlways)
}
