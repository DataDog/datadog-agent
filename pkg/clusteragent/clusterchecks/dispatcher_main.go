// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build clusterchecks

package clusterchecks

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"

	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/integration"
	tagger "github.com/DataDog/datadog-agent/comp/core/tagger/def"
	"github.com/DataDog/datadog-agent/comp/core/tagger/tags"
	"github.com/DataDog/datadog-agent/comp/core/tagger/types"
	workloadfilter "github.com/DataDog/datadog-agent/comp/core/workloadfilter/def"
	healthplatformdef "github.com/DataDog/datadog-agent/comp/healthplatform/store/def"
	cctypes "github.com/DataDog/datadog-agent/pkg/clusteragent/clusterchecks/types"
	"github.com/DataDog/datadog-agent/pkg/config/model"
	pkgconfigsetup "github.com/DataDog/datadog-agent/pkg/config/setup"
	"github.com/DataDog/datadog-agent/pkg/config/structure"
	"github.com/DataDog/datadog-agent/pkg/status/health"
	"github.com/DataDog/datadog-agent/pkg/util/clusteragent"
	"github.com/DataDog/datadog-agent/pkg/util/hostname"
	le "github.com/DataDog/datadog-agent/pkg/util/kubernetes/apiserver/leaderelection/metrics"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/clustername"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// clusterAgentOnlyChecks monitor their own process, so they are never dispatched.
var clusterAgentOnlyChecks = map[string]struct{}{
	"agentprofiling": {},
}

// toSet builds a lookup set from a config-provided string slice, returning
// nil for an empty slice instead of allocating an empty map.
func toSet(items []string) map[string]struct{} {
	if len(items) == 0 {
		return nil
	}
	set := make(map[string]struct{}, len(items))
	for _, item := range items {
		set[item] = struct{}{}
	}
	return set
}

// dispatcher holds the management logic for cluster-checks
type dispatcher struct {
	store                            *clusterStore
	nodeExpirationSeconds            int64
	unscheduledCheckThresholdSeconds int64
	extraTags                        []string
	clcRunnersClient                 clusteragent.CLCRunnerClientInterface
	advancedDispatching              atomic.Bool
	advancedDispatchingOffReason     atomic.Pointer[string]
	excludedChecks                   map[string]struct{}
	excludedChecksFromDispatching    map[string]struct{}
	rebalancingPeriod                time.Duration
	rebalanceMinPercImprovement      int
	stickiness                       stickinessConfig
	rebalanceMu                      sync.Mutex // the ticker and the rebalance API can run concurrently
	// runnerJoined signals run that a runner registered after warmup, so
	// shards stacked while it was away can be spread without waiting for
	// the next periodic rebalance.
	runnerJoined       chan struct{}
	shardingStrategies []shardingStrategy
	shards             *shardTracker
	// checkGroup maps each check claimed by a runner group to
	// that group; runnerGroups is the set of declared groups.
	checkGroup   map[string]string
	runnerGroups map[string]struct{}
	// healthPlatform reports/resolves the "missing cluster check runners"
	// health issue. It is nil when health platform reporting is unavailable
	// (e.g. the cloudfoundry cluster agent or unit tests).
	healthPlatform healthplatformdef.Component
	// reportedMissingRunnerIDs holds the issue ids this leader reported during the
	// current term. ReportIssue is asynchronous, so a report may not yet appear in
	// the store's active-id index when we clean up; resolving these alongside the
	// indexed ids guarantees a resolve is queued after each report. Only accessed
	// from the dispatch goroutine (report in run()'s loop; teardown after it stops).
	reportedMissingRunnerIDs map[string]struct{}
	// namespaceLoad merges the namespace load reported by hash-sharded KSM
	// runners. It is nil in tests that build a bare dispatcher.
	namespaceLoad *namespaceLoadStore
}

// runnerGroup is an entry of cluster_checks.runner_groups.
type runnerGroup struct {
	Name   string   `mapstructure:"name"`
	Checks []string `mapstructure:"checks"`
}

// loadRunnerGroups reads cluster_checks.runner_groups. An invalid setting
// disables runner groups.
func loadRunnerGroups(cfg model.Reader) (checkGroup map[string]string, runnerGroups map[string]struct{}) {
	var groups []runnerGroup
	if err := structure.UnmarshalKey(cfg, "cluster_checks.runner_groups", &groups, structure.ErrorUnused); err != nil {
		log.Errorf("Ignoring invalid cluster_checks.runner_groups: %v", err)
		return nil, nil
	}
	return parseRunnerGroups(groups)
}

