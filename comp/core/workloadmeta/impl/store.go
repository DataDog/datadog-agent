// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package workloadmetaimpl

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"time"

	"github.com/cenkalti/backoff/v7"

	wmdef "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/comp/core/workloadmeta/telemetry"
	pkgerrors "github.com/DataDog/datadog-agent/pkg/errors"
	"github.com/DataDog/datadog-agent/pkg/status/health"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	"github.com/DataDog/datadog-agent/pkg/util/retry"
)

const (
	retryCollectorInitialInterval = 1 * time.Second
	retryCollectorMaxInterval     = 30 * time.Second
	defaultPullCollectorInterval  = 5 * time.Second
	minCollectorPullInterval      = 1 * time.Second
	maxCollectorPullTime          = 1 * time.Minute
	pullTickerTolerance           = 100 * time.Millisecond
	eventBundleChTimeout          = 1 * time.Second
	closeEventBundleChTimeout     = 10 * time.Second
	eventChBufferSize             = 50
	// firstPullWaitTimeout is how long the pull goroutine waits for at least one
	// collector before doing the first pull.
	firstPullWaitTimeout = 30 * time.Second
)

type subscriber struct {
	name     string
	priority wmdef.SubscriberPriority
	ch       chan wmdef.EventBundle
	filter   *wmdef.Filter
}

// start starts the workload metadata store.
func (w *workloadmeta) start(ctx context.Context) {
	w.firstCollectorReady = make(chan struct{})

	w.startWg.Add(1)
	go func() {
		defer w.startWg.Done()
		health := health.RegisterLiveness("workloadmeta-store")
		for {
			select {
			case <-health.C:

			case evs := <-w.eventCh:
				telemetry.PendingEventBundles.Dec()
				w.handleEvents(evs)

			case source := <-w.unexpectedSourceCh:
				w.stopExpectingSource(source)

			case <-ctx.Done():
				err := health.Deregister()
				if err != nil {
					w.log.Warnf("error de-registering health check: %s", err)
				}
				return
			}
		}
	}()

	// Start collectors in the background so we don't block the pull goroutine
	// for the full retry duration (which can cause E2E timeouts when context
	// is cancelled during slow startup).
	w.startWg.Add(1)
	go func() {
		defer w.startWg.Done()
		if err := w.startCandidatesWithRetry(ctx); err != nil && ctx.Err() == nil {
			w.log.Errorf("error starting collectors: %s", err)
		}
	}()

	w.startWg.Add(1)
	go func() {
		defer w.startWg.Done()
		pullTicker := time.NewTicker(minCollectorPullInterval)

		// Wait for at least one collector or timeout before first pull, so we
		// don't signal CollectorsInitialized after an empty pull
		// but also don't block on full startCandidatesWithRetry.
		select {
		case <-w.firstCollectorReady:
			w.log.Debug("collector startup resolved, starting pull loop")
		case <-time.After(firstPullWaitTimeout):
			w.log.Warnf("no workloadmeta collector ready after %s, starting pull loop anyway", firstPullWaitTimeout)
		case <-ctx.Done():
			pullTicker.Stop()
			w.unsubscribeAll()
			w.log.Infof("stopped workloadmeta store")
			return
		}
		w.pull(ctx)
		w.updateCollectorStatus(wmdef.CollectorsInitialized)

		// Register liveness only after we're in the pull loop.
		health := health.RegisterLiveness("workloadmeta-puller")

		for {
			select {
			case <-health.C:

			case <-pullTicker.C:
				w.pull(ctx)

			case <-ctx.Done():
				pullTicker.Stop()

				err := health.Deregister()
				if err != nil {
					w.log.Warnf("error de-registering health check: %s", err)
				}

				w.unsubscribeAll()

				w.log.Infof("stopped workloadmeta store")

				return
			}
		}
	}()

	w.log.Info("workloadmeta store initialized successfully")
}

// Subscribe returns a channel where workload metadata events will be streamed
// as they happen. On first subscription, it will also generate an EventTypeSet
// event for each entity present in the store that matches filter, unless the
// filter type is EventTypeUnset.
func (w *workloadmeta) Subscribe(name string, priority wmdef.SubscriberPriority, filter *wmdef.Filter) chan wmdef.EventBundle {
	// ch needs to be buffered since we'll send it events before the
	// subscriber has the chance to start receiving from it. if it's
	// unbuffered, it'll deadlock.
	sub := subscriber{
		name:     name,
		priority: priority,
		ch:       make(chan wmdef.EventBundle, 1),
		filter:   filter,
	}

	var events []wmdef.Event

	// lock the store and only unlock once the subscriber has been added,
	// otherwise the subscriber can lose events. adding the subscriber
	// before locking the store can cause deadlocks if the store sends
	// events before this function returns.
	w.storeMut.RLock()
	defer w.storeMut.RUnlock()

	if filter == nil || filter.EventType() != wmdef.EventTypeUnset {
		for kind, entitiesOfKind := range w.store {
			if !sub.filter.MatchKind(kind) {
				continue
			}

			for _, cachedEntity := range entitiesOfKind {
				entity := cachedEntity.get(sub.filter.Source())
				if entity != nil && sub.filter.MatchEntity(entity) {
					events = append(events, wmdef.Event{
						Type:       wmdef.EventTypeSet,
						Entity:     entity,
						IsComplete: w.completeness.isComplete(kind, cachedEntity.reportedSources()),
					})
				}
			}
		}

		// sort events by kind and ID for deterministic ordering
		sort.Slice(events, func(i, j int) bool {
			a := events[i].Entity.GetID()
			b := events[j].Entity.GetID()

			if a.Kind != b.Kind {
				return a.Kind < b.Kind
			}

			return a.ID < b.ID
		})
	}

	w.subscribersMut.Lock()
	defer w.subscribersMut.Unlock()

	// notifyChannel should not wait when doing the first subscription, as
	// the subscriber is not ready to receive events yet
	w.notifyChannel(sub.name, sub.ch, events, false)

	w.subscribers = append(w.subscribers, sub)
	sort.SliceStable(w.subscribers, func(i, j int) bool {
		return w.subscribers[i].priority < w.subscribers[j].priority
	})

	telemetry.Subscribers.Inc()

	return sub.ch
}

