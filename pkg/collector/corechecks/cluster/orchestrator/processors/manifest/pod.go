// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package manifest

import (
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/DataDog/datadog-agent/comp/core/config"
	tagger "github.com/DataDog/datadog-agent/comp/core/tagger/def"
	taggertypes "github.com/DataDog/datadog-agent/comp/core/tagger/types"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	kubetypes "github.com/DataDog/datadog-agent/internal/third_party/kubernetes/pkg/kubelet/types"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/processors"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/processors/common"
	podtagprovider "github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/processors/k8s/pod_tag_provider"
	k8sTransformers "github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/transformers/k8s"
	"github.com/DataDog/datadog-agent/pkg/orchestrator"
	"github.com/DataDog/datadog-agent/pkg/redact"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// NewPodHandlers creates the manifest handlers of the pods.
func NewPodHandlers(cfg config.Component, store workloadmeta.Component, tagger tagger.Component) Handlers {
	return &podHandlers{tagProvider: podtagprovider.NewPodTagProvider(cfg, store, tagger)}
}

// podHandlers prepare the manifests of the pods, whose version, UID and tags come from their model.
type podHandlers struct {
	genericHandlers
	tagProvider podtagprovider.PodTagProvider
}

// PrepareManifest keeps the order of the existing pod processing, because the version hashes the model with its tags.
func (h *podHandlers) PrepareManifest(ctx processors.ProcessorContext, resource interface{}, sent Sent) (Prepared, bool) {
	pctx := ctx.(*processors.K8sProcessorContext)
	pod := resource.(*corev1.Pod).DeepCopy()
	common.RedactMetadata(pod)
	m := k8sTransformers.ExtractPod(ctx, pod)

	// The UIDs of the static pods are not unique across nodes.
	if kubetypes.IsStaticPod(pod) {
		pod.UID = types.UID(k8sTransformers.GenerateUniqueK8sStaticPodHash(pctx.HostName, pod.Name, pod.Namespace, pctx.Cfg.KubeClusterName))
		m.Metadata.Uid = string(pod.UID)
	}
	taggerTags, err := h.tagProvider.GetTags(pod, taggertypes.HighCardinality)
	if err != nil {
		log.Debugf("Could not retrieve tags for pod: %s", err)
		return Prepared{}, true
	}
	m.Tags = k8sTransformers.AppendPodTags(m.Tags, pod, m.Status, taggerTags)
	if err := k8sTransformers.FillK8sPodResourceVersion(m); err != nil {
		log.Warnc("Failed to compute pod resource version: "+err.Error(), orchestrator.ExtraLogContext...)
		return Prepared{}, true
	}
	if sent(pod.UID, m.Metadata.ResourceVersion) {
		return Prepared{}, true
	}

	common.SetTypeMeta(ctx, pod)
	if pctx.Cfg.IsScrubbingEnabled {
		redact.ScrubPod(pod, pctx.Cfg.Scrubber)
	}
	return Prepared{
		Resource:        pod,
		UID:             pod.UID,
		ResourceVersion: m.Metadata.ResourceVersion,
		Tags:            m.Tags,
		NodeName:        pod.Spec.NodeName,
	}, false
}
