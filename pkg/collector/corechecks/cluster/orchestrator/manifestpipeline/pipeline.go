// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

// Package manifestpipeline is the dedicated manifest pipeline of the orchestrator check. It runs beside the existing
// pipeline with its own processing, cache of sent resources, payloads and deleted resources, so that removing the
// existing pipeline does not change it.
package manifestpipeline

import (
	"fmt"
	"sync"
	"time"

	"github.com/DataDog/datadog-agent/pkg/aggregator/sender"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/collectors"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/collectors/k8s"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/collectors/sources"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/processors/manifest"
	"github.com/DataDog/datadog-agent/pkg/orchestrator"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// Check is the orchestrator check that runs the pipeline. It gives the sender and the check status.
type Check interface {
	GetSender() (sender.Sender, error)
	Warnf(format string, params ...interface{}) error
}

// Pipeline processes the resources of the collectors of the check and sends their manifests. With it, the check
// assumes that manifest collection, the manifest buffer, terminated resources and terminated pods are enabled.
type Pipeline struct {
	check  Check
	runCfg *collectors.CollectorRunConfig
	// onFlush records the statistics of the manifests of a payload.
	onFlush func(manifests []interface{})

	// mu protects deletionsEnabled and collectors, and keeps the infrastructure tags from changing while deleted
	// resources are sent.
	mu               sync.Mutex
	deletionsEnabled bool
	collectors       map[k8s.Collector]*collectorState
}

// collectorState is what the pipeline keeps for a collector: the processor of its manifests, and the deleted resources
// that it has not sent yet.
type collectorState struct {
	manifests *manifest.Processor
	deleted   []interface{}
}

// New creates the dedicated manifest pipeline of a check, with the run configuration of its collector bundle.
func New(check Check, runCfg *collectors.CollectorRunConfig, onFlush func(manifests []interface{})) *Pipeline {
	return &Pipeline{
		check:      check,
		runCfg:     runCfg,
		onFlush:    onFlush,
		collectors: map[k8s.Collector]*collectorState{},
	}
}

// Run processes the resources of the collectors and sends their manifests, then the manifests of the deleted resources.
// The manifests of a run share payloads, which it sends when they are full and at the end of the run.
func (p *Pipeline) Run(sender sender.Sender, collectorList []k8s.Collector) {
	b := p.newBatch(sender)
	defer b.flush()

	p.mu.Lock()
	p.retain(collectorList)
	p.mu.Unlock()
	for _, collector := range collectorList {
		// The check reports the skipped collectors.
		if collector.Metadata().IsSkipped {
			continue
		}
		list, err := collector.List()
		if err == nil {
			p.mu.Lock()
			manifests := p.stateOf(collector).manifests
			p.mu.Unlock()
			var sent int
			sent, err = p.process(sender, b, collector, manifests, list, false)
			if err == nil {
				p.setCacheStats(collector, len(list), sent)
			}
		}
		if err != nil {
			p.warnRunError(collector, err)
		}
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	p.sendDeleted(sender, b)
}

// AddDeleted queues a deleted resource of a collector until the next run, while deletions are enabled. It sets the
// deletion time of a resource that has none.
func (p *Pipeline) AddDeleted(collector k8s.Collector, obj interface{}) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.deletionsEnabled {
		return
	}
	resource, err := sources.DeletedResource(obj)
	if err != nil {
		log.Warn(err)
		return
	}
	state := p.stateOf(collector)
	state.deleted = append(state.deleted, withDeletionTimestamp(resource, time.Now()))
}

// EnableDeletions starts queueing the deleted resources, whatever terminated_resources.enabled says.
func (p *Pipeline) EnableDeletions() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.deletionsEnabled = true
}

// DisableDeletions sends the queued deleted resources right away and stops queueing them, when the check loses its
// leadership or stops.
func (p *Pipeline) DisableDeletions() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.deletionsEnabled {
		return
	}
	p.deletionsEnabled = false
	sender, err := p.check.GetSender()
	if err != nil {
		_ = p.check.Warnf("Failed to get sender: %s", err)
		return
	}
	b := p.newBatch(sender)
	p.sendDeleted(sender, b)
	b.flush()
}

