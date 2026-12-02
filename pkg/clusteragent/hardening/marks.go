// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver

package hardening

import (
	"context"
	"encoding/json"
	"slices"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

const (
	// EnabledLabel on a pod template routes its pods to the hardening webhook.
	EnabledLabel = "hardening.datadoghq.com/enabled"
	// PoliciesAnnotation on a pod template holds its Marks.
	PoliciesAnnotation = "hardening.datadoghq.com/policies"
	// AppliedAnnotation on a pod records what the webhook did for each
	// policy and container.
	AppliedAnnotation = "hardening.datadoghq.com/applied"
	// ExcludedAnnotation on a Deployment holds the Exclusions the leader recorded.
	ExcludedAnnotation = "hardening.datadoghq.com/excluded"
	// ChangedAnnotation on a Deployment maps each policy to when the leader last
	// changed the Deployment's template for it in a change that counts toward
	// the hourly cap, so that a new leader rebuilds the pace from it.
	ChangedAnnotation = "hardening.datadoghq.com/changed"
	// Acknowledged unmarks survive a leader change and removal of an exclusion.
	acknowledgedUnmarksAnnotation = "hardening.datadoghq.com/acknowledged-unmarks"
	// OptOutAnnotation set to "true" on a Deployment removes every policy
	// from it, for good. Only a person sets it.
	OptOutAnnotation = "hardening.datadoghq.com/opt-out"
	// AppliedUnknown is the AppliedAnnotation value for a policy the replica
	// serving the webhook has not loaded.
	AppliedUnknown = "skipped: unknown policy"
	// AppliedInactive is the AppliedAnnotation value for a policy the replica
	// serving the webhook holds as stopped or not listing this cluster.
	AppliedInactive = "skipped: the policy is stopped or does not list this cluster"
	// AppliedOK is the AppliedAnnotation value for a container the webhook hardened.
	AppliedOK = "applied"
)

// Marks maps a policy id to the containers it hardens in a pod template. A
// policy with no container is one the leader unmarked itself, which tells
// it apart from a mark someone else removed.
type Marks map[string][]string

// ParseMarks decodes a PoliciesAnnotation value; an invalid one has no marks.
func ParseMarks(v string) Marks {
	m := Marks{}
	if v != "" {
		_ = json.Unmarshal([]byte(v), &m)
	}
	return m
}

// hardening reports whether any policy hardens a container.
func (m Marks) hardening() bool {
	for _, containers := range m {
		if len(containers) > 0 {
			return true
		}
	}
	return false
}

func (m Marks) encode() string {
	raw, _ := json.Marshal(m)
	return string(raw)
}

// Exclusion records that a policy must not mark containers of a Deployment
// again: the leader reverted them (ReasonRolledBack), or someone removed the
// mark (ReasonRemoved). No container means every container.
type Exclusion struct {
	Policy     string    `json:"policy"`
	Containers []string  `json:"containers,omitempty"`
	Reason     string    `json:"reason"`
	At         time.Time `json:"at"`
}

const (
	// ReasonRolledBack is an Exclusion the leader recorded when it reverted a failed rollout.
	ReasonRolledBack = "rolled_back"
	// ReasonRemoved is an Exclusion the leader recorded when someone removed its mark.
	ReasonRemoved = "removed"
)

func parseExclusions(v string) []Exclusion {
	var list []Exclusion
	if v != "" {
		_ = json.Unmarshal([]byte(v), &list)
	}
	return list
}

func encodeExclusions(list []Exclusion) string {
	raw, _ := json.Marshal(list)
	return string(raw)
}

func excludes(list []Exclusion, policy, container string) bool {
	return slices.ContainsFunc(list, func(e Exclusion) bool {
		return e.Policy == policy && (len(e.Containers) == 0 || slices.Contains(e.Containers, container))
	})
}

// revertsSince counts the policy's reverts recorded after t.
func revertsSince(list []Exclusion, policy string, t time.Time) int {
	n := 0
	for _, e := range list {
		if e.Policy == policy && e.Reason == ReasonRolledBack && e.At.After(t) {
			n++
		}
	}
	return n
}

// parseChanged decodes a ChangedAnnotation value; an invalid one records no change.
func parseChanged(v string) map[string]time.Time {
	var changed map[string]time.Time
	if err := json.Unmarshal([]byte(v), &changed); err != nil || changed == nil {
		return map[string]time.Time{}
	}
	return changed
}

// AppliedKey is the AppliedAnnotation key of a policy on a container.
func AppliedKey(policy, container string) string {
	return policy + "/" + container
}

// appliedResults decodes a pod's AppliedAnnotation; a pod the webhook never saw has none.
func appliedResults(p *corev1.Pod) map[string]string {
	var results map[string]string
	_ = json.Unmarshal([]byte(p.Annotations[AppliedAnnotation]), &results)
	return results
}

// patchMarks sets d's template marks, with the label when one hardens a
// container, and, unless exclusions is nil, its exclusions.
func (c *Controller) patchMarks(ctx context.Context, d *appsv1.Deployment, marks Marks, exclusions []Exclusion) error {
	var annotations map[string]any
	if exclusions != nil {
		annotations = map[string]any{ExcludedAnnotation: encodeExclusions(exclusions)}
	}
	return c.patchMarksWith(ctx, d, marks, annotations, false)
}

// patchExclusions sets d's exclusions, and nothing in its template.
func (c *Controller) patchExclusions(ctx context.Context, d *appsv1.Deployment, exclusions []Exclusion) error {
	return c.patch(ctx, d, types.MergePatchType, map[string]any{"metadata": map[string]any{
		"resourceVersion": d.ResourceVersion,
		"annotations":     map[string]any{ExcludedAnnotation: encodeExclusions(exclusions)},
	}}, false)
}

// patchPaced sets d's template marks in a change that counts toward p's
// hourly cap, and counts it in pc. It records the change on d in the same
// patch, so that a new leader counts it too.
func (c *Controller) patchPaced(ctx context.Context, p *Policy, pc *pacing, d *appsv1.Deployment, marks Marks, now time.Time) error {
	changed := parseChanged(d.Annotations[ChangedAnnotation])
	changed[p.ID] = now
	raw, err := json.Marshal(changed)
	if err != nil {
		return err
	}
	if err := c.patchMarksWith(ctx, d, marks, map[string]any{ChangedAnnotation: string(raw)}, false); err != nil {
		return err
	}
	pc.count(d, now)
	return nil
}

// updateAcknowledgedUnmarks tracks controller-removed containers until they
// are marked again, so older ReplicaSets cannot turn those unmarks into exclusions.
func updateAcknowledgedUnmarks(d *appsv1.Deployment, marks Marks) (any, bool) {
	raw := d.Annotations[acknowledgedUnmarksAnnotation]
	acknowledged := ParseMarks(raw)
	if acknowledged == nil {
		acknowledged = Marks{}
	}
	changed := false
	for policy, containers := range acknowledged {
		remaining := slices.DeleteFunc(slices.Clone(containers), func(name string) bool { return slices.Contains(marks[policy], name) })
		if len(remaining) == len(containers) {
			continue
		}
		changed = true
		if len(remaining) == 0 {
			delete(acknowledged, policy)
		} else {
			acknowledged[policy] = remaining
		}
	}
	for policy, containers := range ParseMarks(d.Spec.Template.Annotations[PoliciesAnnotation]) {
		for _, name := range containers {
			if !slices.Contains(marks[policy], name) && !slices.Contains(acknowledged[policy], name) {
				acknowledged[policy] = append(acknowledged[policy], name)
				changed = true
			}
		}
	}
	if len(acknowledged) == 0 {
		return nil, changed
	}
	return acknowledged.encode(), changed
}

// patchMarksWith also sets d's annotations, unless nil. It carries the
// resourceVersion the marks were read from, so a concurrent change fails with
// a conflict instead of being overwritten.
func (c *Controller) patchMarksWith(ctx context.Context, d *appsv1.Deployment, marks Marks, annotations map[string]any, dryRun bool) error {
	if !dryRun {
		if value, changed := updateAcknowledgedUnmarks(d, marks); changed {
			if annotations == nil {
				annotations = map[string]any{}
			}
			annotations[acknowledgedUnmarksAnnotation] = value
		}
	}
	var label, annotation any // null removes the key in a merge patch
	if marks.hardening() {
		label = "true"
	}
	if len(marks) > 0 {
		annotation = marks.encode()
	}
	metadata := map[string]any{"resourceVersion": d.ResourceVersion}
	if annotations != nil {
		metadata["annotations"] = annotations
	}
	return c.patch(ctx, d, types.MergePatchType, map[string]any{
		"metadata": metadata,
		"spec": map[string]any{"template": map[string]any{"metadata": map[string]any{
			"labels":      map[string]any{EnabledLabel: label},
			"annotations": map[string]any{PoliciesAnnotation: annotation},
		}}},
	}, dryRun)
}

func (c *Controller) patch(ctx context.Context, d *appsv1.Deployment, pt types.PatchType, body any, dryRun bool) error {
	data, err := json.Marshal(body)
	if err != nil {
		return err
	}
	opts := metav1.PatchOptions{FieldManager: fieldManager}
	if dryRun {
		opts.DryRun = []string{metav1.DryRunAll}
	}
	_, err = c.client.AppsV1().Deployments(d.Namespace).Patch(ctx, d.Name, pt, data, opts)
	if !dryRun {
		c.metrics.countAPIError(opPatchDeployment, err)
	}
	return err
}
