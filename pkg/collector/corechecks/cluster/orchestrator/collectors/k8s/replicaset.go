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
	appsv1Informers "k8s.io/client-go/informers/apps/v1"
	appsv1Listers "k8s.io/client-go/listers/apps/v1"
	"k8s.io/client-go/tools/cache"
)

// NewReplicaSetCollectorVersions builds the group of collector versions.
func NewReplicaSetCollectorVersions(tagger tagger.Component) collectors.CollectorVersions {
	return collectors.NewCollectorVersions(
		NewReplicaSetCollector(tagger),
	)
}

// ReplicaSetCollector is a collector for Kubernetes ReplicaSets.
type ReplicaSetCollector struct {
	informer  appsv1Informers.ReplicaSetInformer
	lister    appsv1Listers.ReplicaSetLister
	metadata  *collectors.CollectorMetadata
	processor *processors.Processor
}

// NewReplicaSetCollector creates a new collector for the Kubernetes ReplicaSet
// resource.
func NewReplicaSetCollector(tagger tagger.Component) *ReplicaSetCollector {
	return &ReplicaSetCollector{
		metadata: &collectors.CollectorMetadata{
			IsDefaultVersion:                     true,
			IsStable:                             true,
			IsMetadataProducer:                   true,
			IsManifestProducer:                   true,
			SupportsManifestBuffering:            true,
			Name:                                 utilTypes.ReplicaSetName,
			Kind:                                 kubernetes.ReplicaSetKind,
			NodeType:                             orchestrator.K8sReplicaSet,
			Group:                                utilTypes.ReplicaSetGroup,
			Version:                              utilTypes.ReplicaSetVersion,
			SupportsTerminatedResourceCollection: true,
		},
		processor: processors.NewProcessor(k8sProcessors.NewReplicaSetHandlers(tagger)),
	}
}

// Informer returns the shared informer.
func (c *ReplicaSetCollector) Informer() cache.SharedInformer {
	return c.informer.Informer()
}

// Init is used to initialize the collector.
func (c *ReplicaSetCollector) Init(rcfg *collectors.CollectorRunConfig) {
	c.informer = collectors.NewTypedInformer(rcfg.OrchestratorInformerFactory.DynamicInformerFactory, c.metadata.GVR(), appsv1Listers.NewReplicaSetLister)
	c.lister = c.informer.Lister()
}

// Metadata is used to access information about the collector.
func (c *ReplicaSetCollector) Metadata() *collectors.CollectorMetadata {
	return c.metadata
}

// Run triggers the collection process.
func (c *ReplicaSetCollector) Run(rcfg *collectors.CollectorRunConfig) (*collectors.CollectorRunResult, error) {
	list, err := c.lister.List(labels.Everything())
	if err != nil {
		return nil, collectors.NewListingError(err)
	}

	return c.Process(rcfg, list)
}

// Process is used to process the list of resources and return the result.
func (c *ReplicaSetCollector) Process(rcfg *collectors.CollectorRunConfig, list interface{}) (*collectors.CollectorRunResult, error) {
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
