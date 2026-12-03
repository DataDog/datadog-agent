// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver

package hardening

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"

	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// watch follows a Deployment p marks. It removes the containers an emergency
// stop covers at once, and those an exception covers at the usual pace. It
// reverts a rollout the leader started that failed, and reports any later
// failure as degraded. It reports whether the Deployment is currently failing.
func (c *Controller) watch(ctx context.Context, p *Policy, pc *pacing, exc *ExceptionSet, d *appsv1.Deployment, containers []string, touched map[types.UID]bool, sum *passSummary, now time.Time) (bool, error) {
	if stopped := covered(containers, d, func(ctr *corev1.Container) bool {
		return exc != nil && exc.Stops(c.store.ClusterID(), d.Namespace, d.Name, ctr.Name, ctr.Image)
	}); len(stopped) > 0 {
		return false, c.exempt(ctx, p, nil, d, containers, stopped, touched, byEmergencyStop, now)
	}
	// Before failures: exempting a degraded Deployment is how a team clears its pause.
	if exempt := covered(containers, d, func(ctr *corev1.Container) bool {
		return exc != nil && exc.Exempts(d.Namespace, d.Name, ctr.Name, ctr.Image)
	}); len(exempt) > 0 && pc.hourlyLeft(p, now) > 0 {
		return false, c.exempt(ctx, p, pc, d, containers, exempt, touched, byException, now)
	}
	history, err := c.replicaSets(ctx, d)
	if err != nil {
		return false, err
	}
	if recorded, err := c.recordRemovalIn(ctx, p, d, containers, exc, history, touched, now); recorded || err != nil {
		return false, err
	}
	current := currentReplicaSet(history, d)
	pods := c.podsOf(d, current)
	var previous *corev1.PodTemplateSpec
	if !succeeded(d) {
		previous = leaderRolloutBase(history, d, current)
	}
	failureTargets := containers
	if previous != nil {
		marked := ParseMarks(previous.Annotations[PoliciesAnnotation])[p.ID]
		failureTargets = slices.DeleteFunc(slices.Clone(containers), func(ctr string) bool {
			return slices.Contains(marked, ctr)
		})
	}
	if len(failureTargets) > 0 {
		if sign := failure(d, p, failureTargets, pods, now); sign.problem != "" {
			if previous != nil {
				pc.onRevert(p, d)
				sum.reverts++
				return true, c.revert(ctx, p, d, containers, failureTargets, sign, touched, now)
			}
			delete(pc.members, d.UID)
			c.reportDegraded(p, d, sign.problem, sign.at, sum)
			return true, nil
		}
	}
	if rolloutInProgress(d) {
		return false, nil
	}
	return false, c.settleRollout(ctx, p, pc, d, containers, pods, touched, sum, now)
}

func (c *Controller) settleRollout(ctx context.Context, p *Policy, pc *pacing, d *appsv1.Deployment, containers []string, currentPods []*corev1.Pod, touched map[types.UID]bool, sum *passSummary, now time.Time) error {
	activePods := slices.DeleteFunc(currentPods, func(pod *corev1.Pod) bool { return !active(pod) })
	if !replicasCarryControl(d, p, containers, activePods) {
		return c.onUnhardened(ctx, p, pc, d, containers, activePods, touched, sum, now)
	}
	delete(pc.members, d.UID)
	delete(c.decided, rejectionKey{p.ID, d.UID})
	if len(activePods) > 0 {
		c.report(p.ID, d, "applied", "")
	}
	return nil
}

// onUnhardened handles d's finished rollout, a pod of which runs without the
// control. If the webhook refused the pod, or a later admission controller
// rewrote the securityContext it set, d is rejected and releases the batch.
// If the webhook missed the pod, the control was never tested on d when d is
// a batch member, or when p's own rollout left no pod with it: d is requeued.
// A member of another leader's batch is requeued only when p's own rollout
// created such a pod.
// Otherwise d is left to its next rollout, and released from the batch: the
// control ran on a pod of the template, the pods that miss it replaced the
// rollout's, or the rollout is a team's release.
// It reads the API server only once the pod informer shows such a pod, and
// then once per rollout of d, unless it waits for the hourly cap.
func (c *Controller) onUnhardened(ctx context.Context, p *Policy, pc *pacing, d *appsv1.Deployment, containers []string, pods []*corev1.Pod, touched map[types.UID]bool, sum *passSummary, now time.Time) error {
	k := rejectionKey{p.ID, d.UID}
	seen := coverage(d, p, containers, nil, pods)
	if dec, ok := c.decided[k]; (seen.missed == "" && seen.refused == "") || (ok && dec.covers(d, seen)) {
		return nil
	}
	history, cov, err := c.liveCoverage(ctx, d, p, containers)
	if err != nil || history == nil {
		return err
	}
	if miss := rolloutMiss(history, p, pc, d, containers, cov); miss != "" {
		c.withdrawApplied(p, d)
		if pc.hourlyLeft(p, now) > 0 {
			return c.requeue(ctx, p, pc, d, miss, touched, sum, now)
		}
		return nil
	}
	if cov.refused != "" {
		delete(pc.members, d.UID)
		c.reject(p, d, rejection{cov.refusedOn, fmt.Sprintf("the control does not run on %v: %s", cov.refusedOn, cov.refused), cov.category})
	} else if cov.missed != "" {
		delete(pc.members, d.UID)
		c.withdrawApplied(p, d)
	} else {
		return nil
	}
	c.decided[k] = decision{generation: d.Generation, refusedOn: cov.refusedOn, reason: cov.refused, missed: cov.missed != ""}
	return nil
}

