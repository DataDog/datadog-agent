// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver

package hardening

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	appslisters "k8s.io/client-go/listers/apps/v1"
	corelisters "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"

	rcclient "github.com/DataDog/datadog-agent/pkg/config/remote/client"
	"github.com/DataDog/datadog-agent/pkg/remoteconfig/state"
	kubeutil "github.com/DataDog/datadog-agent/pkg/util/kubernetes"
	apicommon "github.com/DataDog/datadog-agent/pkg/util/kubernetes/apiserver/common"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/apiserver/common/namespace"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

const (
	resyncPeriod     = 30 * time.Second
	filePollInterval = 10 * time.Second
	informerResync   = 10 * time.Minute
	fieldManager     = "datadog-cluster-agent-hardening"
	// replicaSyncWait is Remote Config's default poll interval. The leader
	// waits this long after it first sees a policy list its cluster, so that
	// every replica has loaded it before the first marked pod is created.
	replicaSyncWait = time.Minute
	// heartbeatPeriod is how often the leader reports every status again,
	// since enforcement outlives the status events' retention.
	heartbeatPeriod = time.Hour
)

// Start loads hardening configs from Remote Config and the configs file, and
// runs the leader controller, which sends its status events through
// reporting. It returns the Store the webhook reads. client writes;
// informerClient, which has no request timeout, feeds the informers.
func Start(ctx context.Context, configsFile, clusterID string, client, informerClient kubernetes.Interface, leadership func() (bool, uint64), rcClient *rcclient.Client, reporting Reporting) (*Store, error) {
	if rcClient == nil && configsFile == "" {
		return nil, errors.New("workload hardening needs remote config or admission_controller.hardening.configs_file")
	}
	store := NewStore(clusterID)
	if rcClient != nil {
		rcClient.SubscribeWithInitialConfig(state.ProductCWSProfiles, store.OnRCUpdate)
	}
	if configsFile != "" {
		go store.WatchFile(ctx, configsFile, filePollInterval)
	}
	factory := informers.NewSharedInformerFactory(informerClient, informerResync)
	// Only the pods of marked templates, which carry the label.
	podFactory := informers.NewSharedInformerFactoryWithOptions(informerClient, informerResync,
		informers.WithTweakListOptions(func(o *metav1.ListOptions) { o.LabelSelector = EnabledLabel + "=true" }))
	deployments := factory.Apps().V1().Deployments()
	pods := podFactory.Core().V1().Pods()
	c := NewController(client, deployments.Lister(), pods.Lister(), store, leadership)
	c.self = selfDeployment()
	c.events = newStatusEvents(reporting)
	c.metrics.countWatchErrors(deployments.Informer(), opWatchDeployments)
	c.metrics.countWatchErrors(pods.Informer(), opWatchPods)
	registerStatusPage(store, c)
	go c.runReadiness(ctx)
	synced := []cache.InformerSynced{deployments.Informer().HasSynced, pods.Informer().HasSynced}
	go func() {
		factory.Start(ctx.Done())
		podFactory.Start(ctx.Done())
		if !cache.WaitForCacheSync(ctx.Done(), synced...) {
			return
		}
		c.synced.Store(true)
		c.Run(ctx)
	}()
	return store, nil
}

// selfDeployment returns the Cluster Agent's own Deployment. The name is empty
// when the pod name is unknown, so that the leader skips the whole namespace.
func selfDeployment() types.NamespacedName {
	self := types.NamespacedName{Namespace: namespace.GetMyNamespace()}
	pod, err := apicommon.GetSelfPodName()
	if err != nil {
		log.Warnf("hardening: cannot find the Cluster Agent's own Deployment, skipping namespace %s: %v", self.Namespace, err)
		return self
	}
	self.Name = kubeutil.ParseDeploymentForPodName(pod)
	return self
}

