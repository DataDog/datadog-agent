// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package manifestpipeline

import (
	"github.com/DataDog/datadog-agent/pkg/aggregator/sender"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/collectors"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/processors"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/processors/common"
)

// batch groups the manifests of the collectors during a run into payloads of up to MaxPerMessage manifests, and sends
// each payload when it is full or the run ends.
type batch struct {
	runCfg    *collectors.CollectorRunConfig
	sender    sender.Sender
	onFlush   func(manifests []interface{})
	manifests []interface{}
}

func (p *Pipeline) newBatch(sender sender.Sender) *batch {
	return &batch{runCfg: p.runCfg, sender: sender, onFlush: p.onFlush}
}

// add adds manifests to the batch.
func (b *batch) add(manifests []interface{}) {
	for _, manifest := range manifests {
		if len(b.manifests) >= b.runCfg.Config.MaxPerMessage {
			b.flush()
		}
		b.manifests = append(b.manifests, manifest)
	}
}

// flush sends the batched manifests.
func (b *batch) flush() {
	if len(b.manifests) == 0 {
		return
	}
	ctx := &processors.K8sProcessorContext{
		BaseProcessorContext: processors.BaseProcessorContext{
			Cfg:          b.runCfg.Config,
			MsgGroupID:   b.runCfg.MsgGroupRef.Inc(),
			ClusterID:    b.runCfg.ClusterID,
			AgentVersion: b.runCfg.AgentVersion,
		},
		APIClient: b.runCfg.APIClient,
	}
	b.sender.OrchestratorManifest(processors.ChunkManifest(ctx, common.BaseHandlers{}.BuildManifestMessageBody, b.manifests), b.runCfg.ClusterID)
	if b.onFlush != nil {
		b.onFlush(b.manifests)
	}
	b.manifests = nil
}