// Unsubscribe ends a subscription to entity events and closes its channel.
func (w *workloadmeta) Unsubscribe(ch chan wmdef.EventBundle) {
	w.subscribersMut.Lock()
	defer w.subscribersMut.Unlock()

	for i, sub := range w.subscribers {
		if sub.ch == ch {
			w.subscribers = slices.Delete(w.subscribers, i, i+1)
			telemetry.Subscribers.Dec()
			close(ch)
			return
		}
	}
}

// GetContainer implements Store#GetContainer.
func (w *workloadmeta) GetContainer(id string) (*wmdef.Container, error) {
	entity, err := w.getEntityByKind(wmdef.KindContainer, id)
	if err != nil {
		return nil, err
	}

	return entity.(*wmdef.Container), nil
}

// ListContainers implements Store#ListContainers.
func (w *workloadmeta) ListContainers() []*wmdef.Container {
	return w.ListContainersWithFilter(nil)
}

// ListContainersWithFilter implements Store#ListContainersWithFilter
func (w *workloadmeta) ListContainersWithFilter(filter wmdef.EntityFilterFunc[*wmdef.Container]) []*wmdef.Container {
	entities := w.listEntitiesByKind(wmdef.KindContainer)

	// Not very efficient
	containers := make([]*wmdef.Container, 0, len(entities))
	for _, entity := range entities {
		container := entity.(*wmdef.Container)

		if filter == nil || filter(container) {
			containers = append(containers, container)
		}
	}

	return containers
}

// GetKubernetesPod implements Store#GetKubernetesPod
func (w *workloadmeta) GetKubernetesPod(id string) (*wmdef.KubernetesPod, error) {
	entity, err := w.getEntityByKind(wmdef.KindKubernetesPod, id)
	if err != nil {
		return nil, err
	}

	return entity.(*wmdef.KubernetesPod), nil
}

// GetKubernetesPodByName implements Store#GetKubernetesPodByName
func (w *workloadmeta) GetKubernetesPodByName(podName, podNamespace string) (*wmdef.KubernetesPod, error) {
	entities := w.listEntitiesByKind(wmdef.KindKubernetesPod)

	// TODO race condition with statefulsets
	// If a statefulset pod is recreated, the pod name and namespace would be identical, but the pod UID would be
	// different. There is the possibility that the new pod is added to the workloadmeta store before the old one is
	// removed, so there is a chance that the wrong pod is returned.
	for k := range entities {
		entity := entities[k].(*wmdef.KubernetesPod)
		if entity.Name == podName && entity.Namespace == podNamespace {
			return entity, nil
		}
	}

	return nil, pkgerrors.NewNotFound(podName)
}

// ListKubernetesPods implements Store#ListKubernetesPods
func (w *workloadmeta) ListKubernetesPods() []*wmdef.KubernetesPod {
	entities := w.listEntitiesByKind(wmdef.KindKubernetesPod)

	pods := make([]*wmdef.KubernetesPod, 0, len(entities))
	for i := range entities {
		pods = append(pods, entities[i].(*wmdef.KubernetesPod))
	}

	return pods
}

func (w *workloadmeta) GetKubeletMetrics() (*wmdef.KubeletMetrics, error) {
	// There should only be one entity of this kind with the ID used in the
	// Kubelet collector
	entity, err := w.getEntityByKind(wmdef.KindKubeletMetrics, wmdef.KubeletMetricsID)
	if err != nil {
		return nil, err
	}

	return entity.(*wmdef.KubeletMetrics), nil
}

func (w *workloadmeta) GetKubeCapabilities() (*wmdef.KubeCapabilities, error) {
	// There should only be one entity of this kind with the ID used in the
	// Kubelet collector
	entity, err := w.getEntityByKind(wmdef.KindKubeCapabilities, wmdef.KubeCapabilitiesID)
	if err != nil {
		return nil, err
	}

	return entity.(*wmdef.KubeCapabilities), nil
}

// GetProcess implements Store#GetProcess.
func (w *workloadmeta) GetProcess(pid int32) (*wmdef.Process, error) {
	id := strconv.Itoa(int(pid))

	entity, err := w.getEntityByKind(wmdef.KindProcess, id)
	if err != nil {
		return nil, err
	}

	return entity.(*wmdef.Process), nil
}

// ListProcesses implements Store#ListProcesses.
func (w *workloadmeta) ListProcesses() []*wmdef.Process {
	entities := w.listEntitiesByKind(wmdef.KindProcess)

	processes := make([]*wmdef.Process, 0, len(entities))
	for i := range entities {
		processes = append(processes, entities[i].(*wmdef.Process))
	}

	return processes
}

