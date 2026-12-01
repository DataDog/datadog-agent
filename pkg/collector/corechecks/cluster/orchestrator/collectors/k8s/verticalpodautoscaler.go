// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package k8s

import (
	tagger "github.com/DataDog/datadog-agent/comp/core/tagger/def"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/collectors"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/processors"
	k8sProcessors "github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/processors/k8s"
	utilTypes "github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/util"
	"github.com/DataDog/datadog-agent/pkg/orchestrator"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes"

	v1Informers "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/client/informers/externalversions/autoscaling.k8s.io/v1"
	v1Listers "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/client/listers/autoscaling.k8s.io/v1"

	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/tools/cache"
)

// NewVerticalPodAutoscalerCollectorVersions builds the group of collector versions.
func NewVerticalPodAutoscalerCollectorVersions(tagger tagger.Component) collectors.CollectorVersions {
	return collectors.NewCollectorVersions(
		NewVerticalPodAutoscalerCollector(tagger),
	)
}

// VerticalPodAutoscalerCollector is a collector for Kubernetes VPAs.
type VerticalPodAutoscalerCollector struct {
	informer  v1Informers.VerticalPodAutoscalerInformer
	lister    v1Listers.VerticalPodAutoscalerLister
	metadata  *collectors.CollectorMetadata
	processor *processors.Processor
}

// NewVerticalPodAutoscalerCollector creates a new collector for the Kubernetes
// VerticalPodAutoscaler resource.
func NewVerticalPodAutoscalerCollector(tagger tagger.Component) *VerticalPodAutoscalerCollector {
	return &VerticalPodAutoscalerCollector{
		metadata: &collectors.CollectorMetadata{
			IsDefaultVersion:                     true,
			IsManifestProducer:                   true,
			IsMetadataProducer:                   true,
			IsStable:                             true,
			SupportsManifestBuffering:            true,
			SupportsTerminatedResourceCollection: true,
			Group:                                utilTypes.VpaGroup,
			Kind:                                 kubernetes.VerticalPodAutoscalerKind,
			Name:                                 utilTypes.VpaName,
			Version:                              utilTypes.VpaVersion,
			NodeType:                             orchestrator.K8sVerticalPodAutoscaler,
		},
		processor: processors.NewProcessor(k8sProcessors.NewVerticalPodAutoscalerHandlers(tagger)),
	}
}

// Informer returns the shared informer.
func (c *VerticalPodAutoscalerCollector) Informer() cache.SharedInformer {
	return c.informer.Informer()
}

// Init is used to initialize the collector.
func (c *VerticalPodAutoscalerCollector) Init(rcfg *collectors.CollectorRunConfig) {
	c.informer = collectors.NewTypedInformer(rcfg.OrchestratorInformerFactory.DynamicInformerFactory, c.metadata.GVR(), v1Listers.NewVerticalPodAutoscalerLister)
	c.lister = c.informer.Lister()
}

// Metadata is used to access information about the collector.
func (c *VerticalPodAutoscalerCollector) Metadata() *collectors.CollectorMetadata {
	return c.metadata
}

// Run triggers the vpa collection process.
func (c *VerticalPodAutoscalerCollector) Run(rcfg *collectors.CollectorRunConfig) (*collectors.CollectorRunResult, error) {
	list, err := c.lister.List(labels.Everything())
	if err != nil {
		return nil, collectors.NewListingError(err)
	}

	return c.Process(rcfg, list)
}

// Process is used to process the list of resources and return the result.
func (c *VerticalPodAutoscalerCollector) Process(rcfg *collectors.CollectorRunConfig, list interface{}) (*collectors.CollectorRunResult, error) {
	ctx := collectors.NewK8sProcessorContext(rcfg, c.metadata)

	processResult, listed, processed := c.processor.Process(ctx, list)

	if processed == -1 {
		return nil, collectors.ErrProcessingPanic
	}

	result := &collectors.CollectorRunResult{
		Result:             processResult,
		ResourcesListed:    listed,
		ResourcesProcessed: processed,
	}

	return result, nil
}
