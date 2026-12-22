// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver

package schedulergoodput

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	corelisters "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"

	gpuutil "github.com/DataDog/datadog-agent/pkg/util/gpu"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/apiserver"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// informerPods watches the pods that KAI schedules, selected on the API server
// by spec.schedulerName, so that a run reads them from memory instead of
// listing the pods of the cluster. It starts on the first list, which only the
// leader makes, and stops when the replica loses the lead or the check stops.
//
// Once synced, a broken watch keeps serving the last pods it saw while the
// informer retries, so the goodput keeps counting their last state meanwhile.
// That only lasts until the watch has received nothing for watchStaleAfter
// (see watchStalled), or until a Forbidden or Unauthorized error (see
// onWatchError): then the informer lists the pods again, and the goodput keeps
// counting only from that fresh list. A watch that receives nothing is not
// necessarily broken, so a healthy but quiet watch can also get a new list.
type informerPods struct {
	schedulerName string
	newClient     func() (kubernetes.Interface, error)

	// mu guards the fields below: Cancel closes the source while a run may
	// still list it.
	mu            sync.Mutex
	closed        bool
	stopCh        chan struct{}
	lister        corelisters.PodLister
	synced        cache.InformerSynced
	notSyncedRuns int
	warned        bool
	// progress is the resource version the informer last received, from an
	// event or a bookmark. watchStalled tracks when it last changed.
	progress     func() string
	lastVersion  string
	lastProgress time.Time
	now          func() time.Time

	errMu        sync.Mutex
	lastWatchErr error
	// lostAccess is set when the synced informer gets a Forbidden or
	// Unauthorized error (see onWatchError).
	lostAccess atomic.Bool
}

const (
	// podSyncTimeout bounds the wait for the first list of the pods, in the
	// run that starts the informer.
	podSyncTimeout = 3 * time.Second
	// notSyncedWarnRuns is how many runs the informer may take to sync before
	// a warning, such as when the Cluster Agent may not list or watch pods.
	notSyncedWarnRuns = 4
	// watchStaleAfter is how long the informer may receive nothing before the
	// pods are listed again. The API server usually sends a bookmark about
	// every minute even when no pod changes, but Kubernetes does not guarantee
	// it: receiving nothing is a reason to refresh the cache, not proof that
	// the watch is broken, and a healthy but quiet watch can reach it too.
	watchStaleAfter = 3 * time.Minute
)

var errPodSourceClosed = errors.New("the pod source is closed")

func newInformerPods(schedulerName string) *informerPods {
	return &informerPods{schedulerName: schedulerName, newClient: apiServerInformerClient, now: time.Now}
}

func apiServerInformerClient() (kubernetes.Interface, error) {
	client, err := apiserver.GetAPIClient()
	if err != nil {
		return nil, fmt.Errorf("getting the API server client: %w", err)
	}
	return client.InformerCl, nil
}

func (p *informerPods) list(ctx context.Context) ([]*corev1.Pod, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil, errPodSourceClosed
	}
	if p.lister != nil && p.lostAccess.Swap(false) {
		// The cache holds the pods from before the access was lost: start
		// again from a new list, and a new baseline, rather than count them.
		log.Warnf("Scheduling goodput: lost access to the pods of %s, so KAI PodGroups are not counted until they are listed again: %v", p.schedulerName, p.watchErr())
		p.stopLocked()
		return nil, errPodsNotSynced
	}
	if p.lister != nil && p.synced() && p.watchStalled() {
		// The cache may be stale, even if the API server answers lists, or the
		// watch may only be quiet: either way, a new informer lists the pods
		// again below. If that list completes in this run, counting goes on
		// from it, and otherwise the run gets errPodsNotSynced and the goodput
		// starts a new baseline.
		apiErrors.Inc(kaiScheduler, "watch_pods")
		log.Debugf("Scheduling goodput: the pod watch of %s received nothing for over %s, listing the pods again (last error: %v)", p.schedulerName, watchStaleAfter, p.watchErr())
		p.stopLocked()
	}
	if p.lister == nil {
		if err := p.start(); err != nil {
			return nil, err
		}
		// Wait for the first list within the run, so that a new leader loses
		// one interval, as for Kueue, rather than two. Cancel cancels ctx
		// before it closes the source, so this does not hold it up.
		syncCtx, cancel := context.WithTimeout(ctx, podSyncTimeout)
		cache.WaitForCacheSync(syncCtx.Done(), p.synced)
		cancel()
	}
	if !p.synced() {
		p.notSyncedRuns++
		if p.notSyncedRuns >= notSyncedWarnRuns && !p.warned {
			p.warned = true
			log.Warnf("Scheduling goodput: the pods of %s are not listed yet, so KAI PodGroups are not counted; check that the Cluster Agent can list and watch pods (last error: %v)", p.schedulerName, p.watchErr())
		}
		return nil, errPodsNotSynced
	}
	p.notSyncedRuns = 0
	return p.lister.List(labels.Everything())
}