// ListProcessesWithFilter implements Store#ListProcessesWithFilter
func (w *workloadmeta) ListProcessesWithFilter(filter wmdef.EntityFilterFunc[*wmdef.Process]) []*wmdef.Process {
	entities := w.listEntitiesByKind(wmdef.KindProcess)

	processes := make([]*wmdef.Process, 0, len(entities))
	for i := range entities {
		process := entities[i].(*wmdef.Process)

		if filter == nil || filter(process) {
			processes = append(processes, process)
		}
	}

	return processes
}

// GetContainerForProcess implements Store#GetContainerForProcess
func (w *workloadmeta) GetContainerForProcess(processID string) (*wmdef.Container, error) {
	w.storeMut.RLock()
	defer w.storeMut.RUnlock()

	processEntities, ok := w.store[wmdef.KindProcess]
	if !ok {
		return nil, pkgerrors.NewNotFound(string(wmdef.KindProcess))
	}

	processEntity, ok := processEntities[processID]
	if !ok {
		return nil, pkgerrors.NewNotFound(processID)
	}

	process := processEntity.cached.(*wmdef.Process)
	if process.Owner == nil || process.Owner.Kind != wmdef.KindContainer {
		return nil, pkgerrors.NewNotFound(processID)
	}

	containerEntities, ok := w.store[wmdef.KindContainer]
	if !ok {
		return nil, pkgerrors.NewNotFound(process.Owner.ID)
	}

	container, ok := containerEntities[process.Owner.ID]
	if !ok {
		return nil, pkgerrors.NewNotFound(process.Owner.ID)
	}

	return container.cached.(*wmdef.Container), nil
}

// GetKubernetesPodForContainer implements Store#GetKubernetesPodForContainer
func (w *workloadmeta) GetKubernetesPodForContainer(containerID string) (*wmdef.KubernetesPod, error) {
	w.storeMut.RLock()
	defer w.storeMut.RUnlock()

	containerEntities, ok := w.store[wmdef.KindContainer]
	if !ok {
		return nil, pkgerrors.NewNotFound(containerID)
	}

	containerEntity, ok := containerEntities[containerID]
	if !ok {
		return nil, pkgerrors.NewNotFound(containerID)
	}

	container := containerEntity.cached.(*wmdef.Container)
	if container.Owner == nil || container.Owner.Kind != wmdef.KindKubernetesPod {
		return nil, pkgerrors.NewNotFound(containerID)
	}

	podEntities, ok := w.store[wmdef.KindKubernetesPod]
	if !ok {
		return nil, pkgerrors.NewNotFound(container.Owner.ID)
	}

	pod, ok := podEntities[container.Owner.ID]
	if !ok {
		return nil, pkgerrors.NewNotFound(container.Owner.ID)
	}

	return pod.cached.(*wmdef.KubernetesPod), nil
}

// GetKubernetesNode implements Store#GetKubernetesNode.
func (w *workloadmeta) GetKubernetesNode(name string) (*wmdef.KubernetesNode, error) {
	entity, err := w.getEntityByKind(wmdef.KindKubernetesNode, name)
	if err != nil {
		return nil, err
	}

	return entity.(*wmdef.KubernetesNode), nil
}

// ListKubernetesNodes implements Store#ListKubernetesNodes.
func (w *workloadmeta) ListKubernetesNodes() []*wmdef.KubernetesNode {
	entities := w.listEntitiesByKind(wmdef.KindKubernetesNode)

	nodes := make([]*wmdef.KubernetesNode, 0, len(entities))
	for _, entity := range entities {
		nodes = append(nodes, entity.(*wmdef.KubernetesNode))
	}

	return nodes
}

// GetKubernetesDeployment implements Store#GetKubernetesDeployment
func (w *workloadmeta) GetKubernetesDeployment(id string) (*wmdef.KubernetesDeployment, error) {
	entity, err := w.getEntityByKind(wmdef.KindKubernetesDeployment, id)
	if err != nil {
		return nil, err
	}

	return entity.(*wmdef.KubernetesDeployment), nil
}

// GetKubernetesKueueQueue implements Store#GetKubernetesKueueQueue
func (w *workloadmeta) GetKubernetesKueueQueue(id string) (*wmdef.KubernetesKueueQueue, error) {
	entity, err := w.getEntityByKind(wmdef.KindKubernetesKueueQueue, id)
	if err != nil {
		return nil, err
	}

	return entity.(*wmdef.KubernetesKueueQueue), nil
}

// GetKubernetesKueueResourceFlavor implements Store#GetKubernetesKueueResourceFlavor
func (w *workloadmeta) GetKubernetesKueueResourceFlavor(id string) (*wmdef.KubernetesKueueResourceFlavor, error) {
	entity, err := w.getEntityByKind(wmdef.KindKubernetesKueueResourceFlavor, id)
	if err != nil {
		return nil, err
	}

	return entity.(*wmdef.KubernetesKueueResourceFlavor), nil
}

// ListKubernetesKueueResourceFlavors implements Store#ListKubernetesKueueResourceFlavors
func (w *workloadmeta) ListKubernetesKueueResourceFlavors() []*wmdef.KubernetesKueueResourceFlavor {
	entities := w.listEntitiesByKind(wmdef.KindKubernetesKueueResourceFlavor)

	flavors := make([]*wmdef.KubernetesKueueResourceFlavor, 0, len(entities))
	for _, entity := range entities {
		flavors = append(flavors, entity.(*wmdef.KubernetesKueueResourceFlavor))
	}

	return flavors
}

