// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver

// Package gputopology implements the gpu_topology check of the Cluster Agent.
// It sends the gpu.scheduling.topology.* metrics: how the GPUs of a node group
// are used across the levels of a scheduler topology (block, rack, host...).
// The node groups are each Kueue ResourceFlavor with a topologyName, with the
// levels of its Kueue Topology, and each KAI Scheduler node pool, with the
// levels of every KAI Topology that applies to it.
//
// The check reads the Kueue Topologies and ResourceFlavors, the KAI
// Topologies, the nodes and the pods from the Cluster Agent workloadmeta,
// converts them into the input of
// the engine package, which does the counting, and sends the result without a
// host, with the cluster tags added explicitly. Only the leader sends, and only
// once every store it reads has finished its initial LIST: before that, every
// node would look free.
package gputopology

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"sync"

	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/integration"
	"github.com/DataDog/datadog-agent/comp/core/config"
	tagger "github.com/DataDog/datadog-agent/comp/core/tagger/def"
	"github.com/DataDog/datadog-agent/comp/core/tagger/tags"
	"github.com/DataDog/datadog-agent/comp/core/tagger/types"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/aggregator/sender"
	"github.com/DataDog/datadog-agent/pkg/collector/check"
	core "github.com/DataDog/datadog-agent/pkg/collector/corechecks"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/cluster/gputopology/engine"
	"github.com/DataDog/datadog-agent/pkg/config/structure"
	"github.com/DataDog/datadog-agent/pkg/util/flavor"
	"github.com/DataDog/datadog-agent/pkg/util/hostname"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/clustername"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	"github.com/DataDog/datadog-agent/pkg/util/option"
)

// SyncGate tells whether the workloadmeta stores the check reads finished
// their initial LIST. In the Cluster Agent it is the
// pkg/clusteragent/gputopologygate Gate.
type SyncGate interface {
	Synced() bool
}

// Check sends the gpu.scheduling.topology.* metrics.
type Check struct {
	core.CheckBase

	wmeta  workloadmeta.Component
	tagger tagger.Component
	cfg    config.Component
	gate   SyncGate

	assumedTolerations []engine.Toleration
	maxDomainsPerLevel int
	// nodePoolLabel is the node label key of the KAI node pools.
	nodePoolLabel string

	// leader tells whether this replica is the leader. It is a field so that
	// tests do not need a leader election.
	leader func() (bool, error)
	// cluster returns the cluster name (kube_cluster_name) and ID
	// (orch_cluster_id), empty when unknown. A field for tests.
	cluster func() (name, id string)

	mu sync.Mutex
	// cappedLevels are the levels whose domain.gpus series are dropped
	// because of max_domains_per_level, so that the warning is logged once.
	cappedLevels map[string]bool
	// taintedKAIPairs are the (KAI Topology, node pool) pairs whose GPU
	// nodes are all tainted, so that it is logged once.
	taintedKAIPairs map[string]bool
	// warnedNoClusterName is set once the empty cluster name was logged.
	warnedNoClusterName bool
	// synced is the last Synced answer, to log its changes once.
	synced bool
}

// Factory creates a new check factory.
func Factory(wmeta workloadmeta.Component, tagger tagger.Component, cfg config.Component, gate SyncGate) option.Option[func() check.Check] {
	return option.New(func() check.Check {
		return newCheck(wmeta, tagger, cfg, gate)
	})
}

func newCheck(wmeta workloadmeta.Component, tagger tagger.Component, cfg config.Component, gate SyncGate) *Check {
	return &Check{
		CheckBase:       core.NewCheckBase(CheckName),
		wmeta:           wmeta,
		tagger:          tagger,
		cfg:             cfg,
		gate:            gate,
		leader:          func() (bool, error) { return cluster.IsLeader(cfg) },
		cluster:         clusterNameAndID,
		cappedLevels:    map[string]bool{},
		taintedKAIPairs: map[string]bool{},
	}
}

