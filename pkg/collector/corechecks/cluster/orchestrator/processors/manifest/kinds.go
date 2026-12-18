// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package manifest

import (
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	vpav1 "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/apis/autoscaling.k8s.io/v1"

	"github.com/DataDog/datadog-agent/comp/core/config"
	tagger "github.com/DataDog/datadog-agent/comp/core/tagger/def"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/processors"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/processors/common"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/transformers"
	k8sTransformers "github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/transformers/k8s"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes"
)

// HandlersFor returns the manifest handlers of a kind: the generic handlers with the payload envelope of the kind, or
// the handlers of the pods, whose version comes from their model.
func HandlersFor(kind schema.GroupKind, isCustomResource bool, cfg config.Component, store workloadmeta.Component, tagger tagger.Component) Handlers {
	switch {
	case isCustomResource:
		return NewCustomResourceHandlers(tagger)
	case kind == schema.GroupKind{Group: corev1.GroupName, Kind: kubernetes.PodKind}:
		return NewPodHandlers(cfg, store, tagger)
	case kind == schema.GroupKind{Group: apiextensionsv1.GroupName, Kind: kubernetes.CustomResourceDefinitionKind}:
		return NewCustomResourceDefinitionHandlers(tagger)
	default:
		return NewHandlers(tagger)
	}
}

// manifestTags returns the tags of the manifest of a resource: the content tags, then the tagger tags of its entity and
// of the workload that it autoscales. Unstructured objects only get the autoscaler tags, like in the existing pipeline.
func manifestTags(t tagger.Component, ctx processors.ProcessorContext, r object) []string {
	switch r.(type) {
	case *unstructured.Unstructured:
		return processors.GetAutoscalerTags(t, r)
	// The custom resource definitions, the metadata-only ConfigMaps and Secrets, and the Helm release ConfigMaps have no
	// tags in the existing pipeline.
	case *apiextensionsv1.CustomResourceDefinition, *metav1.PartialObjectMetadata, *corev1.ConfigMap:
		return nil
	default:
		return processors.AppendObjectTags(t, ctx, r, contentTags(r))
	}
}

// contentTags returns the tags that the content of a resource gives, which the existing pipeline also puts on its
// model: the condition, status, phase and role tags of some kinds, and the unified service tags and team tag. The
// manifests can drop the kind-specific tags once their consumers compute them.
func contentTags(r object) []string {
	switch r := r.(type) {
	case *appsv1.DaemonSet:
		return k8sTransformers.DaemonSetTags(r)
	case *appsv1.Deployment:
		return k8sTransformers.DeploymentTags(r)
	case *appsv1.ReplicaSet:
		return k8sTransformers.ReplicaSetTags(r)
	case *appsv1.StatefulSet:
		return k8sTransformers.StatefulSetTags(r)
	case *autoscalingv2.HorizontalPodAutoscaler:
		return k8sTransformers.HorizontalPodAutoscalerTags(r)
	case *batchv1.Job:
		return k8sTransformers.JobTags(r)
	case *corev1.LimitRange:
		return k8sTransformers.LimitRangeTags(r)
	case *corev1.Namespace:
		return k8sTransformers.NamespaceTags(r)
	case *corev1.Node:
		return k8sTransformers.NodeTags(r)
	case *corev1.PersistentVolume:
		return k8sTransformers.PersistentVolumeTags(r)
	case *storagev1.StorageClass:
		return k8sTransformers.StorageClassTags(r)
	case *vpav1.VerticalPodAutoscaler:
		return k8sTransformers.VerticalPodAutoscalerTags(r)
	default:
		return transformers.RetrieveResourceTags(r.GetLabels(), r.GetAnnotations())
	}
}

// dropFields removes the fields that some manifests always leave out: the field-manager history of the ConfigMaps, the
// Secrets and the Helm release ConfigMaps.
func dropFields(r object) {
	switch r.(type) {
	case *metav1.PartialObjectMetadata, *corev1.ConfigMap:
		r.SetManagedFields(nil)
	}
}

// setTypeMeta sets the kind and the API version of the collector, which typed informers do not set. Unstructured
// objects keep the ones from the API server.
func setTypeMeta(ctx processors.ProcessorContext, r object) {
	if _, ok := r.(*unstructured.Unstructured); !ok {
		common.SetTypeMeta(ctx, r)
	}
}

// nodeName returns the node name of the manifest of a resource: a node reports itself.
func nodeName(r object) string {
	if node, ok := r.(*corev1.Node); ok {
		return node.Name
	}
	return ""
}
