// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package collectors

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"k8s.io/apiextensions-apiserver/pkg/client/informers/externalversions"
	"k8s.io/apimachinery/pkg/runtime/schema"
	vpai "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/client/informers/externalversions"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/metadata"
	"k8s.io/client-go/metadata/metadatainformer"
	"k8s.io/client-go/tools/cache"
)

// OrchestratorInformerFactory contains all informer factories used by the orchestration check
type OrchestratorInformerFactory struct {
	InformerFactory               informers.SharedInformerFactory
	UnassignedPodInformerFactory  informers.SharedInformerFactory
	DynamicInformerFactory        dynamicinformer.DynamicSharedInformerFactory
	ClusterDynamicInformerFactory dynamicinformer.DynamicSharedInformerFactory
	CRDInformerFactory            externalversions.SharedInformerFactory
	VPAInformerFactory            vpai.SharedInformerFactory
	// HelmReleaseConfigMapInformerFactory only watches the ConfigMaps Helm uses to store releases.
	HelmReleaseConfigMapInformerFactory informers.SharedInformerFactory
	// ConfigMapMetadataInformerFactory watches ConfigMap metadata. It excludes Helm releases when they are collected
	// separately.
	ConfigMapMetadataInformerFactory metadatainformer.SharedInformerFactory
	// SecretMetadataInformerFactory watches Secret metadata.
	SecretMetadataInformerFactory metadatainformer.SharedInformerFactory
	// Shared, when set, replaces the other factories: the existing pipeline and the dedicated manifest pipeline then
	// share its informers. Remove the other factories with the existing pipeline.
	Shared *SharedInformers
}

// InformerClients are the API clients of the dynamic and metadata informers, which have no request timeout.
type InformerClients struct {
	Dynamic  dynamic.Interface
	Metadata metadata.Interface
}

// SharedInformerKey identifies the objects that an informer watches.
type SharedInformerKey struct {
	GVR           schema.GroupVersionResource
	Namespace     string
	LabelSelector string
	FieldSelector string
	MetadataOnly  bool
}

// SharedInformers creates the informer of each key once, so that every collector of the same objects lists it.
type SharedInformers struct {
	Clients InformerClients
	// Namespace limits the namespaced resources to a namespace, when set.
	Namespace string
	Resync    time.Duration

	mu        sync.Mutex
	informers map[SharedInformerKey]cache.SharedIndexInformer
}

// NewSharedInformers returns an empty set of shared informers.
func NewSharedInformers(clients InformerClients, namespace string, resync time.Duration) *SharedInformers {
	return &SharedInformers{Clients: clients, Namespace: namespace, Resync: resync}
}

// Informer returns the informer of a key, which newInformer creates on first use. Both pipelines run the informer, and
// only the first run starts it.
func (s *SharedInformers) Informer(key SharedInformerKey, newInformer func() cache.SharedIndexInformer) cache.SharedIndexInformer {
	s.mu.Lock()
	defer s.mu.Unlock()
	informer, found := s.informers[key]
	if !found {
		informer = &runOnceInformer{SharedIndexInformer: newInformer()}
		if s.informers == nil {
			s.informers = map[SharedInformerKey]cache.SharedIndexInformer{}
		}
		s.informers[key] = informer
	}
	return informer
}

// runOnceInformer ignores the runs after the first one, which client-go would log a warning for.
type runOnceInformer struct {
	cache.SharedIndexInformer
	started atomic.Bool
}

// Run starts the informer on its first call and returns at once on the next ones.
func (i *runOnceInformer) Run(stopCh <-chan struct{}) {
	if i.started.CompareAndSwap(false, true) {
		i.SharedIndexInformer.Run(stopCh)
	}
}

// RunWithContext starts the informer on its first call and returns at once on the next ones.
func (i *runOnceInformer) RunWithContext(ctx context.Context) {
	if i.started.CompareAndSwap(false, true) {
		i.SharedIndexInformer.RunWithContext(ctx)
	}
}