// Configure checks that the feature is on and reads its settings.
func (c *Check) Configure(senderManager sender.SenderManager, integrationConfigDigest uint64, config, initConfig integration.Data, source string, provider string) error {
	c.BuildID(integrationConfigDigest, config, initConfig)
	if err := c.CommonConfigure(senderManager, initConfig, config, source, provider); err != nil {
		return err
	}

	if !c.cfg.GetBool("gpu_topology.enabled") || (!c.cfg.GetBool("cluster_agent.kueue.enabled") && !c.cfg.GetBool("cluster_agent.kai_scheduler.enabled")) {
		// The default conf is only scheduled when gpu_topology and a
		// scheduler are on (see the _gpu_topology identifier), so this is for
		// a hand-written config.
		return fmt.Errorf("%w: gpu_topology.enabled is off, or cluster_agent.kueue.enabled and cluster_agent.kai_scheduler.enabled are both off", check.ErrSkipCheckInstance)
	}
	// Without leader_election no replica is the leader and nothing is sent.
	// The kubeapiserver workloadmeta collector already logs it once at
	// startup ("gpu_topology requires leader_election"), so it isn't repeated
	// here.

	tolerations, err := assumedTolerations(c.cfg)
	if err != nil {
		log.Warnf("%s: ignoring gpu_topology.assumed_tolerations: %v", CheckName, err)
	}
	c.assumedTolerations = tolerations
	c.maxDomainsPerLevel = c.cfg.GetInt("gpu_topology.max_domains_per_level")
	c.nodePoolLabel = c.cfg.GetString("gpu_topology.kai.node_pool_label")
	return nil
}

// Run sends the metrics of every Kueue ResourceFlavor with a topology and of
// every (KAI Topology, node pool) pair, on the leader only, once the data is
// complete.
func (c *Check) Run() error {
	// Only the Cluster Agent registers the check, and its data is only in the
	// Cluster Agent workloadmeta: this guards against any other registration.
	if flavor.GetFlavor() != flavor.ClusterAgent {
		return nil
	}

	// A replica that doesn't know whether it is the leader behaves as a
	// follower. The error is the failure of the run, so it isn't logged too.
	leader, err := c.leader()
	if err != nil || !leader {
		return err
	}
	if !c.isSynced() {
		return nil
	}

	s, err := c.GetSender()
	if err != nil {
		return err
	}
	s.DisableDefaultHostname(true)
	defer s.Commit()

	emitter := &emitter{sender: s, common: c.commonTags(), maxDomainsPerLevel: c.maxDomainsPerLevel, capped: c.capLevel}
	for _, result := range c.compute() {
		emitter.emit(result)
	}
	return nil
}

// isSynced reads the gate and logs its changes.
func (c *Check) isSynced() bool {
	synced := c.gate != nil && c.gate.Synced()
	c.mu.Lock()
	defer c.mu.Unlock()
	if synced != c.synced {
		c.synced = synced
		if synced {
			log.Infof("%s: the workloadmeta stores are synced, sending metrics", CheckName)
		} else {
			log.Infof("%s: waiting for the workloadmeta stores to be synced before sending metrics", CheckName)
		}
	}
	return synced
}

// compute returns the engine result of every Kueue ResourceFlavor with a
// topology and of every (KAI Topology, node pool) pair known to workloadmeta.
func (c *Check) compute() []engine.Result {
	in := &inputs{wmeta: c.wmeta}
	results := c.computeKueue(in)
	results = append(results, c.computeKAI(in)...)
	for _, result := range results {
		for _, o := range result.Overcommits {
			log.Debugf("%s: node %s has %d %s allocated for %d allocatable", CheckName, o.Node, o.Allocated, o.Resource, o.Allocatable)
		}
	}
	return results
}

// inputs converts the workloadmeta nodes and pods once per run, and only
// when there is a topology to report.
type inputs struct {
	wmeta workloadmeta.Component
	nodes []engine.Node
	alloc engine.Allocations
	done  bool
}

