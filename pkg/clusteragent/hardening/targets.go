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
	"math"
	"slices"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
)

const (
	eligibilityCacheTTL    = 5 * time.Minute
	pausedEligibilityBatch = 20
)

// markBatch marks the next batch of candidates, within the hourly cap.
func (c *Controller) markBatch(ctx context.Context, p *Policy, pc *pacing, exc *ExceptionSet, candidates []*appsv1.Deployment, touched map[types.UID]bool, now time.Time) error {
	left := min(pc.batch, pc.hourlyLeft(p, now))
	for _, d := range candidates {
		if left == 0 {
			return nil
		}
		marks, err := c.eligibleMarks(ctx, p, exc, d, touched, now)
		if err != nil {
			return err
		}
		if marks == nil {
			continue
		}
		if err := c.patchPaced(ctx, p, pc, d, marks, now); err != nil {
			return err
		}
		touched[d.UID] = true
		c.metrics.marks.count(p, "")
		pc.members[d.UID] = true
		delete(pc.adopted, d.UID)
		pc.inBatch = true
		left--
	}
	return nil
}

func (c *Controller) checkPausedCandidates(ctx context.Context, p *Policy, pc *pacing, exc *ExceptionSet, candidates []*appsv1.Deployment, touched map[types.UID]bool, now time.Time) error {
	start, found := slices.BinarySearchFunc(candidates, pc.lastEligibilityCheck, func(d *appsv1.Deployment, last string) int {
		return strings.Compare(key(d), last)
	})
	if found {
		start++
	}
	checked := 0
	for i := 0; i < len(candidates) && checked < pausedEligibilityBatch; i++ {
		d := candidates[(start+i)%len(candidates)]
		if !readyForEligibilityCheck(d, touched) {
			continue
		}
		pc.lastEligibilityCheck = key(d)
		checked++
		if _, err := c.eligibleMarks(ctx, p, exc, d, touched, now); err != nil {
			return err
		}
	}
	return nil
}

func readyForEligibilityCheck(d *appsv1.Deployment, touched map[types.UID]bool) bool {
	return !touched[d.UID] && !d.Spec.Paused && !rolloutInProgress(d)
}

// markable reports whether p may still mark a container of d, from what the
// leader knows without an API call, and reports d rejected when pre-flight or
// an earlier dry run rules it out. While pre-flight cannot tell, every
// Deployment may.
func (c *Controller) markable(p *Policy, exc *ExceptionSet, d *appsv1.Deployment) bool {
	if !preflightable(p, exc) {
		return true
	}
	containers, r := c.candidateTargets(p, exc, d)
	c.reject(p, d, r)
	return len(containers) > 0
}

// preflightable reports whether pre-flight can tell what p hardens with exc:
// once an exceptions generation is complete, and while this Cluster Agent
// refuses neither the policy nor those exceptions, which it may read in part.
func preflightable(p *Policy, exc *ExceptionSet) bool {
	return exc != nil && p.refused == nil && exc.refused == nil
}

// candidateTargets returns the containers p may still mark on d, from
// pre-flight and from what the API server said about the same targets at d's
// generation. When it returns none, r is why pre-flight or a dry run rejected
// them, if either did.
func (c *Controller) candidateTargets(p *Policy, exc *ExceptionSet, d *appsv1.Deployment) (containers []string, r rejection) {
	containers, r = c.targets(p, exc, d)
	if len(containers) == 0 {
		return nil, r
	}
	existing := ParseMarks(d.Spec.Template.Annotations[PoliciesAnnotation])[p.ID]
	containers = slices.DeleteFunc(containers, func(ctr string) bool { return slices.Contains(existing, ctr) })
	if len(containers) == 0 {
		return nil, rejection{}
	}
	k, now := rejectionKey{p.ID, d.UID}, c.now()
	if refused := c.rejected[k]; refused.targets.same(d, containers, now) {
		return nil, refused.rejection
	}
	if c.carried[k].covers(d, containers, now) {
		return nil, rejection{}
	}
	return containers, rejection{}
}

