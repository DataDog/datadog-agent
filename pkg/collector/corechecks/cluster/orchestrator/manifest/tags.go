// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package manifest

import (
	"sync"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/DataDog/datadog-agent/comp/core/config"
	"github.com/DataDog/datadog-agent/comp/core/tagger/collectors"
	taggercommon "github.com/DataDog/datadog-agent/comp/core/tagger/common"
	tagger "github.com/DataDog/datadog-agent/comp/core/tagger/def"
	taggertypes "github.com/DataDog/datadog-agent/comp/core/tagger/types"
	taggerutils "github.com/DataDog/datadog-agent/comp/core/tagger/utils"
	wmutil "github.com/DataDog/datadog-agent/comp/core/workloadmeta/collectors/util"
	kubernetesresourceparsers "github.com/DataDog/datadog-agent/comp/core/workloadmeta/collectors/util/kubernetes_resource_parsers"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/registry"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// Tagger returns the tags that the check sends, from the tagger of the Agent: those of the payloads, and those of each
// object. The object tags depend on the Agent configuration or are only known by the tagger, like the labels as tags
// and the autoscalers. Tags that derive only from the content are left to the intake.
type Tagger struct {
	agent tagger.Component
	// pods is only set on a Cluster Check Runner.
	pods *podTagger

	mu        sync.Mutex
	infraTags []string
}

// NewTagger returns the tagger of the manifests.
func NewTagger(agent tagger.Component) *Tagger {
	return &Tagger{agent: agent}
}

// NewCLCTagger returns the tagger of the manifests on a Cluster Check Runner. The Agent tagger is there the one of the
// Cluster Agent, which has no pod entities, so the pod tags are extracted from the pods with the local configuration.
func NewCLCTagger(cfg config.Component, store workloadmeta.Component, agent tagger.Component) *Tagger {
	parser, err := kubernetesresourceparsers.NewPodParser(cfg.GetStringSlice("cluster_agent.kubernetes_resources_collection.pod_annotations_exclude"))
	if err != nil {
		log.Warnf("Failed to parse the pod annotations to exclude: %s", err)
	}
	return &Tagger{agent: agent, pods: &podTagger{parser: parser, extractor: collectors.NewPodTagExtractor(cfg, store), tagger: agent}}
}

// GlobalTags returns the tags that apply to everything the Agent sends, like DD_TAGS.
func (t *Tagger) GlobalTags() ([]string, error) {
	return t.agent.GlobalTags(taggertypes.LowCardinality)
}

// PayloadTags returns the tags of a payload: the configured ones and the infrastructure mode. On a Cluster Check Runner
// the mode comes from the tagger stream of the Cluster Agent, which can connect late and restart, so the last known one
// is kept.
func (t *Tagger) PayloadTags(configured []string) []string {
	if t == nil {
		return configured
	}
	infraTags := t.agent.GetInfraTags()
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(infraTags) > 0 {
		t.infraTags = infraTags
	}
	// The configuration of a check dispatched to a Cluster Check Runner can already carry the mode.
	return taggerutils.AppendUniqueTags(configured, t.infraTags...)
}

// ObjectTags returns the tags of an object.
func (t *Tagger) ObjectTags(kind Kind, obj Object) []string {
	if t == nil || obj.GetName() == "" {
		return nil
	}
	if u, ok := obj.(*unstructured.Unstructured); ok && t.pods != nil && kind.Group == "" && kind.Kind == "Pod" {
		return t.pods.tags(u)
	}
	entity := taggercommon.BuildTaggerEntityID(wmutil.KubernetesObjectEntityID(kind.Group, kind.Kind, kind.Resource,
		obj.GetNamespace(), obj.GetName(), string(obj.GetUID())))
	tags, err := t.agent.Tag(entity, taggertypes.HighCardinality)
	if err != nil {
		log.Debugf("Could not retrieve tags for %s %s: %s", kind.Kind, ref(obj), err)
	}
	if target, ok := autoscalerTarget(kind, obj); ok {
		tags = appendAutoscalerTags(t.agent, tags, target)
	}
	return tags
}

// autoscalerTarget returns the workload that an autoscaler of the object targets: the object itself, or the owner of a
// ReplicaSet. The tagger has the pod autoscaler tags in the entity of the pod.
func autoscalerTarget(kind Kind, obj Object) (workloadmeta.AutoscalerTarget, bool) {
	target := workloadmeta.AutoscalerTarget{Namespace: obj.GetNamespace(), Name: obj.GetName()}
	switch (schema.GroupKind{Group: kind.Group, Kind: kind.Kind}) {
	case schema.GroupKind{Group: appsv1.GroupName, Kind: kubernetes.StatefulSetKind}:
		target.Kind = workloadmeta.AutoscalerTargetStatefulSet
	case schema.GroupKind{Group: appsv1.GroupName, Kind: kubernetes.ReplicaSetKind}:
		u, ok := obj.(*unstructured.Unstructured)
		if !ok {
			return target, false
		}
		for _, owner := range u.GetOwnerReferences() {
			gv, err := schema.ParseGroupVersion(owner.APIVersion)
			if err != nil {
				continue
			}
			if target.Kind = scalableOwnerKind(gv.Group, owner.Kind); target.Kind != "" {
				target.Name = owner.Name
				break
			}
		}
	default:
		target.Kind = scalableOwnerKind(kind.Group, kind.Kind)
	}
	return target, target.Kind != "" && target.Namespace != "" && target.Name != ""
}

// scalableOwnerKind returns the autoscaler target kind of the workloads that own ReplicaSets, and an empty one for the
// other kinds.
func scalableOwnerKind(group, kind string) workloadmeta.AutoscalerTargetKind {
	switch (schema.GroupKind{Group: group, Kind: kind}) {
	case schema.GroupKind{Group: appsv1.GroupName, Kind: kubernetes.DeploymentKind}:
		return workloadmeta.AutoscalerTargetDeployment
	case schema.GroupKind{Group: registry.ArgoAPIGroup, Kind: kubernetes.RolloutKind}:
		return workloadmeta.AutoscalerTargetArgoRollout
	}
	return ""
}

// appendAutoscalerTags appends the tags of the autoscalers of a workload.
func appendAutoscalerTags(t tagger.Component, tags []string, target workloadmeta.AutoscalerTarget) []string {
	autoscalerTags, err := t.Tag(taggercommon.BuildAutoscaledWorkloadEntityID(target), taggertypes.HighCardinality)
	if err != nil {
		log.Debugf("Could not retrieve the autoscaler tags of %s %s/%s: %s", target.Kind, target.Namespace, target.Name, err)
	}
	return taggerutils.AppendUniqueTags(tags, autoscalerTags...)
}

// podTagger extracts the tags of the pods, and adds the autoscaler tags of their workload from the tagger.
type podTagger struct {
	parser    kubernetesresourceparsers.ObjectParser
	extractor *collectors.PodTagExtractor
	tagger    tagger.Component
}

func (p *podTagger) tags(obj *unstructured.Unstructured) []string {
	if p.parser == nil {
		return nil
	}
	pod := &corev1.Pod{}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(obj.Object, pod); err != nil {
		log.Debugf("Could not read pod %s: %s", ref(obj), err)
		return nil
	}
	podEntity, ok := p.parser.Parse(pod).(*workloadmeta.KubernetesPod)
	if !ok {
		log.Debugf("Could not parse pod %s", ref(obj))
		return nil
	}
	tags := p.extractor.Extract(podEntity, taggertypes.HighCardinality)
	if target, ok := podEntity.AutoscalerTarget(); ok {
		tags = appendAutoscalerTags(p.tagger, tags, target)
	}
	return tags
}
