// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package observerimpl

import (
	"context"
	"slices"
	"strings"
	"sync"

	"github.com/DataDog/datadog-agent/comp/anomalydetection/internal/logging"
	"github.com/DataDog/datadog-agent/comp/anomalydetection/internal/servicefilter"
	taggertypes "github.com/DataDog/datadog-agent/comp/core/tagger/types"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
)

const (
	podWatcherSubscriberName = "anomalydetection-pod-service-watcher"
	podStandardLabelPrefix   = "tags.datadoghq.com/"
	podServiceLabelKey       = "tags.datadoghq.com/service"
)

// podWmetaStore is the subset of workloadmeta.Component used by podServiceWatcher.
type podWmetaStore interface {
	Subscribe(name string, priority workloadmeta.SubscriberPriority, filter *workloadmeta.Filter) chan workloadmeta.EventBundle
	Unsubscribe(ch chan workloadmeta.EventBundle)
}

// podTaggerStore is the subset of tagger.Component used by podServiceWatcher.
type podTaggerStore interface {
	Tag(entityID taggertypes.EntityID, cardinality taggertypes.TagCardinality) ([]string, error)
	Subscribe(subscriptionID string, filter *taggertypes.Filter) (taggertypes.Subscription, error)
}

type trackedPod struct {
	services         []string
	containerIDs     []string
	explicitServices bool
}

// podServiceWatcher watches workloadmeta pods and tagger entities to dynamically update observer service filtering.
type podServiceWatcher struct {
	baseConfig     servicefilter.Config
	targetPolicy   servicefilter.Policy
	wmeta          podWmetaStore
	tagger         podTaggerStore
	onFilterChange func(*servicefilter.Filter)

	pods                  map[string]*trackedPod
	containerToPod        map[string]string
	serviceRefCounts      map[string]int
	lastEffectiveServices []string
	warnedRawAnnotation   map[string]string

	startOnce sync.Once
	stopOnce  sync.Once
	cancel    context.CancelFunc
	stopped   sync.WaitGroup
}

func newPodServiceWatcher(
	baseConfig servicefilter.Config,
	wmeta podWmetaStore,
	tagger podTaggerStore,
	onFilterChange func(*servicefilter.Filter),
) *podServiceWatcher {
	targetPolicy := servicefilter.PolicyBlock
	if baseConfig.DefaultPolicy == servicefilter.PolicyBlock {
		targetPolicy = servicefilter.PolicyAllow
	}
	return &podServiceWatcher{
		baseConfig:            baseConfig,
		targetPolicy:          targetPolicy,
		wmeta:                 wmeta,
		tagger:                tagger,
		onFilterChange:        onFilterChange,
		pods:                  make(map[string]*trackedPod),
		containerToPod:        make(map[string]string),
		serviceRefCounts:      make(map[string]int),
		lastEffectiveServices: slices.Clone(baseConfig.StaticServices),
		warnedRawAnnotation:   make(map[string]string),
	}
}

func (w *podServiceWatcher) start(ctx context.Context) {
	w.startOnce.Do(func() {
		if w.wmeta == nil {
			return
		}
		runCtx, cancel := context.WithCancel(ctx)
		w.cancel = cancel

		wmetaFilter := workloadmeta.NewFilterBuilder().
			AddKind(workloadmeta.KindKubernetesPod).
			Build()
		wmetaCh := w.wmeta.Subscribe(podWatcherSubscriberName, workloadmeta.NormalPriority, wmetaFilter)

		var taggerSub taggertypes.Subscription
		var taggerCh chan []taggertypes.EntityEvent
		if w.tagger != nil {
			tagFilter := taggertypes.NewFilterBuilder().
				Include(taggertypes.KubernetesPodUID, taggertypes.ContainerID).
				Build(taggertypes.LowCardinality)
			sub, err := w.tagger.Subscribe(podWatcherSubscriberName, tagFilter)
			if err != nil {
				logging.Warnf("pod service watcher failed to subscribe to tagger, falling back to workloadmeta-driven lookups: %v", err)
			} else if sub != nil {
				taggerSub = sub
				taggerCh = sub.EventsChan()
			}
		}

		w.stopped.Add(1)
		go w.run(runCtx, wmetaCh, taggerSub, taggerCh)
	})
}

func (w *podServiceWatcher) stop() {
	w.stopOnce.Do(func() {
		if w.cancel != nil {
			w.cancel()
		}
		w.stopped.Wait()
	})
}