func (in *inputs) get() ([]engine.Node, engine.Allocations) {
	if !in.done {
		in.done = true
		in.nodes = engineNodes(in.wmeta.ListKubernetesNodes())
		in.alloc = allocations(in.wmeta.ListKubernetesPods())
	}
	return in.nodes, in.alloc
}

// computeKueue returns the result of every Kueue ResourceFlavor with a
// topologyName, on the nodes its spec.nodeLabels select, with its
// tolerations.
func (c *Check) computeKueue(in *inputs) []engine.Result {
	topologies := map[string][]string{}
	for _, t := range c.wmeta.ListKubernetesKueueTopologies() {
		topologies[t.Name] = t.Levels
	}

	flavors := c.wmeta.ListKubernetesKueueResourceFlavors()
	slices.SortFunc(flavors, func(a, b *workloadmeta.KubernetesKueueResourceFlavor) int {
		return cmp.Compare(a.Name, b.Name)
	})

	var results []engine.Result
	for _, rf := range flavors {
		if rf.TopologyName == "" {
			continue
		}
		levels, found := topologies[rf.TopologyName]
		if !found || len(levels) == 0 {
			log.Debugf("%s: ResourceFlavor %s uses the unknown or empty Topology %s", CheckName, rf.Name, rf.TopologyName)
			continue
		}
		nodes, alloc := in.get()
		results = append(results, engine.Compute(engine.Topology{
			Scheduler:          schedulerKueue,
			Name:               rf.TopologyName,
			NodeGroup:          rf.Name,
			Levels:             levels,
			Tolerations:        tolerations(rf.Tolerations),
			AssumedTolerations: c.assumedTolerations,
		}, flavorNodes(nodes, rf.NodeAffinityLabels), alloc))
	}
	return results
}

// computeKAI returns the result of every (KAI Topology, node pool) pair where
// a GPU node of the pool has the Topology's coarsest level label. A KAI
// Topology doesn't name its nodes (jobs pick it), so this keeps the pairs that
// can place a job. KAI has no flavor tolerations: pods carry their own, so
// only the NoSchedule GPU resource taints and gpu_topology.assumed_tolerations
// are tolerated.
func (c *Check) computeKAI(in *inputs) []engine.Result {
	topologies := c.wmeta.ListKubernetesKAITopologies()
	if len(topologies) == 0 {
		return nil
	}
	slices.SortFunc(topologies, func(a, b *workloadmeta.KubernetesKAITopology) int {
		return cmp.Compare(a.Name, b.Name)
	})

	nodes, alloc := in.get()
	pools := nodePools(nodes, c.nodePoolLabel)
	poolNames := slices.Sorted(maps.Keys(pools))

	var results []engine.Result
	for _, t := range topologies {
		if len(t.Levels) == 0 {
			log.Debugf("%s: KAI Topology %s has no levels", CheckName, t.Name)
			continue
		}
		for _, pool := range poolNames {
			if !hasGPUNodeWithLabel(pools[pool], t.Levels[0]) {
				continue
			}
			// Every node of the pool is passed, not only those with the
			// Topology's labels: a mislabelled node must show as
			// missing_labels. So when KAI Topologies with different labels
			// share a pool, each counts the other's nodes as missing_labels.
			result := engine.Compute(engine.Topology{
				Scheduler:          schedulerKAI,
				Name:               t.Name,
				NodeGroup:          pool,
				Levels:             t.Levels,
				AssumedTolerations: c.assumedTolerations,
			}, pools[pool], alloc)
			c.logTaintedKAIPair(result, pools[pool])
			results = append(results, result)
		}
	}
	return results
}