func rolloutMiss(history []appsv1.ReplicaSet, p *Policy, pc *pacing, d *appsv1.Deployment, containers []string, cov podCoverage) string {
	if cov.missed == "" || (pc.members[d.UID] && !pc.adopted[d.UID]) {
		return cov.missed
	}
	if _, byPolicy := policyRollout(history, p, d, containers); byPolicy && (pc.members[d.UID] || !cov.hardened) {
		return cov.missedByRollout
	}
	return ""
}

const webhookMissedReason = "the webhook missed the rollout"

func (c *Controller) withdrawApplied(p *Policy, d *appsv1.Deployment) {
	k := statusKey{p.ID, key(d)}
	if e := c.events.deployments[k]; e != nil && e.DeploymentUID == d.UID && e.Status == "applied" {
		c.report(p.ID, d, ReasonRemoved, webhookMissedReason)
	}
}

// decision is how the watch decided about a marked Deployment's pods that
// run without the control, until its next rollout.
type decision struct {
	generation int64
	// refusedOn and reason are what it reported rejected, if anything.
	refusedOn []string
	missed    bool
	reason    string
}

// covers reports whether the decision still holds for d, whose pods the
// informer shows as seen: the same rollout, rejected for the same reason.
func (dec decision) covers(d *appsv1.Deployment, seen podCoverage) bool {
	return dec.generation == d.Generation && slices.Equal(seen.refusedOn, dec.refusedOn) && seen.refused == dec.reason && dec.missed == (seen.missed != "")
}

// pruneDecisions forgets the decisions, rejections, carried controls and
// removal checks about Deployments that are gone, and for policies that no
// longer list this cluster: one that lists it again checks its Deployments again.
func (c *Controller) pruneDecisions(deployments []*appsv1.Deployment, listed map[string]*Policy) {
	present := make(map[types.UID]bool, len(deployments))
	for _, d := range deployments {
		present[d.UID] = true
	}
	stale := func(k rejectionKey) bool { return listed[k.policy] == nil || !present[k.deployment] }
	maps.DeleteFunc(c.decided, func(k rejectionKey, _ decision) bool { return stale(k) })
	maps.DeleteFunc(c.rejected, func(k rejectionKey, _ dryRunRefusal) bool { return stale(k) })
	maps.DeleteFunc(c.carried, func(k rejectionKey, _ checkedTargets) bool { return stale(k) })
	maps.DeleteFunc(c.noRemoval, func(k rejectionKey, _ int64) bool { return stale(k) })
}

// liveCoverage reads d's ReplicaSets and pods from the API server, as a
// decision must not rest on informers that lag, and classifies the pods of
// the current ReplicaSet. The history is nil until that ReplicaSet exists.
func (c *Controller) liveCoverage(ctx context.Context, d *appsv1.Deployment, p *Policy, containers []string) ([]appsv1.ReplicaSet, podCoverage, error) {
	history, err := c.replicaSets(ctx, d)
	current := currentReplicaSet(history, d)
	if err != nil || current == nil {
		return nil, podCoverage{}, err
	}
	pods, err := c.livePods(ctx, d)
	if err != nil {
		return nil, podCoverage{}, err
	}
	return history, coverage(d, p, containers, current, pods), nil
}

