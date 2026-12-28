// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

//go:build kubeapiserver && test

package k8s

import (
	"fmt"
	"slices"

	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/registry"
)

// MustBuiltinCollector builds the collector of a built-in resource of the registry, and panics when it is unknown.
func MustBuiltinCollector(name, version string, deps registry.Dependencies) Collector {
	for _, resource := range registry.Resources() {
		if resource.Resource == name && !resource.IsCustomResource() && slices.Contains(resource.Versions, version) {
			return NewResourceCollector(resource, version, deps)
		}
	}
	panic(fmt.Sprintf("no registry resource %s with version %s", name, version))
}

// NewCRCollectorForTest builds the collector of a custom resource without a kind, as API discovery does when the API
// server gives none. Unlike discovery, it passes no dependencies, so its manifests have no tagger tags.
func NewCRCollectorForTest(name, groupVersion string) (*ResourceCollector, error) {
	entry, err := registry.CustomResource(name, groupVersion, "")
	if err != nil {
		return nil, err
	}
	return NewResourceCollector(entry, entry.Versions[0], registry.Dependencies{}), nil
}