// parseRunnerGroups maps each claimed check to its runner group. A check
// claimed by several groups stays with the first one listed.
func parseRunnerGroups(groups []runnerGroup) (checkGroup map[string]string, runnerGroups map[string]struct{}) {
	if len(groups) == 0 {
		return nil, nil
	}

	checkGroup = make(map[string]string)
	runnerGroups = make(map[string]struct{}, len(groups))
	for _, group := range groups {
		if group.Name == "" {
			log.Errorf("Ignoring cluster_checks.runner_groups entry without a name")
			continue
		}
		if _, dup := runnerGroups[group.Name]; dup {
			log.Errorf("Ignoring duplicate cluster_checks.runner_groups entry %q", group.Name)
			continue
		}
		runnerGroups[group.Name] = struct{}{}
		for _, check := range group.Checks {
			if owner, claimed := checkGroup[check]; claimed {
				log.Errorf("Check %q is claimed by cluster checks runner groups %q and %q: keeping %q", check, owner, group.Name, owner)
				continue
			}
			checkGroup[check] = group.Name
		}
	}
	log.Infof("Cluster checks runner groups: %+v", groups)
	return checkGroup, runnerGroups
}

func newDispatcher(tagger tagger.Component, healthPlatform healthplatformdef.Component) *dispatcher {
	d := &dispatcher{
		store:                    newClusterStore(),
		shards:                   newShardTracker(),
		runnerJoined:             make(chan struct{}, 1),
		healthPlatform:           healthPlatform,
		reportedMissingRunnerIDs: make(map[string]struct{}),
		namespaceLoad:            newNamespaceLoadStore(),
	}
	d.nodeExpirationSeconds = pkgconfigsetup.Datadog().GetInt64("cluster_checks.node_expiration_timeout")
	d.unscheduledCheckThresholdSeconds = pkgconfigsetup.Datadog().GetInt64("cluster_checks.unscheduled_check_threshold")

	if d.unscheduledCheckThresholdSeconds < d.nodeExpirationSeconds {
		log.Warnf("The unscheduled_check_threshold value should be larger than node_expiration_timeout, setting it to the same value")
		d.unscheduledCheckThresholdSeconds = d.nodeExpirationSeconds
	}

	// Attach the cluster agent's global tags to all dispatched checks
	// as defined in the tagger's workloadmeta collector
	var err error
	d.extraTags, err = tagger.GlobalTags(types.LowCardinality)
	if err != nil {
		log.Warnf("Cannot get global tags from the tagger: %v", err)
	} else {
		log.Debugf("Adding global tags to cluster check dispatcher: %v", d.extraTags)
	}

	hname, _ := hostname.Get(context.TODO())
	clusterTagValue := clustername.GetClusterName(context.TODO(), hname)
	clusterTagName := pkgconfigsetup.Datadog().GetString("cluster_checks.cluster_tag_name")
	if clusterTagValue != "" {
		if clusterTagName != "" && !pkgconfigsetup.Datadog().GetBool("disable_cluster_name_tag_key") {
			d.extraTags = append(d.extraTags, clusterTagName+":"+clusterTagValue)
			log.Info("Adding both tags cluster_name and kube_cluster_name. You can use 'disable_cluster_name_tag_key' in the Agent config to keep the kube_cluster_name tag only")
		}
		d.extraTags = append(d.extraTags, tags.KubeClusterName+":"+clusterTagValue)
	}

	clusterIDTagValue, err := clustername.GetClusterID()
	if err != nil {
		log.Warnf("Failed to get cluster ID: %v", err)
	}
	if clusterIDTagValue != "" {
		d.extraTags = append(d.extraTags, tags.OrchClusterID+":"+clusterIDTagValue)
	}

	d.checkGroup, d.runnerGroups = loadRunnerGroups(pkgconfigsetup.Datadog())

	// These options will almost always be empty
	d.excludedChecks = toSet(pkgconfigsetup.Datadog().GetStringSlice("cluster_checks.exclude_checks"))
	d.excludedChecksFromDispatching = toSet(pkgconfigsetup.Datadog().GetStringSlice("cluster_checks.exclude_checks_from_dispatching"))

	ksmShardingEnabled := pkgconfigsetup.Datadog().GetBool("cluster_checks.ksm_sharding_enabled")
	if ksmShardingEnabled {
		// KSM sharding configuration notes:
		// - Namespace labels/annotations as tags require GLOBAL config (kubernetes_resources_labels_as_tags)
		// - Check-specific labels_as_tags in KSM config is NOT supported with sharding
		// - Sharding also breaks check-specific label_joins across different resource types
		log.Info("KSM sharding enabled. For namespace labels/annotations as tags, check-specific config (labels_as_tags in KSM config) is not supported with sharding - use global kubernetes_resources_labels_as_tags instead.")
		log.Warn("KSM sharding can separate pod and node collectors, preventing node-to-pod label joins. Pod metrics may lose node-derived tags: kube_region, kube_zone, container_runtime_version, kernel_version, kubelet_version, os_image, and configured node label/annotation tags. " +
			"Running a separate KSM instance with pod_collection_mode: node_kubelet on each node Agent can retain host-level tags for locally collected pod metrics, but does not restore node-to-pod label joins.")
	}

	// An instance declaring shard_criteria gets hash sharding; otherwise it can
	// use resource-group sharding. Both KSM strategies precede generic instance
	// sharding, but are mutually exclusive with each other.
	ksmHashSharding := newKSMHashShardingManager(ksmShardingEnabled)
	ksmSharding := newKSMShardingManager(ksmShardingEnabled)

	instanceShardingEnabled := pkgconfigsetup.Datadog().GetBool("cluster_checks.instance_sharding_enabled")
	excludedInstanceShardingChecks := toSet(pkgconfigsetup.Datadog().GetStringSlice("cluster_checks.instance_sharding_exclude_checks"))
	instanceSharding := newInstanceShardingManager(instanceShardingEnabled, excludedInstanceShardingChecks)

	d.shardingStrategies = []shardingStrategy{ksmHashSharding, ksmSharding, instanceSharding}

	d.rebalancingPeriod = pkgconfigsetup.Datadog().GetDuration("cluster_checks.rebalance_period")
	d.rebalanceMinPercImprovement = pkgconfigsetup.Datadog().GetInt("cluster_checks.rebalance_min_percentage_improvement")
	d.stickiness = stickinessConfig{
		enabled:    pkgconfigsetup.Datadog().GetBool("cluster_checks.stickiness_enabled"),
		factor:     pkgconfigsetup.Datadog().GetFloat64("cluster_checks.stickiness_factor"),
		upperLimit: pkgconfigsetup.Datadog().GetFloat64("cluster_checks.stickiness_upper_limit"),
		lowerLimit: pkgconfigsetup.Datadog().GetFloat64("cluster_checks.stickiness_lower_limit"),
	}
	advancedDispatchingEnabled := pkgconfigsetup.Datadog().GetBool("cluster_checks.advanced_dispatching_enabled")
	if !advancedDispatchingEnabled {
		d.setAdvancedDispatchingOffReason("disabled by cluster_checks.advanced_dispatching_enabled")
		return d
	}

	d.clcRunnersClient, err = clusteragent.GetCLCRunnerClient()
	if err != nil {
		log.Warnf("Cannot create CLC runners client, advanced dispatching will be disabled: %v", err)
		d.setAdvancedDispatchingOffReason(fmt.Sprintf("the cluster check runners client is unavailable: %v", err))
	} else {
		d.advancedDispatching.Store(true)
	}

	return d
}

