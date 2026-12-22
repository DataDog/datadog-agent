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

	"github.com/benbjohnson/clock"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/collectors"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/collectors/sources"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/processors"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/registry"
	"github.com/DataDog/datadog-agent/pkg/orchestrator"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// Collector collects one version of a Kubernetes resource. ResourceCollector implements it for every kind of the
// registry.
type Collector interface {
	// Init gets the source of the resources.
	Init(rcfg *collectors.CollectorRunConfig)
	// Metadata describes the collector.
	Metadata() *collectors.CollectorMetadata
	// Run lists the stored resources and processes them.
	Run(rcfg *collectors.CollectorRunConfig) (*collectors.CollectorRunResult, error)
	// List returns the stored resources.
	List() ([]interface{}, error)
	// Process processes a list of resources, like the deleted resources that the collector bundle buffers.
	Process(rcfg *collectors.CollectorRunConfig, list interface{}) (*collectors.CollectorRunResult, error)
	// Source returns what reports the events of the resources: their informer, which also stores them, or the event
	// source of resources that are not stored. It is nil before Init, and after Init fails.
	Source() sources.EventSource
	// GVR returns the group, version and API resource that the collector watches, which discovery checks.
	GVR() schema.GroupVersionResource
	// ClusterScoped reports whether the collected resource is cluster-scoped, when discovery knows it.
	ClusterScoped() bool
	// SetClusterScoped records the scope that discovery reports for the watched resource.
	SetClusterScoped(clusterScoped bool)
}

// ResourceCollector collects one version of a resource of the registry, from its source.
type ResourceCollector struct {
	resource  registry.Resource
	metadata  *collectors.CollectorMetadata
	processor processors.ListProcessor
	// source reports the events of the resources: their informer, which also stores them, or the event source of
	// resources that are not stored. It is nil until Init, and after an informer error.
	source sources.EventSource
	// initErr is the informer error. The collector then sends nothing.
	initErr error
}

// NewResourceCollector creates the collector of a version of a resource of the registry.
func NewResourceCollector(resource registry.Resource, version string, d registry.Dependencies) *ResourceCollector {
	processing := resource.LegacyProcessing(d, version)
	return &ResourceCollector{
		resource:  resource,
		metadata:  NewMetadata(resource, version, processing.IsMetadataProducer),
		processor: processing.Processor,
	}
}

// NewMetadata returns the metadata of the collector of a version of a resource of the registry.
func NewMetadata(resource registry.Resource, version string, isMetadataProducer bool) *collectors.CollectorMetadata {
	return &collectors.CollectorMetadata{
		IsDefaultVersion:                     slices.Index(resource.Versions, version) == 0,
		IsStable:                             resource.IsEnabled(),
		IsMetadataProducer:                   isMetadataProducer,
		IsManifestProducer:                   true,
		SupportsManifestBuffering:            !resource.IgnoreManifestBuffer,
		SupportsTerminatedResourceCollection: !resource.IgnoreDeletions,
		Group:                                resource.Group,
		Version:                              version,
		Name:                                 resource.Resource,
		Kind:                                 resource.Kind,
		NodeType:                             resource.NodeType,
		MaxMessageBytes:                      resource.MaxMessageBytes,
	}
}

// NewResourceCollectors returns the collectors of the built-in resources of the registry, one for each version, in the
// order of the registry. API discovery selects custom resources.
func NewResourceCollectors(d registry.Dependencies) []Collector {
	var resourceCollectors []Collector
	for _, resource := range registry.Resources() {
		if resource.IsCustomResource() {
			continue
		}
		for _, version := range resource.Versions {
			resourceCollectors = append(resourceCollectors, NewResourceCollector(resource, version, d))
		}
	}
	return resourceCollectors
}

// GVR returns the group, version and API resource that the collector watches.
func (c *ResourceCollector) GVR() schema.GroupVersionResource {
	return c.resource.GVR(c.metadata.Version)
}

// ClusterScoped reports whether the collected resource is cluster-scoped.
func (c *ResourceCollector) ClusterScoped() bool {
	return c.resource.ClusterScoped
}

// SetClusterScoped records the scope that discovery reports for the watched resource.
func (c *ResourceCollector) SetClusterScoped(clusterScoped bool) {
	c.resource.ClusterScoped = clusterScoped
}

// Source returns the informer or the event source of the resource.
func (c *ResourceCollector) Source() sources.EventSource {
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

var _ Collector = (*ResourceCollector)(nil)

// Metadata is used to access information about the collector.
func (c *ResourceCollector) Metadata() *collectors.CollectorMetadata {
	return c.metadata
}

// Run lists the stored resources and processes them.
func (c *ResourceCollector) Run(rcfg *collectors.CollectorRunConfig) (*collectors.CollectorRunResult, error) {
	list, err := c.List()
	if err != nil {
		return nil, err
	}
	return c.Process(rcfg, list)
}

// List returns the stored resources.
func (c *ResourceCollector) List() ([]interface{}, error) {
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
	return list, nil
}

// Process is used to process the list of resources and return the result. The list is either the content of an
// informer or a typed slice of terminated resources.
func (c *ResourceCollector) Process(rcfg *collectors.CollectorRunConfig, list interface{}) (*collectors.CollectorRunResult, error) {
	if c.initErr != nil {
		return nil, c.initErr
	}
	ctx := NewProcessorContext(rcfg, c.metadata)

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

// NewProcessorContext creates the processor context of a run of a collector.
func NewProcessorContext(rcfg *collectors.CollectorRunConfig, metadata *collectors.CollectorMetadata) *processors.K8sProcessorContext {
	return &processors.K8sProcessorContext{
		BaseProcessorContext: processors.BaseProcessorContext{
			Cfg:                 rcfg.Config,
			MsgGroupID:          rcfg.MsgGroupRef.Inc(),
			NodeType:            metadata.NodeType,
			ManifestProducer:    !rcfg.Config.ManifestPipelineEnabled, // The dedicated manifest pipeline sends the manifests.
			ClusterID:           rcfg.ClusterID,
			Kind:                metadata.Kind,
			APIVersion:          metadata.GroupVersion(),
			CollectorGroup:      metadata.Group,
			CollectorName:       metadata.Name,
			CollectorTags:       metadata.CollectorTags(),
			TerminatedResources: rcfg.TerminatedResources,
			AgentVersion:        rcfg.AgentVersion,
			Clock:               clock.New(),
			MaxMessageBytes:     metadata.MaxMessageBytes,
		},
		APIClient: rcfg.APIClient,
		HostName:  rcfg.HostName,
	}
}
