// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

// Package manifest processes Kubernetes resources into their manifests only, for the dedicated manifest pipeline, with
// that pipeline's cache of sent resources. It reuses the handlers of the resources, so that the manifests match those of
// the existing processing.
package manifest

import (
	jsoniter "github.com/json-iterator/go"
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
	h processors.Handlers
}

// NewProcessor creates the manifest processor of a kind.
func NewProcessor(h processors.Handlers) *Processor {
	return &Processor{h: h}
}

// Process returns the manifests of the resources that changed since the pipeline last sent them. It fails after a panic.
func (p *Processor) Process(ctx processors.ProcessorContext, list interface{}) (manifests []interface{}, err error) {
	// The error stays when a panic stops the processing.
	err = collectors.ErrProcessingPanic
	defer processors.RecoverOnPanic()

	// The list holds the objects of the informer cache, which the loop copies before it changes them.
	rawList := p.h.ResourceList(ctx, list)
	manifests = make([]interface{}, 0, len(rawList))
	for _, rawResource := range rawList {
		cacheChecked := false
		if rawVersion := p.h.ResourceVersionFromRaw(ctx, rawResource); rawVersion != "" {
			if p.isSent(ctx, p.h.ResourceUID(ctx, rawResource), rawVersion) {
				continue
			}
			cacheChecked = true
		}

		resource := p.h.CloneResource(rawResource)
		p.h.ScrubBeforeExtraction(ctx, resource)
		// The model gives the tags of the manifest.
		resourceModel := p.h.ExtractResource(ctx, resource)
		if skip := p.h.EnrichModel(ctx, resource, resourceModel); skip {
			continue
		}

		uid := p.h.ResourceUID(ctx, resource)
		resourceVersion := p.h.ResourceVersion(ctx, resource, resourceModel)
		if !cacheChecked && p.isSent(ctx, uid, resourceVersion) {
			continue
		}

		if skip := p.h.BeforeMarshalling(ctx, resource, resourceModel); skip {
			continue
		}
		p.h.ScrubBeforeMarshalling(ctx, resource)
		content, err := json.Marshal(resource)
		if err != nil {
			log.Warnc(processors.NewMarshallingError(err).Error(), orchestrator.ExtraLogContext...)
			continue
		}

		manifests = append(manifests, &model.Manifest{
			Type:            int32(ctx.GetNodeType()),
			Uid:             string(uid),
			ResourceVersion: resourceVersion,
			Content:         content,
			Version:         "v1",
			ContentType:     "json",
			// Manifests of several collectors share a payload, so the collector tags go on each manifest.
			Tags:         util.ImmutableTagsJoin(ctx.GetCollectorTags(), p.h.GetMetadataTags(ctx, resourceModel)),
			IsTerminated: ctx.IsTerminatedResources(),
			Kind:         ctx.GetKind(),
			ApiVersion:   ctx.GetAPIVersion(),
			NodeName:     p.h.GetNodeName(ctx, resource),
		})
	}
	return manifests, nil
}

// Messages groups manifests into payloads, with the envelope of the handlers.
func (p *Processor) Messages(ctx processors.ProcessorContext, manifests []interface{}) []model.MessageBody {
	return processors.ChunkManifest(ctx, p.h.BuildManifestMessageBody, manifests)
}

// isSent reports whether the pipeline sent the resource and it did not change since, and records it otherwise.
func (p *Processor) isSent(ctx processors.ProcessorContext, uid types.UID, resourceVersion string) bool {
	return orchestrator.SkipKubernetesManifest(CollectorKey(ctx), uid, resourceVersion)
}

// CollectorKey returns the key of the collector of a context in the cache of sent resources of the pipeline.
func CollectorKey(ctx processors.ProcessorContext) string {
	return ctx.GetCollectorGroup() + "/" + ctx.GetCollectorName()
}