// Stop implements the scheduler.Scheduler interface
// no-op for now
func (d *dispatcher) Stop() {
}

// ExclusionScopes implements scheduler.Scheduler#ExclusionScopes.
func (d *dispatcher) ExclusionScopes() []workloadfilter.Scope {
	return []workloadfilter.Scope{workloadfilter.MetricsFilter}
}

// Schedule implements the scheduler.Scheduler interface
func (d *dispatcher) Schedule(configs []integration.Config) {
	var failedConfigs, excludedConfigs int
	span := tracer.StartSpan("cluster_checks.dispatcher.schedule",
		tracer.ResourceName("scheduleConfigs"),
		tracer.SpanType("worker"))
	span.SetTag("config_count", len(configs))
	checkNames := make([]string, 0, len(configs))
	for _, c := range configs {
		checkNames = append(checkNames, c.Name)
	}
	span.SetTag("check_names", strings.Join(checkNames, ","))
	defer func() {
		span.SetTag("excluded_configs", excludedConfigs)
		span.SetTag("failed_configs", failedConfigs)
		if failedConfigs > 0 {
			span.SetTag("error", true)
		}
		span.Finish()
	}()

	for _, c := range configs {
		if _, found := d.excludedChecks[c.Name]; found {
			log.Infof("Excluding check due to config: %s", c.Name)
			excludedConfigs++
			continue
		}

		if !c.ClusterCheck {
			continue // Ignore non cluster-check configs
		}

		if _, found := clusterAgentOnlyChecks[c.Name]; found {
			log.Warnf("Not dispatching %s: it can only run on the Cluster Agent, remove cluster_check: true from its configuration", c.Name)
			excludedConfigs++
			continue
		}

		if c.HasFilter(workloadfilter.MetricsFilter) || c.HasFilter(workloadfilter.GlobalFilter) {
			log.Debugf("Config %s is filtered out for metrics collection, ignoring it", c.Name)
			continue
		}

		if c.NodeName != "" {
			// An endpoint check backed by a pod
			patched, err := d.patchEndpointsConfiguration(c)
			if err != nil {
				log.Warnf("Cannot patch endpoint configuration %s: %s", c.Digest(), err)
				failedConfigs++
				continue
			}
			d.addEndpointConfig(patched, c.NodeName)
			continue
		}

		if shards, handled := d.prepareShardSchedule(c); handled {
			for _, patched := range shards {
				d.add(patched)
			}
			continue
		}

		patched, err := d.patchConfiguration(c)
		if err != nil {
			log.Warnf("Cannot patch configuration %s: %s", c.Digest(), err)
			failedConfigs++
			continue
		}
		d.add(patched)
	}
}