// eligibleMarks builds the marks that passed preflight and dry runs. A prior
// customer unmark is recorded on Deployment metadata so it survives history pruning.
func (c *Controller) eligibleMarks(ctx context.Context, p *Policy, exc *ExceptionSet, d *appsv1.Deployment, touched map[types.UID]bool, now time.Time) (Marks, error) {
	if !readyForEligibilityCheck(d, touched) {
		return nil, nil
	}
	targets, _ := c.candidateTargets(p, exc, d)
	if len(targets) == 0 {
		return nil, nil
	}
	marks := ParseMarks(d.Spec.Template.Annotations[PoliciesAnnotation])
	existing, hasEntry := marks[p.ID]
	if !hasEntry && c.noRemoval[rejectionKey{p.ID, d.UID}] != d.Generation {
		return nil, nil
	}
	current, ok := c.removalReplicaSets[d.UID]
	if !ok {
		history, err := c.replicaSets(ctx, d)
		if err != nil {
			return nil, err
		}
		current = currentReplicaSet(history, d)
	}
	added, err := c.withoutCarried(ctx, p, d, current, slices.Clone(targets))
	if err != nil {
		return nil, err
	}
	if len(added) == 0 {
		c.carried[rejectionKey{p.ID, d.UID}] = checkedTargets{generation: d.Generation, containers: targets, expiresAt: now.Add(eligibilityCacheTTL)}
		return nil, nil
	}
	kept := slices.DeleteFunc(slices.Clone(existing), func(ctr string) bool {
		return FindContainer(&d.Spec.Template.Spec, ctr) == nil
	})
	combined := append(kept, added...)
	marks[p.ID] = combined
	if reason, err := c.dryRun(ctx, p, d, marks, added); reason != "" || err != nil {
		c.refuse(p, d, targets, rejection{added, reason, rejectDryRun}, now)
		return nil, err
	}
	return marks, nil
}

// rejection is why pre-flight, a dry run or the watch rejects containers of a
// Deployment, and the reason's category. An empty reason means there is
// nothing to harden, which is not a rejection.
type rejection struct {
	containers []string
	reason     string
	category   string
}

// reject reports d rejected for p, about r's containers, and counts it when
// the status changed: pre-flight rejects d again on every pass.
func (c *Controller) reject(p *Policy, d *appsv1.Deployment, r rejection) {
	if r.reason != "" && c.reportContainers(p.ID, d, r.containers, "rejected", r.reason) {
		c.metrics.rejections.count(p, r.category)
	}
}

// refuse reports d rejected for p because a dry run refused r, and keeps d
// out of the candidates until the cached check expires or its targets change.
func (c *Controller) refuse(p *Policy, d *appsv1.Deployment, targets []string, r rejection, now time.Time) {
	if r.reason != "" {
		c.rejected[rejectionKey{p.ID, d.UID}] = dryRunRefusal{
			targets:   checkedTargets{generation: d.Generation, containers: targets, expiresAt: now.Add(eligibilityCacheTTL)},
			rejection: r,
		}
	}
	c.reject(p, d, r)
}

// targets returns the containers of d that p should mark, or why pre-flight
// rejects which containers. Containers an exception, an emergency stop or an
// exclusion covers, or that set the control already, are skipped without a
// reason.
func (c *Controller) targets(p *Policy, exc *ExceptionSet, d *appsv1.Deployment) ([]string, rejection) {
	if d.Namespace == c.self.Namespace && (c.self.Name == "" || d.Name == c.self.Name) {
		return nil, rejection{}
	}
	spec := &d.Spec.Template.Spec
	exclusions := parseExclusions(d.Annotations[ExcludedAnnotation])
	var targets, refusedOn, refused []string
	var category string
	for i := range spec.Containers {
		ctr := &spec.Containers[i]
		if exc.Exempts(d.Namespace, d.Name, ctr.Name, ctr.Image) ||
			exc.Stops(c.store.ClusterID(), d.Namespace, d.Name, ctr.Name, ctr.Image) ||
			excludes(exclusions, p.ID, ctr.Name) ||
			SetsControl(p.Control, ctr.Name, spec) {
			continue
		}
		if reason, cat := containerRefusal(p.Control, ctr, spec); reason != "" {
			refusedOn = append(refusedOn, ctr.Name)
			refused = append(refused, ctr.Name+": "+reason)
			category = cmp.Or(category, cat)
			continue
		}
		targets = append(targets, ctr.Name)
	}
	if len(targets) == 0 {
		return nil, rejection{refusedOn, strings.Join(refused, "; "), category}
	}
	if reason := deploymentSafety(d); reason != "" {
		return nil, rejection{targets, reason, rejectRolloutSafety}
	}
	return targets, rejection{}
}

