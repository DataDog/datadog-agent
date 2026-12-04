// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver

package kubeapiserver

import (
	"context"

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

// shouldHaveGPUTopologyData returns true when the gpu_topology check needs
// data from workloadmeta: Kueue Topologies and ResourceFlavors, nodes, and pods
// with their GPU requests. It requires the Kueue metadata collection.
func shouldHaveGPUTopologyData(cfg config.Reader) bool {
	return cfg.GetBool("gpu_topology.enabled") && shouldHaveKueueMetadata(cfg)
}

// warnIfGPUTopologyWithoutKueue logs a warning when gpu_topology is enabled
// but can't work because the Kueue metadata collection is disabled.
func warnIfGPUTopologyWithoutKueue(cfg config.Reader) {
	if cfg.GetBool("gpu_topology.enabled") && !shouldHaveKueueMetadata(cfg) {
		log.Warnf("gpu_topology.enabled requires cluster_agent.kueue.enabled, GPU topology data won't be collected")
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

// kueueGVRsToCollect returns the served version of each Kueue resource that
// can be listed. Like the other Kueue resources, it uses the group's preferred
// version, or else any version serving the resource (Topology is served on
// v1alpha1, v1beta1 or v1beta2 depending on the Kueue release). probeClient is
// used to check RBAC: a resource that is forbidden is skipped with a single
// warning instead of retrying forever and blocking readiness. Other errors are
// temporary, so the resource is still collected. It must have a
// request timeout, because the probe blocks the collector start.
func kueueGVRsToCollect(ctx context.Context, discoveryClient discovery.DiscoveryInterface, probeClient dynamic.Interface, groupResources []schema.GroupResource) []schema.GroupVersionResource {
	// Not using getGVRsForRequestedResources because it logs missing resources
	// as errors, and Topologies only exist with Kueue >= 0.9.
	groupResourceToVersion, err := discoverGroupResourceVersions(discoveryClient)
	if err != nil {
		log.Errorf("failed to discover Kueue resources for the GPU topology: %v", err)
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
			// are retried by the reflector, like for the other Kueue stores
			log.Infof("failed to list %s, will retry: %v", groupResource, err)
		}

		gvrs = append(gvrs, gvr)
	}
	return gvrs
}

// startGPUTopologyKueueStores starts the Kueue ResourceFlavor and Topology
// stores that can be listed, and registers them with the GPU topology gate. It
// returns the stores for the readiness check: only the ResourceFlavor one, as
// without gpu_topology. The Topology store only matters to the gpu_topology
// check, which waits for the gate, so a Topology that can't be listed (e.g.
// the Kueue conversion webhook is down) doesn't block the Cluster Agent
// readiness. probeClient must have a request timeout (see kueueGVRsToCollect).
func startGPUTopologyKueueStores(ctx context.Context, wlmetaStore workloadmeta.Component, discoveryClient discovery.DiscoveryInterface, probeClient dynamic.Interface, client dynamic.Interface, gate *gputopologygate.Gate) []syncedStore {
	var readinessStores []syncedStore
	for _, gvr := range kueueGVRsToCollect(ctx, discoveryClient, probeClient, []schema.GroupResource{kueueResourceFlavorGroupResource, kueueTopologyGroupResource}) {
		switch gvr.GroupResource() {
		case kueueResourceFlavorGroupResource:
			reflector, store, err := newKueueResourceFlavorStore(wlmetaStore, client, gvr)
			if err != nil {
				log.Errorf("failed to create Kueue ResourceFlavor store for %s: %v", gvr.Resource, err)
				continue
			}
			readinessStores = append(readinessStores, store)
			gate.AddStores(store)
			go reflector.Run(ctx.Done())
		case kueueTopologyGroupResource:
			reflector, store := newKueueTopologyStore(wlmetaStore, client, gvr)
			gate.AddStores(store)
			go reflector.Run(ctx.Done())
		}
	}
	return readinessStores
}
