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

	"k8s.io/apimachinery/pkg/labels"
	corev1Informers "k8s.io/client-go/informers/core/v1"
	corev1Listers "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
)

// NewLimitRangeCollectorVersions builds the group of collector versions.
func NewLimitRangeCollectorVersions(tagger tagger.Component) collectors.CollectorVersions {
	return collectors.NewCollectorVersions(
		NewLimitRangeCollector(tagger),
	)
}

// LimitRangeCollector is a collector for Kubernetes LimitRanges.
type LimitRangeCollector struct {
	informer  corev1Informers.LimitRangeInformer
	lister    corev1Listers.LimitRangeLister
	metadata  *collectors.CollectorMetadata
	processor *processors.Processor
}

// NewLimitRangeCollector creates a new collector for the Kubernetes
// LimitRange resource.
func NewLimitRangeCollector(tagger tagger.Component) *LimitRangeCollector {
	return &LimitRangeCollector{
		metadata: &collectors.CollectorMetadata{
			IsDefaultVersion:                     true,
			IsStable:                             true,
			IsMetadataProducer:                   true,
			IsManifestProducer:                   true,
			SupportsManifestBuffering:            true,
			Name:                                 utilTypes.LimitRangeName,
			Kind:                                 kubernetes.LimitRangeKind,
			NodeType:                             orchestrator.K8sLimitRange,
			Group:                                utilTypes.LimitRangeGroup,
			Version:                              utilTypes.LimitRangeVersion,
			SupportsTerminatedResourceCollection: true,
		},
		processor: processors.NewProcessor(k8sProcessors.NewLimitRangeHandlers(tagger)),
	}
}

// Informer returns the shared informer.
func (c *LimitRangeCollector) Informer() cache.SharedInformer {
	return c.informer.Informer()
}

// Init is used to initialize the collector.
func (c *LimitRangeCollector) Init(rcfg *collectors.CollectorRunConfig) {
	c.informer = collectors.NewTypedInformer(rcfg.OrchestratorInformerFactory.DynamicInformerFactory, c.metadata.GVR(), corev1Listers.NewLimitRangeLister)
	c.lister = c.informer.Lister()
}

// Metadata is used to access information about the collector.
func (c *LimitRangeCollector) Metadata() *collectors.CollectorMetadata {
	return c.metadata
}

// Run triggers the collection process.
func (c *LimitRangeCollector) Run(rcfg *collectors.CollectorRunConfig) (*collectors.CollectorRunResult, error) {
	list, err := c.lister.List(labels.Everything())
	if err != nil {
		return nil, collectors.NewListingError(err)
	}

	return c.Process(rcfg, list)
}

// Process is used to process the list of resources and return the result.
func (c *LimitRangeCollector) Process(rcfg *collectors.CollectorRunConfig, list interface{}) (*collectors.CollectorRunResult, error) {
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
