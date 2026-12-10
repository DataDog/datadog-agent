// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package collectors

import (
	"sync"

	"github.com/benbjohnson/clock"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apiextensions-apiserver/pkg/client/informers/externalversions"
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

	// Informer returns the shared informer for that resource.
	Informer() cache.SharedInformer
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
	// PodDeletions sends the events of the pod deletion watch to the terminated pod collector of each pipeline.
	PodDeletions PodDeletionHandlers

	// runningInformers makes sure that an informer shared by both pipelines runs once. It is keyed by the informer
	// store, because typed informer factories return a new wrapper around the same informer on each call.
	runningMu        sync.Mutex
	runningInformers map[cache.Store]struct{}
}

// RunInformer runs an informer until stopCh is closed, unless it already runs.
func (f *OrchestratorInformerFactory) RunInformer(informer cache.SharedInformer, stopCh chan struct{}) {
	f.runningMu.Lock()
	defer f.runningMu.Unlock()
	store := informer.GetStore()
	if _, found := f.runningInformers[store]; found {
		return
	}
	if f.runningInformers == nil {
		f.runningInformers = map[cache.Store]struct{}{}
	}
	f.runningInformers[store] = struct{}{}
	go informer.Run(stopCh)
}

// PodDeletionHandlers sends the pods of one deletion watch to several handlers.
type PodDeletionHandlers struct {
	mu       sync.Mutex
	handlers []func(*v1.Pod)
}

// Add registers a handler. It returns true for the first handler, whose caller starts the watch.
func (h *PodDeletionHandlers) Add(handler func(*v1.Pod)) (first bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.handlers = append(h.handlers, handler)
	return len(h.handlers) == 1
}

// Notify sends a deleted pod to every handler.
func (h *PodDeletionHandlers) Notify(pod *v1.Pod) {
	h.mu.Lock()
	handlers := h.handlers
	h.mu.Unlock()
	for _, handler := range handlers {
		handler(pod)
	}
}

// NewK8sProcessorContext creates a new processor context for k8s resources.
func NewK8sProcessorContext(rcfg *CollectorRunConfig, metadata *CollectorMetadata) *processors.K8sProcessorContext {
	return &processors.K8sProcessorContext{
		BaseProcessorContext: processors.BaseProcessorContext{
			Cfg:                 rcfg.Config,
			MsgGroupID:          rcfg.MsgGroupRef.Inc(),
			NodeType:            metadata.NodeType,
			ManifestProducer:    rcfg.SendsManifests(),
			ManifestPipeline:    rcfg.Pipeline == ManifestPipeline,
			ClusterID:           rcfg.ClusterID,
			Kind:                metadata.Kind,
			APIVersion:          metadata.GroupVersion(),
			CollectorGroup:      metadata.Group,
			CollectorName:       metadata.Name,
			CollectorTags:       metadata.CollectorTags(),
			TerminatedResources: rcfg.TerminatedResources,
			AgentVersion:        rcfg.AgentVersion,
			Clock:               clock.New(),
		},
		APIClient: rcfg.APIClient,
		HostName:  rcfg.HostName,
	}
}