// containerRefusal returns why pre-flight refuses to harden ctr with control,
// and the reason's category, or "".
func containerRefusal(control Control, ctr *corev1.Container, spec *corev1.PodSpec) (reason, category string) {
	if ctr.ReadinessProbe == nil && ctr.StartupProbe == nil {
		return "no readiness or startup probe, so pods that crash at start could replace every replica", rejectNoProbe
	}
	_, reason = Render(control, ctr.Name, spec)
	return reason, rejectManifest
}

// deploymentSafety reports why d's rollout cannot catch a control that breaks
// its pods in time, or "". Recreate tears down every replica first, and a
// maxUnavailable that covers every replica does the same in effect.
func deploymentSafety(d *appsv1.Deployment) string {
	if ptr.Deref(d.Spec.RevisionHistoryLimit, 1) == 0 {
		return "revisionHistoryLimit is 0, so a removed mark could not be told from a new Deployment"
	}
	if d.Spec.Strategy.Type == appsv1.RecreateDeploymentStrategyType {
		return "deployment uses the Recreate strategy, so a failing control would take every pod down"
	}
	if reason := progressDeadline(d); reason != "" {
		return reason
	}
	replicas := int(ptr.Deref(d.Spec.Replicas, 1))
	if replicas == 0 {
		return ""
	}
	maxUnavailable := ptr.To(intstr.FromString("25%"))
	if ru := d.Spec.Strategy.RollingUpdate; ru != nil && ru.MaxUnavailable != nil {
		maxUnavailable = ru.MaxUnavailable
	}
	// Round down, as the Deployment controller itself does.
	n, err := intstr.GetScaledValueFromIntOrPercent(maxUnavailable, replicas, false)
	if err != nil {
		return fmt.Sprintf("cannot resolve maxUnavailable: %v", err)
	}
	if n >= replicas {
		return "maxUnavailable allows every pod to be down"
	}
	return ""
}

const (
	// maxProgressDeadline is the longest progressDeadlineSeconds pre-flight
	// accepts: how long a rollout the leader started may go without progress,
	// holding its batch, when its pods neither restart nor say why they cannot
	// start.
	maxProgressDeadline = 30 * time.Minute
	// defaultProgressDeadlineSeconds is the API server's default.
	defaultProgressDeadlineSeconds = 600
)

// progressDeadline reports why d's rollout could stall for longer than
// maxProgressDeadline before Kubernetes reports it, or "". At MaxInt32 the
// Deployment controller drops the Progressing condition, so neither a stall
// nor a completed rollout would ever be reported.
func progressDeadline(d *appsv1.Deployment) string {
	seconds := ptr.Deref(d.Spec.ProgressDeadlineSeconds, defaultProgressDeadlineSeconds)
	if seconds == math.MaxInt32 {
		return "progressDeadlineSeconds disables the progress deadline, so a stalled rollout would never be reported"
	}
	if time.Duration(seconds)*time.Second > maxProgressDeadline {
		return fmt.Sprintf("progressDeadlineSeconds is %d, above %d, so a stalled rollout would hold its batch that long before Kubernetes reports it", seconds, int(maxProgressDeadline.Seconds()))
	}
	return ""
}

