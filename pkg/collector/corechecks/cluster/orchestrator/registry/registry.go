// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

// Package registry lists the Kubernetes resources that the orchestrator check collects. An entry says which resource
// it is, when the check collects it and how to watch it. Every entry is collected the same way: as unstructured
// objects, whose manifests the check sends.
package registry

import (
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// CRDCollector is the name of the collector of the CRDs, which the custom resources come with.
const CRDCollector = "customresourcedefinitions"

// Resource is an entry of the registry.
type Resource struct {
	// Group is the API group.
	Group string
	// Resource is the API resource. An empty resource selects every resource of the group.
	Resource string
	// Versions are the API versions, preferred first. The check collects the first one that the API server serves.
	Versions []string
	// Name is the collector name, when it differs from the resource, like for a second watch of the same resource.
	Name string

	// Enabled reports whether the check collects the resource when its configuration does not list collectors. Nil
	// means always.
	Enabled func() bool
	// AddedWith is the collector whose selection also selects this one, when it is enabled.
	AddedWith string
	// MaxMessageBytes is the payload size budget of the resource. Zero uses orchestrator_explorer.max_message_bytes.
	MaxMessageBytes int

	// VersionedTags marks a resource whose manifests get a new version when only their tags change, so that the new tags
	// are sent at once.
	VersionedTags bool

	// Watch is how the check watches the resource.
	Watch Watch
	// Hook adjusts the manifests of the resource.
	Hook Hook
	// DerivedFrom is set for a resource that no API serves, which the check computes from another one, like the
	// cluster from the nodes. Kind is then its kind; discovery gives the kind of the others.
	DerivedFrom *schema.GroupVersionResource
	Kind        string
}

// Watch is how the check watches a resource.
type Watch struct {
	// MetadataOnly watches only the metadata of the objects, for resources whose content is sensitive.
	MetadataOnly bool
	// LabelSelector and FieldSelector limit the watched objects.
	LabelSelector string
	FieldSelector string
	// WatchDeletions takes the deletions from a watch of every object instead of the informer, whose selector also
	// reports the objects that leave it, like the pods that get scheduled.
	WatchDeletions bool
}

// Hook adjusts the manifests of a resource. It never adds tags or fields.
type Hook struct {
	// NodeName returns the node of an object, which its manifest reports.
	NodeName func(obj *unstructured.Unstructured) string
}

// CollectorName returns the name that the check configuration selects the resource by.
func (r Resource) CollectorName() string {
	if r.Name != "" {
		return r.Name
	}
	return r.Resource
}

// IsEnabled reports whether the check collects the resource when its configuration does not list collectors.
func (r Resource) IsEnabled() bool {
	return r.Enabled == nil || r.Enabled()
}

// Resources returns the registry. Each call builds new entries, so callers can change them.
func Resources() []Resource {
	return resourceRegistry()
}

// Lookup returns the entry of a collector name in a group.
func Lookup(group, name string) (Resource, bool) {
	for _, r := range resourceRegistry() {
		if r.Group == group && r.CollectorName() == name {
			return r, true
		}
	}
	return Resource{}, false
}

// Unlisted returns the entry of a resource that the check configuration lists but the registry does not.
func Unlisted(group, name, version string) Resource {
	return resource(group, name, version, enabledBy(never))
}