// ListKubernetesKueueTopologies implements Store#ListKubernetesKueueTopologies
func (w *workloadmeta) ListKubernetesKueueTopologies() []*wmdef.KubernetesKueueTopology {
	entities := w.listEntitiesByKind(wmdef.KindKubernetesKueueTopology)

	topologies := make([]*wmdef.KubernetesKueueTopology, 0, len(entities))
	for _, entity := range entities {
		topologies = append(topologies, entity.(*wmdef.KubernetesKueueTopology))
	}

	return topologies
}

// ListKubernetesKAITopologies implements Store#ListKubernetesKAITopologies
func (w *workloadmeta) ListKubernetesKAITopologies() []*wmdef.KubernetesKAITopology {
	entities := w.listEntitiesByKind(wmdef.KindKubernetesKAITopology)

	topologies := make([]*wmdef.KubernetesKAITopology, 0, len(entities))
	for _, entity := range entities {
		topologies = append(topologies, entity.(*wmdef.KubernetesKAITopology))
	}

	return topologies
}

// GetKubernetesKueueWorkload implements Store#GetKubernetesKueueWorkload
func (w *workloadmeta) GetKubernetesKueueWorkload(id string) (*wmdef.KubernetesKueueWorkload, error) {
	entity, err := w.getEntityByKind(wmdef.KindKubernetesKueueWorkload, id)
	if err != nil {
		return nil, err
	}

	return entity.(*wmdef.KubernetesKueueWorkload), nil
}

// GetKubernetesKAIPodGroup implements Store#GetKubernetesKAIPodGroup
func (w *workloadmeta) GetKubernetesKAIPodGroup(id string) (*wmdef.KubernetesKAIPodGroup, error) {
	entity, err := w.getEntityByKind(wmdef.KindKubernetesKAIPodGroup, id)
	if err != nil {
		return nil, err
	}

	return entity.(*wmdef.KubernetesKAIPodGroup), nil
}

// ListECSTasks implements Store#ListECSTasks
func (w *workloadmeta) ListECSTasks() []*wmdef.ECSTask {
	entities := w.listEntitiesByKind(wmdef.KindECSTask)

	tasks := make([]*wmdef.ECSTask, 0, len(entities))
	for _, entity := range entities {
		task := entity.(*wmdef.ECSTask)
		tasks = append(tasks, task)
	}

	return tasks
}

// GetECSTask implements Store#GetECSTask
func (w *workloadmeta) GetECSTask(id string) (*wmdef.ECSTask, error) {
	entity, err := w.getEntityByKind(wmdef.KindECSTask, id)
	if err != nil {
		return nil, err
	}

	return entity.(*wmdef.ECSTask), nil
}

// ListImages implements Store#ListImages
func (w *workloadmeta) ListImages() []*wmdef.ContainerImageMetadata {
	entities := w.listEntitiesByKind(wmdef.KindContainerImageMetadata)

	images := make([]*wmdef.ContainerImageMetadata, 0, len(entities))
	for _, entity := range entities {
		image := entity.(*wmdef.ContainerImageMetadata)
		images = append(images, image)
	}

	return images
}

// GetImage implements Store#GetImage
func (w *workloadmeta) GetImage(id string) (*wmdef.ContainerImageMetadata, error) {
	entity, err := w.getEntityByKind(wmdef.KindContainerImageMetadata, id)
	if err != nil {
		return nil, err
	}

	return entity.(*wmdef.ContainerImageMetadata), nil
}

// GetKubernetesMetadata implements Store#GetKubernetesMetadata.
func (w *workloadmeta) GetKubernetesMetadata(id wmdef.KubeMetadataEntityID) (*wmdef.KubernetesMetadata, error) {
	entity, err := w.getEntityByKind(wmdef.KindKubernetesMetadata, string(id))
	if err != nil {
		return nil, err
	}

	return entity.(*wmdef.KubernetesMetadata), nil
}

// ListKubernetesMetadata implements Store#ListKubernetesMetadata.
func (w *workloadmeta) ListKubernetesMetadata(filterFunc wmdef.EntityFilterFunc[*wmdef.KubernetesMetadata]) []*wmdef.KubernetesMetadata {
	entities := w.listEntitiesByKind(wmdef.KindKubernetesMetadata)

	var metadata []*wmdef.KubernetesMetadata
	for _, entity := range entities {
		kubeMetadata := entity.(*wmdef.KubernetesMetadata)

		if filterFunc == nil || filterFunc(kubeMetadata) {
			metadata = append(metadata, kubeMetadata)
		}
	}

	return metadata
}

// GetGPU implements Store#GetGPU.
func (w *workloadmeta) GetGPU(id string) (*wmdef.GPU, error) {
	entity, err := w.getEntityByKind(wmdef.KindGPU, id)
	if err != nil {
		return nil, err
	}

	return entity.(*wmdef.GPU), nil
}

// GetKubelet implements Store#GetKubelet.
func (w *workloadmeta) GetKubelet() (*wmdef.Kubelet, error) {
	entity, err := w.getEntityByKind(wmdef.KindKubelet, wmdef.KubeletID)
	if err != nil {
		return nil, err
	}

	return entity.(*wmdef.Kubelet), nil
}

