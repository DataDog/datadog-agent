// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package k8s

import (
	"fmt"
	"slices"

	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/cache"

	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/collectors"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/processors"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/registry"
	"github.com/DataDog/datadog-agent/pkg/orchestrator"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// ResourceCollector collects one version of a resource of the registry, from its informer.
type ResourceCollector struct {
	resource  registry.Resource
	metadata  *collectors.CollectorMetadata
	processor *processors.Processor
	informer  cache.SharedIndexInformer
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
		processor: processors.NewProcessor(processing.Handlers),
	}
}

// NewResourceCollectorVersions returns the collectors of the built-in resources of the registry, one for each version,
// and the collectors that do not watch a resource: the cluster and terminated pods. API discovery selects custom
// resources.
func NewResourceCollectorVersions(d registry.Dependencies) []collectors.CollectorVersions {
	// The cluster collector shares the node informer. It comes first so that the bundle does not attach the deleted
	// resource handler of the node collector to that informer, and deleted nodes are not sent.
	resources := registry.Resources()
	versions := make([]collectors.CollectorVersions, 0, len(resources)+2)
	versions = append(versions, NewClusterCollectorVersions())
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
	return append(versions, NewTerminatedPodCollectorVersions(d.Config, d.Store, d.Tagger))
}

// GVR returns the group, version and API resource that the collector watches.
func (c *ResourceCollector) GVR() schema.GroupVersionResource {
	return c.resource.GVR(c.metadata.Version)
}

// Informer returns the shared informer.
func (c *ResourceCollector) Informer() cache.SharedInformer {
	if c.informer == nil {
		return nil
	}
	return c.informer
}

// Init gets the informer of the resource.
func (c *ResourceCollector) Init(rcfg *collectors.CollectorRunConfig) {
	c.informer, c.initErr = c.resource.NewInformer(rcfg.OrchestratorInformerFactory, c.GVR())
	if c.initErr != nil {
		c.initErr = fmt.Errorf("unable to get the informer of %s: %w", c.metadata.FullName(), c.initErr)
		_ = log.Errorc(c.initErr.Error(), orchestrator.ExtraLogContext...)
	}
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
	list := c.informer.GetIndexer().List()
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

	processResult, listed, processed := c.processor.Process(ctx, list)
	if processed == -1 {
		return nil, collectors.ErrProcessingPanic
	}

	return &collectors.CollectorRunResult{
		Result:             processResult,
		ResourcesListed:    listed,
		ResourcesProcessed: processed,
	}, nil
}
