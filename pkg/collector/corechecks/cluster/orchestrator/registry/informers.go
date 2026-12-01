// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package registry

import (
	"fmt"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/cache"

	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/collectors"
	"github.com/DataDog/datadog-agent/pkg/redact"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

const (
	// HelmReleaseLabelSelector selects the ConfigMaps Helm uses to store releases.
	HelmReleaseLabelSelector = "owner=helm"
	// NonHelmReleaseLabelSelector excludes the ConfigMaps Helm uses to store releases.
	NonHelmReleaseLabelSelector = "owner!=helm"
)

// TypedInformer returns the informer of a resource from the typed informer factory. It is the default informer.
func TypedInformer(f *collectors.OrchestratorInformerFactory, gvr schema.GroupVersionResource) (cache.SharedIndexInformer, error) {
	informer, err := f.InformerFactory.ForResource(gvr)
	if err != nil {
		return nil, err
	}
	return informer.Informer(), nil
}

// DynamicInformer returns the informer of a resource from the dynamic informer factory, which stores unstructured
// objects.
func DynamicInformer(f *collectors.OrchestratorInformerFactory, gvr schema.GroupVersionResource) (cache.SharedIndexInformer, error) {
	return f.DynamicInformerFactory.ForResource(gvr).Informer(), nil
}

func crdInformer(f *collectors.OrchestratorInformerFactory, gvr schema.GroupVersionResource) (cache.SharedIndexInformer, error) {
	informer, err := f.CRDInformerFactory.ForResource(gvr)
	if err != nil {
		return nil, err
	}
	return informer.Informer(), nil
}

func vpaInformer(f *collectors.OrchestratorInformerFactory, gvr schema.GroupVersionResource) (cache.SharedIndexInformer, error) {
	informer, err := f.VPAInformerFactory.ForResource(gvr)
	if err != nil {
		return nil, err
	}
	return informer.Informer(), nil
}

// unassignedPodInformer watches the pods that are not scheduled yet.
func unassignedPodInformer(f *collectors.OrchestratorInformerFactory, gvr schema.GroupVersionResource) (cache.SharedIndexInformer, error) {
	informer, err := f.UnassignedPodInformerFactory.ForResource(gvr)
	if err != nil {
		return nil, err
	}
	return informer.Informer(), nil
}

// helmReleaseConfigMapInformer watches ConfigMaps, whatever the collector name of the entry.
func helmReleaseConfigMapInformer(f *collectors.OrchestratorInformerFactory, _ schema.GroupVersionResource) (cache.SharedIndexInformer, error) {
	informer, err := f.HelmReleaseConfigMapInformerFactory.ForResource(corev1.SchemeGroupVersion.WithResource("configmaps"))
	if err != nil {
		return nil, err
	}
	return withTransform(informer.Informer(), trimHelmReleaseConfigMap, false)
}

func configMapMetadataInformer(f *collectors.OrchestratorInformerFactory, gvr schema.GroupVersionResource) (cache.SharedIndexInformer, error) {
	return withTransform(f.ConfigMapMetadataInformerFactory.ForResource(gvr).Informer(), trimConfigMapMetadata, false)
}

// secretMetadataInformer fails when it cannot trim objects, so that the collector never sends sensitive metadata.
func secretMetadataInformer(f *collectors.OrchestratorInformerFactory, gvr schema.GroupVersionResource) (cache.SharedIndexInformer, error) {
	return withTransform(f.SecretMetadataInformerFactory.ForResource(gvr).Informer(), trimSecretMetadata, true)
}

// withTransform trims objects before the informer stores them. A transform can only be set before the informer starts,
// so a shared informer may already have one.
func withTransform(informer cache.SharedIndexInformer, transform cache.TransformFunc, required bool) (cache.SharedIndexInformer, error) {
	if err := informer.SetTransform(transform); err != nil {
		if required {
			return nil, fmt.Errorf("unable to set the transform, the collection is disabled: %w", err)
		}
		log.Debugf("Unable to set the informer transform: %v", err)
	}
	return informer, nil
}

// trimConfigMapMetadata removes managed fields and sensitive annotations and labels before they are stored.
func trimConfigMapMetadata(obj interface{}) (interface{}, error) {
	if m, ok := obj.(*metav1.PartialObjectMetadata); ok {
		m.ManagedFields = nil
		redact.RemoveSensitiveAnnotationsAndLabels(m.Annotations, m.Labels)
	}
	return obj, nil
}

// trimHelmReleaseConfigMap removes managed fields and sensitive annotations and labels before they are stored.
func trimHelmReleaseConfigMap(obj interface{}) (interface{}, error) {
	if cm, ok := obj.(*corev1.ConfigMap); ok {
		cm.ManagedFields = nil
		redact.RemoveSensitiveAnnotationsAndLabels(cm.Annotations, cm.Labels)
	}
	return obj, nil
}

// trimSecretMetadata removes managed fields and sensitive annotations and labels before they are stored.
func trimSecretMetadata(obj interface{}) (interface{}, error) {
	if m, ok := obj.(*metav1.PartialObjectMetadata); ok {
		m.ManagedFields = nil
		for _, key := range redact.GetSensitiveAnnotationsAndLabels() {
			delete(m.Annotations, key)
			delete(m.Labels, key)
		}
	}
	return obj, nil
}