// Controller marks the Deployments each policy covers, a few at a time, and
// watches the rollouts it starts. It acts only on the leader.
type Controller struct {
	client      kubernetes.Interface
	deployments appslisters.DeploymentLister
	// pods lists the pods of marked templates only.
	pods       corelisters.PodLister
	store      *Store
	leadership func() (bool, uint64)
	now        func() time.Time
	// self is the Cluster Agent's own Deployment, which is never hardened.
	self     types.NamespacedName
	syncWait time.Duration

	// firstSeen maps a policy id to when this leader first saw it active.
	firstSeen map[string]time.Time
	// pacing adopts the changes other leaders recorded in the Deployments'
	// ChangedAnnotation. ponytail: firstSeen and the rejections are in memory,
	// so a new leader waits for the replicas and checks every Deployment again.
	pacing map[string]*pacing
	// rejected holds the target containers a dry run refused, and carried
	// those whose pods carried the control from another admission controller.
	rejected map[rejectionKey]dryRunRefusal
	carried  map[rejectionKey]checkedTargets
	// noRemoval holds the generation at which the ReplicaSet history of a
	// Deployment with no entry for a policy showed no removal to record, and
	// removalFrom, per policy, the last Deployment whose history a pass read.
	noRemoval          map[rejectionKey]int64
	removalFrom        map[string]string
	removalReplicaSets map[types.UID]*appsv1.ReplicaSet
	status             map[statusKey]string
	// decided maps a marked Deployment to how the watch rejected it for a
	// policy, or left it to its next rollout, so that it reads the API server
	// about it again only once that no longer holds.
	decided map[rejectionKey]decision
	// lastHeartbeat is when every status was last reported again.
	lastHeartbeat   time.Time
	wasLeader       bool
	leadershipEpoch uint64
	events          *statusEvents
	metrics         *metrics
	// view is what the status page shows of the leader's last pass, and
	// synced whether the informers synced, which the passes wait for.
	view   leaderView
	synced atomic.Bool
}

type rejectionKey struct {
	policy     string
	deployment types.UID
}

// checkedTargets are target containers the leader checked through the API
// server, at a Deployment's generation.
type checkedTargets struct {
	generation int64
	containers []string
	expiresAt  time.Time
}

// dryRunRefusal is a dry run's refusal of targets, and what it reported.
type dryRunRefusal struct {
	targets   checkedTargets
	rejection rejection
}

// covers reports whether ct checked every one of d's target containers, at d's generation.
func (ct checkedTargets) covers(d *appsv1.Deployment, containers []string, now time.Time) bool {
	return now.Before(ct.expiresAt) && ct.generation == d.Generation && !slices.ContainsFunc(containers, func(ctr string) bool {
		return !slices.Contains(ct.containers, ctr)
	})
}

// same reports whether ct checked exactly d's target containers, at d's
// generation: a dry run refused for some containers may pass for fewer.
func (ct checkedTargets) same(d *appsv1.Deployment, containers []string, now time.Time) bool {
	return now.Before(ct.expiresAt) && ct.generation == d.Generation && slices.Equal(ct.containers, containers)
}

// NewController returns a Controller.
func NewController(client kubernetes.Interface, deployments appslisters.DeploymentLister, pods corelisters.PodLister, store *Store, leadership func() (bool, uint64)) *Controller {
	return &Controller{
		client:      client,
		deployments: deployments,
		pods:        pods,
		store:       store,
		leadership:  leadership,
		now:         time.Now,
		syncWait:    replicaSyncWait,
		firstSeen:   map[string]time.Time{},
		pacing:      map[string]*pacing{},
		rejected:    map[rejectionKey]dryRunRefusal{},
		carried:     map[rejectionKey]checkedTargets{},
		noRemoval:   map[rejectionKey]int64{},
		removalFrom: map[string]string{},
		decided:     map[rejectionKey]decision{},
		status:      map[statusKey]string{},
		events:      newStatusEvents(Reporting{}),
		metrics:     defaultMetrics,
	}
}