// requeue removes p's mark from d, whose rollout finished with pods the
// webhook missed, as the leader's own unmark. Unlike a revert it excludes
// nothing and counts toward no pause threshold, since the control was not the
// cause. d is a candidate again for a later batch, so that a rollout the
// leader watches tests the control, rather than the team's next release.
func (c *Controller) requeue(ctx context.Context, p *Policy, pc *pacing, d *appsv1.Deployment, why string, touched map[types.UID]bool, sum *passSummary, now time.Time) error {
	marks := ParseMarks(d.Spec.Template.Annotations[PoliciesAnnotation])
	marks[p.ID] = []string{}
	if err := c.patchPaced(ctx, p, pc, d, marks, now); err != nil {
		return err
	}
	touched[d.UID] = true
	sum.requeued[d.UID] = true
	c.metrics.requeues.count(p, "")
	pc.onMiss(p, d, why, now)
	k := statusKey{p.ID, key(d)}
	if e := c.events.deployments[k]; e == nil || e.Reason != webhookMissedReason {
		c.clearStatus(p.ID, d)
	}
	delete(c.decided, rejectionKey{p.ID, d.UID})
	log.Infof("hardening policy %s on %s: will mark it again: %s", p.ID, key(d), why)
	return nil
}

// podCoverage is what the webhook did for a policy on the pods of a
// Deployment's marked templates.
type podCoverage struct {
	// hardened is set when a pod carries the control.
	hardened bool
	// missed says why a pod lacks it because the webhook did not run, had not
	// loaded the policy or held a stale one, missedByRollout the same for a
	// pod the rollout created, before it completed, and refused why pods the
	// webhook did not miss lack it: the first that the webhook refused, and the
	// first whose securityContext a later admission controller rewrote.
	missed, missedByRollout, refused string
	// refusedOn are the containers refused lists, in the template's order.
	refusedOn []string
	// category is the rejection category of refused: the webhook's refusal
	// when there is one.
	category string
}

// coverage classifies the webhook's result for p on each of pods, of those
// that current, the ReplicaSet of d's template, runs unless it is nil.
func coverage(d *appsv1.Deployment, p *Policy, containers []string, current *appsv1.ReplicaSet, pods []*corev1.Pod) podCoverage {
	var cov podCoverage
	var refusal, rewrite string
	refused := map[string]bool{}
	done, _ := completedAt(d)
	for _, pod := range pods {
		if (current != nil && !ownedByReplicaSet(pod, current)) || len(ParseMarks(pod.Annotations[PoliciesAnnotation])[p.ID]) == 0 {
			continue
		}
		results := appliedResults(pod)
		for _, ctr := range containers {
			switch r := results[AppliedKey(p.ID, ctr)]; {
			case SetsControl(p.Control, ctr, &pod.Spec):
				cov.hardened = true
			case r == "" || r == AppliedUnknown || r == AppliedInactive:
				cov.missed = cmp.Or(cov.missed, withoutControl(pod, ctr, r))
				if pod.CreationTimestamp.Time.Before(done) {
					cov.missedByRollout = cmp.Or(cov.missedByRollout, withoutControl(pod, ctr, r))
				}
			case r == AppliedOK:
				rewrite = cmp.Or(rewrite, withoutControl(pod, ctr, r)+": a later admission controller rewrote the securityContext")
				refused[ctr] = true
			default:
				refusal = cmp.Or(refusal, withoutControl(pod, ctr, r))
				refused[ctr] = true
			}
		}
	}
	cov.refused = strings.Join(slices.DeleteFunc([]string{refusal, rewrite}, func(s string) bool { return s == "" }), "; ")
	cov.refusedOn = slices.DeleteFunc(slices.Clone(containers), func(ctr string) bool { return !refused[ctr] })
	switch {
	case refusal != "":
		cov.category = rejectWebhook
	case rewrite != "":
		cov.category = rejectRewritten
	}
	return cov
}

// withoutControl says that a container of pod runs without the control, with
// the webhook's result.
func withoutControl(pod *corev1.Pod, ctr, result string) string {
	return fmt.Sprintf("pod %s runs without the control on %s (webhook: %q)", pod.Name, ctr, result)
}

// policyRollout reports whether d's current rollout in history comes from a
// change to the hardening keys alone, which only the leader makes, and
// whether p's mark changed in it.
func policyRollout(history []appsv1.ReplicaSet, p *Policy, d *appsv1.Deployment, containers []string) (leader, byPolicy bool) {
	prev := leaderRolloutBase(history, d, currentReplicaSet(history, d))
	if prev == nil {
		return false, false
	}
	return true, !slices.Equal(ParseMarks(prev.Annotations[PoliciesAnnotation])[p.ID], containers)
}

// covered returns the marked containers of d's template that match.
func covered(containers []string, d *appsv1.Deployment, match func(*corev1.Container) bool) []string {
	return slices.DeleteFunc(slices.Clone(containers), func(name string) bool {
		ctr := FindContainer(&d.Spec.Template.Spec, name)
		return ctr == nil || !match(ctr)
	})
}

