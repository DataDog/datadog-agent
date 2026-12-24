// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package registry

import (
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	pkgconfigsetup "github.com/DataDog/datadog-agent/pkg/config/setup"
)

const (
	// HelmReleaseLabelSelector selects the ConfigMaps that Helm stores its releases in.
	HelmReleaseLabelSelector = "owner=helm"
	// NonHelmReleaseLabelSelector excludes the ConfigMaps that Helm stores its releases in.
	NonHelmReleaseLabelSelector = "owner!=helm"
)

type option func(*Resource)

func resource(group, name, version string, options ...option) Resource {
	r := Resource{Group: group, Resource: name, Versions: []string{version}}
	for _, o := range options {
		o(&r)
	}
	return r
}

func enabledBy(enabled func() bool) option { return func(r *Resource) { r.Enabled = enabled } }

func withVersions(versions ...string) option {
	return func(r *Resource) { r.Versions = append(r.Versions, versions...) }
}

func named(name string) option { return func(r *Resource) { r.Name = name } }

func addedWith(name string) option { return func(r *Resource) { r.AddedWith = name } }

// withCRDs collects a custom resource where the CRDs are collected, so that only one of several check configurations
// does.
func withCRDs(enabled func() bool) option {
	return func(r *Resource) {
		r.Enabled = enabled
		r.AddedWith = CRDCollector
	}
}

func withVersionedTags() option { return func(r *Resource) { r.VersionedTags = true } }

func metadataOnly() option { return func(r *Resource) { r.Watch.MetadataOnly = true } }

func withLabelSelector(selector string) option {
	return func(r *Resource) { r.Watch.LabelSelector = selector }
}

func withNodeName(nodeName func(*unstructured.Unstructured) string) option {
	return func(r *Resource) { r.Hook.NodeName = nodeName }
}

func withMaxMessageBytes(key string) option {
	return func(r *Resource) { r.MaxMessageBytes = pkgconfigsetup.Datadog().GetInt(key) }
}

func derivedFrom(kind, group, version, resource string) option {
	return func(r *Resource) {
		r.Kind = kind
		r.DerivedFrom = &schema.GroupVersionResource{Group: group, Version: version, Resource: resource}
	}
}

func setting(key string) func() bool {
	return func() bool { return pkgconfigsetup.Datadog().GetBool(key) }
}

// never is the default selection of the resources that the check only collects when its configuration lists them.
func never() bool { return false }

var ootbEnabled = setting("orchestrator_explorer.custom_resources.ootb.enabled")

func ootbSetting(key string) func() bool {
	return func() bool { return ootbEnabled() && pkgconfigsetup.Datadog().GetBool(key) }
}

var (
	gatewayAPIEnabled         = ootbSetting("orchestrator_explorer.custom_resources.ootb.gateway_api")
	serviceMeshEnabled        = ootbSetting("orchestrator_explorer.custom_resources.ootb.service_mesh")
	ingressControllersEnabled = ootbSetting("orchestrator_explorer.custom_resources.ootb.ingress_controllers")
)

func withFieldSelector(selector string) option {
	return func(r *Resource) { r.Watch.FieldSelector = selector }
}

func withDeletionWatch() option { return func(r *Resource) { r.Watch.WatchDeletions = true } }

var helmReleasesEnabled = setting("orchestrator_explorer.helm_releases.configmaps.enabled")

// withoutHelmReleases leaves out the Helm release ConfigMaps when they have their own entry, with their data.
func withoutHelmReleases() option {
	return func(r *Resource) {
		if helmReleasesEnabled() {
			r.Watch.LabelSelector = NonHelmReleaseLabelSelector
		}
	}
}

func objectName(obj *unstructured.Unstructured) string { return obj.GetName() }

func podNodeName(obj *unstructured.Unstructured) string {
	nodeName, _, _ := unstructured.NestedString(obj.Object, "spec", "nodeName")
	return nodeName
}
