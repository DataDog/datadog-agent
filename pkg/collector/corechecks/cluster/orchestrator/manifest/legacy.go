// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package manifest

// This file keeps the manifests of the dedicated pipeline equal to those of the existing pipeline, from the same typed
// objects, which the dynamic informers convert to. Remove it with the existing pipeline.

import (
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	vpav1 "k8s.io/autoscaler/vertical-pod-autoscaler/pkg/apis/autoscaling.k8s.io/v1"

	model "github.com/DataDog/agent-payload/v5/process"
	tagger "github.com/DataDog/datadog-agent/comp/core/tagger/def"
	taggertypes "github.com/DataDog/datadog-agent/comp/core/tagger/types"
	kubetypes "github.com/DataDog/datadog-agent/internal/third_party/kubernetes/pkg/kubelet/types"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/processors"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/processors/common"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/transformers"
	k8sTransformers "github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/transformers/k8s"
	"github.com/DataDog/datadog-agent/pkg/orchestrator"
	"github.com/DataDog/datadog-agent/pkg/redact"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// legacyType returns the node type of the manifests, which the payload still carries.
func legacyType(ctx *processors.K8sProcessorContext) int32 {
	return int32(ctx.GetNodeType())
}

// legacyEnvelope returns the payload envelope of a kind: custom resources, their definitions and the cluster keep
// their own.
func legacyEnvelope(ctx *processors.K8sProcessorContext) func(processors.ProcessorContext, []interface{}, int) model.MessageBody {
	switch ctx.GetNodeType() {
	case orchestrator.K8sCR:
		return func(ctx processors.ProcessorContext, manifests []interface{}, groupSize int) model.MessageBody {
			return common.ExtractCRManifests(ctx, manifests, groupSize)
		}
	case orchestrator.K8sCRD:
		return func(ctx processors.ProcessorContext, manifests []interface{}, groupSize int) model.MessageBody {
			return common.ExtractCRDManifests(ctx, manifests, groupSize)
		}
	case orchestrator.K8sCluster:
		return func(ctx processors.ProcessorContext, manifests []interface{}, groupSize int) model.MessageBody {
			m := common.ExtractModelManifests(ctx, manifests, groupSize)
			// The cluster payload has no group size or system information.
			m.GroupSize, m.SystemInfo = 0, nil
			return m
		}
	default:
		return func(ctx processors.ProcessorContext, manifests []interface{}, groupSize int) model.MessageBody {
			return common.ExtractModelManifests(ctx, manifests, groupSize)
		}
	}
}

// legacyPreparePod prepares a pod like the existing pod processing, whose version hashes the pod model with its tags,
// so the order of the steps matters.
func (b *Builder) legacyPreparePod(ctx *processors.K8sProcessorContext, pod *corev1.Pod, isSent sent) (prepared, bool) {
	pod = pod.DeepCopy()
	common.RedactMetadata(pod)
	m := k8sTransformers.ExtractPod(ctx, pod)

	// The UIDs of the static pods are not unique across nodes.
	if kubetypes.IsStaticPod(pod) {
		pod.UID = types.UID(k8sTransformers.GenerateUniqueK8sStaticPodHash(ctx.HostName, pod.Name, pod.Namespace, ctx.Cfg.KubeClusterName))
		m.Metadata.Uid = string(pod.UID)
	}
	taggerTags, err := b.pods.GetTags(pod, taggertypes.HighCardinality)
	if err != nil {
		log.Debugf("Could not retrieve tags for pod: %s", err)
		return prepared{}, false
	}
	m.Tags = k8sTransformers.AppendPodTags(m.Tags, pod, m.Status, taggerTags)
	if err := k8sTransformers.FillK8sPodResourceVersion(m); err != nil {
		log.Warnc("Failed to compute pod resource version: "+err.Error(), orchestrator.ExtraLogContext...)
		return prepared{}, false
	}
	if isSent(pod.UID, m.Metadata.ResourceVersion) {
		return prepared{}, false
	}

	common.SetTypeMeta(ctx, pod)
	if ctx.Cfg.IsScrubbingEnabled {
		redact.ScrubPod(pod, ctx.Cfg.Scrubber)
	}
	return prepared{
		content:         pod,
		uid:             pod.UID,
		resourceVersion: m.Metadata.ResourceVersion,
		tags:            m.Tags,
		nodeName:        pod.Spec.NodeName,
	}, true
}

// legacyTags returns the tags of the manifest of an object: the content tags, then the tagger tags of its entity and
// of the workload that it autoscales. Unstructured objects only get the autoscaler tags.
func legacyTags(t tagger.Component, ctx processors.ProcessorContext, r object) []string {
	switch r.(type) {
	case *unstructured.Unstructured:
		return processors.GetAutoscalerTags(t, r)
	// The custom resource definitions, the metadata-only ConfigMaps and Secrets, and the Helm release ConfigMaps have no
	// tags.
	case *apiextensionsv1.CustomResourceDefinition, *metav1.PartialObjectMetadata, *corev1.ConfigMap:
		return nil
	default:
		return processors.AppendObjectTags(t, ctx, r, contentTags(r))
	}
}

// contentTags returns the tags that the content of an object gives, which the existing pipeline also puts on its
// model: the condition, status, phase and role tags of some kinds, and the unified service tags and team tag.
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

// legacyDropFields removes the field-manager history of the ConfigMaps, the Secrets and the Helm release ConfigMaps,
// the only manifests that leave it out.
func legacyDropFields(r object) {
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

// nodeName returns the node name of the manifest of an object: a node reports itself.
func nodeName(r object) string {
	if node, ok := r.(*corev1.Node); ok {
		return node.Name
	}
	return ""
}