// Unschedule implements the scheduler.Scheduler interface
func (d *dispatcher) Unschedule(configs []integration.Config) {
	var failedConfigs int
	span := tracer.StartSpan("cluster_checks.dispatcher.unschedule",
		tracer.ResourceName("unscheduleConfigs"),
		tracer.SpanType("worker"))
	span.SetTag("config_count", len(configs))
	defer func() {
		span.SetTag("failed_configs", failedConfigs)
		if failedConfigs > 0 {
			span.SetTag("error", true)
		}
		span.Finish()
	}()

	for _, c := range configs {
		if !c.ClusterCheck {
			continue // Ignore non cluster-check configs
		}

		if _, found := clusterAgentOnlyChecks[c.Name]; found {
			continue
		}

		if c.NodeName != "" {
			patched, err := d.patchEndpointsConfiguration(c)
			if err != nil {
				log.Warnf("Cannot patch endpoint configuration %s: %s", c.Digest(), err)
				failedConfigs++
				continue
			}
			d.removeEndpointConfig(patched, c.NodeName)
			continue
		}

		if digests, handled := d.prepareShardUnschedule(c); handled {
			for _, digest := range digests {
				d.removeConfig(digest)
			}
			continue
		}

		patched, err := d.patchConfiguration(c)
		if err != nil {
			log.Warnf("Cannot patch configuration %s: %s", c.Digest(), err)
			failedConfigs++
			continue
		}
		d.removeConfig(patched.Digest())
	}
}

// dispatchDangling places dangling configs on eligible nodes. The store stays
// locked throughout so that a concurrent Unschedule can't be undone.
func (d *dispatcher) dispatchDangling() {
	d.store.Lock()
	defer d.store.Unlock()

	for digest, c := range d.store.danglingConfigs {
		target, anyNode := d.getNodeForConfig(c.config)
		if target == "" {
			log.Warnf("No eligible node to dispatch %s:%s on, will retry later", c.config.Name, digest)
			if anyNode {
				configsNoEligibleWorker.Inc(le.JoinLeaderValue)
			}
			continue
		}
		log.Infof("Dispatching dangling configuration %s:%s to node %s", c.config.Name, digest, target)
		d.addConfigLocked(c.config, target)
		d.deleteDangling([]string{digest})
	}
}

// add stores and delegates a given configuration
func (d *dispatcher) add(config integration.Config) bool {
	// Pick and place under one lock: a node expired in between would
	// otherwise be recreated by addConfig, without IP or heartbeat.
	d.store.Lock()
	target, anyNode := d.getNodeForConfig(config)
	added := d.addConfigLocked(config, target)
	d.store.Unlock()

	if target == "" {
		log.Warnf("No eligible node to dispatch %s:%s on, will retry later", config.Name, config.Digest())
		if anyNode {
			configsNoEligibleWorker.Inc(le.JoinLeaderValue)
		}
	} else {
		log.Infof("Dispatching configuration %s:%s to node %s", config.Name, config.Digest(), target)
	}

	return added
}

// reset empties the store and resets all states
func (d *dispatcher) reset() {
	// clean up shards because if this pod becomes a leader again
	// it should reschedule the check
	d.shards.reset()

	d.store.Lock()
	defer d.store.Unlock()
	d.store.reset()
}

