// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

//go:build kubeapiserver && test

package k8s

import (
	"fmt"
	"slices"

	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/collectors"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/registry"
)

// MustBuiltinCollector builds the collector of a built-in resource of the registry, and panics when it is unknown.
func MustBuiltinCollector(name, version string, deps registry.Dependencies) collectors.K8sCollector {
	for _, resource := range registry.Resources() {
		if resource.Resource == name && !resource.IsCustomResource() && slices.Contains(resource.Versions, version) {
			return NewResourceCollector(resource, version, resource.LegacyProcessing(deps, version))
		}
	}
	panic(fmt.Sprintf("no registry resource %s with version %s", name, version))
}

// NewCRCollectorForTest builds the collector of a custom resource, as API discovery does, without a kind.
func NewCRCollectorForTest(name, groupVersion string) (*ResourceCollector, error) {
	entry, err := registry.CustomResource(name, groupVersion, "")
	if err != nil {
		return nil, err
	}
	return NewResourceCollector(entry, entry.Versions[0], entry.LegacyProcessing(registry.Dependencies{}, entry.Versions[0])), nil
}
