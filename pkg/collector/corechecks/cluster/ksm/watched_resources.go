// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver

package ksm

import (
	"cmp"
	"slices"
	"strings"

	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/kube-state-metrics/v2/pkg/customresourcestate"

	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/integration"
	core "github.com/DataDog/datadog-agent/pkg/collector/corechecks"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster"
	kubestatemetrics "github.com/DataDog/datadog-agent/pkg/kubestatemetrics/builder"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/apiserver"
)

const extendedSuffix = "_extended"

// WatchedResources returns what an instance of the check would hold in memory
// on a cluster check runner, one entry per store. served are the resources that
// the API server serves.
func WatchedResources(c *apiserver.APIClient, instance integration.Data, served []*v1.APIResourceList) ([]cluster.WatchedResource, error) {
	config := &KSMConfig{}
	if err := config.parse(instance); err != nil {
		return nil, err
	}
	// Resolved below: the check needs an informer for them.
	customResources := config.CustomResource.Spec.Resources
	config.CustomResource = customresourcestate.Metrics{}

	k := newKSMCheck(core.NewCheckBase(CheckName), config, nil, nil)
	k.isRunningOnNodeAgent = false
	k.configurePodCollection(kubestatemetrics.New(), config.Collectors)

	var stores []servedResource
	collectors := []string{"pods"}
	if config.PodCollectionMode != clusterAggregatesOnlyPodCollection {
		var err error
		if collectors, err = servedCollectors(config.Collectors, served); err != nil {
			return nil, err
		}
		for _, resource := range customResources {
			gvk := schema.GroupVersionKind(resource.GroupVersionKind)
			stores = append(stores, servedKind(served, gvk)...)
		}
	}
	for _, collector := range k.discoverCustomResources(c, collectors, served).collectors {
		if store, found := servedStore(served, collector); found {
			stores = append(stores, store)
		}
	}

	namespaces := config.Namespaces
	if len(namespaces) == 0 {
		namespaces = []string{v1.NamespaceAll}
	}
	watched := make([]cluster.WatchedResource, 0, len(stores)*len(namespaces))
	for _, store := range stores {
		for _, namespace := range namespaces {
			resource := cluster.WatchedResource{Name: store.name, GVR: store.gvr}
			// The check has a store per namespace even for cluster-scoped resources.
			if store.namespaced {
				resource.Namespace = namespace
			}
			if config.PodCollectionMode == clusterUnassignedPodCollection && store.gvr == v1Pods {
				resource.FieldSelector = "spec.nodeName="
			}
			watched = append(watched, resource)
		}
	}
	return watched, nil
}

var v1Pods = schema.GroupVersionResource{Version: "v1", Resource: "pods"}

type servedResource struct {
	name       string
	gvr        schema.GroupVersionResource
	namespaced bool
}

// servedStore returns the resource of a store key: either "pods" or
// "core/v1, Resource=pods_extended".
func servedStore(served []*v1.APIResourceList, key string) (servedResource, bool) {
	groupVersion, name, qualified := strings.Cut(key, ", Resource=")
	if !qualified {
		name = key
	}
	groupVersion = strings.TrimPrefix(groupVersion, "core/")
	resource := strings.TrimSuffix(name, extendedSuffix)
	var other servedResource
	for _, list := range served {
		if qualified && list.GroupVersion != groupVersion {
			continue
		}
		i := slices.IndexFunc(list.APIResources, func(r v1.APIResource) bool { return r.Name == resource })
		if i < 0 {
			continue
		}
		gv, err := schema.ParseGroupVersion(list.GroupVersion)
		if err != nil {
			continue
		}
		found := servedResource{name: name, gvr: gv.WithResource(resource), namespaced: list.APIResources[i].Namespaced}
		// Another group can serve the same name, like pods in metrics.k8s.io.
		if qualified || scheme.Scheme.IsGroupRegistered(gv.Group) {
			return found, true
		}
		other = cmp.Or(other, found)
	}
	return other, other.name != ""
}

// servedKind returns the resources of a kind, whose version and kind can be "*".
func servedKind(served []*v1.APIResourceList, gvk schema.GroupVersionKind) []servedResource {
	var found []servedResource
	for _, list := range served {
		gv, err := schema.ParseGroupVersion(list.GroupVersion)
		if err != nil || gv.Group != gvk.Group || (gvk.Version != "*" && gv.Version != gvk.Version) {
			continue
		}
		for _, r := range list.APIResources {
			if (gvk.Kind == "*" || r.Kind == gvk.Kind) && !strings.Contains(r.Name, "/") {
				found = append(found, servedResource{name: r.Name, gvr: gv.WithResource(r.Name), namespaced: r.Namespaced})
			}
		}
	}
	return found
}
