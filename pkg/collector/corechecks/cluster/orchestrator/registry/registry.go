// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

// Package registry lists the Kubernetes resources that the orchestrator check collects, and how to watch and process
// them.
package registry

import (
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/cache"

	"github.com/DataDog/datadog-agent/comp/core/config"
	tagger "github.com/DataDog/datadog-agent/comp/core/tagger/def"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/collectors"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/processors"
	pkgconfigsetup "github.com/DataDog/datadog-agent/pkg/config/setup"
	"github.com/DataDog/datadog-agent/pkg/orchestrator"
	pkgorchestratormodel "github.com/DataDog/datadog-agent/pkg/orchestrator/model"
)

// Resource is an entry of the registry. It describes one kind, for every version that the check collects.
type Resource struct {
	// Group is the API group.
	Group string
	// Versions are the API versions, preferred first. Built-in resources get a collector for each version. Custom
	// resources use the first version that the API server serves.
	Versions []string
	// Resource is the collector name, which is also the API resource name unless the informer selects another one.
	// For a custom resource, an empty name selects every resource of the group.
	Resource string
	// Kind is the resource kind. Discovery sets the kind of custom resources.
	Kind string
	// NodeType is the payload type. Custom resources use orchestrator.K8sCR.
	NodeType pkgorchestratormodel.NodeType
	// Enabled reports whether the resource is collected when the check configuration does not select collectors. Nil
	// means always.
	Enabled func() bool
	// IgnoreDeletions disables the collection of deleted resources.
	IgnoreDeletions bool
	// ManifestOnly marks a resource that has handlers but no structured metadata payload.
	ManifestOnly bool
	// NewHandlers creates the handlers of a version. Nil processes the resource as an unstructured object, which only
	// has a manifest.
	NewHandlers func(d Dependencies, version string) processors.Handlers
	// Informer returns the informer that watches the resource. Nil uses the typed informer factory.
	Informer InformerFunc
	// MaxCount, when set, is the maximum number of resources that a run lists. A run that lists more sends nothing.
	MaxCount *int
}

// Dependencies are the components that the handlers use.
type Dependencies struct {
	Config config.Component
	Store  workloadmeta.Component
	Tagger tagger.Component
}

// InformerFunc returns the informer that watches a resource.
type InformerFunc func(f *collectors.OrchestratorInformerFactory, gvr schema.GroupVersionResource) (cache.SharedIndexInformer, error)

// IsCustomResource reports whether the entry is a custom resource, selected through API discovery.
func (r Resource) IsCustomResource() bool {
	return r.NodeType == orchestrator.K8sCR
}

// HasMetadata reports whether the resource has a structured metadata payload.
func (r Resource) HasMetadata() bool {
	return r.NewHandlers != nil && !r.ManifestOnly
}

// IsEnabled reports whether the resource is collected when the check configuration does not select collectors.
func (r Resource) IsEnabled() bool {
	return r.Enabled == nil || r.Enabled()
}

// Resources returns the registry.
func Resources() []Resource {
	return resourceRegistry
}

// resource returns a registry entry. The payload type, group, resource name and version identify the kind;
// orchestrator.K8sCR marks a custom resource. Options add the rest: the handlers, the watch, and the setting that
// enables the kind. An entry without handlers only has a manifest.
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
	// Users can lower the number of custom resources to collect, but not above our maximum.
	maxCount := min(pkgconfigsetup.Datadog().GetInt("orchestrator_explorer.custom_resources.max_count"), defaultMaximumCRDQuota)
	r := resource(orchestrator.K8sCR, gv.Group, name, gv.Version, enabledBy(Never), withInformer(DynamicInformer))
	r.Kind = kind
	r.MaxCount = &maxCount
	return r, nil
}

// resourceOption sets an optional field of an entry.
type resourceOption func(*Resource)

// withHandlers sets handlers that only need the tagger, which most resources use.
func withHandlers[H processors.Handlers](newHandlers func(tagger.Component) H) resourceOption {
	return withHandlerFunc(func(d Dependencies, _ string) processors.Handlers { return newHandlers(d.Tagger) })
}

func withHandlerFunc(newHandlers func(d Dependencies, version string) processors.Handlers) resourceOption {
	return func(r *Resource) { r.NewHandlers = newHandlers }
}

func withInformer(informer InformerFunc) resourceOption {
	return func(r *Resource) { r.Informer = informer }
}

// enabledBy sets the function that reports whether the resource is collected by default.
func enabledBy(enabled func() bool) resourceOption {
	return func(r *Resource) { r.Enabled = enabled }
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