// ListGPUs implements Store#ListGPUs.
func (w *workloadmeta) ListGPUs() []*wmdef.GPU {
	entities := w.listEntitiesByKind(wmdef.KindGPU)

	gpuList := make([]*wmdef.GPU, 0, len(entities))
	for i := range entities {
		gpuList = append(gpuList, entities[i].(*wmdef.GPU))
	}

	return gpuList
}

// Notify implements Store#Notify
// Callers must not hold storeMut: a full queue can block until handleEvents acquires it.
func (w *workloadmeta) Notify(events []wmdef.CollectorEvent) {
	if len(events) > 0 {
		telemetry.PendingEventBundles.Inc()
		w.eventCh <- events
	}
}

// ResetProcesses implements Store#ResetProcesses
func (w *workloadmeta) ResetProcesses(newProcesses []wmdef.Entity, source wmdef.Source) {
	w.storeMut.RLock()

	var events []wmdef.CollectorEvent
	newProcessEntities := classifyByKindAndID(newProcesses)[wmdef.KindProcess]

	processStore := w.store[wmdef.KindProcess]
	// Remove processes that are no longer present. Changed processes are
	// updated by their set event below, so they must not be unset first.
	for ID, storedProcess := range processStore {
		if _, found := newProcessEntities[ID]; !found {
			events = append(events, wmdef.CollectorEvent{
				Type:   wmdef.EventTypeUnset,
				Source: source,
				Entity: storedProcess.cached,
			})
		}
	}

	// Add new processes
	for _, newP := range newProcesses {
		events = append(events, wmdef.CollectorEvent{
			Type:   wmdef.EventTypeSet,
			Source: source,
			Entity: newP,
		})
	}

	w.storeMut.RUnlock()
	w.Notify(events)
}

// Reset implements Store#Reset
func (w *workloadmeta) Reset(newEntities []wmdef.Entity, source wmdef.Source) {
	w.storeMut.RLock()

	var events []wmdef.CollectorEvent

	// Create a "set" event for each entity that need to be in the store.
	// The store will takes care of not sending events for entities that already
	// exist and haven't changed.
	for _, newEntity := range newEntities {
		events = append(events, wmdef.CollectorEvent{
			Type:   wmdef.EventTypeSet,
			Source: source,
			Entity: newEntity,
		})
	}

	// Create an "unset" event for each entity that needs to be deleted
	newEntitiesByKindAndID := classifyByKindAndID(newEntities)
	for kind, storedEntitiesOfKind := range w.store {
		initialEntitiesOfKind, found := newEntitiesByKindAndID[kind]
		if !found {
			initialEntitiesOfKind = make(map[string]wmdef.Entity)
		}

		for ID, storedEntity := range storedEntitiesOfKind {
			if _, found = initialEntitiesOfKind[ID]; !found {
				events = append(events, wmdef.CollectorEvent{
					Type:   wmdef.EventTypeUnset,
					Source: source,
					Entity: storedEntity.cached,
				})
			}
		}
	}

	w.storeMut.RUnlock()
	w.Notify(events)
}

// IsInitialized: If startCandidates is run at least once, return true.
func (w *workloadmeta) IsInitialized() bool {
	w.collectorMut.RLock()
	defer w.collectorMut.RUnlock()
	return w.collectorsInitialized == wmdef.CollectorsInitialized
}

func (w *workloadmeta) validatePushEvents(events []wmdef.Event) error {
	for _, event := range events {
		if event.Type != wmdef.EventTypeSet && event.Type != wmdef.EventTypeUnset {
			return errors.New("unsupported Event type: only EventTypeSet and EventTypeUnset types are allowed for push events")
		}
	}
	return nil
}

// Push implements Store#Push
func (w *workloadmeta) Push(source wmdef.Source, events ...wmdef.Event) error {
	err := w.validatePushEvents(events)
	if err != nil {
		return err
	}

	collectorEvents := make([]wmdef.CollectorEvent, len(events))
	for index, event := range events {
		collectorEvents[index] = wmdef.CollectorEvent{
			Type:   event.Type,
			Source: source,
			Entity: event.Entity,
		}
	}

	w.Notify(collectorEvents)
	return nil
}

func (w *workloadmeta) startCandidatesWithRetry(ctx context.Context) error {
	expBackoff := backoff.NewExponentialBackOff()
	expBackoff.InitialInterval = retryCollectorInitialInterval
	expBackoff.MaxInterval = retryCollectorMaxInterval

	if len(w.candidates) == 0 {
		// No collectors to start; allow pull goroutine to proceed (first pull will be empty).
		w.firstCollectorReadyOnce.Do(func() { close(w.firstCollectorReady) })
		// TODO: this should actually probably just be an error?
		return nil
	}

	_, err := backoff.Retry(ctx, func() (any, error) {
		select {
		case <-ctx.Done():
			return nil, backoff.Permanent(fmt.Errorf("stopped before all collectors were able to start: %v", w.candidates))
		default:
		}

		if w.startCandidates(ctx) {
			// All candidates have been processed (started successfully or failed
			// with a non-retriable error). If none of them actually started,
			// unblock the pull goroutine so it can proceed with an empty first
			// pull and signal that the store is initialized, instead of waiting
			// for firstPullWaitTimeout. This avoids autodiscovery logging a
			// spurious "Workloadmeta collectors are not ready" error on every
			// startup in environments with no applicable collector.
			w.firstCollectorReadyOnce.Do(func() { close(w.firstCollectorReady) })
			return nil, nil
		}

		return nil, errors.New("some collectors failed to start. Will retry")
	}, backoff.WithBackOff(expBackoff), backoff.WithMaxElapsedTime(0))
	if err != nil {
		// Close so the pull goroutine unblocks instead of waiting for firstPullWaitTimeout.
		w.firstCollectorReadyOnce.Do(func() { close(w.firstCollectorReady) })
		if ctx.Err() != nil {
			w.log.Debugf("workloadmeta stopped before all collectors started: %s", err)
		} else {
			w.log.Warnf("workloadmeta failed to start collectors: %s", err)
		}
	}
	return err
}

