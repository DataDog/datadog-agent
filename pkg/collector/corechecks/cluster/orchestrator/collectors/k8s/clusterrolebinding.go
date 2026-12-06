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
	rbacv1Informers "k8s.io/client-go/informers/rbac/v1"
	rbacv1Listers "k8s.io/client-go/listers/rbac/v1"
	"k8s.io/client-go/tools/cache"
)

// NewClusterRoleBindingCollectorVersions builds the group of collector versions.
func NewClusterRoleBindingCollectorVersions(tagger tagger.Component) collectors.CollectorVersions {
	return collectors.NewCollectorVersions(
		NewClusterRoleBindingCollector(tagger),
	)
}

// ClusterRoleBindingCollector is a collector for Kubernetes ClusterRoleBindings.
type ClusterRoleBindingCollector struct {
	informer  rbacv1Informers.ClusterRoleBindingInformer
	lister    rbacv1Listers.ClusterRoleBindingLister
	metadata  *collectors.CollectorMetadata
	processor *processors.Processor
}

// NewClusterRoleBindingCollector creates a new collector for the Kubernetes
// ClusterRoleBinding resource.
func NewClusterRoleBindingCollector(tagger tagger.Component) *ClusterRoleBindingCollector {
	return &ClusterRoleBindingCollector{
		metadata: &collectors.CollectorMetadata{
			IsDefaultVersion:                     true,
			IsStable:                             true,
			IsMetadataProducer:                   true,
			IsManifestProducer:                   true,
			SupportsManifestBuffering:            true,
			Name:                                 utilTypes.ClusterRoleBindingName,
			Kind:                                 kubernetes.ClusterRoleBindingKind,
			NodeType:                             orchestrator.K8sClusterRoleBinding,
			Group:                                utilTypes.ClusterRoleBindingGroup,
			Version:                              utilTypes.ClusterRoleBindingVersion,
			SupportsTerminatedResourceCollection: true,
		},
		processor: processors.NewProcessor(k8sProcessors.NewClusterRoleBindingHandlers(tagger)),
	}
}

// Informer returns the shared informer.
func (c *ClusterRoleBindingCollector) Informer() cache.SharedInformer {
	return c.informer.Informer()
}

// Init is used to initialize the collector.
func (c *ClusterRoleBindingCollector) Init(rcfg *collectors.CollectorRunConfig) {
	c.informer = collectors.NewTypedInformer(rcfg.OrchestratorInformerFactory.DynamicInformerFactory, c.metadata.GVR(), rbacv1Listers.NewClusterRoleBindingLister)
	c.lister = c.informer.Lister()
}

// Metadata is used to access information about the collector.
func (c *ClusterRoleBindingCollector) Metadata() *collectors.CollectorMetadata {
	return c.metadata
}

// Run triggers the collection process.
func (c *ClusterRoleBindingCollector) Run(rcfg *collectors.CollectorRunConfig) (*collectors.CollectorRunResult, error) {
	list, err := c.lister.List(labels.Everything())
	if err != nil {
		return nil, collectors.NewListingError(err)
	}

	return c.Process(rcfg, list)
}

// Process is used to process the list of resources and return the result.
func (c *ClusterRoleBindingCollector) Process(rcfg *collectors.CollectorRunConfig, list interface{}) (*collectors.CollectorRunResult, error) {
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
