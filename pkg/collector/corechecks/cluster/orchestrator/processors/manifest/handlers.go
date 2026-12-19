// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package manifest

import (
	"reflect"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"

	model "github.com/DataDog/agent-payload/v5/process"
	tagger "github.com/DataDog/datadog-agent/comp/core/tagger/def"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/processors"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/processors/common"
)

// Handlers are what the dedicated manifest pipeline needs from the handlers of a kind.
type Handlers interface {
	// ResourceList converts a list of resources, such as the content of an informer, to a list of interfaces.
	ResourceList(ctx processors.ProcessorContext, list interface{}) []interface{}
	// PrepareManifest returns a copy of a resource of the informer cache that is ready to marshal, with its type set and
	// its sensitive data redacted, and the other fields of its manifest. It calls sent as soon as it knows the identity
	// of the resource, and skips the resource when sent reports it unchanged.
	PrepareManifest(ctx processors.ProcessorContext, resource interface{}, sent Sent) (prepared Prepared, skip bool)
	// BuildManifestMessageBody builds the payload of a group of manifests.
	BuildManifestMessageBody(ctx processors.ProcessorContext, manifests []interface{}, groupSize int) model.MessageBody
}

// Sent reports whether the pipeline already sent this version of a resource, and records it otherwise.
type Sent func(uid types.UID, resourceVersion string) bool

// Prepared is a resource ready to marshal, with the fields of its manifest.
type Prepared struct {
	Resource        interface{}
	UID             types.UID
	ResourceVersion string
	Tags            []string
	NodeName        string
}

// NewHandlers creates the generic manifest handlers of a kind, typed or unstructured. The kinds differ only in what
// kinds.go lists: the tags, the redaction, the type and the node name of their manifests.
func NewHandlers(tagger tagger.Component) Handlers {
	return &genericHandlers{tagger: tagger}
}

// NewCustomResourceHandlers creates the generic manifest handlers of a custom resource, whose manifests keep their own
// payload envelope.
func NewCustomResourceHandlers(tagger tagger.Component) Handlers {
	return &genericHandlers{tagger: tagger, envelope: customResourceEnvelope}
}

// NewCustomResourceDefinitionHandlers creates the generic manifest handlers of the custom resource definitions, whose
// manifests keep their own payload envelope.
func NewCustomResourceDefinitionHandlers(tagger tagger.Component) Handlers {
	return &genericHandlers{tagger: tagger, envelope: customResourceDefinitionEnvelope}
}

// object is a Kubernetes resource of an informer.
type object interface {
	metav1.Object
	runtime.Object
}

// envelope is the payload envelope of the manifests of a kind.
type envelope int

const (
	manifestEnvelope envelope = iota
	customResourceEnvelope
	customResourceDefinitionEnvelope
)

type genericHandlers struct {
	tagger   tagger.Component
	envelope envelope
}

// ResourceList returns a list of resources, such as the content of an informer, as a list of interfaces.
func (h *genericHandlers) ResourceList(_ processors.ProcessorContext, list interface{}) []interface{} {
	if resources, ok := list.([]interface{}); ok {
		return resources
	}
	// A typed list, such as []*appsv1.Deployment or the []runtime.Object of a dynamic informer.
	value := reflect.ValueOf(list)
	resources := make([]interface{}, 0, value.Len())
	for i := range value.Len() {
		resources = append(resources, value.Index(i).Interface())
	}
	return resources
}

func (h *genericHandlers) PrepareManifest(ctx processors.ProcessorContext, resource interface{}, sent Sent) (Prepared, bool) {
	r := resource.(object)
	if sent(r.GetUID(), r.GetResourceVersion()) {
		return Prepared{}, true
	}

	// The copy keeps the object of the informer cache unchanged.
	r = r.DeepCopyObject().(object)
	common.RedactMetadata(r)
	dropFields(r)
	tags := manifestTags(h.tagger, ctx, r)
	if pctx, ok := ctx.(*processors.K8sProcessorContext); ok && pctx.Cfg.IsScrubbingEnabled {
		common.RedactSpec(r, pctx.Cfg.Scrubber)
	}
	setTypeMeta(ctx, r)
	return Prepared{
		Resource:        r,
		UID:             r.GetUID(),
		ResourceVersion: r.GetResourceVersion(),
		Tags:            tags,
		NodeName:        nodeName(r),
	}, false
}

func (h *genericHandlers) BuildManifestMessageBody(ctx processors.ProcessorContext, manifests []interface{}, groupSize int) model.MessageBody {
	switch h.envelope {
	case customResourceEnvelope:
		return common.ExtractCRManifests(ctx, manifests, groupSize)
	case customResourceDefinitionEnvelope:
		return common.ExtractCRDManifests(ctx, manifests, groupSize)
	default:
		return common.ExtractModelManifests(ctx, manifests, groupSize)
	}
}