func (w *podServiceWatcher) run(
	ctx context.Context,
	wmetaCh chan workloadmeta.EventBundle,
	taggerSub taggertypes.Subscription,
	taggerCh chan []taggertypes.EntityEvent,
) {
	defer w.stopped.Done()
	defer w.wmeta.Unsubscribe(wmetaCh)
	if taggerSub != nil {
		defer taggerSub.Unsubscribe()
	}

	for wmetaCh != nil || taggerCh != nil {
		select {
		case <-ctx.Done():
			return
		case bundle, ok := <-wmetaCh:
			if !ok {
				wmetaCh = nil
				continue
			}
			w.handleWorkloadMetaBundle(bundle)
		case events, ok := <-taggerCh:
			if !ok {
				taggerCh = nil
				continue
			}
			w.handleTaggerEvents(events)
		}
	}
}

func (w *podServiceWatcher) handleWorkloadMetaBundle(bundle workloadmeta.EventBundle) {
	bundle.Acknowledge()
	changed := false
	for _, event := range bundle.Events {
		pod, ok := event.Entity.(*workloadmeta.KubernetesPod)
		if !ok || pod == nil || pod.EntityID.ID == "" {
			continue
		}
		switch event.Type {
		case workloadmeta.EventTypeUnset:
			delete(w.warnedRawAnnotation, pod.EntityID.ID)
			if w.untrackPod(pod.EntityID.ID) {
				changed = true
			}
		case workloadmeta.EventTypeSet:
			if w.handlePodSet(pod) {
				changed = true
			}
		}
	}
	if changed {
		w.reconcileFilter()
	}
}

func (w *podServiceWatcher) handlePodSet(pod *workloadmeta.KubernetesPod) bool {
	parsed, found, err := servicefilter.ParsePodAnnotation(pod.Annotations)
	if err != nil {
		raw := pod.Annotations[servicefilter.PodAnnotationKey]
		if prevRaw, warned := w.warnedRawAnnotation[pod.EntityID.ID]; !warned || prevRaw != raw {
			w.warnedRawAnnotation[pod.EntityID.ID] = raw
			logging.Warnf("pod %s/%s (%s) has invalid %s annotation: %v", pod.Namespace, pod.Name, pod.EntityID.ID, servicefilter.PodAnnotationKey, err)
		}
		return w.untrackPod(pod.EntityID.ID)
	}
	delete(w.warnedRawAnnotation, pod.EntityID.ID)

	if !found || !parsed.HasPolicy || parsed.Policy != w.targetPolicy {
		return w.untrackPod(pod.EntityID.ID)
	}

	containerIDs := collectPodContainerIDs(pod)
	if len(parsed.Services) > 0 {
		return w.updateTrackedPod(pod.EntityID.ID, parsed.Services, containerIDs, true)
	}
	services := w.resolvePodServices(pod, containerIDs)
	return w.updateTrackedPod(pod.EntityID.ID, services, containerIDs, false)
}

func (w *podServiceWatcher) handleTaggerEvents(events []taggertypes.EntityEvent) {
	changed := false
	for _, ev := range events {
		if ev.EventType == taggertypes.EventTypeDeleted {
			continue
		}
		var podUID string
		switch ev.Entity.ID.GetPrefix() {
		case taggertypes.KubernetesPodUID:
			podUID = ev.Entity.ID.GetID()
		case taggertypes.ContainerID:
			podUID = w.containerToPod[ev.Entity.ID.GetID()]
		default:
			continue
		}
		if podUID == "" {
			continue
		}
		tp, ok := w.pods[podUID]
		if !ok || tp.explicitServices {
			continue
		}
		services := w.resolveServicesFromTagger(podUID, tp.containerIDs)
		if w.updateTrackedPod(podUID, services, tp.containerIDs, false) {
			changed = true
		}
	}
	if changed {
		w.reconcileFilter()
	}
}

func (w *podServiceWatcher) resolvePodServices(pod *workloadmeta.KubernetesPod, containerIDs []string) []string {
	if w.tagger != nil {
		return w.resolveServicesFromTagger(pod.EntityID.ID, containerIDs)
	}
	return resolveServicesFromPodLabels(pod)
}

