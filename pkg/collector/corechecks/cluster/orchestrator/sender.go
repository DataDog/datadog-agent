// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package orchestrator

import (
	"fmt"
	"math/rand"
	"slices"

	"go.uber.org/atomic"

	model "github.com/DataDog/agent-payload/v5/process"
	"github.com/DataDog/datadog-agent/pkg/aggregator/sender"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/discovery"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/manifest"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/orchestrator/watcher"
	"github.com/DataDog/datadog-agent/pkg/orchestrator"
	orchcfg "github.com/DataDog/datadog-agent/pkg/orchestrator/config"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	"github.com/DataDog/datadog-agent/pkg/version"
)

// manifestSender sends what the collectors return: it builds the manifests and groups them into payloads.
type manifestSender struct {
	tagger   *manifest.Tagger
	builder  *manifest.Builder
	envelope manifest.Envelope
	limits   manifest.Limits
	groupID  *atomic.Int32
}

// newManifestSender returns the sender of the manifests, to configure before it sends.
func newManifestSender(tagger *manifest.Tagger) *manifestSender {
	return &manifestSender{tagger: tagger, groupID: atomic.NewInt32(rand.Int31())}
}

// Configure sets what the payloads of the check have in common. checkTags are the tags of the check configuration.
func (s *manifestSender) Configure(cfg *orchcfg.OrchestratorConfig, checkTags []string, clusterID string) error {
	globalTags, err := s.tagger.GlobalTags()
	if err != nil {
		return fmt.Errorf("could not get global tags from tagger: %w", err)
	}
	scrubber := cfg.Scrubber
	if !cfg.IsScrubbingEnabled {
		scrubber = nil
	}
	s.builder = manifest.NewBuilder(s.tagger, scrubber)
	s.limits = manifest.Limits{MaxCount: cfg.MaxPerMessage, MaxBytes: cfg.MaxWeightPerMessageBytes}
	s.envelope = manifest.Envelope{
		ClusterName:  cfg.KubeClusterName,
		ClusterID:    clusterID,
		Tags:         slices.Concat(checkTags, globalTags),
		AgentVersion: agentVersion(),
	}
	return nil
}

// Send runs each collector and sends the manifests of its changed objects, then of its deleted ones. It returns a
// warning for each collector that fails, or is skipped although the user expects it.
func (s *manifestSender) Send(sender sender.Sender, collectors []watcher.Collector) (warnings []string) {
	batch := s.newBatch(sender)
	defer batch.Flush()

	for _, c := range collectors {
		target := c.Target()
		if skipped, ok := c.(*watcher.Skipped); ok {
			if !skipped.Quiet {
				warnings = append(warnings, fmt.Sprintf("Collector %s is skipped: %s", target.Name(), skipped.Reason))
			}
			// A loading collector can already queue deletions: the pods have their own deletion watch.
			s.add(batch, target, skipped.TakeDeleted(), true)
			continue
		}
		collection, err := c.Collect()
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("Collector %s failed to run: %s", target.Name(), err))
		} else {
			sent := s.add(batch, target, collection.Objects, false)
			orchestrator.RecordRun(target.Key(), len(collection.Objects), sent)
		}
		s.add(batch, target, collection.Deleted, true)
	}
	return warnings
}

// SendDeleted sends the manifests of the queued deleted objects of collectors that stop, without their live objects:
// another leader may already send newer versions of those.
func (s *manifestSender) SendDeleted(sender sender.Sender, collectors []watcher.Collector) {
	batch := s.newBatch(sender)
	defer batch.Flush()

	for _, c := range collectors {
		s.add(batch, c.Target(), c.TakeDeleted(), true)
	}
}

// add adds the manifests of the objects of a target to a batch, and returns how many it added.
func (s *manifestSender) add(batch *manifest.Batch, target discovery.Target, objects []manifest.Object, deleted bool) (added int) {
	kind := manifest.KindOf(target)
	for _, obj := range objects {
		if m, ok := s.builder.Build(kind, obj, deleted); ok {
			batch.Add(m)
			added++
		}
	}
	return added
}

func (s *manifestSender) newBatch(sender sender.Sender) *manifest.Batch {
	envelope := s.envelope
	envelope.Tags = s.tagger.PayloadTags(envelope.Tags)
	return manifest.NewBatch(envelope, s.limits, s.groupID.Inc, func(body model.MessageBody) {
		sender.OrchestratorManifest([]model.MessageBody{body}, envelope.ClusterID)
	})
}

func agentVersion() *model.AgentVersion {
	v, err := version.Agent()
	if err != nil {
		log.Warnf("Failed to get agent version: %s", err)
	}
	return &model.AgentVersion{Major: v.Major, Minor: v.Minor, Patch: v.Patch, Pre: v.Pre, Meta: v.Meta, Commit: v.Commit}
}
