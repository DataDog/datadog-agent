// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver

package processors

import (
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	taggercommon "github.com/DataDog/datadog-agent/comp/core/tagger/common"
	tagger "github.com/DataDog/datadog-agent/comp/core/tagger/def"
	taggertypes "github.com/DataDog/datadog-agent/comp/core/tagger/types"
	taggerutils "github.com/DataDog/datadog-agent/comp/core/tagger/utils"
	wmutil "github.com/DataDog/datadog-agent/comp/core/workloadmeta/collectors/util"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// AppendObjectTags appends the tagger tags of a Kubernetes object of the collector of a context to its tags: the tags of
// its entity, then the tags of the workload that it autoscales. It appends neither without a tagger or when it fails.
func AppendObjectTags(t tagger.Component, ctx ProcessorContext, obj metav1.Object, tags []string) []string {
	if t == nil {
		return tags
	}
	entity := taggercommon.BuildTaggerEntityID(wmutil.KubernetesObjectEntityID(ctx.GetCollectorGroup(), ctx.GetKind(),
		ctx.GetCollectorName(), obj.GetNamespace(), obj.GetName(), string(obj.GetUID())))
	taggerTags, err := t.Tag(entity, taggertypes.HighCardinality)
	if err != nil {
		log.Debugf("Could not retrieve tags for %s %s: %s", strings.ToLower(ctx.GetKind()), objectRef(obj), err)
		return tags
	}

	tags = append(tags, taggerTags...)
	return taggerutils.AppendUniqueTags(tags, GetAutoscalerTags(t, obj)...)
}

// objectRef returns namespace/name for a namespaced object and name for a cluster-scoped one.
func objectRef(obj metav1.Object) string {
	if namespace := obj.GetNamespace(); namespace != "" {
		return namespace + "/" + obj.GetName()
	}
	return obj.GetName()
}