// scanUnscheduledChecks scans the store for configs that have been
// unscheduled for longer than the unscheduledCheckThresholdSeconds
func (d *dispatcher) scanUnscheduledChecks() {
	d.store.Lock()
	defer d.store.Unlock()

	for _, c := range d.store.danglingConfigs {
		if !c.unscheduledCheck && c.isStuckScheduling(d.unscheduledCheckThresholdSeconds) {
			log.Warnf("Detected unscheduled check config. Name:%s, Source:%s", c.config.Name, c.config.Source)
			c.unscheduledCheck = true
			unscheduledCheck.Inc(le.JoinLeaderValue, c.config.Name, c.config.Source)
		}
	}
}

// logWarmupSummary logs the nodes seen by the leader at the end of the warmup phase.
func (d *dispatcher) logWarmupSummary() {
	clcCount, nodeAgentCount := d.store.countNodeTypes()
	log.Infof("Warmup summary: %d nodes registered (%d CLC runners, %d node agents)",
		clcCount+nodeAgentCount, clcCount, nodeAgentCount)
}

// updateAdvancedDispatchingMode checks if any node agents are in the pool
// and disables advanced dispatching if found
func (d *dispatcher) updateAdvancedDispatchingMode() {
	if !d.advancedDispatching.Load() {
		return
	}

	d.store.RLock()
	defer d.store.RUnlock()

	// Check if any node agents are in the pool
	hasNodeAgent := false
	for _, node := range d.store.nodes {
		node.RLock()
		nodetype := node.nodetype
		node.RUnlock()
		if nodetype == cctypes.NodeTypeNodeAgent {
			hasNodeAgent = true
			break
		}
	}

	if hasNodeAgent {
		d.disableAdvancedDispatching()
	}
}

// disableAdvancedDispatching disables advanced dispatching mode
func (d *dispatcher) disableAdvancedDispatching() {
	if d.advancedDispatching.CompareAndSwap(true, false) {
		log.Info("Node agents detected in cluster check pool, disabling advanced dispatching")
		d.setAdvancedDispatchingOffReason("node agents joined the cluster checks pool")
	}
}

func (d *dispatcher) setAdvancedDispatchingOffReason(reason string) {
	d.advancedDispatchingOffReason.Store(&reason)
}

// run is the main management goroutine for the dispatcher
func (d *dispatcher) run(ctx context.Context) {
	d.store.Lock()
	d.store.active = true
	d.store.Unlock()

	healthProbe := health.RegisterLiveness("clusterchecks-dispatch")
	defer health.Deregister(healthProbe) //nolint:errcheck

	cleanupTicker := time.NewTicker(time.Duration(d.nodeExpirationSeconds/2) * time.Second)
	defer cleanupTicker.Stop()

	rebalanceTicker := time.NewTicker(d.rebalancingPeriod)
	defer rebalanceTicker.Stop()

	unscheduledCheckTicker := time.NewTicker(time.Duration(d.unscheduledCheckThresholdSeconds) * time.Second)
	defer unscheduledCheckTicker.Stop()

	// Give nodes a chance to (re-)report before evaluating runner health: the
	// first tick fires one node-expiration window after warmup completes.
	runnersHealthTicker := time.NewTicker(time.Duration(d.nodeExpirationSeconds) * time.Second)
	defer runnersHealthTicker.Stop()

	// Armed when a runner joins; waits one node-expiration window so that
	// runners restarting together are all registered before shards move.
	var spreadShards <-chan time.Time

	for {
		select {
		case <-ctx.Done():
			return
		case <-d.runnerJoined:
			if spreadShards == nil {
				spreadShards = time.After(time.Duration(d.nodeExpirationSeconds) * time.Second)
			}
		case <-spreadShards:
			spreadShards = nil
			if d.advancedDispatching.Load() && d.shardsStacked() {
				log.Info("Shards of one config share a runner while another runner has room, rebalancing")
				if _, err := d.rebalance(false); err != nil {
					log.Infof("Skipping shard-spreading rebalance: %v", err)
				}
			}
		case <-healthProbe.C:
			// This goroutine might hang if the store is deadlocked during a cleanup
		case <-cleanupTicker.C:
			// Expire old nodes, orphaned configs are moved to dangling
			d.expireNodes()

			// Re-dispatch dangling configs
			if d.shouldDispatchDangling() {
				d.dispatchDangling()
			}
		case <-unscheduledCheckTicker.C:
			// Check for configs that have been dangling longer than expected
			d.scanUnscheduledChecks()
		case <-rebalanceTicker.C:
			if d.advancedDispatching.Load() {
				if _, err := d.rebalance(false); err != nil {
					log.Infof("Skipping periodic rebalance: %v", err)
				}
			}
		case <-runnersHealthTicker.C:
			// Report/resolve the missing cluster check runners health issue
			d.checkCLCRunnersHealth()
		}
	}
}
