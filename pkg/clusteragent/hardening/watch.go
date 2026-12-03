// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver

package hardening

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
)

// watch follows a Deployment p marks. It removes the containers an emergency
// stop covers at once, and those an exception covers at the usual pace. It
// reverts a rollout the leader started that failed, and reports any later
// failure as degraded. It reports whether the Deployment is currently failing.
func (c *Controller) watch(ctx context.Context, p *Policy, pc *pacing, exc *ExceptionSet, d *appsv1.Deployment, containers []string, touched map[types.UID]bool, sum *passSummary, now time.Time) (bool, error) {
	if stopped := covered(containers, d, func(ctr *corev1.Container) bool {
		return exc != nil && exc.Stops(c.store.ClusterID(), d.Namespace, d.Name, ctr.Name, ctr.Image)
	}); len(stopped) > 0 {
		return false, c.exempt(ctx, p, d, containers, stopped, touched, "an emergency stop")
	}
	// Before failures: exempting a degraded Deployment is how a team clears its pause.
	if exempt := covered(containers, d, func(ctr *corev1.Container) bool {
		return exc != nil && exc.Exempts(d.Namespace, d.Name, ctr.Name, ctr.Image)
	}); len(exempt) > 0 && pc.hourlyLeft(p, now) > 0 {
		pc.changed = append(pc.changed, now)
		return false, c.exempt(ctx, p, d, containers, exempt, touched, "an exception")
	}
	history, err := c.replicaSets(ctx, d)
	if err != nil {
		return false, err
	}
	current := currentReplicaSet(history, d)
	pods := c.podsOf(d, current)
	applied := !rolloutInProgress(d) && unhardened(d, p, containers, pods) == ""
	if applied {
		delete(pc.members, d.UID)
	}

	previous := leaderRolloutBase(history, d, current)
	failureTargets := containers
	if previous != nil {
		marked := ParseMarks(previous.Annotations[PoliciesAnnotation])[p.ID]
		failureTargets = slices.DeleteFunc(slices.Clone(containers), func(ctr string) bool {
			return slices.Contains(marked, ctr)
		})
	}
	if len(failureTargets) > 0 {
		if problem, at := failure(d, p, failureTargets, pods, now); problem != "" {
			if previous != nil {
				pc.onRevert(p, d)
				sum.reverts++
				return true, c.revert(ctx, p, d, containers, failureTargets, problem, touched, now)
			}
			c.reportDegraded(p, d, problem, at, sum)
			return true, nil
		}
	}
	if applied {
		c.report(p.ID, d, "applied", "")
	}
	return false, nil
}

// covered returns the marked containers of d's template that match.
func covered(containers []string, d *appsv1.Deployment, match func(*corev1.Container) bool) []string {
	return slices.DeleteFunc(slices.Clone(containers), func(name string) bool {
		ctr := FindContainer(&d.Spec.Template.Spec, name)
		return ctr == nil || !match(ctr)
	})
}

// exempt removes containers from p's mark on d, leaving an empty entry when
// none is left, so the removal is told apart from someone else's.
func (c *Controller) exempt(ctx context.Context, p *Policy, d *appsv1.Deployment, containers, removed []string, touched map[types.UID]bool, by string) error {
	marks := ParseMarks(d.Spec.Template.Annotations[PoliciesAnnotation])
	marks[p.ID] = slices.DeleteFunc(slices.Clone(containers), func(ctr string) bool { return slices.Contains(removed, ctr) })
	if err := c.patchMarks(ctx, d, marks, nil); err != nil {
		return err
	}
	touched[d.UID] = true
	c.reportContainers(p.ID, d, removed, "exempted", fmt.Sprintf("%s covers %v", by, removed))
	return nil
}

func (c *Controller) reportDegraded(p *Policy, d *appsv1.Deployment, problem string, at time.Time, sum *passSummary) {
	c.report(p.ID, d, "degraded", problem)
	if sum.degraded == "" && at.After(p.cluster.AddedAt) {
		sum.degraded = fmt.Sprintf("%s is degraded: %s", key(d), problem)
	}
}

// revert removes p's newly added marks from d, restoring any previously
// marked containers, and excludes the reverted containers from p in this cluster.
func (c *Controller) revert(ctx context.Context, p *Policy, d *appsv1.Deployment, containers, added []string, problem string, touched map[types.UID]bool, now time.Time) error {
	marks := ParseMarks(d.Spec.Template.Annotations[PoliciesAnnotation])
	kept := slices.DeleteFunc(slices.Clone(containers), func(ctr string) bool {
		return slices.Contains(added, ctr)
	})
	if len(kept) > 0 {
		marks[p.ID] = kept
	} else {
		delete(marks, p.ID)
	}
	exclusions := append(parseExclusions(d.Annotations[ExcludedAnnotation]),
		Exclusion{Policy: p.ID, Containers: added, Reason: ReasonRolledBack, At: now})
	if err := c.patchMarks(ctx, d, marks, exclusions); err != nil {
		return err
	}
	touched[d.UID] = true
	c.report(p.ID, d, "rolled_back", problem)
	return nil
}