func (w *workloadmeta) startCandidates(ctx context.Context) bool {
	w.collectorMut.Lock()
	defer w.collectorMut.Unlock()

	for id, c := range w.candidates {
		err := c.Start(ctx, w)

		// Leave candidates that returned a retriable error to be
		// re-started in the next tick
		if err != nil && retry.IsErrWillRetry(err) {
			w.log.Debugf("workloadmeta collector %q could not start, but will retry. error: %s", id, err)
			continue
		}

		// Store successfully started collectors for future reference
		if err == nil {
			w.log.Infof("workloadmeta collector %q started successfully", id)
			w.collectors[id] = c

			w.pullsMut.Lock()
			w.pulls[id] = &pullInfo{interval: resolveCollectorPullInterval(c)}
			w.pullsMut.Unlock()

			w.firstCollectorReadyOnce.Do(func() {
				close(w.firstCollectorReady)
			})
		} else {
			w.log.Infof("workloadmeta collector %q could not start. error: %s", id, err)
			if source, ok := collectorSources[id]; ok {
				w.unexpectedSourceCh <- source
			}
		}

		// Remove non-retriable and successfully started collectors
		// from the list of candidates so they're not retried in the
		// next tick
		delete(w.candidates, id)
	}
	if w.collectorsInitialized == wmdef.CollectorsNotStarted {
		w.collectorsInitialized = wmdef.CollectorsStarting
	}
	return len(w.candidates) == 0
}

// stopExpectingSource removes a source from the expected sources and notifies
// subscribers about the cached entities that become complete as a result.
// It must run on the event loop, like handleEvents.
func (w *workloadmeta) stopExpectingSource(source wmdef.Source) {
	w.storeMut.Lock()
	w.subscribersMut.Lock()
	defer w.subscribersMut.Unlock()

	filteredEvents := make(map[subscriber][]wmdef.Event, len(w.subscribers))
	for _, kind := range w.completeness.removeSource(source) {
		for _, cachedEntity := range w.store[kind] {
			reportedSources := cachedEntity.reportedSources()
			if slices.Contains(reportedSources, source) || !w.completeness.isComplete(kind, reportedSources) {
				continue
			}

			for _, sub := range w.subscribers {
				if !sub.filter.MatchKind(kind) || !sub.filter.MatchSource(source) || !sub.filter.MatchEventType(wmdef.EventTypeSet) {
					continue
				}

				entity := cachedEntity.get(sub.filter.Source())
				if entity == nil || !sub.filter.MatchEntity(entity) {
					continue
				}

				filteredEvents[sub] = append(filteredEvents[sub], wmdef.Event{
					Type:       wmdef.EventTypeSet,
					Entity:     entity,
					IsComplete: true,
				})
			}
		}
	}

	w.storeMut.Unlock()

	for _, sub := range w.subscribers {
		if evs := filteredEvents[sub]; len(evs) > 0 {
			w.notifyChannel(sub.name, sub.ch, evs, true)
		}
	}
}

func (w *workloadmeta) updateCollectorStatus(status wmdef.CollectorStatus) {
	w.collectorMut.Lock()
	defer w.collectorMut.Unlock()
	if w.collectorsInitialized == wmdef.CollectorsInitialized {
		return // already initialized
	} else if status == wmdef.CollectorsInitialized && w.collectorsInitialized == wmdef.CollectorsNotStarted {
		return // no collectors to initialize yet
	}
	w.collectorsInitialized = status
}

func (w *workloadmeta) pull(ctx context.Context) {
	w.collectorMut.RLock()
	defer w.collectorMut.RUnlock()

	for id, c := range w.collectors {
		w.pullsMut.Lock()
		pullStatus := w.pulls[id]
		alreadyRunning := !pullStatus.ongoingSince.IsZero()

		// Skip if already running
		if alreadyRunning {
			timeRunning := time.Since(pullStatus.ongoingSince)
			if timeRunning > maxCollectorPullTime {
				w.log.Errorf("collector %q has been running for too long (%d seconds)", id, timeRunning/time.Second)
			} else {
				w.log.Debugf("collector %q is still running. Will not pull again for now", id)
			}
			w.pullsMut.Unlock()
			continue
		}

		// The tolerance accounts for the delay between a tick firing and
		// lastPullStart being recorded. Without this, some ticks can be skipped
		// and double the intended pull interval.
		pullNeeded := pullStatus.lastPullStart.IsZero() ||
			time.Since(pullStatus.lastPullStart) >= pullStatus.interval-pullTickerTolerance
		if !pullNeeded {
			w.pullsMut.Unlock()
			continue
		}

		now := time.Now()
		pullStatus.ongoingSince = now
		pullStatus.lastPullStart = now
		w.pullsMut.Unlock()

		// Run each pull in its own separate goroutine to reduce
		// latency and unlock the main goroutine to do other work.
		w.startWg.Add(1)
		go func(id string, c wmdef.Collector) {
			defer w.startWg.Done()
			pullCtx, pullCancel := context.WithTimeout(ctx, maxCollectorPullTime)
			defer pullCancel()

			err := c.Pull(pullCtx)
			if err != nil {
				w.log.Warnf("error pulling from collector %q: %s", id, err.Error())
				telemetry.PullErrors.Inc(id)
			}

			w.pullsMut.Lock()
			pullDuration := time.Since(pullStatus.ongoingSince)
			telemetry.PullDuration.Observe(pullDuration.Seconds(), id)
			pullStatus.ongoingSince = time.Time{}
			w.pullsMut.Unlock()
		}(id, c)
	}
}

