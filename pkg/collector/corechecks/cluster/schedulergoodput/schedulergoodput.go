// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver

// Package schedulergoodput implements the check that sends the scheduling
// goodput of the batch schedulers (Kueue and KAI Scheduler) from the Cluster
// Agent.
//
// On each run, every GPU workload is classified into one state, and the time
// since the previous run, multiplied by the GPUs it requests, is added to one
// of two counts, in GPU-hours: gpu.scheduling.waiting_time while it waits to be
// fully runnable, and gpu.scheduling.fully_admitted_time while it is. The
// goodput of any group of workloads, such as a queue or a cluster, is
// fully_admitted_time / (fully_admitted_time + waiting_time), computed at query
// time from one series per workload. Only the leader of the Cluster Agent
// sends the metrics, so each interval is counted once.
package schedulergoodput

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/integration"
	"github.com/DataDog/datadog-agent/comp/core/config"
	tagger "github.com/DataDog/datadog-agent/comp/core/tagger/def"
	"github.com/DataDog/datadog-agent/comp/core/tagger/tags"
	telemetry "github.com/DataDog/datadog-agent/comp/core/telemetry/def"
	telemetryimpl "github.com/DataDog/datadog-agent/comp/core/telemetry/impl"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/aggregator/sender"
	"github.com/DataDog/datadog-agent/pkg/collector/check"
	core "github.com/DataDog/datadog-agent/pkg/collector/corechecks"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster"
	configutils "github.com/DataDog/datadog-agent/pkg/config/utils"
	"github.com/DataDog/datadog-agent/pkg/util/hostname"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/clustername"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	"github.com/DataDog/datadog-agent/pkg/util/option"
)

const (
	// CheckName is the name of the check
	CheckName = "job_scheduler_goodput"
	// globalTagsTimeout bounds the reads of the hostname and cluster name in
	// Configure, which can query the cloud provider.
	globalTagsTimeout = 10 * time.Second
)

var (
	apiErrors = telemetryimpl.GetCompatComponent().NewCounterWithOpts(
		CheckName,
		"api_errors",
		[]string{"scheduler", "call"},
		"Number of failed Kubernetes API calls of the scheduling goodput.",
		telemetry.Options{NoDoubleUnderscoreSep: true},
	)
	skippedWorkloads = telemetryimpl.GetCompatComponent().NewCounterWithOpts(
		CheckName,
		"skipped_workloads",
		[]string{"scheduler"},
		"Number of times a workload could not be read and was not counted.",
		telemetry.Options{NoDoubleUnderscoreSep: true},
	)
)

// Check sends the scheduling goodput of Kueue Workloads and KAI PodGroups.
type Check struct {
	core.CheckBase

	wmeta  workloadmeta.Component
	tagger tagger.Component
	cfg    config.Component

	kueue *kueueGoodput
	kai   *kaiGoodput

	// The subscription keeps the latest version of each Workload and PodGroup,
	// which every run reads.
	updates   chan workloadmeta.EventBundle
	mu        sync.Mutex
	workloads map[string]*workloadmeta.KubernetesKueueWorkload
	podGroups map[string]*workloadmeta.KubernetesKAIPodGroup

	// tags are added to every series: the cluster name and the global tags,
	// since the series have no host.
	tags []string

	// ctx is canceled when the check stops, which ends its API calls.
	ctx    context.Context
	cancel context.CancelFunc
	// runM serializes the runs, and the reset that follows a Cancel, which
	// the collector can call while a run is in progress.
	runM sync.Mutex

	// leader tells whether this replica is the leader, and now the time of a
	// run. They are fields so that tests do not need a leader election or a clock.
	leader func() (bool, error)
	now    func() time.Time
}

// Factory creates a new check factory
func Factory(wmeta workloadmeta.Component, tagger tagger.Component, cfg config.Component) option.Option[func() check.Check] {
	return option.New(func() check.Check {
		return &Check{
			CheckBase: core.NewCheckBase(CheckName),
			wmeta:     wmeta,
			tagger:    tagger,
			cfg:       cfg,
			workloads: map[string]*workloadmeta.KubernetesKueueWorkload{},
			podGroups: map[string]*workloadmeta.KubernetesKAIPodGroup{},
			leader:    func() (bool, error) { return cluster.IsLeader(cfg) },
			now:       time.Now,
		}
	})
}

// Configure subscribes the check to the Workloads and PodGroups it computes the goodput of.
func (c *Check) Configure(senderManager sender.SenderManager, integrationConfigDigest uint64, config, initConfig integration.Data, source string, provider string) error {
	c.BuildID(integrationConfigDigest, config, initConfig)
	if err := c.CommonConfigure(senderManager, initConfig, config, source, provider); err != nil {
		return err
	}

	kueueEnabled := c.cfg.GetBool("cluster_agent.kueue.enabled") && c.cfg.GetBool("cluster_agent.kueue.goodput.enabled")
	kaiEnabled := c.cfg.GetBool("cluster_agent.kai_scheduler.enabled") && c.cfg.GetBool("cluster_agent.kai_scheduler.goodput.enabled")
	if !kueueEnabled && !kaiEnabled {
		// The default conf only schedules the check when a flag is on (see the
		// _job_scheduler_goodput identifier), so this is for a hand-written config.
		return fmt.Errorf("%w: cluster_agent.kueue.goodput.enabled and cluster_agent.kai_scheduler.goodput.enabled are both off (or their scheduler is not enabled)", check.ErrSkipCheckInstance)
	}
	if !c.cfg.GetBool("leader_election") {
		log.Warn("leader_election is not enabled in the Cluster Agent, the " + CheckName + " check will not send metrics")
	}

	filter := workloadmeta.NewFilterBuilder()
	if kueueEnabled {
		c.kueue = newKueueGoodput(c.wmeta, c.tagger)
		filter = filter.AddKind(workloadmeta.KindKubernetesKueueWorkload)
	}
	if kaiEnabled {
		c.kai = newKAIGoodput(newInformerPods(c.cfg.GetString("cluster_agent.kai_scheduler.goodput.scheduler_name")), apiServerJobs{})
		filter = filter.AddKind(workloadmeta.KindKubernetesKAIPodGroup)
	}
	c.tags = globalTags(c.cfg)
	c.ctx, c.cancel = context.WithCancel(context.Background())

	c.updates = c.wmeta.Subscribe(CheckName, workloadmeta.NormalPriority, filter.Build())
	go c.receive(c.updates)
	return nil
}

