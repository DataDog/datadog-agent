// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver && test

package podtagprovider

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	taggertypes "github.com/DataDog/datadog-agent/comp/core/tagger/types"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/processorstest"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
)

func TestCLCPodTagProviderAutoscalerTags(t *testing.T) {
	const (
		namespace     = "default"
		workloadName  = "web"
		autoscalerTag = "kube_autoscaler_kind:horizontalpodautoscaler"
	)
	cfg := configmock.New(t)
	cfg.SetInTest("clc_runner_enabled", true)
	cfg.SetInTest("extra_config_providers", []string{"clusterchecks"})
	tagger := processorstest.NewFakeTagger(map[taggertypes.EntityID][]string{
		taggertypes.NewKubernetesAutoscaledWorkloadEntityID("statefulset", namespace, workloadName): {autoscalerTag},
	})
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name:      "web-0",
		Namespace: namespace,
		OwnerReferences: []metav1.OwnerReference{{
			APIVersion: "apps/v1",
			Kind:       "StatefulSet",
			Name:       workloadName,
		}},
	}}
	provider := NewPodTagProvider(cfg, nil, tagger)

	tags, err := provider.GetTags(pod, taggertypes.LowCardinality)
	require.NoError(t, err)
	assert.Contains(t, tags, "kube_namespace:"+namespace)
	assert.Contains(t, tags, autoscalerTag)
}
