// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

// Package manifest processes Kubernetes resources into their manifests only, for the dedicated manifest pipeline, with
// that pipeline's cache of sent resources. The manifests match those of the existing processing.
package manifest

import (
	jsoniter "github.com/json-iterator/go"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"

	model "github.com/DataDog/agent-payload/v5/process"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/collectors"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/processors"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/util"
	"github.com/DataDog/datadog-agent/pkg/orchestrator"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// json marshals the resources like the existing processing, which sorts their maps.
var json = jsoniter.ConfigCompatibleWithStandardLibrary

// Processor processes the resources of a kind into manifests with the handlers of the kind.
type Processor struct {
	h Handlers
}

// NewProcessor creates the manifest processor of a kind.
func NewProcessor(h Handlers) *Processor {
	return &Processor{h: h}
}

// Process returns the manifests of the resources that changed since the pipeline last sent them. It fails after a panic.
func (p *Processor) Process(ctx processors.ProcessorContext, list interface{}) (manifests []interface{}, err error) {
	// The error stays when a panic stops the processing.
	err = collectors.ErrProcessingPanic
	defer processors.RecoverOnPanic()

	collector := CollectorKey(ctx)
	sent := func(uid types.UID, resourceVersion string) bool {
		return orchestrator.SkipKubernetesManifest(collector, uid, resourceVersion)
	}
	// The list holds the objects of the informer cache, which the handlers copy before they change them.
	resources := p.h.ResourceList(ctx, list)
	manifests = make([]interface{}, 0, len(resources))
	for _, resource := range resources {
		prepared, skip := p.h.PrepareManifest(ctx, resource, sent)
		if skip {
			continue
		}
		content, err := json.Marshal(prepared.Resource)
		if err != nil {
			log.Warnc(processors.NewMarshallingError(err).Error(), orchestrator.ExtraLogContext...)
			continue
		}

		// Content without Kubernetes type metadata, like the cluster model, has no kind in the existing pipeline.
		kind, apiVersion := ctx.GetKind(), ctx.GetAPIVersion()
		if _, typed := prepared.Resource.(runtime.Object); !typed {
			kind, apiVersion = "", ""
		}
		// Resources from a metadata-only informer have no spec or data, so consumers must not read them as full objects.
		_, isMetadata := prepared.Resource.(*metav1.PartialObjectMetadata)
		manifests = append(manifests, &model.Manifest{
			Type:            int32(ctx.GetNodeType()),
			Uid:             string(prepared.UID),
			ResourceVersion: prepared.ResourceVersion,
			Content:         content,
			Version:         "v1",
			ContentType:     "json",
			// Manifests of several collectors share a payload, so the collector tags go on each manifest.
			Tags:         util.ImmutableTagsJoin(ctx.GetCollectorTags(), prepared.Tags),
			IsTerminated: ctx.IsTerminatedResources(),
			Kind:         kind,
			ApiVersion:   apiVersion,
			NodeName:     prepared.NodeName,
			IsMetadata:   isMetadata,
		})
	}
	return manifests, nil
}

// Messages groups manifests into payloads, with the envelope of the handlers.
func (p *Processor) Messages(ctx processors.ProcessorContext, manifests []interface{}) []model.MessageBody {
	return processors.ChunkManifest(ctx, p.h.BuildManifestMessageBody, manifests)
}

// CollectorKey returns the key of the collector of a context in the cache of sent resources of the pipeline.
func CollectorKey(ctx processors.ProcessorContext) string {
	return ctx.GetCollectorGroup() + "/" + ctx.GetCollectorName()
}