// exemption is what removes containers from a policy's mark: how statuses
// name it, and its unmarks tag.
type exemption struct {
	by, tag string
}

var (
	byEmergencyStop = exemption{"an emergency stop", unmarkEmergencyStop}
	byException     = exemption{"an exception", unmarkException}
)

// exempt removes containers from p's mark on d, leaving an empty entry when
// none is left, so the removal is told apart from someone else's. The change
// counts toward pc's hourly cap, unless pc is nil.
func (c *Controller) exempt(ctx context.Context, p *Policy, pc *pacing, d *appsv1.Deployment, containers, removed []string, touched map[types.UID]bool, by exemption, now time.Time) error {
	marks := ParseMarks(d.Spec.Template.Annotations[PoliciesAnnotation])
	marks[p.ID] = slices.DeleteFunc(slices.Clone(containers), func(ctr string) bool { return slices.Contains(removed, ctr) })
	var err error
	if pc != nil {
		err = c.patchPaced(ctx, p, pc, d, marks, now)
	} else {
		err = c.patchMarks(ctx, d, marks, nil)
	}
	if err != nil {
		return err
	}
	touched[d.UID] = true
	c.metrics.unmarks.count(p, by.tag)
	c.reportContainers(p.ID, d, removed, "exempted", fmt.Sprintf("%s covers %v", by.by, removed))
	return nil
}

// failureSign is a sign that the pods a policy hardens on a Deployment fail:
// what it is, when it happened, and the revert trigger it counts as.
type failureSign struct {
	problem string
	at      time.Time
	trigger string
}

func (c *Controller) reportDegraded(p *Policy, d *appsv1.Deployment, problem string, at time.Time, sum *passSummary) {
	c.report(p.ID, d, "degraded", problem)
	if sum.degraded == "" && at.After(p.cluster.AddedAt) {
		sum.degraded = fmt.Sprintf("%s is degraded: %s", key(d), problem)
	}
}

// revert removes p's newly added marks from d, restoring any previously
// marked containers, and excludes the reverted containers from p in this cluster.
func (c *Controller) revert(ctx context.Context, p *Policy, d *appsv1.Deployment, containers, added []string, sign failureSign, touched map[types.UID]bool, now time.Time) error {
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
		c.metrics.revertFailures.count(p, "")
		return err
	}
	touched[d.UID] = true
	c.metrics.reverts.count(p, sign.trigger)
	c.report(p.ID, d, "rolled_back", sign.problem)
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
		if err := c.patchPaced(ctx, p, pc, d, marks, now); err != nil {
			return err
		}
		touched[d.UID] = true
		c.metrics.unmarks.count(p, unmarkInactive)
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
	_, ok := completedAt(d)
	return ok
}