// WithLock runs fn while no deleted resources are queued or sent.
func (p *Pipeline) WithLock(fn func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	fn()
}

// sendDeleted processes and sends the queued deleted resources. A batch that fails to process is dropped. It must be
// called with p.mu held.
func (p *Pipeline) sendDeleted(sender sender.Sender, b *batch) {
	for collector, state := range p.collectors {
		if len(state.deleted) == 0 {
			continue
		}
		deleted := state.deleted
		state.deleted = nil
		if _, err := p.process(sender, b, collector, state.manifests, deleted, true); err != nil {
			log.Warnc(fmt.Sprintf("Failed to process the deleted resources of %s in the dedicated manifest pipeline: %s", collector.Metadata().FullName(), err), orchestrator.ExtraLogContext...)
		}
	}
}

// process processes resources of a collector and sends their manifests: in the batch of the run, or directly for the
// resources with their own payload envelope or message size limit. The manifests of deleted resources are
// marked as terminated. It returns the number of manifests that it sends.
func (p *Pipeline) process(sender sender.Sender, b *batch, collector k8s.Collector, processor *manifest.Processor, list interface{}, deleted bool) (int, error) {
	ctx := k8s.NewProcessorContext(p.runCfg, collector.Metadata())
	ctx.ManifestProducer = true
	ctx.TerminatedResources = deleted
	manifests, err := processor.Process(ctx, list)
	if err != nil {
		return 0, err
	}
	if collector.Metadata().SupportsManifestBuffering {
		b.add(manifests)
	} else if len(manifests) > 0 {
		sender.OrchestratorManifest(processor.Messages(ctx, manifests), p.runCfg.ClusterID)
	}
	return len(manifests), nil
}

// setCacheStats sets the cache statistics of the kind of a collector, which the existing pipeline sets unless
// manifests_only stops it. The misses are the manifests sent, like the pods of the pod check, where the existing
// pipeline counts its messages. Like there, a collector that stores nothing does not reset the statistics of its kind.
func (p *Pipeline) setCacheStats(collector k8s.Collector, listed, sent int) {
	if !p.runCfg.Config.ManifestsOnly {
		return
	}
	if source := collector.Source(); source != nil && source.GetStore() != nil {
		orchestrator.SetCacheStats(listed, sent, collector.Metadata().NodeType)
	}
}

// stateOf returns what the pipeline keeps for a collector, which it creates on the first use of the collector. It must
// be called with p.mu held.
func (p *Pipeline) stateOf(collector k8s.Collector) *collectorState {
	if state, ok := p.collectors[collector]; ok {
		return state
	}
	state := &collectorState{manifests: manifest.NewProcessor(collector.NewManifestHandlers())}
	p.collectors[collector] = state
	return state
}

// retain drops what the pipeline keeps for the collectors that the check no longer runs, like those of removed CRDs,
// once their deleted resources are sent. It must be called with p.mu held.
func (p *Pipeline) retain(collectorList []k8s.Collector) {
	current := make(map[k8s.Collector]struct{}, len(collectorList))
	for _, collector := range collectorList {
		current[collector] = struct{}{}
	}
	for collector, state := range p.collectors {
		if _, ok := current[collector]; !ok && len(state.deleted) == 0 {
			delete(p.collectors, collector)
		}
	}
}

// warnRunError reports that a collector failed to run, in the check status for the collectors that only this pipeline
// runs, which are all of them with manifests_only; the existing pipeline reports the others.
func (p *Pipeline) warnRunError(collector k8s.Collector, err error) {
	if !collector.Metadata().IsMetadataProducer || p.runCfg.Config.ManifestsOnly {
		_ = p.check.Warnf("Collector %s failed to run: %s", collector.Metadata().FullName(), err.Error())
		return
	}
	log.Warnc(fmt.Sprintf("Collector %s failed to run in the dedicated manifest pipeline: %s", collector.Metadata().FullName(), err), orchestrator.ExtraLogContext...)
}