// Run reconciles on every config change and every resyncPeriod, until ctx is done.
func (c *Controller) Run(ctx context.Context) {
	ticker := time.NewTicker(resyncPeriod)
	defer ticker.Stop()
	for {
		c.reconcile(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-c.store.Changes():
		}
	}
}

func (c *Controller) isLeader() bool {
	leader, _ := c.leadership()
	return leader
}

func (c *Controller) reconcile(ctx context.Context) {
	leader, epoch := c.leadership()
	if c.wasLeader && (!leader || epoch != c.leadershipEpoch) {
		c.resetLeadershipState()
	}
	c.wasLeader, c.leadershipEpoch = leader, epoch
	if !leader {
		c.publish(nil)
		return
	}
	now := c.now()
	policies := c.snapshotPolicies()
	deployments, err := c.deployments.List(labels.Everything())
	if err != nil {
		log.Warnf("hardening: cannot list Deployments: %v", err)
		return
	}
	clear(c.events.progress)
	slices.SortFunc(deployments, func(a, b *appsv1.Deployment) int { return strings.Compare(key(a), key(b)) })
	// A Deployment changes at most once per pass: the listed copies are stale after a patch.
	touched := map[types.UID]bool{}
	c.removalReplicaSets = map[types.UID]*appsv1.ReplicaSet{}
	defer func() { c.removalReplicaSets = nil }()
	for _, d := range deployments {
		if err := c.optOut(ctx, d, touched, now); err != nil {
			log.Warnf("hardening: %s: will retry: %v", key(d), err)
		}
	}
	for _, p := range policies {
		start := time.Now()
		if err := c.reconcilePolicy(ctx, p, deployments, touched, now); err != nil {
			log.Warnf("hardening policy %s: will retry: %v", p.ID, err)
		}
		c.metrics.passDuration.Observe(time.Since(start).Seconds(), p.ID, string(p.Control))
		if ctx.Err() != nil {
			return
		}
	}
	c.heartbeat(deployments, now)
	c.publish(c.leaderStatuses())
}

func (c *Controller) reconcilePolicy(ctx context.Context, p *Policy, deployments []*appsv1.Deployment, touched map[types.UID]bool, now time.Time) error {
	pc := c.pacingFor(p, deployments, now)
	if !p.Active() {
		delete(c.firstSeen, p.ID)
		c.setPaused(p, "")
		if err := c.unmarkInactive(ctx, p, pc, deployments, touched, now); err != nil {
			return err
		}
		c.events.progress[p.ID] = progress{completedAt: c.now(), refused: errorString(p.refused)}
		return nil
	}
	if _, ok := c.firstSeen[p.ID]; !ok {
		c.firstSeen[p.ID] = now
	}
	exc, _ := c.store.Exceptions(p.Control, p.MinExceptionsGeneration)
	sum := passSummary{requeued: map[types.UID]bool{}}
	candidates, err := c.watchAll(ctx, p, pc, exc, deployments, touched, &sum, now)
	if err != nil {
		return err
	}
	c.settle(p, pc, deployments)
	reason, err := c.reconcileCandidates(ctx, p, pc, exc, &sum, deployments, candidates, touched, now)
	if err != nil {
		return err
	}
	c.setProgress(p, exc, deployments, pc, sum.requeued, reason)
	return nil
}

func (c *Controller) reconcileCandidates(ctx context.Context, p *Policy, pc *pacing, exc *ExceptionSet, sum *passSummary, deployments, candidates []*appsv1.Deployment, touched map[types.UID]bool, now time.Time) (string, error) {
	reason := c.markWait(p, pc, exc, sum, deployments, candidates, now)
	if reason == "" {
		return reason, c.markBatch(ctx, p, pc, exc, candidates, touched, now)
	}
	log.Debugf("hardening policy %s: not marking: %s", p.ID, reason)
	if _, paused := c.events.pauses[p.ID]; paused && preflightable(p, exc) {
		return reason, c.checkPausedCandidates(ctx, p, pc, exc, candidates, touched, now)
	}
	return reason, nil
}

