// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver

package schedulergoodput

import (
	"fmt"
	"sort"
	"time"

	corev1 "k8s.io/api/core/v1"

	"github.com/DataDog/datadog-agent/comp/core/tagger/tags"
	kubernetesresourceparsers "github.com/DataDog/datadog-agent/comp/core/workloadmeta/collectors/util/kubernetes_resource_parsers"
	gpuutil "github.com/DataDog/datadog-agent/pkg/util/gpu"
)

const (
	waitingMetric       = "gpu.scheduling.waiting_time"
	fullyAdmittedMetric = "gpu.scheduling.fully_admitted_time"
	secondsPerHour      = 3600.0
)

// reasonCategory is the general category of a badput reason, shared by every
// scheduler and submitted as reason. The scheduler's own reason is a plain
// string, submitted as scheduler_reason.
type reasonCategory string

const (
	quotaOrCapacity        reasonCategory = "quota_or_capacity"
	placementOrTopology    reasonCategory = "placement_or_topology"
	configurationOrRequest reasonCategory = "configuration_or_request"
	preemptionOrReclaim    reasonCategory = "preemption_or_reclaim"
	startupOrSystem        reasonCategory = "startup_or_system"
	otherOrUnknown         reasonCategory = "other_or_unknown"
)

// category is the metric a workload contributes to while it is in a state.
type category int

const (
	categoryNone category = iota
	categoryBadput
	categoryFullyAdmitted
)

// observation is a workload as seen on one run.
type observation struct {
	state    string
	category category
	gpus     float64
	gpuType  string
	// tags identify the workload and its queue.
	tags []string
	// reason is the raw reason of a badput state (scheduler_reason), and cause
	// its general category (reason).
	reason string
	cause  reasonCategory
	// finished is true once the workload completed: it contributes its last
	// interval and is not tracked any longer.
	finished bool
	// finishedAt is when the workload, or its last pod, completed. It cuts the
	// last interval.
	finishedAt time.Time
	// recoveredAt is when a Kueue Workload became ready again after waiting to
	// recover (PodsReady=True, Recovered), which ends its recovery badput.
	recoveredAt time.Time
	// ownerFinishedAt is when the owning Job of a KAI PodGroup completed or
	// failed, which can be later than its last pod.
	ownerFinishedAt time.Time

	// queue and localQueue are the Kueue queues of a Workload, kept to hold its
	// ClusterQueue when it cannot be resolved for a moment.
	queue      string
	localQueue string
	// skipInterval is true when the state of the workload is unknown for the
	// interval that ends at this run, which then contributes nothing.
	skipInterval bool
}

// contribution is the GPU time of one workload over the interval since the
// previous run, attributed to the state it was in at the start of the interval.
type contribution struct {
	// uid and state are the workload and the state it was in.
	uid      string
	state    string
	category category
	gpus     float64
	seconds  float64
	tags     []string
	gpuType  string
	reason   string
	cause    reasonCategory
}

// cutoffFunc returns when the interval since previousRun ends for a workload
// whose state changed from previous to current, if it ends before the run.
type cutoffFunc func(previous, current observation, previousRun time.Time) (time.Time, bool)

// tracker keeps the observations of the previous run and computes the
// contributions of the next one. It samples each workload at every run and
// holds its state until the next one: a workload only contributes fully
// admitted time for an interval that started with it fully runnable, so
// badput never stops before the workload is seen runnable.
type tracker struct {
	previous    map[string]observation
	previousRun time.Time
	cutoff      cutoffFunc
}

func newTracker(cutoff cutoffFunc) *tracker {
	return &tracker{cutoff: cutoff}
}

// reset forgets the baseline, so that the next run does not attribute an
// interval whose state was not observed.
func (t *tracker) reset() {
	t.previous = nil
	t.previousRun = time.Time{}
}

// tracked returns the observation of the previous run of a workload.
func (t *tracker) tracked(uid string) (observation, bool) {
	o, found := t.previous[uid]
	return o, found
}

// update records the observations of a run and returns the contributions of
// the interval since the previous one. now must carry a monotonic reading, so
// that a change of the wall clock cannot make an interval negative.
func (t *tracker) update(current map[string]observation, now time.Time) []contribution {
	var contributions []contribution
	if t.previous != nil {
		if elapsed := now.Sub(t.previousRun).Seconds(); elapsed > 0 {
			contributions = t.contributions(current, elapsed)
		}
	}

	next := make(map[string]observation, len(current))
	for uid, o := range current {
		// A finished workload contributed its last interval. A workload that
		// disappeared is dropped without one, as when it was deleted is unknown.
		if !o.finished {
			o.skipInterval = false
			next[uid] = o
		}
	}
	t.previous = next
	t.previousRun = now
	return contributions
}

