// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package k8s

import (
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"

	model "github.com/DataDog/agent-payload/v5/process"

	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/processors"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/processors/common"
	"github.com/DataDog/datadog-agent/pkg/redact"
)

// CRHandlers implements the Handlers interface for Kubernetes CronJobs.
type CRHandlers struct {
	// IsGenericResource is a flag to indicate if the resource is a generic resource.
	IsGenericResource bool
	common.BaseHandlers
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
	pctx := ctx.(*processors.K8sProcessorContext)
	cm := common.ExtractModelManifests(ctx, resourceManifests, groupSize)
	if cr.IsGenericResource {
		return cm
	}

	return &model.CollectorManifestCR{
		Manifest: cm,
		// CRs are manifests, CollectorTags should be added to the inner Manifests, not the outer (embedded) CollectorManifests
		Tags: pctx.Cfg.ExtraTags,
	}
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
func (cr *CRHandlers) ResourceList(ctx processors.ProcessorContext, list interface{}) (resources []interface{}) {
	resourceList := list.([]runtime.Object)
	resources = make([]interface{}, 0, len(resourceList))

	for _, resource := range resourceList {
		resources = append(resources, resource)
	}

	return resources
}

// CloneResource returns a deep copy of the resource.
//
//nolint:revive
func (cr *CRHandlers) CloneResource(resource interface{}) interface{} {
	return resource.(*unstructured.Unstructured).DeepCopy()
}

// ResourceVersionFromRaw returns the resource version from the raw resource.
//
//nolint:revive
func (cr *CRHandlers) ResourceVersionFromRaw(_ processors.ProcessorContext, resource interface{}) string {
	return resource.(*unstructured.Unstructured).GetResourceVersion()
}

// ResourceUID is a handler called to retrieve the resource UID.
//
//nolint:revive // TODO(CAPP) Fix revive linter
func (cr *CRHandlers) ResourceUID(ctx processors.ProcessorContext, resource interface{}) types.UID {
	return resource.(*unstructured.Unstructured).GetUID()
}

// ResourceVersion is a handler called to retrieve the resource version.
//
//nolint:revive // TODO(CAPP) Fix revive linter
func (cr *CRHandlers) ResourceVersion(ctx processors.ProcessorContext, resource, resourceModel interface{}) string {
	return resource.(*unstructured.Unstructured).GetResourceVersion()
}

// GetMetadataTags returns the resource's autoscaler tags for its manifest.
// For custom resources, GetAutoscalerTags currently supports only Argo Rollouts
// (API group argoproj.io, kind Rollout); other custom resources get no additional tags.
//
//nolint:revive // TODO(CAPP) Fix revive linter
func (cr *CRHandlers) GetMetadataTags(ctx processors.ProcessorContext, resourceMetadataModel interface{}) []string {
	return processors.GetAutoscalerTags(ctx.(*processors.K8sProcessorContext).Tagger, resourceMetadataModel)
}

// ScrubBeforeExtraction is a handler called to redact the raw resource before
// it is extracted as an internal resource model.
//
//nolint:revive // TODO(CAPP) Fix revive linter
func (cr *CRHandlers) ScrubBeforeExtraction(ctx processors.ProcessorContext, resource interface{}) {
	pctx := ctx.(*processors.K8sProcessorContext)
	r := resource.(*unstructured.Unstructured)
	annotations := r.GetAnnotations()
	labels := r.GetLabels()
	redact.RemoveSensitiveAnnotationsAndLabels(annotations, labels)
	r.SetAnnotations(annotations)
	r.SetLabels(labels)

	if pctx.Cfg.IsScrubbingEnabled {
		redact.ScrubCRManifest(r, pctx.Cfg.Scrubber)
	}
}
