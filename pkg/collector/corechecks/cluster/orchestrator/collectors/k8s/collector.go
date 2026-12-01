// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package k8s

import (
	"fmt"

	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/cache"

	"github.com/DataDog/datadog-agent/comp/core/config"
	tagger "github.com/DataDog/datadog-agent/comp/core/tagger/def"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/collectors"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/processors"
	pkgconfigsetup "github.com/DataDog/datadog-agent/pkg/config/setup"
	pkgorchestratormodel "github.com/DataDog/datadog-agent/pkg/orchestrator/model"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// Dependencies holds the components that handlers can need.
type Dependencies struct {
	Config config.Component
	Store  workloadmeta.Component
	Tagger tagger.Component
}

// informerSource returns the informer that watches a resource.
type informerSource func(f *collectors.OrchestratorInformerFactory, gvr schema.GroupVersionResource) (cache.SharedIndexInformer, error)

// Resource describes a Kubernetes resource that the orchestrator check collects with the generic Collector.
type Resource struct {
	metadata collectors.CollectorMetadata
	resource string
	// stableSetting, when set, is the setting that makes the collector stable.
	stableSetting string
	source        informerSource
	// transform trims each object before the informer stores it.
	transform cache.TransformFunc
	// transformRequired disables the collector when its transform cannot be set.
	transformRequired bool
	// limit, when limited is set, fails a run that lists more objects.
	limit    int
	limited  bool
	handlers func(deps Dependencies) processors.Handlers
	// toList converts the stored objects to the typed list that the handlers expect.
	toList func(objects []interface{}) (interface{}, error)
	// newCollector builds a collector that does not use the generic Collector.
	newCollector func(deps Dependencies) collectors.K8sCollector
}

// option changes a Resource.
type option func(*Resource)

// newResource describes a resource whose objects have the type P. By default, its collector is stable, produces
// metadata and manifests, buffers manifests, collects terminated resources and watches typed objects.
func newResource[P any](name, kind, group, version string, nodeType pkgorchestratormodel.NodeType, handlers func(Dependencies) processors.Handlers, opts ...option) Resource {
	r := Resource{
		metadata: collectors.CollectorMetadata{
			IsDefaultVersion:                     true,
			IsStable:                             true,
			IsMetadataProducer:                   true,
			IsManifestProducer:                   true,
			SupportsManifestBuffering:            true,
			SupportsTerminatedResourceCollection: true,
			Name:                                 name,
			Kind:                                 kind,
			Group:                                group,
			Version:                              version,
			NodeType:                             nodeType,
		},
		resource: name,
		source:   fromTyped,
		handlers: handlers,
		toList:   typedList[P],
	}
	for _, opt := range opts {
		opt(&r)
	}
	return r
}

// custom describes a collector that keeps its own implementation.
func custom(name string, newCollector func(Dependencies) collectors.K8sCollector) Resource {
	return Resource{metadata: collectors.CollectorMetadata{Name: name}, newCollector: newCollector}
}

// manifestOnly makes the collector produce manifests only.
func manifestOnly() option {
	return func(r *Resource) { r.metadata.IsMetadataProducer = false }
}

// unstable makes the collector run only when it is configured.
func unstable() option {
	return func(r *Resource) { r.metadata.IsStable = false }
}

// stableWhen makes the collector stable when the setting is true.
func stableWhen(setting string) option {
	return func(r *Resource) { r.stableSetting = setting }
}

// notDefaultVersion makes the collector run only when its version is the best one that the API server serves.
func notDefaultVersion() option {
	return func(r *Resource) { r.metadata.IsDefaultVersion = false }
}

// unbuffered makes the collector send its manifests without the manifest buffer.
func unbuffered() option {
	return func(r *Resource) { r.metadata.SupportsManifestBuffering = false }
}

// noTerminatedResources makes the collector ignore deleted objects.
func noTerminatedResources() option {
	return func(r *Resource) { r.metadata.SupportsTerminatedResourceCollection = false }
}

// watchedAs sets the API resource name, when the collector name differs from it.
func watchedAs(resource string) option {
	return func(r *Resource) { r.resource = resource }
}

// from sets the informer source.
func from(source informerSource) option {
	return func(r *Resource) { r.source = source }
}

// withTransform trims each object before the informer stores it. When required, the collector is disabled if the
// transform cannot be set, so that it never sends untrimmed objects.
func withTransform(transform cache.TransformFunc, required bool) option {
	return func(r *Resource) {
		r.transform = transform
		r.transformRequired = required
	}
}

// withLimit fails a run that lists more objects than the limit.
func withLimit(limit int) option {
	return func(r *Resource) {
		r.limit = limit
		r.limited = true
	}
}

// generic marks the collector of a resource collected as an untyped generic resource.
func generic() option {
	return func(r *Resource) { r.metadata.IsGenericCollector = true }
}

// GVR returns the group, version and resource of the collected resource.
func (r Resource) GVR() schema.GroupVersionResource {
	return schema.GroupVersionResource{Group: r.metadata.Group, Version: r.metadata.Version, Resource: r.resource}
}

// NewCollector builds the collector of the resource.
func (r Resource) NewCollector(deps Dependencies) collectors.K8sCollector {
	if r.newCollector != nil {
		return r.newCollector(deps)
	}
	metadata := r.metadata
	if r.stableSetting != "" {
		metadata.IsStable = pkgconfigsetup.Datadog().GetBool(r.stableSetting)
	}
	return &Collector{
		resource:  r,
		metadata:  &metadata,
		processor: processors.NewProcessor(r.handlers(deps)),
	}
}

// Collector collects one Kubernetes resource from its informer.
type Collector struct {
	resource  Resource
	metadata  *collectors.CollectorMetadata
	processor *processors.Processor
	informer  cache.SharedIndexInformer
	initErr   error
}

// GVR returns the group, version and resource of the collected resource.
func (c *Collector) GVR() schema.GroupVersionResource {
	return c.resource.GVR()
}

// Informer returns the shared informer.
func (c *Collector) Informer() cache.SharedInformer {
	if c.informer == nil {
		return nil
	}
	return c.informer
}

// Init gets the informer of the resource.
func (c *Collector) Init(rcfg *collectors.CollectorRunConfig) {
	informer, err := c.resource.source(rcfg.OrchestratorInformerFactory, c.GVR())
	if err != nil {
		c.initErr = fmt.Errorf("unable to get the informer of %s: %w", c.metadata.FullName(), err)
		log.Error(c.initErr)
		return
	}
	c.informer = informer
	if c.resource.transform == nil {
		return
	}
	if err := informer.SetTransform(c.resource.transform); err != nil {
		if c.resource.transformRequired {
			c.initErr = fmt.Errorf("unable to set transform on the %s informer, its collection is disabled: %w", c.metadata.FullName(), err)
			log.Warn(c.initErr)
			return
		}
		log.Debugf("Unable to set transform on the %s informer: %v", c.metadata.FullName(), err)
	}
}

// Metadata is used to access information about the collector.
func (c *Collector) Metadata() *collectors.CollectorMetadata {
	return c.metadata
}

// Run lists the stored objects and processes them.
func (c *Collector) Run(rcfg *collectors.CollectorRunConfig) (*collectors.CollectorRunResult, error) {
	if c.initErr != nil {
		return nil, c.initErr
	}
	objects := c.informer.GetIndexer().List()
	if c.resource.limited && len(objects) > c.resource.limit {
		return nil, collectors.NewListingError(fmt.Errorf("crd collector %s/%s has reached to the limit %d, skipping it", c.metadata.GroupVersion(), c.metadata.Name, c.resource.limit))
	}
	list, err := c.resource.toList(objects)
	if err != nil {
		return nil, collectors.NewListingError(err)
	}
	return c.Process(rcfg, list)
}

// Process is used to process the list of resources and return the result.
func (c *Collector) Process(rcfg *collectors.CollectorRunConfig, list interface{}) (*collectors.CollectorRunResult, error) {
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

// typedList converts the stored objects to a []P, in the order a lister returns them.
func typedList[P any](objects []interface{}) (interface{}, error) {
	list := make([]P, 0, len(objects))
	for _, object := range objects {
		typed, ok := object.(P)
		if !ok {
			return nil, fmt.Errorf("unexpected object type %T, expected %T", object, *new(P))
		}
		list = append(list, typed)
	}
	return list, nil
}