// start creates and starts the informer. p.mu must be held.
func (p *informerPods) start() error {
	client, err := p.newClient()
	if err != nil {
		return err
	}
	selector := fields.OneTermEqualSelector("spec.schedulerName", p.schedulerName).String()
	factory := informers.NewSharedInformerFactoryWithOptions(client, 0,
		informers.WithTweakListOptions(func(options *metav1.ListOptions) { options.FieldSelector = selector }))
	pods := factory.Core().V1().Pods()
	informer := pods.Informer()
	if err := informer.SetTransform(slimPod); err != nil {
		return fmt.Errorf("setting the pod transform: %w", err)
	}
	stopCh := make(chan struct{})
	if err := informer.SetWatchErrorHandler(func(_ *cache.Reflector, err error) {
		p.onWatchError(stopCh, informer.HasSynced, err)
	}); err != nil {
		return fmt.Errorf("setting the watch error handler: %w", err)
	}
	p.lister = pods.Lister()
	p.synced = informer.HasSynced
	p.stopCh = stopCh
	p.progress = informer.LastSyncResourceVersion
	p.lastVersion, p.lastProgress = "", p.now()
	p.notSyncedRuns, p.warned = 0, false
	p.lostAccess.Store(false)
	factory.Start(p.stopCh)
	return nil
}

// watchStalled tells whether the informer has received nothing, not even a
// bookmark, for longer than watchStaleAfter, so that the pods are listed
// again. The informer retries a broken watch on its own and keeps its cache
// meanwhile, and a list that succeeds does not mean that the watch works
// again: only what the watch receives tells that the cache is fresh. Receiving
// nothing does not prove the watch is broken either, as bookmarks are not
// guaranteed: it only means the cache is not known to be fresh. p.mu must be
// held.
func (p *informerPods) watchStalled() bool {
	now := p.now()
	if version := p.progress(); version != p.lastVersion {
		p.lastVersion, p.lastProgress = version, now
		return false
	}
	return now.Sub(p.lastProgress) > watchStaleAfter
}

// onWatchError records an error of the informer. The informer retries on its
// own and keeps its cache meanwhile, which is right for a short disconnection.
// A Forbidden or Unauthorized error once it synced means the Cluster Agent
// lost access to the pods, which retrying does not fix: the next list stops
// the informer instead of counting the last pods it saw. Errors of an informer
// already stopped are ignored.
func (p *informerPods) onWatchError(stopCh <-chan struct{}, synced cache.InformerSynced, err error) {
	apiErrors.Inc(kaiScheduler, "watch_pods")
	p.errMu.Lock()
	p.lastWatchErr = err
	p.errMu.Unlock()
	select {
	case <-stopCh:
		return
	default:
	}
	if synced() && (apierrors.IsForbidden(err) || apierrors.IsUnauthorized(err)) {
		p.lostAccess.Store(true)
	}
}

func (p *informerPods) watchErr() error {
	p.errMu.Lock()
	defer p.errMu.Unlock()
	return p.lastWatchErr
}

// stop stops the informer, which starts again on the next list.
func (p *informerPods) stop() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stopLocked()
}