func (w *workloadmeta) handleEvents(evs []wmdef.CollectorEvent) {
	w.storeMut.Lock()
	w.subscribersMut.Lock()
	defer w.subscribersMut.Unlock()

	filteredEvents := make(map[subscriber][]wmdef.Event, len(w.subscribers))
	for _, sub := range w.subscribers {
		filteredEvents[sub] = make([]wmdef.Event, 0, len(evs))
	}

	for _, ev := range evs {
		entityID := ev.Entity.GetID()

		telemetry.EventsReceived.Inc(string(entityID.Kind), string(ev.Source))

		entitiesOfKind, ok := w.store[entityID.Kind]
		if !ok {
			w.store[entityID.Kind] = make(map[string]*cachedEntity)
			entitiesOfKind = w.store[entityID.Kind]
		}

		cachedEntity, ok := entitiesOfKind[entityID.ID]

		// Keep the old merged claim until the update is applied, including
		// partial source unsets. The index always follows the merged store.
		var previousKueueWorkload *wmdef.KubernetesKueueWorkload
		if ok && entityID.Kind == wmdef.KindKubernetesKueueWorkload {
			previousKueueWorkload = cachedEntity.cached.(*wmdef.KubernetesKueueWorkload)
		}

		switch ev.Type {
		case wmdef.EventTypeSet:
			if !ok {
				entitiesOfKind[entityID.ID] = newCachedEntity()
				cachedEntity = entitiesOfKind[entityID.ID]
			}

			found, changed := cachedEntity.set(ev.Source, ev.Entity)

			if !found {
				telemetry.StoredEntities.Inc(
					string(entityID.Kind),
					string(ev.Source),
				)
			}

			if !changed {
				continue
			}
		case wmdef.EventTypeUnset:
			// if the entity we're trying to remove was not
			// present in the store, skip generating any
			// events for downstream subscribers. this
			// fixes an issue where collectors emit
			// EventTypeUnset events for pause containers
			// they never emitted a EventTypeSet for.

			if !ok {
				continue
			}

			_, sourceOk := cachedEntity.sources[ev.Source]
			if !sourceOk {
				continue
			}

			// Save a copy of the entity before removing the source. The
			// original is used below to notify subscribers with the pre-delete
			// merged state.
			//
			// This serves two purposes:
			//
			// 1. Subscribers that process deletes (like the container_lifecycle
			// check) receive the full entity data (exit code, timestamps, etc.)
			// instead of just an ID. This way collectors don't need to cache
			// entity state before emitting an unset.
			//
			// 2. When one source is removed but others remain, subscribers get
			// a Set event with all sources still present. This prevents tags
			// from disappearing when one collector reports a delete before the
			// others. For example, if containerd reports a container delete
			// before kubelet, sending the post-delete state would remove the
			// containerd tags from the tagger. Those tags would stay missing
			// until kubelet reports the delete too, and then for 5 more minutes
			// (the tagger's deletedTTL).
			c := cachedEntity
			cachedEntity = c.copy()

			c.unset(ev.Source)

			telemetry.StoredEntities.Dec(
				string(entityID.Kind),
				string(ev.Source),
			)

			if len(c.sources) == 0 {
				delete(entitiesOfKind, entityID.ID)
			}
		default:
			w.log.Errorf("cannot handle event of type %d. event dump: %+v", ev.Type, ev)
		}

		if entityID.Kind == wmdef.KindKubernetesKueueWorkload {
			var current *wmdef.KubernetesKueueWorkload
			if stored := entitiesOfKind[entityID.ID]; stored != nil {
				current = stored.cached.(*wmdef.KubernetesKueueWorkload)
			}
			w.updateKueueWorkloadIndex(previousKueueWorkload, current)
		}

		for _, sub := range w.subscribers {
			filter := sub.filter

			// Notice that we cannot call filter.MatchEntity() here because
			// the entity included in the event might be incomplete if it's
			// an unset event. Some collectors only send the entity ID in
			// unset events, for example. The call to filter.MatchEntity()
			// is done below using the cached entity.
			if !filter.MatchSource(ev.Source) || !filter.MatchEventType(ev.Type) {
				// event should be filtered out because it
				// doesn't match the filter.
				continue
			}

			var isEventTypeSet bool
			if ev.Type == wmdef.EventTypeSet {
				isEventTypeSet = true
			} else if filter.Source() == wmdef.SourceAll {
				isEventTypeSet = len(cachedEntity.sources) > 1
			} else {
				isEventTypeSet = false
			}

			entity := cachedEntity.get(filter.Source())
			if !filter.MatchEntity(entity) {
				continue
			}

			if isEventTypeSet {
				filteredEvents[sub] = append(filteredEvents[sub], wmdef.Event{
					Type:       wmdef.EventTypeSet,
					Entity:     entity,
					IsComplete: w.completeness.isComplete(entityID.Kind, cachedEntity.reportedSources()),
				})
			} else {
				entity = entity.DeepCopy()
				err := entity.Merge(ev.Entity)
				if err != nil {
					w.log.Errorf("cannot merge %+v into %+v: %s", entity, ev.Entity, err)
					continue
				}

				filteredEvents[sub] = append(filteredEvents[sub], wmdef.Event{
					Type:   wmdef.EventTypeUnset,
					Entity: entity,
					// Same as with entity, completeness refers to the copy
					// before the unset took place
					IsComplete: w.completeness.isComplete(entityID.Kind, cachedEntity.reportedSources()),
				})
			}
		}
	}

	// unlock the store before notifying subscribers, as they might need to
	// read it for related entities (such as a pod's containers) while they
	// process an event.
	w.storeMut.Unlock()

	for _, sub := range w.subscribers {
		if evs, found := filteredEvents[sub]; found {
			if len(evs) == 0 {
				continue
			}

			w.notifyChannel(sub.name, sub.ch, evs, true)
		}
	}
}

