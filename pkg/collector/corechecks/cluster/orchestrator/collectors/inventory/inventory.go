// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

//nolint:revive // TODO(CAPP) Fix revive linter
package inventory

import (
	"fmt"

	"github.com/DataDog/datadog-agent/comp/core/config"
	tagger "github.com/DataDog/datadog-agent/comp/core/tagger/def"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	k8sCollectors "github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/collectors/k8s"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/registry"
)

// CollectorInventory is used to store and retrieve available collectors.
type CollectorInventory struct {
	collectors []k8sCollectors.Collector
	// deps also serve the collectors of the custom resources that the check discovers.
	deps registry.Dependencies
}

// NewCollectorInventory returns a new inventory containing all known
// collectors.
func NewCollectorInventory(cfg config.Component, store workloadmeta.Component, tagger tagger.Component) *CollectorInventory {
	deps := registry.Dependencies{Config: cfg, Store: store, Tagger: tagger}
	return &CollectorInventory{collectors: k8sCollectors.NewResourceCollectors(deps), deps: deps}
}

// CustomResourceCollector returns the collector of a custom resource that the check discovers.
func (ci *CollectorInventory) CustomResourceCollector(resource registry.Resource) k8sCollectors.Collector {
	return k8sCollectors.NewResourceCollector(resource, resource.Versions[0], ci.deps)
}

// CollectorForDefaultVersion retrieves a collector given its name. It returns an error if the
// name is not known.
func (ci *CollectorInventory) CollectorForDefaultVersion(collectorName string) (k8sCollectors.Collector, error) {
	for _, c := range ci.collectors {
		if c.Metadata().Name == collectorName && c.Metadata().IsDefaultVersion {
			return c, nil
		}
	}
	return nil, fmt.Errorf("no collector found for name %s", collectorName)
}

// CollectorForVersion gets a collector given its name and version. It returns
// an error if the collector name or version is not known.
func (ci *CollectorInventory) CollectorForVersion(collectorName, collectorGroupVersion string) (k8sCollectors.Collector, error) {
	for _, c := range ci.collectors {
		if c.Metadata().Name == collectorName && c.Metadata().GroupVersion() == collectorGroupVersion {
			return c, nil
		}
	}
	return nil, fmt.Errorf("no collector found for name %s and version %s", collectorName, collectorGroupVersion)
}

// Groups returns the API groups of the collectors in the inventory.
func (ci *CollectorInventory) Groups() map[string]struct{} {
	groups := make(map[string]struct{})
	for _, c := range ci.collectors {
		groups[c.Metadata().Group] = struct{}{}
	}
	return groups
}

// StableCollectors get a list of all stable collectors in the inventory.
func (ci *CollectorInventory) StableCollectors() []k8sCollectors.Collector {
	var stableCollectors []k8sCollectors.Collector
	for _, c := range ci.collectors {
		if c.Metadata().IsStable && c.Metadata().IsDefaultVersion {
			stableCollectors = append(stableCollectors, c)
		}
	}
	return stableCollectors
}
