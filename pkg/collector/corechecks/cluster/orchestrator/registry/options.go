// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package registry

import (
	"k8s.io/apimachinery/pkg/runtime/schema"

	tagger "github.com/DataDog/datadog-agent/comp/core/tagger/def"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/processors"
	pkgconfigsetup "github.com/DataDog/datadog-agent/pkg/config/setup"
	"github.com/DataDog/datadog-agent/pkg/orchestrator"
	pkgorchestratormodel "github.com/DataDog/datadog-agent/pkg/orchestrator/model"
)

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

// withCustomProcessor processes the whole list with a processor that needs no dependency.
func withCustomProcessor[P processors.ListProcessor](newProcessor func() P) resourceOption {
	return func(r *Resource) {
		r.NewProcessor = func(Dependencies, string) processors.ListProcessor { return newProcessor() }
	}
}

func withInformer(informer InformerFunc) resourceOption {
	return func(r *Resource) { r.Watch.Informer = informer }
}

func metadataOnly() resourceOption {
	return func(r *Resource) { r.Watch.MetadataOnly = true }
}

func withLabelSelector(selector string) resourceOption {
	return func(r *Resource) { r.Watch.LabelSelector = selector }
}

func withFieldSelector(selector string) resourceOption {
	return func(r *Resource) { r.Watch.FieldSelector = selector }
}

// withoutHelmReleases leaves out the ConfigMaps that Helm stores its releases in, when their own collector reports
// them.
func withoutHelmReleases() resourceOption {
	return func(r *Resource) {
		if pkgconfigsetup.Datadog().GetBool("orchestrator_explorer.helm_releases.configmaps.enabled") {
			r.Watch.LabelSelector = NonHelmReleaseLabelSelector
		}
	}
}

// withEventSource replaces the informer with a source of events, for a resource that is not stored.
func withEventSource(source EventSourceFunc) resourceOption {
	return func(r *Resource) { r.Watch.EventSource = source }
}

// derivedFrom builds the resource of a kind from another one in the dedicated manifest pipeline, like the cluster from
// the nodes.
func derivedFrom(kind, group, version, resource string) resourceOption {
	return func(r *Resource) {
		r.Kind = kind
		r.DerivedFrom = &schema.GroupVersionResource{Group: group, Version: version, Resource: resource}
	}
}

// withDeletions reports the deletions of the resource from a source instead of its informer.
func withDeletions(source EventSourceFunc) resourceOption {
	return func(r *Resource) {
		r.Watch.Deletions = source
		r.IgnoreDeletions = true
	}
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