// removalChecks picks the Deployments whose ReplicaSet history the pass reads
// to find a removed mark of p, whatever holds marking back: a rollback
// restores an older template without the mark, and often the annotations that
// went with it. Due are those with no entry for p, once per generation; the
// pass picks at most removalChecksPerPass of them, from where the previous
// pass stopped, so that each gets its turn.
func (c *Controller) removalChecks(p *Policy, deployments []*appsv1.Deployment) map[types.UID]bool {
	var due []*appsv1.Deployment
	for _, d := range deployments {
		if _, entry := ParseMarks(d.Spec.Template.Annotations[PoliciesAnnotation])[p.ID]; !entry && !optedOut(d) && c.noRemoval[rejectionKey{p.ID, d.UID}] != d.Generation {
			due = append(due, d)
		}
	}
	start := slices.IndexFunc(due, func(d *appsv1.Deployment) bool { return key(d) > c.removalFrom[p.ID] })
	picked := map[types.UID]bool{}
	for i := range min(len(due), removalChecksPerPass) {
		d := due[(max(start, 0)+i)%len(due)]
		picked[d.UID] = true
		c.removalFrom[p.ID] = key(d)
	}
	return picked
}

// watchRemoval records that someone removed p's mark from d, when the pass
// picked d to check. It reports whether it recorded a removal.
func (c *Controller) watchRemoval(ctx context.Context, p *Policy, d *appsv1.Deployment, touched, checks map[types.UID]bool, now time.Time) (bool, error) {
	if !checks[d.UID] || touched[d.UID] {
		return false, nil
	}
	history, err := c.replicaSets(ctx, d)
	if err != nil {
		return false, err
	}
	c.removalReplicaSets[d.UID] = currentReplicaSet(history, d)
	return c.recordRemovalIn(ctx, p, d, nil, nil, history, touched, now)
}

// recordRemovalIn records the containers of d that history shows someone
// removed p's mark from and reports whether it recorded any.
func (c *Controller) recordRemovalIn(ctx context.Context, p *Policy, d *appsv1.Deployment, containers []string, exc *ExceptionSet, history []appsv1.ReplicaSet, touched map[types.UID]bool, now time.Time) (bool, error) {
	exclusions := parseExclusions(d.Annotations[ExcludedAnnotation])
	acknowledged := ParseMarks(d.Annotations[acknowledgedUnmarksAnnotation])[p.ID]
	removed := slices.DeleteFunc(lastMarked(history, d, p.ID), func(ctr string) bool {
		container := FindContainer(&d.Spec.Template.Spec, ctr)
		return container == nil || slices.Contains(containers, ctr) ||
			slices.Contains(acknowledged, ctr) || excludes(exclusions, p.ID, ctr) ||
			(exc != nil && (exc.Exempts(d.Namespace, d.Name, ctr, container.Image) ||
				exc.Stops(c.store.ClusterID(), d.Namespace, d.Name, ctr, container.Image)))
	})
	if len(removed) == 0 {
		c.noRemoval[rejectionKey{p.ID, d.UID}] = d.Generation
		return false, nil
	}
	if err := c.recordRemoval(ctx, p, d, exclusions, removed, touched, now); err != nil {
		return false, err
	}
	return true, nil
}

// recordRemoval records that someone removed p's mark from containers of d,
// so that no leader marks them again even once the ReplicaSet history is
// gone. It changes no template, which would start a rollout.
func (c *Controller) recordRemoval(ctx context.Context, p *Policy, d *appsv1.Deployment, exclusions []Exclusion, containers []string, touched map[types.UID]bool, now time.Time) error {
	exclusions = append(exclusions, Exclusion{Policy: p.ID, Containers: containers, Reason: ReasonRemoved, At: now})
	if err := c.patchExclusions(ctx, d, exclusions); err != nil {
		return err
	}
	touched[d.UID] = true
	c.reportContainers(p.ID, d, containers, "removed", "an older ReplicaSet carries the policy on these containers but the pod template does not, so a rollback or a deploy tool removed it")
	return nil
}

// lastMarked returns the most recent earlier marks, stopping at an empty
// entry because the leader deliberately unmarked the policy there.
func lastMarked(history []appsv1.ReplicaSet, d *appsv1.Deployment, policy string) []string {
	last := len(history) - 1
	if last >= 0 && sameTemplate(&history[last].Spec.Template, &d.Spec.Template, false) {
		last--
	}
	for i := last; i >= 0; i-- {
		if containers, ok := ParseMarks(history[i].Spec.Template.Annotations[PoliciesAnnotation])[policy]; ok {
			return containers
		}
	}
	return nil
}