// unmarkInactive removes a stopped policy, or one that no longer lists this
// cluster, from the Deployments it marks, at the usual pace.
func (c *Controller) unmarkInactive(ctx context.Context, p *Policy, pc *pacing, deployments []*appsv1.Deployment, touched map[types.UID]bool, now time.Time) error {
	for _, d := range deployments {
		marks := ParseMarks(d.Spec.Template.Annotations[PoliciesAnnotation])
		if touched[d.UID] || len(marks[p.ID]) == 0 {
			continue
		}
		if pc.hourlyLeft(p, now) == 0 {
			return nil
		}
		marks[p.ID] = []string{}
		if err := c.patchMarks(ctx, d, marks, nil); err != nil {
			return err
		}
		pc.changed = append(pc.changed, now)
		touched[d.UID] = true
		c.clearStatus(p.ID, d)
	}
	return nil
}

// succeeded reports whether d's latest rollout completed. The Deployment
// controller keeps that condition when pods fail later, until the next rollout.
func succeeded(d *appsv1.Deployment) bool {
	if d.Status.ObservedGeneration < d.Generation {
		return false
	}
	return slices.ContainsFunc(d.Status.Conditions, func(c appsv1.DeploymentCondition) bool {
		return c.Type == appsv1.DeploymentProgressing && c.Reason == "NewReplicaSetAvailable"
	})
}

// hadAvailability reports whether d's Available=False can be a loss the control
// caused: d completed a rollout, or pods of its template exist and d is past
// its first revision. A new Deployment, even one copied with its revision,
// never had availability to lose.
func hadAvailability(d *appsv1.Deployment) bool {
	rev := d.Annotations["deployment.kubernetes.io/revision"]
	return succeeded(d) || (d.Status.UpdatedReplicas > 0 && rev != "" && rev != "1")
}

// currentReplicaSet finds the latest revision that runs the Deployment's template.
func currentReplicaSet(history []appsv1.ReplicaSet, d *appsv1.Deployment) *appsv1.ReplicaSet {
	for i := len(history) - 1; i >= 0; i-- {
		if sameTemplate(&history[i].Spec.Template, &d.Spec.Template, false) {
			return &history[i]
		}
	}
	return nil
}

// leaderRolloutBase returns the previous template of an unfinished rollout
// started by a change to only the hardening keys.
func leaderRolloutBase(history []appsv1.ReplicaSet, d *appsv1.Deployment, current *appsv1.ReplicaSet) *corev1.PodTemplateSpec {
	if current == nil || succeeded(d) {
		return nil
	}
	cur := slices.IndexFunc(history, func(rs appsv1.ReplicaSet) bool { return rs.UID == current.UID })
	if cur <= 0 || !sameTemplate(&history[cur-1].Spec.Template, &d.Spec.Template, true) {
		return nil
	}
	return &history[cur-1].Spec.Template
}

// failure returns the latest sign that the pods p hardens on d fail, and when
// it happened, or "". The latest, since a Deployment condition keeps the time
// it was first set while its pods may still be failing.
func failure(d *appsv1.Deployment, p *Policy, containers []string, pods []*corev1.Pod, now time.Time) (string, time.Time) {
	problem, at := deploymentFailure(d)
	for _, pod := range pods {
		results := appliedResults(pod)
		for _, s := range pod.Status.ContainerStatuses {
			if !slices.Contains(containers, s.Name) || results[AppliedKey(p.ID, s.Name)] != AppliedOK {
				continue
			}
			if why, when := containerFailure(p.Control, pod, &s, now); why != "" && (problem == "" || when.After(at)) {
				problem, at = why, when
			}
		}
	}
	return problem, at
}

// deploymentFailure returns how d's conditions report its rollout failing,
// and since when, or "".
func deploymentFailure(d *appsv1.Deployment) (string, time.Time) {
	if d.Status.ObservedGeneration < d.Generation {
		return "", time.Time{}
	}
	var problem string
	var at time.Time
	for _, cond := range d.Status.Conditions {
		var reason string
		var when time.Time
		switch {
		case cond.Type == appsv1.DeploymentProgressing && cond.Reason == "ProgressDeadlineExceeded":
			reason, when = "the rollout stalled (ProgressDeadlineExceeded)", cond.LastUpdateTime.Time
		case cond.Type == appsv1.DeploymentAvailable && cond.Status == corev1.ConditionFalse && hadAvailability(d):
			reason, when = "the Deployment lost availability (Available=False)", cond.LastTransitionTime.Time
		default:
			continue
		}
		if problem == "" || when.After(at) {
			problem, at = reason, when
		}
	}
	return problem, at
}

