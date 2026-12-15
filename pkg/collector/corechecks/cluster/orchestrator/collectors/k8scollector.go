// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package collectors

import (
	"github.com/benbjohnson/clock"
	"k8s.io/apiextensions-apiserver/pkg/client/informers/externalversions"
	"k8s.io/apimachinery/pkg/runtime/schema"
	vpai "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/client/informers/externalversions"
	"k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/metadata/metadatainformer"
	"k8s.io/client-go/tools/cache"

	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/processors"
)

// K8sCollector is an interface that represents the collection process for a k8s resource type.
type K8sCollector interface {
	Collector

	// Source returns what reports the events of the resources: their informer, which also stores them, or the event
	// source of resources that are not stored. It is nil before Init, and after Init fails.
	Source() EventSource
	// GVR returns the API resource that the collector watches, which discovery checks.
	GVR() schema.GroupVersionResource
}

// EventSource reports the events of resources, and stores them when it is an informer. The collector bundle adds the
// handlers of each collector to its source and runs it.
type EventSource interface {
	AddEventHandler(handler cache.ResourceEventHandler) (cache.ResourceEventHandlerRegistration, error)
	Run(stopCh <-chan struct{})
	// GetStore returns the store of the resources, or nil for a source that does not store them.
	GetStore() cache.Store
}

// CollectorVersions represents the list of collector implementations that are
// supported, each one being tied to a specific kubernetes group and version.
type CollectorVersions struct {
	Collectors []K8sCollector
}

// NewCollectorVersions is used to build the collector version list.
func NewCollectorVersions(versions ...K8sCollector) CollectorVersions {
	return CollectorVersions{
		versions,
	}
}

// CollectorForVersion retrieves the collector implementing a given group/version. If
// no collector is known for that group/version, returns (nil, false).
func (cv *CollectorVersions) CollectorForVersion(groupVersion string) (K8sCollector, bool) {
	for _, collector := range cv.Collectors {
		if collector.Metadata().GroupVersion() == groupVersion {
			return collector, true
		}
	}
	return nil, false
}

// OrchestratorInformerFactory contains all informer factories used by the orchestration check
type OrchestratorInformerFactory struct {
	InformerFactory              informers.SharedInformerFactory
	UnassignedPodInformerFactory informers.SharedInformerFactory
	DynamicInformerFactory       dynamicinformer.DynamicSharedInformerFactory
	CRDInformerFactory           externalversions.SharedInformerFactory
	VPAInformerFactory           vpai.SharedInformerFactory
	// HelmReleaseConfigMapInformerFactory only watches the ConfigMaps Helm uses to store releases.
	HelmReleaseConfigMapInformerFactory informers.SharedInformerFactory
	// ConfigMapMetadataInformerFactory watches ConfigMap metadata. It excludes Helm releases when they are collected
	// separately.
	ConfigMapMetadataInformerFactory metadatainformer.SharedInformerFactory
	// SecretMetadataInformerFactory watches Secret metadata.
	SecretMetadataInformerFactory metadatainformer.SharedInformerFactory
}

// NewK8sProcessorContext creates a new processor context for k8s resources.
func NewK8sProcessorContext(rcfg *CollectorRunConfig, metadata *CollectorMetadata) *processors.K8sProcessorContext {
	return &processors.K8sProcessorContext{
		BaseProcessorContext: processors.BaseProcessorContext{
			Cfg:                 rcfg.Config,
			MsgGroupID:          rcfg.MsgGroupRef.Inc(),
			NodeType:            metadata.NodeType,
			ManifestProducer:    true,
			ClusterID:           rcfg.ClusterID,
			Kind:                metadata.Kind,
			APIVersion:          metadata.GroupVersion(),
			CollectorGroup:      metadata.Group,
			CollectorName:       metadata.Name,
			CollectorTags:       metadata.CollectorTags(),
			TerminatedResources: rcfg.TerminatedResources,
			AgentVersion:        rcfg.AgentVersion,
			Clock:               clock.New(),
			MaxMessageBytes:     metadata.MaxMessageBytes,
		},
		APIClient: rcfg.APIClient,
		Tagger:    rcfg.Tagger,
		HostName:  rcfg.HostName,
	}
}
