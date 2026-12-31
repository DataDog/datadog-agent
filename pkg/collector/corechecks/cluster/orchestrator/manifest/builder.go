// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

// Package manifest builds the manifests of Kubernetes objects for the dedicated manifest pipeline, with that pipeline's
// cache of sent objects. Until the existing pipeline goes, legacy.go keeps the manifests equal to its own.
package manifest

import (
	jsoniter "github.com/json-iterator/go"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	model "github.com/DataDog/agent-payload/v5/process"
	"github.com/DataDog/datadog-agent/comp/core/config"
	tagger "github.com/DataDog/datadog-agent/comp/core/tagger/def"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/collectors"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/processors"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/processors/common"
	podtagprovider "github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/processors/k8s/pod_tag_provider"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/util"
	"github.com/DataDog/datadog-agent/pkg/orchestrator"
	"github.com/DataDog/datadog-agent/pkg/redact"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// json sorts the maps of the objects, so that an unchanged object always has the same content.
var json = jsoniter.ConfigCompatibleWithStandardLibrary

// Object is an object to send: a Kubernetes object of an informer, or a *Derived.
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

// object is a Kubernetes object of an informer.
type object interface {
	metav1.Object
	runtime.Object
}

// sent reports whether the pipeline already sent this version of an object.
type sent func(uid types.UID, resourceVersion string) bool

// prepared is an object ready to marshal, with the fields of its manifest.
type prepared struct {
	content         any
	uid             types.UID
	resourceVersion string
	tags            []string
	nodeName        string
}

// Builder builds the manifests of the objects of any kind.
type Builder struct {
	tagger tagger.Component
	pods   podtagprovider.PodTagProvider
}

// NewBuilder returns a builder that tags the manifests with the tagger, and the pods like the existing pipeline.
func NewBuilder(cfg config.Component, store workloadmeta.Component, t tagger.Component) *Builder {
	return &Builder{tagger: t, pods: podtagprovider.NewPodTagProvider(cfg, store, t)}
}

// Build returns the manifests of the objects of a collector that changed since the pipeline last sent them, or of all
// the deleted objects, and fails after a panic. It copies the objects of the informer cache before it changes them.
func (b *Builder) Build(ctx *processors.K8sProcessorContext, objects []Object) (manifests []interface{}, err error) {
	// The error stays when a panic stops the build.
	err = collectors.ErrProcessingPanic
	defer processors.RecoverOnPanic()

	key := cacheKey(ctx)
	deleted := ctx.IsTerminatedResources()
	isSent := func(uid types.UID, resourceVersion string) bool {
		// A deleted object keeps the version that the pipeline may have sent, so its deletion bypasses the cache.
		return !deleted && orchestrator.IsManifestSent(key, uid, resourceVersion)
	}
	manifests = make([]interface{}, 0, len(objects))
	for _, obj := range objects {
		p, ok := b.prepare(ctx, obj, isSent)
		if !ok {
			continue
		}
		content, err := json.Marshal(p.content)
		if err != nil {
			log.Warnc(processors.NewMarshallingError(err).Error(), orchestrator.ExtraLogContext...)
			continue
		}
		// Recorded once built, so that an object that fails is tried again on the next run.
		if !deleted {
			orchestrator.SetManifestSent(key, p.uid, p.resourceVersion)
		}

		// Content without Kubernetes type metadata, like the cluster, has no kind.
		kind, apiVersion := ctx.GetKind(), ctx.GetAPIVersion()
		if _, typed := p.content.(runtime.Object); !typed {
			kind, apiVersion = "", ""
		}
		// Objects from a metadata-only informer have no spec or data, so consumers must not read them as full objects.
		_, isMetadata := p.content.(*metav1.PartialObjectMetadata)
		manifests = append(manifests, &model.Manifest{
			Type:            legacyType(ctx),
			Uid:             string(p.uid),
			ResourceVersion: p.resourceVersion,
			Content:         content,
			Version:         "v1",
			ContentType:     "json",
			// Manifests of several collectors share a payload, so the collector tags go on each manifest.
			Tags:         util.ImmutableTagsJoin(ctx.GetCollectorTags(), p.tags),
			IsTerminated: ctx.IsTerminatedResources(),
			Kind:         kind,
			ApiVersion:   apiVersion,
			NodeName:     p.nodeName,
			IsMetadata:   isMetadata,
		})
	}
	return manifests, nil
}

// Messages groups the manifests of a collector into payloads.
func (b *Builder) Messages(ctx *processors.K8sProcessorContext, manifests []interface{}) []model.MessageBody {
	return processors.ChunkManifest(ctx, common.BaseHandlers{}.BuildManifestMessageBody, manifests)
}

// prepare returns an object ready to marshal, unless the pipeline already sent its version.
func (b *Builder) prepare(ctx *processors.K8sProcessorContext, obj Object, isSent sent) (prepared, bool) {
	switch o := obj.(type) {
	case *Derived:
		if isSent(o.UID, o.ResourceVersion) {
			return prepared{}, false
		}
		return prepared{content: o.Content, uid: o.UID, resourceVersion: o.ResourceVersion}, true
	case *corev1.Pod:
		return b.legacyPreparePod(ctx, o, isSent)
	}

	r := obj.(object)
	if isSent(r.GetUID(), r.GetResourceVersion()) {
		return prepared{}, false
	}
	r = r.DeepCopyObject().(object)
	common.RedactMetadata(r)
	legacyDropFields(r)
	tags := legacyTags(b.tagger, ctx, r)
	if ctx.Cfg.IsScrubbingEnabled {
		redact.ScrubObject(r, ctx.Cfg.Scrubber)
	}
	setTypeMeta(ctx, r)
	return prepared{
		content:         r,
		uid:             r.GetUID(),
		resourceVersion: r.GetResourceVersion(),
		tags:            tags,
		nodeName:        nodeName(r),
	}, true
}

// cacheKey returns the key of the resource of a context in the cache of sent manifests, like "deployments.apps".
func cacheKey(ctx processors.ProcessorContext) string {
	return schema.GroupResource{Group: ctx.GetCollectorGroup(), Resource: ctx.GetCollectorName()}.String()
}
