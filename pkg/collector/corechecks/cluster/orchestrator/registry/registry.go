// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

// Package registry lists the Kubernetes resources that the orchestrator check collects, and how to watch and process
// them.
package registry

import (
	"math"

	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/cache"

	"github.com/DataDog/datadog-agent/comp/core/config"
	tagger "github.com/DataDog/datadog-agent/comp/core/tagger/def"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/collectors"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/collectors/sources"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/processors"
	k8sProcessors "github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/processors/k8s"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/processors/manifest"
	pkgconfigsetup "github.com/DataDog/datadog-agent/pkg/config/setup"
	"github.com/DataDog/datadog-agent/pkg/orchestrator"
	pkgorchestratormodel "github.com/DataDog/datadog-agent/pkg/orchestrator/model"
)

// Resource is an entry of the registry. It describes one kind, for every version that the check collects: what it is,
// how its collector watches and processes it, when the check collects it, and what the collector sends.
type Resource struct {
	// Group is the API group.
	Group string
	// Versions are the API versions, preferred first: each built-in version gets a collector, and a custom resource
	// uses the first version that the API server serves.
	Versions []string
	// Resource is the collector name, which is also the API resource name unless the watch sets another one. For a
	// custom resource, an empty name selects every resource of the group.
	Resource string
	// Kind is the resource kind. Discovery sets the kind of custom resources.
	Kind string
	// ClusterScoped reports whether a custom resource is cluster-scoped. Discovery sets it.
	ClusterScoped bool
	// NodeType is the payload type. Custom resources use orchestrator.K8sCR.
	NodeType pkgorchestratormodel.NodeType

	// Watch is how the collector receives the resources.
	Watch Watch
	// NewProcessor creates the processor of a version. Nil processes the resource as an unstructured object, which only
	// has a manifest.
	NewProcessor func(d Dependencies, version string) processors.ListProcessor
	// NewManifestHandlers, when set, creates the handlers of the dedicated manifest pipeline instead of those of the
	// kind, like the cluster handlers that aggregate the nodes.
	NewManifestHandlers func() manifest.Handlers

	// Enabled reports whether the resource is collected when the check configuration does not select collectors. Nil
	// means always.
	Enabled func() bool
	// AddedWith, when set, is the collector that brings this one: the check that collects it also collects this one,
	// when it is enabled, like the terminated pods with the pods.
	AddedWith string

	// IgnoreDeletions disables the collection of deleted resources.
	IgnoreDeletions bool
	// IgnoreManifestBuffer sends the manifests of each run directly instead of batching them with other collectors.
	IgnoreManifestBuffer bool
	// MaxMessageBytes, when set, is the message size budget of the resource, instead of
	// orchestrator_explorer.max_message_bytes.
	MaxMessageBytes *int
	// ManifestOnly marks a resource that has a processor but no structured metadata payload.
	ManifestOnly bool
	// MaxCount, when set, is the maximum number of resources that a run lists. A run that lists more sends nothing.
	MaxCount *int
}

// Watch is how a collector receives the resources of a kind: from an informer, which stores them, or from an event
// source, which only reports their events.
type Watch struct {
	// GVR, when set, is the API resource that the collector watches instead of its own, like the nodes for the cluster.
	// Discovery supports the collector when the API server serves that resource.
	GVR *schema.GroupVersionResource
	// Informer returns the informer that stores the resources. Nil uses the typed informer factory for a resource with
	// a processor, and the dynamic informer factory for an unstructured resource.
	Informer InformerFunc
	// EventSource, when set, replaces the informer for a resource that is not stored: the collector lists nothing, and
	// the collector bundle handles the events that the source reports.
	EventSource EventSourceFunc
}

// Dependencies are the components that the processors use.
type Dependencies struct {
	Config config.Component
	Store  workloadmeta.Component
	Tagger tagger.Component
}

// InformerFunc returns the informer that watches a resource.
type InformerFunc func(f *collectors.OrchestratorInformerFactory, gvr schema.GroupVersionResource) (cache.SharedIndexInformer, error)

