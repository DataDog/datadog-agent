// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

// Package manifest builds the manifests of Kubernetes objects and groups them into payloads. It adds only the tagger
// tags, which depend on the Agent configuration; the intake computes the tags that derive from the content.
package manifest

import (
	"fmt"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"

	jsoniter "github.com/json-iterator/go"
	"github.com/twmb/murmur3"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"

	model "github.com/DataDog/agent-payload/v5/process"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/discovery"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/registry"
	"github.com/DataDog/datadog-agent/pkg/orchestrator"
	"github.com/DataDog/datadog-agent/pkg/redact"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// json sorts the maps of the objects, so that an unchanged object always has the same content.
var json = jsoniter.ConfigCompatibleWithStandardLibrary

// Object is an object to send: an *unstructured.Unstructured, a *metav1.PartialObjectMetadata, or a *Derived.
type Object interface {
	GetUID() types.UID
	GetResourceVersion() string
	GetNamespace() string
	GetName() string
}

// Derived is an object that no API serves, like the cluster, which the check computes. Its content has no Kubernetes
// metadata.
type Derived struct {
	UID             types.UID
	ResourceVersion string
	Content         any
}

// GetUID returns the UID of the object.
func (d *Derived) GetUID() types.UID { return d.UID }

// GetResourceVersion returns the version of the object.
func (d *Derived) GetResourceVersion() string { return d.ResourceVersion }

// GetNamespace returns an empty namespace: derived objects are cluster-scoped.
func (d *Derived) GetNamespace() string { return "" }

// GetName returns an empty name: derived objects have no tagger entity.
func (d *Derived) GetName() string { return "" }

// Kind is what the builder needs from a collected resource.
type Kind struct {
	// Key identifies the resource in the cache of sent manifests, like "deployments.apps".
	Key        string
	Group      string
	Resource   string
	Kind       string
	APIVersion string
	// Metadata reports that the objects only hold their metadata.
	Metadata bool
	// VersionedTags reports that the version of a manifest also covers its tags.
	VersionedTags bool
	Hook          registry.Hook
}

// KindOf returns the kind of a target.
func KindOf(t discovery.Target) Kind {
	return Kind{
		Key:           t.Key(),
		Group:         t.GVR.Group,
		Resource:      t.GVR.Resource,
		Kind:          t.Kind,
		APIVersion:    t.GVR.GroupVersion().String(),
		Metadata:      t.Resource.Watch.MetadataOnly,
		VersionedTags: t.Resource.VersionedTags,
		Hook:          t.Resource.Hook,
	}
}

// Builder builds manifests.
type Builder struct {
	tagger   *Tagger
	scrubber *redact.DataScrubber
}

// NewBuilder returns a builder that tags the manifests with the tagger, and redacts them with the scrubber unless it is
// nil. Both can be nil.
func NewBuilder(t *Tagger, scrubber *redact.DataScrubber) *Builder {
	return &Builder{tagger: t, scrubber: scrubber}
}

// Build returns the manifest of an object, unless its version was already sent. A deleted object skips the cache: it is
// always sent, and the cached version stays, so an informer that still stores it does not send it again as live. An object
// that makes the scrubber or the tagger panic is skipped, so that the check still sends the others.
func (b *Builder) Build(kind Kind, obj Object, deleted bool) (m *model.Manifest, ok bool) {
	defer func() {
		if r := recover(); r != nil {
			_ = log.Errorc(fmt.Sprintf("Skipping %s %s, which cannot be processed: %v", kind.Kind, ref(obj), r), orchestrator.ExtraLogContext...)
			log.Debugc(string(debug.Stack()), orchestrator.ExtraLogContext...)
			m, ok = nil, false
		}
	}()

	uid, version := obj.GetUID(), obj.GetResourceVersion()
	var tags []string
	if kind.VersionedTags {
		tags = b.tagger.ObjectTags(kind, obj)
		version = versionWithTags(version, tags)
	}
	if !deleted && orchestrator.IsManifestSent(kind.Key, uid, version) {
		return nil, false
	}

	content, nodeName := b.prepare(kind, obj)
	data, err := json.Marshal(content)
	if err != nil {
		log.Warnc(fmt.Sprintf("Failed to marshal the manifest of %s %s: %s", kind.Kind, ref(obj), err), orchestrator.ExtraLogContext...)
		return nil, false
	}
	if !kind.VersionedTags {
		tags = b.tagger.ObjectTags(kind, obj)
	}
	if !deleted {
		orchestrator.SetManifestSent(kind.Key, uid, version)
	}

	return &model.Manifest{
		Uid:             string(uid),
		ResourceVersion: version,
		Content:         data,
		Version:         "v1",
		ContentType:     "json",
		Tags:            tags,
		IsTerminated:    deleted,
		Kind:            kind.Kind,
		ApiVersion:      kind.APIVersion,
		NodeName:        nodeName,
		IsMetadata:      kind.Metadata,
	}, true
}

// versionWithTags returns a version that changes with the version of an object or with its tags, whatever their order.
func versionWithTags(version string, tags []string) string {
	sorted := slices.Sorted(slices.Values(tags))
	return strconv.FormatUint(murmur3.StringSum64(version+"\n"+strings.Join(sorted, "\n")), 10)
}

// prepare returns the content of a manifest, a scrubbed copy of the trimmed object of the informer cache, and its node.
func (b *Builder) prepare(kind Kind, obj Object) (content any, nodeName string) {
	switch o := obj.(type) {
	case *unstructured.Unstructured:
		c := o.DeepCopy()
		if b.scrubber != nil {
			redact.ScrubManifest(c, b.scrubber)
		}
		if kind.Hook.NodeName != nil {
			nodeName = kind.Hook.NodeName(c)
		}
		return c, nodeName
	case *metav1.PartialObjectMetadata:
		c := o.DeepCopy()
		if b.scrubber != nil {
			redact.ScrubObjectMeta(&c.ObjectMeta, b.scrubber)
		}
		// The metadata API reports the objects as PartialObjectMetadata.
		c.TypeMeta = metav1.TypeMeta{Kind: kind.Kind, APIVersion: kind.APIVersion}
		return c, ""
	case *Derived:
		return o.Content, ""
	default:
		return obj, ""
	}
}

// ref returns namespace/name for a namespaced object and name for a cluster-scoped one.
func ref(obj Object) string {
	if namespace := obj.GetNamespace(); namespace != "" {
		return namespace + "/" + obj.GetName()
	}
	return obj.GetName()
}
