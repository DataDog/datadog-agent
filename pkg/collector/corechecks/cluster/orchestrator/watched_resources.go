// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver

package orchestrator

import (
	"slices"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/integration"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/discovery"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/registry"
	utilTypes "github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/util"
)

// WatchedResources returns what an instance of the check would hold in memory, one entry per informer. served are the
// resources that the API server serves.
func WatchedResources(instance integration.Data, served []*metav1.APIResourceList) ([]cluster.WatchedResource, error) {
	config := &OrchestratorInstance{}
	if err := config.parse(instance); err != nil {
		return nil, err
	}
	d := discovery.New(func() ([]*metav1.APIResourceList, error) { return served, nil })
	if _, err := d.Refresh(); err != nil {
		return nil, err
	}

	var watched []cluster.WatchedResource
	targets, _ := d.Select(config.selection())
	for _, target := range targets {
		resource := cluster.WatchedResource{
			Name:          storedResource(target.Resource.Resource, target.GVR),
			GVR:           target.GVR,
			LabelSelector: target.Resource.Watch.LabelSelector,
			FieldSelector: target.Resource.Watch.FieldSelector,
		}
		if target.Namespaced {
			resource.Namespace = config.Namespace
		}
		// Almost all the ConfigMaps, and the API server only counts without selector.
		if resource.LabelSelector == registry.NonHelmReleaseLabelSelector {
			resource.LabelSelector = ""
		}
		// The cluster shares the informer of the nodes.
		if !slices.Contains(watched, resource) {
			watched = append(watched, resource)
		}
	}
	return watched, nil
}

// storedResource returns the name of the objects that a collector stores: its own, except for the cluster, which
// stores nodes.
func storedResource(collector string, gvr schema.GroupVersionResource) string {
	if collector == utilTypes.ClusterName {
		return gvr.Resource
	}
	return collector
}