// watchAll watches the Deployments p marks, and returns the candidates among
// the others. An error about one Deployment holds marking back for the pass,
// but not the watch of the others.
func (c *Controller) watchAll(ctx context.Context, p *Policy, pc *pacing, exc *ExceptionSet, deployments []*appsv1.Deployment, touched map[types.UID]bool, sum *passSummary, now time.Time) ([]*appsv1.Deployment, error) {
	var candidates []*appsv1.Deployment
	var errs []error
	checks := c.removalChecks(p, deployments)
	for _, d := range deployments {
		if optedOut(d) {
			continue
		}
		containers := ParseMarks(d.Spec.Template.Annotations[PoliciesAnnotation])[p.ID]
		switch {
		case len(containers) == 0:
			if c.unmarked(ctx, p, exc, d, touched, checks, now) {
				candidates = append(candidates, d)
			}
		case !touched[d.UID]:
			failing, err := c.watch(ctx, p, pc, exc, d, containers, touched, sum, now)
			if err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", key(d), err))
				continue
			}
			if preflightable(p, exc) && !touched[d.UID] && !failing && c.markable(p, exc, d) {
				candidates = append(candidates, d)
			}
		}
	}
	return candidates, errors.Join(errs...)
}

// unmarked records a removal of p's mark from d, which p does not mark, or
// reports whether d is a candidate. A removal it cannot record waits for a
// later pass, with d, without holding back the other Deployments.
func (c *Controller) unmarked(ctx context.Context, p *Policy, exc *ExceptionSet, d *appsv1.Deployment, touched, checks map[types.UID]bool, now time.Time) bool {
	recorded, err := c.watchRemoval(ctx, p, d, touched, checks, now)
	if err != nil {
		log.Warnf("hardening policy %s on %s: will look for a removed mark again: %v", p.ID, key(d), err)
		return false
	}
	// One that another policy changed during the pass is still left to
	// harden: tryMark leaves it to a later pass.
	return !recorded && c.markable(p, exc, d)
}

// optedOut reports whether a person set the opt-out annotation on d.
func optedOut(d *appsv1.Deployment) bool {
	return d.Annotations[OptOutAnnotation] == "true"
}

// optOut removes every mark from a Deployment a person opted out, at once, and
// records the removed policies so they outlive the annotation.
func (c *Controller) optOut(ctx context.Context, d *appsv1.Deployment, touched map[types.UID]bool, now time.Time) error {
	marks := ParseMarks(d.Spec.Template.Annotations[PoliciesAnnotation])
	if !optedOut(d) || !marks.hardening() {
		return nil
	}
	exclusions := parseExclusions(d.Annotations[ExcludedAnnotation])
	var removed []string
	for id, containers := range marks {
		if len(containers) > 0 {
			exclusions = append(exclusions, Exclusion{Policy: id, Containers: containers, Reason: ReasonRemoved, At: now})
			removed = append(removed, id)
		}
	}
	if err := c.patchMarks(ctx, d, Marks{}, exclusions); err != nil {
		return err
	}
	touched[d.UID] = true
	for _, id := range removed {
		c.report(id, d, "removed", "the Deployment was opted out")
		c.countOptOut(id)
	}
	return nil
}

// countOptOut counts the removal of policy id's mark from a Deployment opted
// out. A mark of a policy the leader does not hold counts under one tag, so
// that marks people write cannot grow the metric.
func (c *Controller) countOptOut(id string) {
	ref := c.refFor(id)
	if ref.Control == "" {
		ref.PolicyID = unknownPolicy
	}
	c.metrics.unmarks.inc([3]string{ref.PolicyID, string(ref.Control), unmarkOptOut})
}

func key(d *appsv1.Deployment) string {
	return d.Namespace + "/" + d.Name
}
