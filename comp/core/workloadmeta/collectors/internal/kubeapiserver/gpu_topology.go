// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver

package kubeapiserver

import (
	"context"
	"slices"
	"sync/atomic"

	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"

	"github.com/DataDog/datadog-agent/comp/core/config"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/gputopologygate"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

var kueueTopologyGroupResource = schema.GroupResource{
	Group:    kubernetes.KueueGroupName,
	Resource: kubernetes.KueueTopologyResourceName,
}

var kueueResourceFlavorGroupResource = schema.GroupResource{
	Group:    kubernetes.KueueGroupName,
	Resource: kubernetes.KueueResourceFlavorResourceName,
}

var kaiTopologyGroupResource = schema.GroupResource{
	Group:    kubernetes.KAITopologyGroupName,
	Resource: kubernetes.KAITopologyResourceName,
}

// shouldHaveGPUTopologyData returns true when the gpu_topology check needs
// data from workloadmeta: nodes, pods with their GPU requests, and the
// topologies of the enabled schedulers (Kueue Topologies and ResourceFlavors,
// KAI Scheduler Topologies). It requires the Kueue or the KAI Scheduler
// metadata collection, which both collect every pod at startup.
func shouldHaveGPUTopologyData(cfg config.Reader) bool {
	return cfg.GetBool("gpu.schedulers.topology.enabled") && (shouldHaveKueueMetadata(cfg) || shouldHaveKAIMetadata(cfg))
}

// warnIfGPUTopologyWithoutScheduler logs a warning when gpu_topology is
// enabled but can't work because neither the Kueue nor the KAI Scheduler
// metadata collection is enabled.
func warnIfGPUTopologyWithoutScheduler(cfg config.Reader) {
	if cfg.GetBool("gpu.schedulers.topology.enabled") && !shouldHaveGPUTopologyData(cfg) {
		log.Warnf("gpu.schedulers.topology.enabled requires cluster_agent.kueue.enabled or cluster_agent.kai_scheduler.enabled, GPU topology data won't be collected")
	}
}

// warnIfGPUTopologyWithoutLeaderElection logs a warning when gpu_topology is
// enabled without leader election. Only the leader reports GPU topology
// metrics, and without leader election no replica is the leader (as for the
// job_scheduler_events check).
func warnIfGPUTopologyWithoutLeaderElection(cfg config.Reader) {
	if shouldHaveGPUTopologyData(cfg) && !cfg.GetBool("leader_election") {
		log.Warnf("gpu_topology requires leader_election; no GPU topology metrics will be sent")
	}
}

// gpuTopologyGVRsToCollect returns the served version of each scheduler
// resource (Kueue or KAI Scheduler) that can be listed. Like the other
// scheduler stores, it uses the group's preferred version, or else any version
// serving the resource (the Kueue Topology is served on v1alpha1, v1beta1 or
// v1beta2 depending on the Kueue release). probeClient is
// used to check RBAC: a resource that is forbidden is skipped with a single
// warning instead of retrying forever and blocking readiness. Other errors are
// temporary, so the resource is still collected. It must have a
// request timeout, because the probe blocks the collector start.
func gpuTopologyGVRsToCollect(ctx context.Context, discoveryClient discovery.DiscoveryInterface, probeClient dynamic.Interface, groupResources []schema.GroupResource) []schema.GroupVersionResource {
	// Not using getGVRsForRequestedResources because it logs missing resources
	// as errors, and Topologies only exist with Kueue >= 0.9 and recent KAI
	// Scheduler releases.
	groupResourceToVersion, err := discoverGroupResourceVersions(discoveryClient)
	if err != nil {
		log.Errorf("failed to discover scheduler resources for the GPU topology: %v", err)
		return nil
	}

	gvrs := make([]schema.GroupVersionResource, 0, len(groupResources))
	for _, groupResource := range groupResources {
		version, found := groupResourceToVersion[groupResource]
		if !found {
			log.Infof("%s not found in the API server, GPU topology data for it disabled", groupResource)
			continue
		}

		gvr := groupResource.WithVersion(version)
		_, err := probeClient.Resource(gvr).Namespace(metav1.NamespaceAll).List(ctx, metav1.ListOptions{Limit: 1})
		if k8serrors.IsForbidden(err) {
			log.Warnf("missing RBAC to list %s, GPU topology data for it disabled until restart: %v", groupResource, err)
			continue
		}
		if err != nil {
			// Only missing RBAC is permanent: other errors (timeouts, 5xx)
			// are retried by the reflector, like for the other scheduler stores
			log.Infof("failed to list %s, will retry: %v", groupResource, err)
		}

		gvrs = append(gvrs, gvr)
	}
	return gvrs
}

// startGPUTopologyKueueStores starts the Kueue ResourceFlavor and Topology
// stores that can be listed, and registers them with the GPU topology gate. It
// returns the stores for the readiness check: only the ResourceFlavor one, as
// without gpu.schedulers.topology. The Topology store only matters to the gpu_topology
// check, which waits for the gate, so a Topology that can't be listed (e.g.
// the Kueue conversion webhook is down) doesn't block the Cluster Agent
// readiness. probeClient must have a request timeout (see gpuTopologyGVRsToCollect).
func startGPUTopologyKueueStores(ctx context.Context, wlmetaStore workloadmeta.Component, discoveryClient discovery.DiscoveryInterface, probeClient dynamic.Interface, client dynamic.Interface, gate *gputopologygate.Gate) []syncedStore {
	var readinessStores []syncedStore
	for _, gvr := range gpuTopologyGVRsToCollect(ctx, discoveryClient, probeClient, []schema.GroupResource{kueueResourceFlavorGroupResource, kueueTopologyGroupResource}) {
		switch gvr.GroupResource() {
		case kueueResourceFlavorGroupResource:
			reflector, store, err := newKueueResourceFlavorStore(wlmetaStore, client, gvr, true)
			if err != nil {
				log.Errorf("failed to create Kueue ResourceFlavor store for %s: %v", gvr.Resource, err)
				continue
			}
			readinessStores = append(readinessStores, store)
			gate.AddStores(newGateStore(store))
			go reflector.Run(ctx.Done())
		case kueueTopologyGroupResource:
			reflector, store := newKueueTopologyStore(wlmetaStore, client, gvr)
			gate.AddStores(newGateStore(store))
			go reflector.Run(ctx.Done())
		}
	}
	return readinessStores
}

// startGPUTopologyKAIStores starts the KAI Scheduler Topology store if it can
// be listed, and registers it with the GPU topology gate. Like the Kueue
// Topology store, it isn't part of the Cluster Agent readiness: only the
// gpu_topology check waits for it. probeClient must have a request timeout
// (see gpuTopologyGVRsToCollect).
func startGPUTopologyKAIStores(ctx context.Context, wlmetaStore workloadmeta.Component, discoveryClient discovery.DiscoveryInterface, probeClient dynamic.Interface, client dynamic.Interface, gate *gputopologygate.Gate) {
	for _, gvr := range gpuTopologyGVRsToCollect(ctx, discoveryClient, probeClient, []schema.GroupResource{kaiTopologyGroupResource}) {
		reflector, store := newKAITopologyStore(wlmetaStore, client, gvr)
		gate.AddStores(newGateStore(store))
		go reflector.Run(ctx.Done())
	}
}

// gateStore is a store as the GPU topology gate waits for it: synced once its
// initial LIST is applied to workloadmeta. The reflector store is synced once
// its initial LIST is queued with Notify, and workloadmeta applies it
// asynchronously, so without this the check could see a node, but not yet its
// pods, and report its GPUs as free.
type gateStore struct {
	store   *reflectorStore
	applied atomic.Bool
}

func newGateStore(store *reflectorStore) *gateStore {
	return &gateStore{store: store}
}

// HasSynced returns true once the initial LIST of the store is in workloadmeta.
// Workloadmeta applies the events of a store in order, and a batch at once, so
// any entity the store sent that is in workloadmeta means the initial LIST,
// sent first, is applied too.
func (s *gateStore) HasSynced() bool {
	if s.applied.Load() {
		return true
	}

	s.store.mu.Lock()
	synced := s.store.hasSynced
	var id workloadmeta.EntityID
	found := false
	for _, seenID := range s.store.seen {
		id, found = seenID, true
		break
	}
	s.store.mu.Unlock()

	if !synced {
		return false
	}
	// Nothing sent means there's nothing to wait for
	if found && !entityInWorkloadmeta(s.store.wlmetaStore, id) {
		return false
	}
	s.applied.Store(true)
	return true
}

// entityInWorkloadmeta tells whether workloadmeta has the entity, for the
// kinds the GPU topology gate waits for.
func entityInWorkloadmeta(wlmetaStore workloadmeta.Component, id workloadmeta.EntityID) bool {
	var err error
	switch id.Kind {
	case workloadmeta.KindKubernetesNode:
		_, err = wlmetaStore.GetKubernetesNode(id.ID)
	case workloadmeta.KindKubernetesPod:
		_, err = wlmetaStore.GetKubernetesPod(id.ID)
	case workloadmeta.KindKubernetesKueueResourceFlavor:
		_, err = wlmetaStore.GetKubernetesKueueResourceFlavor(id.ID)
	case workloadmeta.KindKubernetesKueueTopology:
		return slices.ContainsFunc(wlmetaStore.ListKubernetesKueueTopologies(), func(t *workloadmeta.KubernetesKueueTopology) bool {
			return t.EntityID == id
		})
	case workloadmeta.KindKubernetesKAITopology:
		return slices.ContainsFunc(wlmetaStore.ListKubernetesKAITopologies(), func(t *workloadmeta.KubernetesKAITopology) bool {
			return t.EntityID == id
		})
	}
	return err == nil
}