// close stops the informer for good: the next lists fail.
func (p *informerPods) close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = true
	p.stopLocked()
}

func (p *informerPods) stopLocked() {
	if p.stopCh != nil {
		close(p.stopCh)
	}
	p.stopCh, p.lister, p.synced = nil, nil, nil
}

// slimPod keeps only what the scheduling goodput reads of a pod, to keep the
// memory of the informer small.
func slimPod(obj interface{}) (interface{}, error) {
	pod, ok := obj.(*corev1.Pod)
	if !ok {
		// Such as a cache.DeletedFinalStateUnknown, which is kept as is.
		return obj, nil
	}
	slim := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:              pod.Name,
			Namespace:         pod.Namespace,
			UID:               pod.UID,
			ResourceVersion:   pod.ResourceVersion,
			DeletionTimestamp: pod.DeletionTimestamp,
		},
		Spec:   corev1.PodSpec{NodeSelector: pod.Spec.NodeSelector},
		Status: corev1.PodStatus{Phase: pod.Status.Phase},
	}
	// Only the required node affinity tells a GPU model; pod (anti-)affinity
	// and preferred terms are not kept.
	if affinity := pod.Spec.Affinity; affinity != nil && affinity.NodeAffinity != nil && affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution != nil {
		slim.Spec.Affinity = &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
			RequiredDuringSchedulingIgnoredDuringExecution: affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution,
		}}
	}
	for _, annotation := range []string{kaiPodGroupAnnotation, kaiGPUFractionAnnotation} {
		if value, found := pod.Annotations[annotation]; found {
			if slim.Annotations == nil {
				slim.Annotations = map[string]string{}
			}
			slim.Annotations[annotation] = value
		}
	}
	for _, container := range pod.Spec.Containers {
		slim.Spec.Containers = append(slim.Spec.Containers, corev1.Container{Resources: gpuResources(container.Resources)})
	}
	for _, container := range pod.Spec.InitContainers {
		slim.Spec.InitContainers = append(slim.Spec.InitContainers, corev1.Container{Resources: gpuResources(container.Resources), RestartPolicy: container.RestartPolicy})
	}
	slim.Status.InitContainerStatuses = terminatedStatuses(pod.Status.InitContainerStatuses)
	slim.Status.ContainerStatuses = terminatedStatuses(pod.Status.ContainerStatuses)
	return slim, nil
}

// gpuResources keeps only the GPU requests and limits of a container.
func gpuResources(resources corev1.ResourceRequirements) corev1.ResourceRequirements {
	var gpus corev1.ResourceRequirements
	for _, name := range gpuutil.GPUResourceNames {
		resource := corev1.ResourceName(name)
		if quantity, found := resources.Requests[resource]; found {
			if gpus.Requests == nil {
				gpus.Requests = corev1.ResourceList{}
			}
			gpus.Requests[resource] = quantity
		}
		if quantity, found := resources.Limits[resource]; found {
			if gpus.Limits == nil {
				gpus.Limits = corev1.ResourceList{}
			}
			gpus.Limits[resource] = quantity
		}
	}
	return gpus
}

func terminatedStatuses(statuses []corev1.ContainerStatus) []corev1.ContainerStatus {
	var out []corev1.ContainerStatus
	for _, status := range statuses {
		// Only when a container terminated is read.
		if status.State.Terminated != nil {
			out = append(out, corev1.ContainerStatus{State: corev1.ContainerState{
				Terminated: &corev1.ContainerStateTerminated{FinishedAt: status.State.Terminated.FinishedAt},
			}})
		}
	}
	return out
}

// apiServerJobs reads Jobs with the API server client of the Cluster Agent.
type apiServerJobs struct{}

func (apiServerJobs) getJob(ctx context.Context, namespace, name string) (*batchv1.Job, error) {
	client, err := apiserver.GetAPIClient()
	if err != nil {
		return nil, fmt.Errorf("getting the API server client: %w", err)
	}
	job, err := client.Cl.BatchV1().Jobs(namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("getting Job %s/%s: %w", namespace, name, err)
	}
	return job, nil
}