// withoutCarried drops the containers whose running pods already carry the
// control, from another admission controller.
func (c *Controller) withoutCarried(ctx context.Context, p *Policy, d *appsv1.Deployment, current *appsv1.ReplicaSet, containers []string) ([]string, error) {
	if current == nil {
		return containers, nil
	}
	list, err := c.client.CoreV1().Pods(d.Namespace).List(ctx, metav1.ListOptions{LabelSelector: selector(d)})
	if err != nil {
		c.metrics.countAPIError(opListPods, err)
		return nil, err
	}
	pods := slices.DeleteFunc(list.Items, func(pod corev1.Pod) bool { return !active(&pod) || !ownedByReplicaSet(&pod, current) })
	if len(pods) == 0 {
		return containers, nil
	}
	return slices.DeleteFunc(slices.Clone(containers), func(ctr string) bool {
		return !slices.ContainsFunc(pods, func(pod corev1.Pod) bool { return !SetsControl(p.Control, ctr, &pod.Spec) })
	}), nil
}

// dryRun dry-runs the template change to marks and the rendered
// securityContexts, and persists neither. It returns the reason when one is refused.
func (c *Controller) dryRun(ctx context.Context, p *Policy, d *appsv1.Deployment, marks Marks, containers []string) (string, error) {
	if err := c.patchMarksWith(ctx, d, marks, nil, true); err != nil {
		return c.dryRunRefusal("dry run of the template change failed", err)
	}
	patched := make([]any, 0, len(containers))
	for _, ctr := range containers {
		sc, _ := Render(p.Control, ctr, &d.Spec.Template.Spec)
		patched = append(patched, map[string]any{"name": ctr, "securityContext": sc})
	}
	err := c.patch(ctx, d, types.StrategicMergePatchType, map[string]any{
		"spec": map[string]any{"template": map[string]any{"spec": map[string]any{"containers": patched}}},
	}, true)
	if err != nil {
		return c.dryRunRefusal("dry run of the securityContext failed", err)
	}
	return "", nil
}

// dryRunRefusal is refusal, and counts the dry run's error when it is not a
// refusal: one rejects the Deployment, as the API server did its job.
func (c *Controller) dryRunRefusal(what string, err error) (string, error) {
	reason, err := refusal(what, err)
	c.metrics.countAPIError(opDryRunDeployment, err)
	return reason, err
}

// refusal returns err as a rejection reason when the API server or the
// cluster's policy refused the patch: invalid, forbidden, or a bad request.
// Every other error says nothing about the Deployment, so it is returned for
// reconcile to retry.
func refusal(what string, err error) (string, error) {
	if refuses(err) {
		return fmt.Sprintf("%s: %v", what, err), nil
	}
	return "", err
}

// refuses reports whether err is the API server or the cluster's policy
// refusing a patch: invalid, forbidden, or a bad request.
func refuses(err error) bool {
	return apierrors.IsInvalid(err) || apierrors.IsForbidden(err) || apierrors.IsBadRequest(err)
}

// rolloutInProgress reports whether d has not finished rolling out its
// current template, including a Deployment that never finished its first.
func rolloutInProgress(d *appsv1.Deployment) bool {
	replicas := ptr.Deref(d.Spec.Replicas, 1)
	s := d.Status
	return s.ObservedGeneration < d.Generation ||
		s.UpdatedReplicas < replicas ||
		s.Replicas > s.UpdatedReplicas ||
		s.AvailableReplicas < s.UpdatedReplicas
}

// selector returns d's label selector; an invalid one selects everything,
// which the callers' owner checks then narrow.
func selector(d *appsv1.Deployment) string {
	sel, err := metav1.LabelSelectorAsSelector(d.Spec.Selector)
	if err != nil {
		return ""
	}
	return sel.String()
}

func ownedByReplicaSet(pod *corev1.Pod, rs *appsv1.ReplicaSet) bool {
	ref := metav1.GetControllerOf(pod)
	return ref != nil && ref.Kind == "ReplicaSet" && ref.UID == rs.UID
}