func (t *tracker) contributions(current map[string]observation, elapsed float64) []contribution {
	uids := make([]string, 0, len(current))
	for uid := range current {
		uids = append(uids, uid)
	}
	sort.Strings(uids)

	var contributions []contribution
	for _, uid := range uids {
		previous, found := t.previous[uid]
		if !found || previous.category == categoryNone || previous.gpus <= 0 || current[uid].skipInterval {
			continue
		}
		seconds := elapsed
		if cutoff, ok := t.cutoff(previous, current[uid], t.previousRun); ok {
			// Clamped to the interval, in case the API server and Agent clocks disagree.
			seconds = min(max(cutoff.Sub(t.previousRun).Seconds(), 0), elapsed)
		}
		contributions = append(contributions, contribution{
			uid:      uid,
			state:    previous.state,
			category: previous.category,
			gpus:     previous.gpus,
			seconds:  seconds,
			tags:     previous.tags,
			gpuType:  previous.gpuType,
			reason:   previous.reason,
			cause:    previous.cause,
		})
	}
	return contributions
}

// point is one metric value to submit.
type point struct {
	metric string
	value  float64
	tags   []string
}

// points returns the metric values of the contributions, in GPU-hours, one
// series per workload and metric, with the extra tags added. Both metrics are
// submitted for each workload, the other one as 0, so that the goodput of a
// group whose workloads all wait, or all run, is 0 or 1 rather than missing.
// Only badput carries the reason.
func points(contributions []contribution, extraTags []string) []point {
	var out []point
	for _, c := range contributions {
		pointTags := make([]string, 0, len(c.tags)+len(extraTags)+1)
		pointTags = append(append(pointTags, c.tags...), extraTags...)
		if c.gpuType != "" {
			pointTags = append(pointTags, tags.GPUType+":"+c.gpuType)
		}
		hours := c.gpus * c.seconds / secondsPerHour
		if c.category == categoryBadput {
			cause := c.cause
			if cause == "" {
				cause = otherOrUnknown
			}
			badputTags := append(append([]string{}, pointTags...), "reason:"+string(cause))
			if c.reason != "" {
				badputTags = append(badputTags, "scheduler_reason:"+c.reason)
			}
			out = append(out, point{waitingMetric, hours, badputTags}, point{fullyAdmittedMetric, 0, pointTags})
			continue
		}
		out = append(out, point{fullyAdmittedMetric, hours, pointTags}, point{waitingMetric, 0, pointTags})
	}
	return out
}

// podGPUs returns the GPU request of a pod (see kubernetesresourceparsers.PodGPUs).
// The Kueue pod templates go through the same PodGPUs and GPUModel at parse
// time, so both paths count GPUs the same way.
func podGPUs(spec *corev1.PodSpec) (float64, error) {
	containers, err := containerGPUs(spec.Containers)
	if err != nil {
		return 0, err
	}
	initContainers, err := containerGPUs(spec.InitContainers)
	if err != nil {
		return 0, err
	}
	return kubernetesresourceparsers.PodGPUs(containers, initContainers), nil
}

func containerGPUs(containers []corev1.Container) ([]kubernetesresourceparsers.ContainerGPUs, error) {
	gpus := make([]kubernetesresourceparsers.ContainerGPUs, 0, len(containers))
	for i := range containers {
		container := &containers[i]
		var total float64
		for _, name := range gpuutil.GPUResourceNames {
			// Kubernetes defaults the request of an extended resource to its
			// limit, and requires them to match.
			quantity, found := container.Resources.Requests[corev1.ResourceName(name)]
			if !found {
				quantity, found = container.Resources.Limits[corev1.ResourceName(name)]
			}
			if !found {
				continue
			}
			if quantity.Sign() < 0 {
				return nil, fmt.Errorf("negative %s quantity %s", name, quantity.String())
			}
			total += quantity.AsApproximateFloat64()
		}
		sidecar := container.RestartPolicy != nil && *container.RestartPolicy == corev1.ContainerRestartPolicyAlways
		gpus = append(gpus, kubernetesresourceparsers.ContainerGPUs{GPUs: total, Sidecar: sidecar})
	}
	return gpus, nil
}

// podGPUModel returns the GPU model that a pod explicitly requires, or "" (see
// kubernetesresourceparsers.GPUModel).
func podGPUModel(spec *corev1.PodSpec) string {
	var termModels [][]string
	if affinity := spec.Affinity; affinity != nil && affinity.NodeAffinity != nil && affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution != nil {
		for _, term := range affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms {
			var models []string
			for _, expression := range term.MatchExpressions {
				if expression.Key == gpuutil.GFDProductLabel && expression.Operator == corev1.NodeSelectorOpIn {
					models = expression.Values
					break
				}
			}
			termModels = append(termModels, models)
		}
	}
	return kubernetesresourceparsers.GPUModel(spec.NodeSelector, termModels)
}

// single returns the only value of a list, or "" when it is empty, has an
// unknown ("") value, or has different values.
func single(values []string) string {
	if len(values) == 0 {
		return ""
	}
	for _, value := range values {
		if value == "" || value != values[0] {
			return ""
		}
	}
	return values[0]
}

// distinctKnown returns the number of distinct known ("" excluded) values.
func distinctKnown(values []string) int {
	seen := map[string]struct{}{}
	for _, value := range values {
		if value != "" {
			seen[value] = struct{}{}
		}
	}
	return len(seen)
}
