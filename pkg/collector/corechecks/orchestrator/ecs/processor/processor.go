// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

// Package processor processes the ECS resources into payloads. It is a copy of the parts of the Kubernetes processor
// that the ECS check uses, so that ECS shares no code with the Kubernetes collection.
package processor

import (
	jsoniter "github.com/json-iterator/go"
	"k8s.io/apimachinery/pkg/types"

	model "github.com/DataDog/agent-payload/v5/process"
	"github.com/DataDog/datadog-agent/pkg/orchestrator"
	"github.com/DataDog/datadog-agent/pkg/orchestrator/config"
	pkgorchestratormodel "github.com/DataDog/datadog-agent/pkg/orchestrator/model"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// Marshal message to JSON.
// We need to enforce order consistency on underlying maps as
// the standard library does.
var json = jsoniter.ConfigCompatibleWithStandardLibrary

// ProcessorContext implements context for processor
type ProcessorContext interface {
	GetOrchestratorConfig() *config.OrchestratorConfig
	GetNodeType() pkgorchestratormodel.NodeType
	GetMsgGroupID() int32
	GetCollectorTags() []string
	GetAgentVersion() *model.AgentVersion
	GetMaxMessageBytes() int
}

// BaseProcessorContext is the base context for all processors
type BaseProcessorContext struct {
	Cfg           *config.OrchestratorConfig
	NodeType      pkgorchestratormodel.NodeType
	MsgGroupID    int32
	ClusterID     string
	CollectorTags []string
	AgentVersion  *model.AgentVersion
}

// GetOrchestratorConfig returns the orchestrator config
func (c *BaseProcessorContext) GetOrchestratorConfig() *config.OrchestratorConfig {
	return c.Cfg
}

// GetNodeType returns the node type
func (c *BaseProcessorContext) GetNodeType() pkgorchestratormodel.NodeType {
	return c.NodeType
}

// GetMsgGroupID returns the message group ID
func (c *BaseProcessorContext) GetMsgGroupID() int32 {
	return c.MsgGroupID
}

// GetCollectorTags returns the CollectorTags
func (c *BaseProcessorContext) GetCollectorTags() []string {
	return c.CollectorTags
}

// GetAgentVersion returns the agent version
func (c *BaseProcessorContext) GetAgentVersion() *model.AgentVersion {
	return c.AgentVersion
}

// GetMaxMessageBytes returns the message size budget of the collector
func (c *BaseProcessorContext) GetMaxMessageBytes() int {
	return c.Cfg.MaxWeightPerMessageBytes
}

// ECSProcessorContext holds ECS resource processing attributes
type ECSProcessorContext struct {
	BaseProcessorContext
	AWSAccountID string
	ClusterName  string
	Region       string
	SystemInfo   *model.SystemInfo
	Hostname     string
}

// Handlers is the interface that is to be implemented for every resource type
// and provides a way to plug in code at different levels of the Processor
// logic.
type Handlers interface {
	// AfterMarshalling runs before the Processor marshals the resource to
	// generate a manifest. If skip is true then the resource processing loop
	// moves on to the next resource.
	AfterMarshalling(ctx ProcessorContext, resource, resourceModel interface{}, yaml []byte) (skip bool)

	// EnrichModel runs before the Processor does a cache lookup for the
	// resource. If skip is true then the resource processing loop moves on to
	// the next resource.
	EnrichModel(ctx ProcessorContext, resource, resourceModel interface{}) (skip bool)

	// BeforeMarshalling runs before the Processor marshals the resource to
	// generate a manifest. If skip is true then the resource processing loop
	// moves on to the next resource.
	BeforeMarshalling(ctx ProcessorContext, resource, resourceModel interface{}) (skip bool)

	// BuildMessageBody is used to build a message containing a chunk of
	// resource models of a certain size. If skip is true then the resource
	// processing loop moves on to the next resource.
	BuildMessageBody(ctx ProcessorContext, resourceModels []interface{}, groupSize int) model.MessageBody

	// ExtractResource is used to build a resource model from the raw
	// resource representation.
	ExtractResource(ctx ProcessorContext, resource interface{}) (resourceModel interface{})

	// ResourceList is used to convert a list of raw resources to a generic list
	// that can be used throughout a Processor.
	ResourceList(ctx ProcessorContext, list interface{}) (resources []interface{})

	// ResourceUID returns the resource UID.
	ResourceUID(ctx ProcessorContext, resource interface{}) types.UID

	// ResourceVersion returns the resource Version.
	ResourceVersion(ctx ProcessorContext, resource, resourceModel interface{}) string

	// GetMetadataTags returns the resource tags with the metadata
	GetMetadataTags(ctx ProcessorContext, resourceMetadataModel interface{}) []string

	GetNodeName(ctx ProcessorContext, resource interface{}) string

	// ScrubBeforeExtraction replaces sensitive information in the resource
	// before resource extraction.
	ScrubBeforeExtraction(ctx ProcessorContext, resource interface{})

	// ScrubBeforeMarshalling replaces sensitive information in the resource
	// before resource marshalling.
	ScrubBeforeMarshalling(ctx ProcessorContext, resource interface{})
}

// Processor is a generic resource processing component. It relies on a set of
// handlers to enrich its processing logic and make it a processor for resources
// of a specific type.
type Processor struct {
	h Handlers
}

// ProcessResult contains the processing result of metadata.
// MetadataMessages is a list of payload, each payload contains a list of resources metadata.
type ProcessResult struct {
	MetadataMessages []model.MessageBody
}

// NewProcessor creates a new processor for a resource type.
func NewProcessor(h Handlers) *Processor {
	return &Processor{
		h: h,
	}
}

// Handlers returns handlers used by the processor.
func (p *Processor) Handlers() Handlers {
	return p.h
}

// Process is used to process a list of resources of a certain type.
func (p *Processor) Process(ctx ProcessorContext, list interface{}) (processResult ProcessResult, listed, processed int) {
	// This default allows detection of panic recoveries.
	processed = -1

	processResult = ProcessResult{
		MetadataMessages: []model.MessageBody{},
	}

	// Make sure to recover if a panic occurs.
	defer RecoverOnPanic()

	resourceList := p.h.ResourceList(ctx, list)
	resourceMetadataModels := make([]interface{}, 0, len(resourceList))
	resourceManifestModels := make([]interface{}, 0, len(resourceList))

	for _, resource := range resourceList {
		// Scrub before extraction.
		p.h.ScrubBeforeExtraction(ctx, resource)

		// Extract the message model from the resource.
		resourceMetadataModel := p.h.ExtractResource(ctx, resource)

		// Execute code before cache check.
		if skip := p.h.EnrichModel(ctx, resource, resourceMetadataModel); skip {
			continue
		}

		resourceUID := p.h.ResourceUID(ctx, resource)
		resourceVersion := p.h.ResourceVersion(ctx, resource, resourceMetadataModel)

		if SkipResource(resourceUID, resourceVersion, ctx.GetNodeType()) {
			continue
		}

		// Execute code before marshalling.
		if skip := p.h.BeforeMarshalling(ctx, resource, resourceMetadataModel); skip {
			continue
		}

		// Scrub the resource before marshalling.
		p.h.ScrubBeforeMarshalling(ctx, resource)

		// Marshal the resource to generate the YAML field.
		yaml, err := json.Marshal(resource)
		if err != nil {
			log.Warnc(NewMarshallingError(err).Error(), orchestrator.ExtraLogContext...)
			continue
		}

		// Stop sending yaml if manifest collection is enabled
		if !ctx.GetOrchestratorConfig().IsManifestCollectionEnabled {
			// Execute code after marshalling.
			if skip := p.h.AfterMarshalling(ctx, resource, resourceMetadataModel, yaml); skip {
				continue
			}
		}

		resourceMetadataModels = append(resourceMetadataModels, resourceMetadataModel)

		// The manifests are only the weights of the metadata chunks.
		resourceManifestModels = append(resourceManifestModels, &model.Manifest{
			Type:            int32(ctx.GetNodeType()),
			Uid:             string(resourceUID),
			ResourceVersion: resourceVersion,
			Content:         yaml,
			Version:         "v1",
			ContentType:     "json",
			Tags:            ImmutableTagsJoin(ctx.GetCollectorTags(), p.h.GetMetadataTags(ctx, resourceMetadataModel)),
			NodeName:        p.h.GetNodeName(ctx, resource),
		})
	}

	processResult.MetadataMessages = ChunkMetadata(ctx, p, resourceMetadataModels, resourceManifestModels)

	return processResult, len(resourceList), len(resourceMetadataModels)
}

// ChunkMetadata is to chunk Metadata payloads
func ChunkMetadata(ctx ProcessorContext, p *Processor, resourceMetadataModels, resourceManifestModels []interface{}) []model.MessageBody {
	// Chunking resources based on the serialized size of their manifest and maximum messages number
	// Chunk metadata messages and use resourceManifestModels as weight indicator
	chunks := chunkOrchestratorPayloadsBySizeAndWeight(resourceMetadataModels, resourceManifestModels, ctx.GetOrchestratorConfig().MaxPerMessage, ctx.GetMaxMessageBytes())

	chunkCount := len(chunks)
	metadataMessages := make([]model.MessageBody, 0, chunkCount)
	for i := 0; i < chunkCount; i++ {
		metadataMessages = append(metadataMessages, p.h.BuildMessageBody(ctx, chunks[i], chunkCount))
	}

	return metadataMessages
}
