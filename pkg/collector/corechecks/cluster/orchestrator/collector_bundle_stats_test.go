// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver && test

package orchestrator

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"k8s.io/client-go/tools/cache"

	model "github.com/DataDog/agent-payload/v5/process"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/collectors"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/processors"
	utilTypes "github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/util"
	"github.com/DataDog/datadog-agent/pkg/orchestrator"
	orchcfg "github.com/DataDog/datadog-agent/pkg/orchestrator/config"
	pkgorchestratormodel "github.com/DataDog/datadog-agent/pkg/orchestrator/model"
)

// TestRunKeepsTheCacheStatsOfStoredCollectors checks that a collector that stores nothing, like the terminated pods,
// does not reset the cache stats of its node type after the collector that stores the resources.
func TestRunKeepsTheCacheStatsOfStoredCollectors(t *testing.T) {
	result := func(listed, messages int) *collectors.CollectorRunResult {
		return &collectors.CollectorRunResult{
			Result:          processors.ProcessResult{MetadataMessages: make([]model.MessageBody, messages)},
			ResourcesListed: listed,
		}
	}
	pods := &fakeK8sCollector{
		metadata:      &collectors.CollectorMetadata{Name: utilTypes.PodName, NodeType: orchestrator.K8sPod},
		processResult: result(3, 1),
		source:        storeSource{store: cache.NewStore(cache.MetaNamespaceKeyFunc)},
	}
	terminatedPods := &fakeK8sCollector{
		metadata:      &collectors.CollectorMetadata{Name: utilTypes.TerminatedPodName, NodeType: orchestrator.K8sPod},
		processResult: result(0, 0),
		source:        storeSource{},
	}
	check := &OrchestratorCheck{}
	runCfg := &collectors.CollectorRunConfig{Config: &orchcfg.OrchestratorConfig{MaxPerMessage: 10}}
	cb := &CollectorBundle{
		check:                    check,
		collectors:               []collectors.K8sCollector{pods, terminatedPods},
		runCfg:                   runCfg,
		terminatedResourceBundle: NewTerminatedResourceBundle(check, runCfg, &ManifestBuffer{}),
	}

	cb.Run(nil)

	stats, _ := orchestrator.KubernetesResourceCache.Get(pkgorchestratormodel.BuildStatsKey(orchestrator.K8sPod))
	assert.Equal(t, pkgorchestratormodel.CheckStats{CacheHits: 2, CacheMiss: 1, NodeType: orchestrator.K8sPod}, stats)
}

// storeSource is an event source with an optional store: an informer stores its resources, other sources do not.
type storeSource struct {
	store cache.Store
}

func (storeSource) AddEventHandler(cache.ResourceEventHandler) (cache.ResourceEventHandlerRegistration, error) {
	return nil, nil
}

func (storeSource) Run(<-chan struct{}) {}

func (s storeSource) GetStore() cache.Store { return s.store }
