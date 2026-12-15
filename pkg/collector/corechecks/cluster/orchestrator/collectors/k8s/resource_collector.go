// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

// Package k8s builds the collectors of the Kubernetes resources of the registry.
package k8s

import (
	"fmt"
	"slices"

	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/collectors"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/processors"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/registry"
	"github.com/DataDog/datadog-agent/pkg/orchestrator"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// ResourceCollector collects one version of a resource of the registry, from its source.
type ResourceCollector struct {
	resource  registry.Resource
	metadata  *collectors.CollectorMetadata
	processor processors.ListProcessor
	// source reports the events of the resources: their informer, which also stores them, or the event source of
	// resources that are not stored. It is nil until Init, and after an informer error.
	source collectors.EventSource
	// initErr is the informer error. The collector then sends nothing.
	initErr error
}

// NewResourceCollector creates the collector of a version of a resource of the registry.
func NewResourceCollector(resource registry.Resource, version string, d registry.Dependencies) *ResourceCollector {
	processing := resource.LegacyProcessing(d, version)
	return &ResourceCollector{
		resource: resource,
		metadata: &collectors.CollectorMetadata{
			IsDefaultVersion:                     slices.Index(resource.Versions, version) == 0,
			IsStable:                             resource.IsEnabled(),
			IsMetadataProducer:                   processing.IsMetadataProducer,
			IsManifestProducer:                   true,
			IsGenericCollector:                   processing.IsGeneric,
			SupportsManifestBuffering:            !resource.IgnoreManifestBuffer,
			SupportsTerminatedResourceCollection: !resource.IgnoreDeletions,
			Group:                                resource.Group,
			Version:                              version,
			Name:                                 resource.Resource,
			Kind:                                 resource.Kind,
			NodeType:                             resource.NodeType,
			MaxMessageBytes:                      resource.MaxMessageBytes,
		},
		processor: processing.Processor,
	}
}

// NewResourceCollectorVersions returns the collectors of the built-in resources of the registry, one for each version.
// API discovery selects custom resources.
func NewResourceCollectorVersions(d registry.Dependencies) []collectors.CollectorVersions {
	resources := registry.Resources()
	versions := make([]collectors.CollectorVersions, 0, len(resources))
	for _, resource := range resources {
		if resource.IsCustomResource() {
			continue
		}
		resourceCollectors := make([]collectors.K8sCollector, 0, len(resource.Versions))
		for _, version := range resource.Versions {
			resourceCollectors = append(resourceCollectors, NewResourceCollector(resource, version, d))
		}
		versions = append(versions, collectors.NewCollectorVersions(resourceCollectors...))
	}
	return versions
}

// GVR returns the group, version and API resource that the collector watches.
func (c *ResourceCollector) GVR() schema.GroupVersionResource {
	return c.resource.GVR(c.metadata.Version)
}

// Source returns the informer or the event source of the resource.
func (c *ResourceCollector) Source() collectors.EventSource {
	return c.source
}

// Init gets the source of the resource: its event source, or its informer.
func (c *ResourceCollector) Init(rcfg *collectors.CollectorRunConfig) {
	if !c.resource.Stored() {
		c.source = c.resource.Watch.EventSource(rcfg)
		return
	}
	informer, err := c.resource.NewInformer(rcfg.OrchestratorInformerFactory, c.GVR())
	if err != nil {
		c.initErr = fmt.Errorf("unable to get the informer of %s: %w", c.metadata.FullName(), err)
		_ = log.Errorc(c.initErr.Error(), orchestrator.ExtraLogContext...)
		return
	}
	c.source = informer
}

// Metadata is used to access information about the collector.
func (c *ResourceCollector) Metadata() *collectors.CollectorMetadata {
	return c.metadata
}

// Run lists the stored resources and processes them.
func (c *ResourceCollector) Run(rcfg *collectors.CollectorRunConfig) (*collectors.CollectorRunResult, error) {
	if c.initErr != nil {
		return nil, c.initErr
	}
	// A collector without a source was not initialized, and would otherwise send nothing without an error.
	if c.source == nil {
		return nil, fmt.Errorf("collector %s has no source: it was not initialized", c.metadata.FullName())
	}
	// A resource that is not stored lists nothing.
	list := []interface{}{}
	if store := c.source.GetStore(); store != nil {
		list = store.List()
	}
	if maxCount := c.resource.MaxCount; maxCount != nil && len(list) > *maxCount {
		return nil, collectors.NewListingError(fmt.Errorf("crd collector %s/%s has reached to the limit %d, skipping it", c.metadata.GroupVersion(), c.metadata.Name, *maxCount))
	}
	return c.Process(rcfg, list)
}

// Process is used to process the list of resources and return the result. The list is either the content of an
// informer or a typed slice of terminated resources.
func (c *ResourceCollector) Process(rcfg *collectors.CollectorRunConfig, list interface{}) (*collectors.CollectorRunResult, error) {
	if c.initErr != nil {
		return nil, c.initErr
	}
	ctx := collectors.NewK8sProcessorContext(rcfg, c.metadata)

	processResult, listed, processed, err := c.processor.Process(ctx, list)
	if processed == -1 {
		return nil, collectors.ErrProcessingPanic
	}
	// A custom processor can fail, for example when it reads extra information from the API server.
	if err != nil {
		return nil, collectors.NewProcessingError(err)
	}

	return &collectors.CollectorRunResult{
		Result:             processResult,
		ResourcesListed:    listed,
		ResourcesProcessed: processed,
	}, nil
}