// completedAt returns when d's latest rollout completed. The Deployment
// controller keeps that time until the next rollout, whatever pods replace
// the rollout's later.
func completedAt(d *appsv1.Deployment) (time.Time, bool) {
	for _, cond := range d.Status.Conditions {
		if cond.Type == appsv1.DeploymentProgressing && cond.Reason == "NewReplicaSetAvailable" {
			return cond.LastUpdateTime.Time, true
		}
	}
	return time.Time{}, false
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

// leaderRolloutBase returns the previous template of a rollout
// started by a change to only the hardening keys.
func leaderRolloutBase(history []appsv1.ReplicaSet, d *appsv1.Deployment, current *appsv1.ReplicaSet) *corev1.PodTemplateSpec {
	if current == nil {
		return nil
	}
	cur := slices.IndexFunc(history, func(rs appsv1.ReplicaSet) bool { return rs.UID == current.UID })
	if cur <= 0 || !sameTemplate(&history[cur-1].Spec.Template, &d.Spec.Template, true) {
		return nil
	}
	return &history[cur-1].Spec.Template
}

// failure returns the latest sign that the pods p hardens on d fail, or none.
// The latest, since a Deployment condition keeps the time it was first set
// while its pods may still be failing.
func failure(d *appsv1.Deployment, p *Policy, containers []string, pods []*corev1.Pod, now time.Time) failureSign {
	sign := deploymentFailure(d)
	for _, pod := range pods {
		results := appliedResults(pod)
		for _, s := range pod.Status.ContainerStatuses {
			// Only a container that runs the control the webhook set: another
			// admission controller may have set it, or removed it, on others.
			if !slices.Contains(containers, s.Name) || results[AppliedKey(p.ID, s.Name)] != AppliedOK || !SetsControl(p.Control, s.Name, &pod.Spec) {
				continue
			}
			if f := containerFailure(p.Control, pod, &s, now); f.problem != "" && (sign.problem == "" || f.at.After(sign.at)) {
				sign = f
			}
		}
	}
	return sign
}

// deploymentFailure returns how d's conditions report its rollout failing,
// and since when, or none.
func deploymentFailure(d *appsv1.Deployment) failureSign {
	if d.Status.ObservedGeneration < d.Generation {
		return failureSign{}
	}
	var sign failureSign
	for _, cond := range d.Status.Conditions {
		var failure failureSign
		switch {
		case cond.Type == appsv1.DeploymentProgressing && cond.Reason == "ProgressDeadlineExceeded":
			failure = failureSign{"the rollout stalled (ProgressDeadlineExceeded)", cond.LastUpdateTime.Time, triggerProgressDeadline}
		case cond.Type == appsv1.DeploymentAvailable && cond.Status == corev1.ConditionFalse && hadAvailability(d):
			failure = failureSign{"the Deployment lost availability (Available=False)", cond.LastTransitionTime.Time, triggerUnavailable}
		default:
			continue
		}
		if sign.problem == "" || failure.at.After(sign.at) {
			sign = failure
		}
	}
	return sign
}

// containerFailure returns how a hardened container fails, and when, or none.
// An OOM kill says nothing about the control. A container the kubelet refuses
// to create never restarts, so only its waiting state shows it, and the
// kubelet keeps refusing it until it is replaced: it fails now.
func containerFailure(control Control, pod *corev1.Pod, s *corev1.ContainerStatus, now time.Time) failureSign {
	if w := s.State.Waiting; w != nil && refusedAsRoot(control, w) {
		return failureSign{fmt.Sprintf("container %s of pod %s cannot start (%s: %s)", s.Name, pod.Name, w.Reason, w.Message), now, triggerNonRootRefused}
	}
	if t := s.LastTerminationState.Terminated; s.RestartCount > 0 && t != nil && t.Reason != "OOMKilled" {
		return failureSign{fmt.Sprintf("container %s of pod %s restarted (%s, exit code %d)", s.Name, pod.Name, t.Reason, t.ExitCode), t.FinishedAt.Time, triggerRestart}
	}
	return failureSign{}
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

// replicasCarryControl only counts observed active pods from the current ReplicaSet.
func replicasCarryControl(d *appsv1.Deployment, p *Policy, containers []string, pods []*corev1.Pod) bool {
	if len(pods) < int(d.Status.UpdatedReplicas) {
		return false
	}
	for _, pod := range pods {
		for _, ctr := range containers {
			if !SetsControl(p.Control, ctr, &pod.Spec) {
				return false
			}
		}
	}
	return true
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
	return byName(slices.DeleteFunc(pods, func(pod *corev1.Pod) bool { return !ownedByReplicaSet(pod, current) }))
}

// livePods returns d's active pods from the API server: a decision to reject
// or requeue d must not rest on a pod informer that lags.
func (c *Controller) livePods(ctx context.Context, d *appsv1.Deployment) ([]*corev1.Pod, error) {
	list, err := c.client.CoreV1().Pods(d.Namespace).List(ctx, metav1.ListOptions{LabelSelector: selector(d)})
	if err != nil {
		c.metrics.countAPIError(opListPods, err)
		return nil, err
	}
	var pods []*corev1.Pod
	for i := range list.Items {
		if pod := &list.Items[i]; active(pod) {
			pods = append(pods, pod)
		}
	}
	return byName(pods), nil
}

// active reports whether Kubernetes counts pod as a replica. A pod that is
// terminating, failed or succeeded may belong to a ReplicaSet a rollout
// replaced.
func active(pod *corev1.Pod) bool {
	return pod.DeletionTimestamp == nil && pod.Status.Phase != corev1.PodFailed && pod.Status.Phase != corev1.PodSucceeded
}

// byName sorts pods by name, so that the pod a status names is the same from
// one pass to the next.
func byName(pods []*corev1.Pod) []*corev1.Pod {
	slices.SortFunc(pods, func(a, b *corev1.Pod) int { return strings.Compare(a.Name, b.Name) })
	return pods
}

// replicaSets returns d's ReplicaSets, oldest revision first: its history.
func (c *Controller) replicaSets(ctx context.Context, d *appsv1.Deployment) ([]appsv1.ReplicaSet, error) {
	list, err := c.client.AppsV1().ReplicaSets(d.Namespace).List(ctx, metav1.ListOptions{LabelSelector: selector(d)})
	if err != nil {
		c.metrics.countAPIError(opListReplicaSets, err)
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
