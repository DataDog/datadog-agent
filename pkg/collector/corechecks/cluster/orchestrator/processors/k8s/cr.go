// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package k8s

import (
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	model "github.com/DataDog/agent-payload/v5/process"
	tagger "github.com/DataDog/datadog-agent/comp/core/tagger/def"

	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/processors"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/processors/common"
)

// CRHandlers implements the Handlers interface for Kubernetes custom resources and generic resources.
type CRHandlers struct {
	common.TypedHandlers[*unstructured.Unstructured]
	// IsGenericResource is a flag to indicate if the resource is a generic resource.
	IsGenericResource bool
	// IsExplicitlyConfigured preserves the manifest of a resource selected through crd_collectors.
	IsExplicitlyConfigured bool
	tagger                 tagger.Component
}

// NewCRHandlers creates the handlers of a custom resource, or of a generic resource without a payload envelope.
func NewCRHandlers(tagger tagger.Component, isGenericResource bool) *CRHandlers {
	return &CRHandlers{IsGenericResource: isGenericResource, tagger: tagger}
}

// BeforeMarshalling keeps the kind and the API version that unstructured objects get from the API server.
func (cr *CRHandlers) BeforeMarshalling(processors.ProcessorContext, interface{}, interface{}) (skip bool) {
	return
}

// AfterMarshalling is a handler called after resource marshalling.
//
//nolint:revive // TODO(CAPP) Fix revive linter
func (cr *CRHandlers) AfterMarshalling(ctx processors.ProcessorContext, resource, resourceModel interface{}, yaml []byte) (skip bool) {
	return
}

// BuildMessageBody is a handler called to build a message body out of a list of
// extracted resources.
//
//nolint:revive // TODO(CAPP) Fix revive linter
func (cr *CRHandlers) BuildMessageBody(ctx processors.ProcessorContext, resourceModels []interface{}, groupSize int) model.MessageBody {
	return nil
}

//nolint:revive // TODO(CAPP) Fix revive linter
func (cr *CRHandlers) BuildManifestMessageBody(ctx processors.ProcessorContext, resourceManifests []interface{}, groupSize int) model.MessageBody {
	if cr.IsGenericResource {
		return common.ExtractModelManifests(ctx, resourceManifests, groupSize)
	}
	// CRs are manifests, CollectorTags should be added to the inner Manifests, not the outer (embedded) CollectorManifests
	return common.ExtractCRManifests(ctx, resourceManifests, groupSize)
}

// ExtractResource returns the resource itself for manifest tag extraction.
//
//nolint:revive // TODO(CAPP) Fix revive linter
func (cr *CRHandlers) ExtractResource(_ processors.ProcessorContext, resource interface{}) interface{} {
	return resource
}

// ResourceList is a handler called to convert a list passed as a generic
// interface to a list of generic interfaces.
//
//nolint:revive // TODO(CAPP) Fix revive linter
func (cr *CRHandlers) ResourceList(_ processors.ProcessorContext, list interface{}) []interface{} {
	return common.RuntimeObjectList(list)
}

// GetMetadataTags returns the resource's autoscaler tags for its manifest.
// For custom resources, GetAutoscalerTags currently supports only Argo Rollouts
// (API group argoproj.io, kind Rollout); other custom resources get no additional tags.
//
//nolint:revive // TODO(CAPP) Fix revive linter
func (cr *CRHandlers) GetMetadataTags(ctx processors.ProcessorContext, resourceMetadataModel interface{}) []string {
	return processors.GetAutoscalerTags(cr.tagger, resourceMetadataModel)
}

// ScrubBeforeExtraction is a handler called to redact the raw resource before
// it is extracted as an internal resource model.
//
//nolint:revive // TODO(CAPP) Fix revive linter
func (cr *CRHandlers) ScrubBeforeExtraction(ctx processors.ProcessorContext, resource interface{}) {
	r := resource.(*unstructured.Unstructured)
	if !cr.IsExplicitlyConfigured && r.GroupVersionKind().GroupKind().String() == "DatadogGenericResource.datadoghq.com" {
		limitDatadogGenericResourceManifest(r)
	}
	cr.TypedHandlers.ScrubBeforeExtraction(ctx, r)
	if pctx := ctx.(*processors.K8sProcessorContext); pctx.Cfg.IsScrubbingEnabled {
		common.RedactSpec(r, pctx.Cfg.Scrubber)
	}
}

// limitDatadogGenericResourceManifest keeps the fields used by Kubernetes Explorer
// on the processor's copy. Automatic DDGR collection uses this list in every scrubbing mode.
func limitDatadogGenericResourceManifest(r *unstructured.Unstructured) {
	manifest := &unstructured.Unstructured{}
	manifest.SetAPIVersion(r.GetAPIVersion())
	manifest.SetKind(r.GetKind())
	manifest.SetName(r.GetName())
	manifest.SetNamespace(r.GetNamespace())
	manifest.SetUID(r.GetUID())
	manifest.SetResourceVersion(r.GetResourceVersion())
	manifest.SetCreationTimestamp(r.GetCreationTimestamp())
	manifest.SetDeletionTimestamp(r.GetDeletionTimestamp())
	manifest.SetLabels(r.GetLabels())

	if resourceType, found, _ := unstructured.NestedString(r.Object, "spec", "type"); found {
		manifest.Object["spec"] = map[string]interface{}{"type": resourceType}
	}
	if syncStatus, found, _ := unstructured.NestedString(r.Object, "status", "syncStatus"); found {
		manifest.Object["status"] = map[string]interface{}{"syncStatus": syncStatus}
	}
	r.Object = manifest.Object
}