func (w *workloadmeta) getEntityByKind(kind wmdef.Kind, id string) (wmdef.Entity, error) {
	w.storeMut.RLock()
	defer w.storeMut.RUnlock()

	entitiesOfKind, ok := w.store[kind]
	if !ok {
		return nil, pkgerrors.NewNotFound(string(kind))
	}

	entity, ok := entitiesOfKind[id]
	if !ok {
		return nil, pkgerrors.NewNotFound(id)
	}

	return entity.cached, nil
}

func (w *workloadmeta) listEntitiesByKind(kind wmdef.Kind) []wmdef.Entity {
	w.storeMut.RLock()
	defer w.storeMut.RUnlock()

	entitiesOfKind, ok := w.store[kind]
	if !ok {
		return nil
	}

	entities := make([]wmdef.Entity, 0, len(entitiesOfKind))
	for _, entity := range entitiesOfKind {
		entities = append(entities, entity.cached)
	}

	return entities
}

func (w *workloadmeta) unsubscribeAll() {
	w.subscribersMut.Lock()
	defer w.subscribersMut.Unlock()

	for _, sub := range w.subscribers {
		close(sub.ch)
	}

	w.subscribers = nil

	telemetry.Subscribers.Set(0)
}

// call holding lock on w.subscribersMut
func (w *workloadmeta) notifyChannel(name string, ch chan wmdef.EventBundle, events []wmdef.Event, wait bool) {
	bundle := wmdef.EventBundle{
		Ch:     make(chan struct{}),
		Events: events,
	}

	// Send with timeout to prevent indefinite blocking
	// There are two timeouts here:
	// 1. closeEventBundleChTimeout: time to wait to send the bundle to the subscriber channel.
	// 2. eventBundleChTimeout: time to wait for the subscriber to acknowledge the bundle.
	bundle.EnqueuedAt = time.Now()
	select {
	case ch <- bundle:
		// Successfully sent
	case <-time.After(closeEventBundleChTimeout):
		// Timeout sending to channel - subscriber not reading, events will be lost
		log.Errorf("collector %q dropped %d event(s) after %v timeout, subscriber is not reading from channel. This may cause data inconsistency for this subscriber.", name, len(bundle.Events), closeEventBundleChTimeout)
		telemetry.NotificationsSent.Inc(name, telemetry.StatusError, "true")
		// Close acknowledgment channel to prevent resource leak
		close(bundle.Ch)
		return
	}

	if wait {
		select {
		case <-bundle.Ch:
			telemetry.NotificationsSent.Inc(name, telemetry.StatusSuccess, "false")
		case <-time.After(eventBundleChTimeout):
			log.Warnf("collector %q did not close the event bundle channel in time, continuing with downstream collectors. bundle size: %d", name, len(bundle.Events))
			telemetry.NotificationsSent.Inc(name, telemetry.StatusError, "false")
		}
	}
}

func classifyByKindAndID(entities []wmdef.Entity) map[wmdef.Kind]map[string]wmdef.Entity {
	res := make(map[wmdef.Kind]map[string]wmdef.Entity)

	for _, entity := range entities {
		kind := entity.GetID().Kind
		entityID := entity.GetID().ID

		_, found := res[kind]
		if !found {
			res[kind] = make(map[string]wmdef.Entity)
		}
		res[kind][entityID] = entity
	}

	return res
}

// resolveCollectorPullInterval returns the pull interval for a collector. If
// the collector defines a custom pull interval, and it's higher than the
// minimum accepted, that value is used. Otherwise, the default is used.
func resolveCollectorPullInterval(c wmdef.Collector) time.Duration {
	if collectorWithCustomInterval, ok := c.(wmdef.PullCollectorWithCustomInterval); ok {
		interval := collectorWithCustomInterval.GetPullInterval()
		if interval >= minCollectorPullInterval {
			return interval
		}
		if interval != 0 { // 0 means apply the default, so it's not an error
			log.Warnf("collector %q requested pull interval %s which is below minimum %s, using default %s",
				c.GetID(), interval, minCollectorPullInterval, defaultPullCollectorInterval)
		}
	}
	return defaultPullCollectorInterval
}