// receive keeps the latest version of each entity. It ends when the check unsubscribes.
func (c *Check) receive(updates chan workloadmeta.EventBundle) {
	for bundle := range updates {
		c.mu.Lock()
		for _, update := range bundle.Events {
			c.apply(update)
		}
		c.mu.Unlock()
		bundle.Acknowledge()
	}
}

func (c *Check) apply(update workloadmeta.Event) {
	switch entity := update.Entity.(type) {
	case *workloadmeta.KubernetesKueueWorkload:
		if update.Type == workloadmeta.EventTypeSet {
			c.workloads[entity.ID] = entity
		} else {
			delete(c.workloads, entity.ID)
		}
	case *workloadmeta.KubernetesKAIPodGroup:
		if update.Type == workloadmeta.EventTypeSet {
			c.podGroups[entity.ID] = entity
		} else {
			delete(c.podGroups, entity.ID)
		}
	}
}

// Cancel stops the subscription, the API calls and the pod informer. A run
// may still be in progress: it sees the canceled context and ends.
func (c *Check) Cancel() {
	if c.updates != nil {
		c.wmeta.Unsubscribe(c.updates)
	}
	if c.cancel != nil {
		c.cancel()
	}
	if c.kai != nil {
		// The pod source is safe for concurrent use, and refuses to start again.
		c.kai.pods.close()
	}
	c.CheckBase.Cancel()
}

// Run submits the GPU time of each workload since the previous run.
func (c *Check) Run() error {
	c.runM.Lock()
	defer c.runM.Unlock()
	if c.ctx != nil && c.ctx.Err() != nil {
		c.reset()
		return nil
	}

	s, err := c.GetSender()
	if err != nil {
		return err
	}
	defer s.Commit()
	// The series belong to the cluster, not to the host of the Cluster Agent.
	s.DisableDefaultHostname(true)

	leader, err := c.leader()
	if err != nil || !leader {
		// A replica that is not the leader sends nothing, and forgets its
		// baseline: when it takes the lead, it starts a new one rather than
		// attribute the time it did not observe.
		c.reset()
		return err
	}

	// The Workloads and PodGroups are the latest that workloadmeta received.
	// It has no freshness signal, so if their watch breaks, the check keeps
	// counting the last state it saw, where the Python checks, which list them
	// on every run, would start a new baseline.
	now := c.now()
	workloads, podGroups := c.snapshot()
	var contributions []contribution
	if c.kueue != nil {
		contributions = append(contributions, c.kueue.collect(workloads, now)...)
	}
	if c.kai != nil {
		contributions = append(contributions, c.kai.collect(c.runContext(), podGroups, now)...)
	}
	for _, p := range points(contributions, c.tags) {
		s.Count(p.metric, p.value, "", p.tags)
	}
	return nil
}

func (c *Check) reset() {
	if c.kueue != nil {
		c.kueue.reset()
	}
	if c.kai != nil {
		c.kai.reset()
	}
}

func (c *Check) runContext() context.Context {
	if c.ctx == nil {
		return context.Background()
	}
	return c.ctx
}

func (c *Check) snapshot() ([]*workloadmeta.KubernetesKueueWorkload, []*workloadmeta.KubernetesKAIPodGroup) {
	c.mu.Lock()
	defer c.mu.Unlock()
	workloads := make([]*workloadmeta.KubernetesKueueWorkload, 0, len(c.workloads))
	for _, w := range c.workloads {
		workloads = append(workloads, w)
	}
	podGroups := make([]*workloadmeta.KubernetesKAIPodGroup, 0, len(c.podGroups))
	for _, pg := range c.podGroups {
		podGroups = append(podGroups, pg)
	}
	return workloads, podGroups
}

// globalTags returns the cluster name and cluster ID tags and the global tags
// of the Agent configuration, which series without a host do not get
// otherwise. The cluster ID tells apart clusters whose name is unknown or
// shared, as for the kubernetes_state_core check.
func globalTags(cfg config.Component) []string {
	ctx, cancel := context.WithTimeout(context.Background(), globalTagsTimeout)
	defer cancel()
	var out []string
	host, _ := hostname.Get(ctx)
	if name := clustername.GetClusterNameTagValue(ctx, host); name != "" {
		out = append(out, tags.KubeClusterName+":"+name)
	}
	if id, err := clustername.GetClusterID(); err != nil {
		log.Warnf("Scheduling goodput: cannot read the cluster ID, so the metrics have no %s tag: %v", tags.OrchClusterID, err)
	} else if id != "" {
		out = append(out, tags.OrchClusterID+":"+id)
	}
	return append(out, configutils.GetConfiguredTags(cfg, false)...)
}
