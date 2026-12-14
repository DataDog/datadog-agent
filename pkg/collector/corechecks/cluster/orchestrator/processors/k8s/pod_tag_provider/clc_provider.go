// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package podtagprovider

import (
	"github.com/DataDog/datadog-agent/comp/core/config"
	"github.com/DataDog/datadog-agent/comp/core/tagger/collectors"
	taggercommon "github.com/DataDog/datadog-agent/comp/core/tagger/common"
	tagger "github.com/DataDog/datadog-agent/comp/core/tagger/def"
	taggertypes "github.com/DataDog/datadog-agent/comp/core/tagger/types"
	taggerutils "github.com/DataDog/datadog-agent/comp/core/tagger/utils"
	kubernetesresourceparsers "github.com/DataDog/datadog-agent/comp/core/workloadmeta/collectors/util/kubernetes_resource_parsers"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"

	corev1 "k8s.io/api/core/v1"
)

// clcTagProvider combines locally extracted pod tags with remote autoscaler tags.
type clcTagProvider struct {
	parser    kubernetesresourceparsers.ObjectParser
	extractor collectors.PodTagExtractor
	tagger    tagger.Component
}

func newCLCTagProvider(cfg config.Component, store workloadmeta.Component, t tagger.Component) PodTagProvider {
	parser, _ := kubernetesresourceparsers.NewPodParser(cfg.GetStringSlice("cluster_agent.kubernetes_resources_collection.pod_annotations_exclude"))
	extractor := *collectors.NewPodTagExtractor(cfg, store)

	return &clcTagProvider{
		parser:    parser,
		extractor: extractor,
		tagger:    t,
	}
}

// GetTags implements PodTagsProvider#GetTags
func (p *clcTagProvider) GetTags(pod *corev1.Pod, cardinality taggertypes.TagCardinality) ([]string, error) {
	parsedEntity := p.parser.Parse(pod)
	podEntity, _ := parsedEntity.(*workloadmeta.KubernetesPod)
	taggerTags := p.extractor.Extract(podEntity, cardinality)
	// The local extractor derives tags from the Pod but does not track autoscalers.
	// Look up the Pod's parent workload in the remote tagger to add kube_autoscaler_kind.
	if target, ok := podEntity.AutoscalerTarget(); ok && p.tagger != nil {
		id := taggercommon.BuildAutoscaledWorkloadEntityID(target)
		autoscalerTags, _ := p.tagger.Tag(id, cardinality)
		taggerTags = taggerutils.AppendUniqueTags(taggerTags, autoscalerTags...)
	}
	return taggerTags, nil
}