// containerFailure returns how a hardened container fails, and when, or "".
// An OOM kill says nothing about the control. A container the kubelet refuses
// to create never restarts, so only its waiting state shows it, and the
// kubelet keeps refusing it until it is replaced: it fails now.
func containerFailure(control Control, pod *corev1.Pod, s *corev1.ContainerStatus, now time.Time) (string, time.Time) {
	if w := s.State.Waiting; w != nil && refusedAsRoot(control, w) {
		return fmt.Sprintf("container %s of pod %s cannot start (%s: %s)", s.Name, pod.Name, w.Reason, w.Message), now
	}
	if t := s.LastTerminationState.Terminated; s.RestartCount > 0 && t != nil && t.Reason != "OOMKilled" {
		return fmt.Sprintf("container %s of pod %s restarted (%s, exit code %d)", s.Name, pod.Name, t.Reason, t.ExitCode), t.FinishedAt.Time
	}
	return "", time.Time{}
}

// kubeletNonRootRefusal matches the start of the Linux kubelet's message when
// it refuses to create a container whose user breaks runAsNonRoot. The
// message is the kubelet's own error, so anchoring it leaves out the
// user-controlled text other CreateContainerConfigErrors quote.
var kubeletNonRootRefusal = regexp.MustCompile(`^container(` +
	` has runAsNonRoot and image (will run as root|has non-numeric user|has an invalid user id)` +
	`|'s runAsUser breaks non-root policy)`)

// refusedAsRoot reports whether the kubelet refused to create a container
// because of non_root, which it checks against the image's user, out of
// pre-flight's sight. CreateContainerConfigError has other causes, such as a
// missing ConfigMap, hence the message.
func refusedAsRoot(control Control, w *corev1.ContainerStateWaiting) bool {
	return control == ControlNonRoot && w.Reason == "CreateContainerConfigError" && kubeletNonRootRefusal.MatchString(w.Message)
}

// unhardened returns why a pod of p's marked template on d runs without the
// control, or "".
func unhardened(d *appsv1.Deployment, p *Policy, containers []string, pods []*corev1.Pod) string {
	seen := false
	for _, pod := range pods {
		podMarks := ParseMarks(pod.Annotations[PoliciesAnnotation])[p.ID]
		if len(podMarks) == 0 || slices.ContainsFunc(containers, func(ctr string) bool { return !slices.Contains(podMarks, ctr) }) {
			continue // a pod of an older template
		}
		seen = true
		results := appliedResults(pod)
		for _, ctr := range containers {
			if r := results[AppliedKey(p.ID, ctr)]; r != AppliedOK {
				return fmt.Sprintf("pod %s started without the control on %s (%q)", pod.Name, ctr, r)
			}
		}
	}
	if !seen && ptr.Deref(d.Spec.Replicas, 1) > 0 {
		return "no pod of the marked template yet"
	}
	return ""
}

// podsOf returns the current ReplicaSet's pods from the marked-pod informer.
func (c *Controller) podsOf(d *appsv1.Deployment, current *appsv1.ReplicaSet) []*corev1.Pod {
	if current == nil {
		return nil
	}
	sel, err := metav1.LabelSelectorAsSelector(d.Spec.Selector)
	if err != nil {
		sel = labels.Everything()
	}
	pods, _ := c.pods.Pods(d.Namespace).List(sel)
	return slices.DeleteFunc(pods, func(pod *corev1.Pod) bool { return !ownedByReplicaSet(pod, current) })
}

// replicaSets returns d's ReplicaSets, oldest revision first: its history.
func (c *Controller) replicaSets(ctx context.Context, d *appsv1.Deployment) ([]appsv1.ReplicaSet, error) {
	list, err := c.client.AppsV1().ReplicaSets(d.Namespace).List(ctx, metav1.ListOptions{LabelSelector: selector(d)})
	if err != nil {
		return nil, err
	}
	history := slices.DeleteFunc(list.Items, func(rs appsv1.ReplicaSet) bool {
		ref := metav1.GetControllerOf(&rs)
		return ref == nil || ref.Kind != "Deployment" || ref.UID != d.UID
	})
	sort.SliceStable(history, func(i, j int) bool { return revision(&history[i]) < revision(&history[j]) })
	return history, nil
}

// revision returns the Deployment revision a ReplicaSet runs; a rollback
// gives an older ReplicaSet the newest one.
func revision(rs *appsv1.ReplicaSet) int64 {
	n, _ := strconv.ParseInt(rs.Annotations["deployment.kubernetes.io/revision"], 10, 64)
	return n
}

// sameTemplate reports whether two pod templates are the same, apart from a
// ReplicaSet's pod-template-hash label and, with ignoreHardening, the
// hardening label and marks.
func sameTemplate(a, b *corev1.PodTemplateSpec, ignoreHardening bool) bool {
	strip := func(t *corev1.PodTemplateSpec) *corev1.PodTemplateSpec {
		t = t.DeepCopy()
		delete(t.Labels, appsv1.DefaultDeploymentUniqueLabelKey)
		if ignoreHardening {
			delete(t.Labels, EnabledLabel)
			delete(t.Annotations, PoliciesAnnotation)
		}
		if len(t.Labels) == 0 {
			t.Labels = nil
		}
		if len(t.Annotations) == 0 {
			t.Annotations = nil
		}
		return t
	}
	return equality.Semantic.DeepEqual(strip(a), strip(b))
}
