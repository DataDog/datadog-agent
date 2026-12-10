// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package collectors

import (
	"testing"

	"github.com/stretchr/testify/assert"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/cache"

	"github.com/DataDog/datadog-agent/pkg/orchestrator/config"
)

func TestPodDeletionHandlers(t *testing.T) {
	var handlers PodDeletionHandlers
	var got []string
	first := handlers.Add(func(pod *v1.Pod) { got = append(got, "existing "+pod.Name) })
	second := handlers.Add(func(pod *v1.Pod) { got = append(got, "manifest "+pod.Name) })

	handlers.Notify(&v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "a"}})

	assert.Equal(t, []bool{true, false}, []bool{first, second})
	assert.Equal(t, []string{"existing a", "manifest a"}, got)
}

// countingInformer counts its runs. The informers of a typed factory share their store.
type countingInformer struct {
	cache.SharedInformer
	store cache.Store
	runs  chan struct{}
}

func (i *countingInformer) GetStore() cache.Store { return i.store }

func (i *countingInformer) Run(<-chan struct{}) { i.runs <- struct{}{} }

func TestRunInformerRunsAnInformerOnce(t *testing.T) {
	var f OrchestratorInformerFactory
	store := cache.NewStore(cache.MetaNamespaceKeyFunc)
	runs := make(chan struct{}, 3)
	stopCh := make(chan struct{})
	defer close(stopCh)

	f.RunInformer(&countingInformer{store: store, runs: runs}, stopCh)
	f.RunInformer(&countingInformer{store: store, runs: runs}, stopCh)
	f.RunInformer(&countingInformer{store: cache.NewStore(cache.MetaNamespaceKeyFunc), runs: runs}, stopCh)

	<-runs
	<-runs
	select {
	case <-runs:
		t.Fatal("an informer shared by two collectors ran twice")
	default:
	}
}

func TestCollectorRunConfigPayloads(t *testing.T) {
	type payloads struct{ Metadata, Manifests bool }
	got := map[string]payloads{}
	for name, rcfg := range map[string]CollectorRunConfig{
		"existing pipeline alone":                                {Pipeline: ExistingPipeline, Config: &config.OrchestratorConfig{}},
		"existing pipeline with the dedicated manifest pipeline": {Pipeline: ExistingPipeline, Config: &config.OrchestratorConfig{ManifestPipelineEnabled: true}},
		"dedicated manifest pipeline":                            {Pipeline: ManifestPipeline, Config: &config.OrchestratorConfig{ManifestPipelineEnabled: true}},
	} {
		got[name] = payloads{Metadata: rcfg.SendsMetadata(), Manifests: rcfg.SendsManifests()}
	}
	assert.Equal(t, map[string]payloads{
		"existing pipeline alone":                                {Metadata: true, Manifests: true},
		"existing pipeline with the dedicated manifest pipeline": {Metadata: true, Manifests: false},
		"dedicated manifest pipeline":                            {Metadata: false, Manifests: true},
	}, got)
}