// logTaintedKAIPair logs once, at info, when the GPU nodes of a (KAI
// Topology, node pool) pair that have its labels are all tainted: KAI has no
// flavor tolerations, so a pool taint every KAI job tolerates must be in
// gpu_topology.assumed_tolerations.
func (c *Check) logTaintedKAIPair(result engine.Result, nodes []engine.Node) {
	tainted, usable := 0, 0
	for _, n := range result.Nodes {
		switch n.State {
		case engine.NodeTainted:
			tainted += n.Count
		case engine.NodeInTopology:
			usable += n.Count
		}
	}
	key := result.Topology.Name + "/" + result.Topology.NodeGroup
	c.mu.Lock()
	defer c.mu.Unlock()
	if tainted == 0 || usable > 0 {
		delete(c.taintedKAIPairs, key)
		return
	}
	if !c.taintedKAIPairs[key] {
		c.taintedKAIPairs[key] = true
		log.Infof("%s: every usable GPU node of KAI node pool %s has a taint that isn't tolerated, so the KAI Topology %s has no capacity there; if the KAI jobs of the pool tolerate it, add it to gpu_topology.assumed_tolerations (taint keys: %v)", CheckName, result.Topology.NodeGroup, result.Topology.Name, untoleratedTaintKeys(nodes, result.Topology.Levels[0], c.assumedTolerations))
	}
}

// commonTags returns the tags of every series: the Cluster Agent global tags
// and the cluster tags, which the Cluster Agent doesn't add to the checks it
// runs itself (only the cluster check dispatcher does, for dispatched checks).
func (c *Check) commonTags() []string {
	var common []string
	if globalTags, err := c.tagger.GlobalTags(types.LowCardinality); err != nil {
		log.Debugf("%s: cannot get the global tags: %v", CheckName, err)
	} else {
		common = append(common, globalTags...)
	}

	name, id := c.cluster()
	if name == "" {
		c.mu.Lock()
		if !c.warnedNoClusterName {
			c.warnedNoClusterName = true
			log.Warnf("%s: the cluster name is unknown, so the metrics have no kube_cluster_name tag and topologies of the same name in different clusters can't be told apart; set cluster_name", CheckName)
		}
		c.mu.Unlock()
	} else {
		common = appendUnique(common, tags.KubeClusterName+":"+name)
		if tagName := c.cfg.GetString("cluster_checks.cluster_tag_name"); tagName != "" && !c.cfg.GetBool("disable_cluster_name_tag_key") {
			common = appendUnique(common, tagName+":"+name)
		}
	}
	if id != "" {
		common = appendUnique(common, tags.OrchClusterID+":"+id)
	}
	return common
}

// capLevel records whether a level has too many domains for the domain.gpus
// series, and logs it once.
func (c *Check) capLevel(key string, domains int, capped bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !capped {
		delete(c.cappedLevels, key)
		return
	}
	if !c.cappedLevels[key] {
		c.cappedLevels[key] = true
		log.Warnf("%s: %s has %d domains, more than gpu_topology.max_domains_per_level (%d): no gpu.scheduling.topology.domain.gpus series for it", CheckName, key, domains, c.maxDomainsPerLevel)
	}
}

// clusterNameAndID returns the kube_cluster_name and orch_cluster_id values,
// as the KSM check and the cluster check dispatcher do.
func clusterNameAndID() (string, string) {
	host, _ := hostname.Get(context.TODO())
	name := clustername.GetClusterNameTagValue(context.TODO(), host)
	id, err := clustername.GetClusterID()
	if err != nil {
		log.Debugf("%s: cannot get the cluster ID: %v", CheckName, err)
	}
	return name, id
}

// assumedTolerations reads gpu_topology.assumed_tolerations.
func assumedTolerations(cfg config.Component) ([]engine.Toleration, error) {
	var raw []struct {
		Key      string `mapstructure:"key"`
		Operator string `mapstructure:"operator"`
		Value    string `mapstructure:"value"`
		Effect   string `mapstructure:"effect"`
	}
	if err := structure.UnmarshalKey(cfg, "gpu_topology.assumed_tolerations", &raw); err != nil {
		return nil, err
	}
	tolerations := make([]engine.Toleration, 0, len(raw))
	for _, t := range raw {
		tolerations = append(tolerations, engine.Toleration{Key: t.Key, Operator: t.Operator, Value: t.Value, Effect: t.Effect})
	}
	return tolerations, nil
}

func appendUnique(list []string, tag string) []string {
	if slices.Contains(list, tag) {
		return list
	}
	return append(list, tag)
}