// EventSourceFunc returns the event source of a resource.
type EventSourceFunc func(rcfg *collectors.CollectorRunConfig) sources.EventSource

// IsCustomResource reports whether the entry is a custom resource, selected through API discovery.
func (r Resource) IsCustomResource() bool {
	return r.NodeType == orchestrator.K8sCR
}

// Processing is how a pipeline processes a version of a resource.
type Processing struct {
	Processor processors.ListProcessor
	// IsMetadataProducer reports whether the processor sends a structured metadata payload.
	IsMetadataProducer bool
}

// LegacyProcessing returns how the existing pipeline processes a version of the resource. A resource without a
// processor uses the custom resource handlers: custom resources keep their payload envelope, and other resources are
// generic.
func (r Resource) LegacyProcessing(d Dependencies, version string) Processing {
	if r.NewProcessor != nil {
		return Processing{Processor: r.NewProcessor(d, version), IsMetadataProducer: !r.ManifestOnly}
	}
	return Processing{Processor: processors.NewHandlerListProcessor(k8sProcessors.NewCRHandlers(d.Tagger, !r.IsCustomResource()))}
}

// ManifestHandlers returns the handlers of the resource in the dedicated manifest pipeline: its own, or those of its
// kind.
func (r Resource) ManifestHandlers(d Dependencies) manifest.Handlers {
	if r.NewManifestHandlers != nil {
		return r.NewManifestHandlers()
	}
	return manifest.HandlersFor(schema.GroupKind{Group: r.Group, Kind: r.Kind}, r.IsCustomResource(), d.Config, d.Store, d.Tagger)
}

// NewInformer returns the informer that watches a version of the resource.
func (r Resource) NewInformer(f *collectors.OrchestratorInformerFactory, gvr schema.GroupVersionResource) (cache.SharedIndexInformer, error) {
	switch {
	case r.Watch.Informer != nil:
		return r.Watch.Informer(f, gvr)
	case r.NewProcessor == nil:
		return dynamicInformer(f, gvr, r.ClusterScoped)
	default:
		return typedInformer(f, gvr)
	}
}

// GVR returns the group, version and API resource that a version of the resource watches.
func (r Resource) GVR(version string) schema.GroupVersionResource {
	if r.Watch.GVR != nil {
		return *r.Watch.GVR
	}
	return schema.GroupVersionResource{Group: r.Group, Version: version, Resource: r.Resource}
}

// Stored reports whether the source of the resource stores it: an informer stores it, an event source does not.
func (r Resource) Stored() bool {
	return r.Watch.EventSource == nil
}

// IsEnabled reports whether the resource is collected when the check configuration does not select collectors.
func (r Resource) IsEnabled() bool {
	return r.Enabled == nil || r.Enabled()
}

// Resources returns the registry. Each call builds new entries, so callers can change them.
func Resources() []Resource {
	return resourceRegistry()
}

// resource returns a registry entry. The payload type, group, resource name and version identify the kind;
// orchestrator.K8sCR marks a custom resource. Options add the rest: the watch, the processor, the selection and the
// payload. An entry without a processor only has a manifest.
func resource(nodeType pkgorchestratormodel.NodeType, group, name, version string, options ...resourceOption) Resource {
	r := Resource{Group: group, Versions: []string{version}, Resource: name, NodeType: nodeType}
	// Discovery sets the kind of custom resources.
	if nodeType != orchestrator.K8sCR {
		r.Kind = nodeType.String()
	}
	for _, option := range options {
		option(&r)
	}
	return r
}

// defaultMaximumCRDQuota is the maximum number of resources of a custom resource collector.
const defaultMaximumCRDQuota = 10000

// CustomResource returns the entry of a custom resource that API discovery selected. Its collector lists at most
// orchestrator_explorer.custom_resources.max_count resources.
func CustomResource(name, groupVersion, kind string) (Resource, error) {
	gv, err := schema.ParseGroupVersion(groupVersion)
	if err != nil {
		return Resource{}, err
	}
	maxCount := maximumCRDQuota()
	r := resource(orchestrator.K8sCR, gv.Group, name, gv.Version, enabledBy(never), withoutManifestBuffer())
	r.Kind = kind
	r.MaxCount = &maxCount
	return r, nil
}

