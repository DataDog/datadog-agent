// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package collectors

import (
	"k8s.io/apiextensions-apiserver/pkg/client/informers/externalversions"
	vpai "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/client/informers/externalversions"
	"k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/metadata/metadatainformer"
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
	// Shared, when set, serves the resources that other checks of the process also watch.
	Shared *SharedInformers
}