func (w *podServiceWatcher) resolveServicesFromTagger(podUID string, containerIDs []string) []string {
	if w.tagger == nil {
		return nil
	}
	var allTags []string
	if podTags, err := w.tagger.Tag(taggertypes.NewEntityID(taggertypes.KubernetesPodUID, podUID), taggertypes.LowCardinality); err == nil {
		allTags = append(allTags, podTags...)
	}
	for _, cid := range containerIDs {
		if ctrTags, err := w.tagger.Tag(taggertypes.NewEntityID(taggertypes.ContainerID, cid), taggertypes.LowCardinality); err == nil {
			allTags = append(allTags, ctrTags...)
		}
	}
	return servicefilter.ExtractServicesFromTags(allTags)
}

func resolveServicesFromPodLabels(pod *workloadmeta.KubernetesPod) []string {
	if pod == nil || len(pod.Labels) == 0 {
		return nil
	}
	var tags []string
	if svc := strings.TrimSpace(pod.Labels[podServiceLabelKey]); svc != "" {
		tags = append(tags, "service:"+svc)
	}
	for _, ctr := range pod.Containers {
		if ctr.Name == "" {
			continue
		}
		if svc := strings.TrimSpace(pod.Labels[podStandardLabelPrefix+ctr.Name+".service"]); svc != "" {
			tags = append(tags, "service:"+svc)
		}
	}
	return servicefilter.ExtractServicesFromTags(tags)
}

func (w *podServiceWatcher) untrackPod(podUID string) bool {
	tp, ok := w.pods[podUID]
	if !ok {
		return false
	}
	for _, cid := range tp.containerIDs {
		if w.containerToPod[cid] == podUID {
			delete(w.containerToPod, cid)
		}
	}
	refChanged := false
	for _, svc := range tp.services {
		if w.decrementServiceRef(svc) {
			refChanged = true
		}
	}
	delete(w.pods, podUID)
	return refChanged
}

func (w *podServiceWatcher) updateTrackedPod(podUID string, services, containerIDs []string, explicitServices bool) bool {
	prev, existed := w.pods[podUID]
	if existed {
		for _, cid := range prev.containerIDs {
			if w.containerToPod[cid] == podUID {
				delete(w.containerToPod, cid)
			}
		}
	}
	for _, cid := range containerIDs {
		w.containerToPod[cid] = podUID
	}

	if existed && prev.explicitServices == explicitServices && slices.Equal(prev.services, services) {
		prev.containerIDs = slices.Clone(containerIDs)
		return false
	}

	refChanged := false
	if existed {
		for _, svc := range prev.services {
			if w.decrementServiceRef(svc) {
				refChanged = true
			}
		}
	}
	for _, svc := range services {
		if w.incrementServiceRef(svc) {
			refChanged = true
		}
	}

	w.pods[podUID] = &trackedPod{
		services:         slices.Clone(services),
		containerIDs:     slices.Clone(containerIDs),
		explicitServices: explicitServices,
	}
	return refChanged
}

func (w *podServiceWatcher) incrementServiceRef(svc string) bool {
	prev := w.serviceRefCounts[svc]
	w.serviceRefCounts[svc] = prev + 1
	return prev == 0
}

func (w *podServiceWatcher) decrementServiceRef(svc string) bool {
	prev := w.serviceRefCounts[svc]
	if prev <= 1 {
		delete(w.serviceRefCounts, svc)
		return prev == 1
	}
	w.serviceRefCounts[svc] = prev - 1
	return false
}

func (w *podServiceWatcher) reconcileFilter() {
	dynamicServices := make([]string, 0, len(w.serviceRefCounts))
	for svc, count := range w.serviceRefCounts {
		if count > 0 {
			dynamicServices = append(dynamicServices, svc)
		}
	}
	slices.Sort(dynamicServices)

	effective := mergeSortedUnique(w.baseConfig.StaticServices, dynamicServices)
	if slices.Equal(effective, w.lastEffectiveServices) {
		return
	}
	w.lastEffectiveServices = effective
	if w.onFilterChange != nil {
		w.onFilterChange(w.baseConfig.BuildFilter(dynamicServices))
	}
}

func collectPodContainerIDs(pod *workloadmeta.KubernetesPod) []string {
	if pod == nil || len(pod.Containers) == 0 {
		return nil
	}
	ids := make([]string, 0, len(pod.Containers))
	for _, ctr := range pod.Containers {
		if ctr.ID != "" {
			ids = append(ids, ctr.ID)
		}
	}
	return ids
}

func mergeSortedUnique(a, b []string) []string {
	if len(a) == 0 && len(b) == 0 {
		return nil
	}
	merged := make([]string, 0, len(a)+len(b))
	merged = append(merged, a...)
	merged = append(merged, b...)
	slices.Sort(merged)
	return slices.Compact(merged)
}