// maximumCRDQuota returns the user-set max_count, capped at defaultMaximumCRDQuota.
// bypass_hard_limit removes every count limit, so max_count is ignored.
func maximumCRDQuota() int {
	if pkgconfigsetup.Datadog().GetBool("orchestrator_explorer.custom_resources.bypass_hard_limit") {
		return math.MaxInt
	}
	return min(pkgconfigsetup.Datadog().GetInt("orchestrator_explorer.custom_resources.max_count"), defaultMaximumCRDQuota)
}

// resourceOption sets an optional field of an entry.
type resourceOption func(*Resource)

// withHandlers processes the resource with handlers that only need the tagger, which most resources use.
func withHandlers[H processors.Handlers](newHandlers func(tagger.Component) H) resourceOption {
	return withHandlerFunc(func(d Dependencies, _ string) processors.Handlers { return newHandlers(d.Tagger) })
}

// withPlainHandlers processes the resource with handlers that need no dependency.
func withPlainHandlers[H processors.Handlers](newHandlers func() H) resourceOption {
	return withHandlerFunc(func(Dependencies, string) processors.Handlers { return newHandlers() })
}

// withHandlerFunc processes the resource with handlers, one resource at a time.
func withHandlerFunc(newHandlers func(d Dependencies, version string) processors.Handlers) resourceOption {
	return func(r *Resource) {
		r.NewProcessor = func(d Dependencies, version string) processors.ListProcessor {
			return processors.NewHandlerListProcessor(newHandlers(d, version))
		}
	}
}

// withManifestHandlers prepares the manifests of the resource with its own handlers, which need no dependency.
func withManifestHandlers[H manifest.Handlers](newHandlers func() H) resourceOption {
	return func(r *Resource) {
		r.NewManifestHandlers = func() manifest.Handlers { return newHandlers() }
	}
}

// withCustomProcessor processes the whole list with a processor that needs no dependency.
func withCustomProcessor[P processors.ListProcessor](newProcessor func() P) resourceOption {
	return func(r *Resource) {
		r.NewProcessor = func(Dependencies, string) processors.ListProcessor { return newProcessor() }
	}
}

func withInformer(informer InformerFunc) resourceOption {
	return func(r *Resource) { r.Watch.Informer = informer }
}

// withEventSource replaces the informer with a source of events, for a resource that is not stored.
func withEventSource(source EventSourceFunc) resourceOption {
	return func(r *Resource) { r.Watch.EventSource = source }
}

// watching sets the API resource that the collector watches instead of its own.
func watching(group, version, resource string) resourceOption {
	return func(r *Resource) {
		r.Watch.GVR = &schema.GroupVersionResource{Group: group, Version: version, Resource: resource}
	}
}

// enabledBy sets the function that reports whether the resource is collected by default.
func enabledBy(enabled func() bool) resourceOption {
	return func(r *Resource) { r.Enabled = enabled }
}

// addedWith sets the collector that brings this one.
func addedWith(collector string) resourceOption {
	return func(r *Resource) { r.AddedWith = collector }
}

// withExtraVersions adds older versions, each collected by its own collector.
func withExtraVersions(versions ...string) resourceOption {
	return func(r *Resource) { r.Versions = append(r.Versions, versions...) }
}

func manifestOnly() resourceOption {
	return func(r *Resource) { r.ManifestOnly = true }
}

func withoutDeletions() resourceOption {
	return func(r *Resource) { r.IgnoreDeletions = true }
}

func withoutManifestBuffer() resourceOption {
	return func(r *Resource) { r.IgnoreManifestBuffer = true }
}

func withMaxMessageBytes(key string) resourceOption {
	return func(r *Resource) {
		maxMessageBytes := pkgconfigsetup.Datadog().GetInt(key)
		r.MaxMessageBytes = &maxMessageBytes
	}
}
