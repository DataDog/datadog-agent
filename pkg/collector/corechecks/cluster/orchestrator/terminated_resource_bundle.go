// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

//nolint:revive // TODO(CAPP) Fix revive linter
package orchestrator

import (
	"fmt"
	"reflect"
	"sync"

	"k8s.io/client-go/tools/cache"

	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/collectors"
	"github.com/DataDog/datadog-agent/pkg/orchestrator"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// TerminatedResourceBundle buffers terminated resources
type TerminatedResourceBundle struct {
	mu                  sync.Mutex
	enabled             bool
	runCfg              *collectors.CollectorRunConfig
	check               *OrchestratorCheck
	terminatedResources map[collectors.K8sCollector][]interface{}
	manifestBuffer      *ManifestBuffer
}

// NewTerminatedResourceBundle returns a TerminatedResourceBundle
func NewTerminatedResourceBundle(check *OrchestratorCheck, runCfg *collectors.CollectorRunConfig, manifestBuffer *ManifestBuffer) *TerminatedResourceBundle {
	tb := &TerminatedResourceBundle{
		check:               check,
		runCfg:              runCfg,
		terminatedResources: make(map[collectors.K8sCollector][]interface{}, 20),
		manifestBuffer:      manifestBuffer,
	}
	return tb
}

// Add adds a terminated object into TerminatedResourceBundle
func (tb *TerminatedResourceBundle) Add(k8sCollector collectors.K8sCollector, obj interface{}) {
	tb.mu.Lock()
	defer tb.mu.Unlock()

	// do not buffer terminated resources if the bundle is not enabled
	if !tb.enabled {
		return
	}

	if _, ok := tb.terminatedResources[k8sCollector]; !ok {
		tb.terminatedResources[k8sCollector] = make([]interface{}, 0, tb.runCfg.Config.MaxPerMessage)
	}

	resource, err := getResource(obj)
	if err != nil {
		log.Warn(err)
		return
	}

	tb.terminatedResources[k8sCollector] = append(tb.terminatedResources[k8sCollector], resource)
}

// Run sends all buffered terminated resources.
func (tb *TerminatedResourceBundle) Run() {
	tb.mu.Lock()
	defer tb.mu.Unlock()
	tb.flush(true)
}

// Enable enables the TerminatedResourceBundle to start buffering terminated resources.
func (tb *TerminatedResourceBundle) Enable() {
	tb.mu.Lock()
	defer tb.mu.Unlock()
	tb.enabled = true
}

// Disable flushes any buffered terminated resources and then disables the bundle
// from accepting new terminated resources.
// Manifests are sent directly via the sender (bypassing the ManifestBuffer)
// because the buffer goroutine may already be stopped when Disable is called.
func (tb *TerminatedResourceBundle) Disable() {
	tb.mu.Lock()
	defer tb.mu.Unlock()

	if !tb.enabled {
		return
	}

	tb.flush(false)
	tb.enabled = false
}

// withLock runs fn while no terminated resource flush is in progress.
func (tb *TerminatedResourceBundle) withLock(fn func()) {
	tb.mu.Lock()
	defer tb.mu.Unlock()
	fn()
}

// locked returns fn, run while no terminated resource flush is in progress.
func (tb *TerminatedResourceBundle) locked(fn func()) func() {
	return func() { tb.withLock(fn) }
}

// flush processes and sends all buffered terminated resources.
// Must be called with tb.mu held.
// When useBuffer is true, manifest messages for collectors that support
// buffering are sent through the ManifestBuffer channel (only safe while the
// ManifestBuffer goroutine is running). When false, all manifests are sent
// directly via the sender.
func (tb *TerminatedResourceBundle) flush(useBuffer bool) {
	if !tb.enabled {
		return
	}

	orchSender, err := tb.check.GetSender()
	if err != nil {
		_ = tb.check.Warnf("Failed to get sender: %s", err)
		return
	}

	for collector := range tb.terminatedResources {
		if len(tb.terminatedResources[collector]) == 0 {
			continue
		}

		result, err := collector.Process(tb.runCfg, tb.terminatedResources[collector])
		if err != nil {
			log.Warnf("Failed to process deletion event: %s", err)
			return
		}

		log.Debugf("Terminated Resource collector %s run stats: listed=%d processed=%d messages=%d", collector.Metadata().FullName(), result.ResourcesListed, result.ResourcesProcessed, len(result.Result.MetadataMessages))

		nt := collector.Metadata().NodeType
		if tb.runCfg.SendsMetadata() {
			orchestrator.SetCacheStats(result.ResourcesListed, len(result.Result.MetadataMessages), nt)
		}

		if tb.runCfg.SendsMetadata() && collector.Metadata().IsMetadataProducer {
			orchSender.OrchestratorMetadata(result.Result.MetadataMessages, tb.runCfg.ClusterID, int(nt))
		}

		if tb.runCfg.SendsManifests() {
			if useBuffer && collector.Metadata().SupportsManifestBuffering {
				BufferManifestProcessResult(result.Result.ManifestMessages, tb.manifestBuffer)
			} else {
				orchSender.OrchestratorManifest(result.Result.ManifestMessages, tb.runCfg.ClusterID)
			}
		}

		tb.terminatedResources[collector] = make([]interface{}, 0, tb.runCfg.Config.MaxPerMessage)
	}
}

// getResource checks if the resource is of type DeletedFinalStateUnknown
// and returns the underlying object if it is, or an error if the object is nil.
func getResource(obj interface{}) (interface{}, error) {
	resource := obj
	if deletedState, ok := obj.(cache.DeletedFinalStateUnknown); ok {
		resource = deletedState.Obj
	}

	if resource == nil || (reflect.ValueOf(resource).Kind() == reflect.Pointer && reflect.ValueOf(resource).IsNil()) {
		return nil, fmt.Errorf("object is nil, skipping, got type: %T", obj)
	}

	return resource, nil
}
