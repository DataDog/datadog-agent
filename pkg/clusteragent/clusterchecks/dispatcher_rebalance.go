// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build clusterchecks

package clusterchecks

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"go.yaml.in/yaml/v3"

	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/integration"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/clusterchecks/types"
	"github.com/DataDog/datadog-agent/pkg/collector/check/defaults"
	checkid "github.com/DataDog/datadog-agent/pkg/collector/check/id"
	le "github.com/DataDog/datadog-agent/pkg/util/kubernetes/apiserver/leaderelection/metrics"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// moveCheck moves a config by its digest from a node to another
func (d *dispatcher) moveConfig(src, dest, digest string) error {
	if src == dest {
		return nil
	}

	log.Debugf("Moving config %s from %s to %s", digest, src, dest)

	d.store.Lock()
	defer d.store.Unlock()

	destNode, destFound := d.store.getNodeStore(dest)
	sourceNode, srcFound := d.store.getNodeStore(src)
	config, configFound := d.store.digestToConfig[digest]
	var instanceIDs []string
	for checkID, checkDigest := range d.store.idToDigest {
		if checkDigest == digest {
			instanceIDs = append(instanceIDs, string(checkID))
		}
	}

	if !destFound || !srcFound {
		log.Debugf("Nodes not found in store: %s, %s. Config %s will not move", src, dest, digest)
		return fmt.Errorf("node %s not found", src)
	}
	if !configFound {
		return fmt.Errorf("no config registered for digest %s", digest)
	}
	// The rebalance plan is computed from an earlier snapshot: the config may
	// have been unscheduled, re-dispatched or moved since.
	if current := d.store.digestToNode[digest]; current != src {
		return fmt.Errorf("config %s is on node %q, not %q", digest, current, src)
	}
	if len(instanceIDs) == 0 {
		return fmt.Errorf("no instances registered for digest %s", digest)
	}

	// Move per-instance runner stats
	var firstErr error
	movedAny := false
	for _, checkID := range instanceIDs {
		stats, err := sourceNode.GetRunnerStats(checkID)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		destNode.AddRunnerStats(checkID, stats)
		sourceNode.RemoveRunnerStats(checkID)
		movedAny = true
	}
	if !movedAny {
		log.Debugf("Cannot get runner stats on node %s for config %s; will not move", src, digest)
		return firstErr
	}

	// Reassign the config at the node level.
	d.store.digestToNode[digest] = dest

	sourceNode.Lock()
	sourceNode.removeConfig(digest, d.configCost(digest, config))
	sourceNode.Unlock()

	destNode.Lock()
	destNode.addConfig(config, d.configCost(digest, config))
	destNode.Unlock()

	// Re-key configsInfo from src to dest.
	for _, checkID := range instanceIDs {
		configsInfo.Delete(src, config.Name, checkID, le.JoinLeaderValue)
		configsInfo.Set(1.0, dest, config.Name, checkID, le.JoinLeaderValue)
	}

	log.Debugf("Config %s moved from %s to %s", digest, src, dest)
	return nil
}

func (d *dispatcher) rebalance(force bool) ([]types.RebalanceResponse, error) {
	if !d.rebalanceMu.TryLock() {
		return nil, types.ErrRebalanceInProgress
	}
	defer d.rebalanceMu.Unlock()

	span := tracer.StartSpan("cluster_checks.dispatcher.rebalance",
		tracer.ResourceName("rebalanceChecks"),
		tracer.SpanType("worker"))
	span.SetTag("force", force)
	defer span.Finish()

	result := d.rebalanceUsingUtilization(force)
	span.SetTag("checks_moved", len(result))
	return result, nil
}

// rebalanceUsingUtilization rebalances the cluster checks deployed in a cluster
// by taking into account the workers utilization of each runner.
//
// When all the workers of a runner are busy running checks (utilization = 1),
// they are not able to accept any new requests to run other checks. If other
// checks need to be run, the agent will be marked as unhealthy and the runner
// pod will be restarted shortly after. What we're trying to achieve is to avoid
// that situation by balancing the checks in a way that all the runners are at
// similar utilization level and none of them approaches a utilization of 1, if
// there's enough capacity in other runners.
//
// The implementation is a classical greedy algorithm. It sorts in descending
// order all the cluster checks by the number of workers that we think that they
// are going to require, and it goes one by one placing them in the runner with
// the lowest utilization. When there are several candidate runners, first, if
// the current node is among the candidates, it leaves the check there to avoid
// unnecessary check schedules and unschedules. If the current runner is not
// among the candidates, it chooses the runner that contains fewer checks.
//
// With cluster_checks.resource_balancing_enabled, checks that hold many
// Kubernetes objects (KSM and orchestrator) are placed before the others:
// memory is what limits them, so they go to the runner whose objects take the
// least of it, see costEstimator and rebalanceResources.
//
// Whatever the outcome, each runner left without any config then gets one from
// a runner that holds several, regardless of stickiness and of the minimum
// improvement required for a rebalance.
//
// To apply this algorithm we need the number of workers of each runner and the
// predicted number of workers that each check deployed in the cluster is going
// to require. The number of workers for each runner is fetched from the CLC
// API. The predicted number of workers of a check is calculated as follows:
// avg_execution_time / interval_execution_time. This means that a check that on
// average takes 3 seconds to run and needs to run every 15 seconds, is going to
// require 3/15=0.20 workers approximately. A check that takes longer to run
// than its defined interval, will be running all the time (approx.), so we
// consider that it requires a whole worker.
//
// Limitations and assumptions:
// - This function does not try to find the optimal solution, but in most cases
// it should find one that's good enough for our use case.
// - It assumes that the execution time of a check is more or less stable and
// can be predicted according to the average execution time of the last few
// runs.
// - It assumes that the checks running on the runners that are not cluster
// checks are not very costly. They're ignored by this function.
// - It can't predict the execution time of checks that are running for the
// first time. This could become a problem for checks that take too long.
func (d *dispatcher) rebalanceUsingUtilization(force bool) []types.RebalanceResponse {
	// Collect CLC runners stats and update cache before rebalancing
	d.updateRunnersStats()

	start := time.Now()
	defer func() {
		rebalancingDuration.Set(time.Since(start).Seconds(), le.JoinLeaderValue)
	}()

	currentConfigsDistribution := d.currentDistribution()
	if d.refreshEstimates(currentConfigsDistribution) {
		currentConfigsDistribution = d.currentDistribution()
	}
	d.updateConfigCosts()
	d.updateConfigResources(currentConfigsDistribution)

	// Partition configs into cohorts by runner group (the group claiming the
	// check, "" for general workers), and rebalance each cohort within its
	// own runners.
	cohorts := make(map[string]*cohort)
	d.store.RLock()
	for digest, config := range currentConfigsDistribution.configs {
		group := d.checkGroup[config.CheckName]
		c, ok := cohorts[group]
		if !ok {
			c = &cohort{group: group, runners: d.groupNodes(group), configs: make(map[string]*configStatus)}
			cohorts[group] = c
		}
		c.configs[digest] = config
	}
	d.store.RUnlock()

	var allMoves []types.RebalanceResponse
	for _, group := range slices.Sorted(maps.Keys(cohorts)) {
		if c := cohorts[group]; len(c.runners) > 0 { // no live runner: nothing to rebalance onto
			allMoves = append(allMoves, d.rebalanceCohort(force, currentConfigsDistribution, c)...)
		}
	}
	return allMoves
}

// cohort is the set of configs of one runner group, and the group's runners.
type cohort struct {
	group    string // "" for general workers
	runners  []string
	configs  map[string]*configStatus // configs with runner stats
	assigned map[string]string        // config digest -> runner, including configs without stats yet
}

// currentPlacement returns the distribution with each config on its current runner.
func (c *cohort) currentPlacement(workersPerRunner map[string]int, stickiness stickinessConfig) configsDistribution {
	distribution := newConfigsDistribution(workersPerRunner, stickiness)
	for digest, configInfo := range c.configs {
		distribution.addConfig(digest, configInfo.CheckName, configInfo.WorkersNeeded, configInfo.Runner, configInfo.Pinned)
		distribution.addResources(digest, configInfo.Resources)
	}
	return distribution
}

// fillEmptyRunners moves one config to each runner of the proposed distribution
// that has none, taken from the busiest runner that holds several, preferably
// one that fits in the empty runner. It returns the number of configs moved.
func (c *cohort) fillEmptyRunners(proposed configsDistribution) int {
	numConfigs := make(map[string]int, len(c.runners))
	for digest, runner := range c.assigned {
		if c.isMovable(digest) {
			runner = proposed.runnerForConfig(digest)
		}
		numConfigs[runner]++
	}
	movable := make(map[string][]string, len(c.runners)) // most expensive first
	for _, digest := range proposed.configsSortedByWorkersNeeded() {
		if c.isMovable(digest) {
			runner := proposed.runnerForConfig(digest)
			movable[runner] = append(movable[runner], digest)
		}
	}

	var empty []string
	for _, runner := range c.runners {
		if _, found := proposed.runners[runner]; found && numConfigs[runner] == 0 {
			empty = append(empty, runner)
		}
	}
	// Smallest first: larger runners have more configs that fit.
	slices.SortStableFunc(empty, func(a, b string) int {
		return cmp.Compare(proposed.runners[a].Workers, proposed.runners[b].Workers)
	})

	filled := 0
	for _, runner := range empty {
		capacity := float64(proposed.runners[runner].Workers)
		donor, index, donorFits := "", 0, false
		for _, candidate := range c.runners {
			digests := movable[candidate]
			if numConfigs[candidate] < 2 || len(digests) == 0 {
				continue
			}
			// Leave the most expensive config in place when there is a choice.
			i := min(1, len(digests)-1)
			for i < len(digests)-1 && proposed.configs[digests[i]].WorkersNeeded > capacity {
				i++
			}
			fits := proposed.configs[digests[i]].WorkersNeeded <= capacity
			busier := donor == "" || proposed.runners[candidate].utilization() > proposed.runners[donor].utilization()
			if (fits && !donorFits) || (fits == donorFits && busier) {
				donor, index, donorFits = candidate, i, fits
			}
		}
		if donor == "" {
			break
		}

		proposed.moveConfig(movable[donor][index], runner)
		movable[donor] = slices.Delete(movable[donor], index, index+1)
		numConfigs[donor]--
		numConfigs[runner]++
		filled++
	}
	return filled
}

// isMovable reports whether a config can be moved. It may have moved since the
// distribution was built.
func (c *cohort) isMovable(digest string) bool {
	config, found := c.configs[digest]
	return found && !config.Pinned && c.assigned[digest] == config.Runner
}

// rebalanceCohort rebalances one cohort's configs within its eligible runners.
func (d *dispatcher) rebalanceCohort(force bool, current configsDistribution, cohort *cohort) []types.RebalanceResponse {
	// Runners that joined after the current snapshot wait for the next rebalance.
	runners := make(map[string]int, len(cohort.runners))
	for _, r := range cohort.runners {
		if runnerStatus, found := current.runners[r]; found {
			runners[r] = runnerStatus.Workers
		}
	}

	cohort.assigned = make(map[string]string)
	d.store.RLock()
	for digest, runner := range d.store.digestToNode {
		if d.checkGroup[d.store.digestToConfig[digest].Name] == cohort.group {
			cohort.assigned[digest] = runner
		}
	}
	d.store.RUnlock()

	currentCohort := cohort.currentPlacement(runners, d.stickiness)
	baseline, resourcesMoved := d.rebalanceResources(force, cohort, runners)
	proposedCohort := newConfigsDistribution(runners, d.stickiness)

	// Baseline: each config on its runner, once resources are balanced.
	// Proposed: pinned configs and those that hold many resources stay, the rest
	// go greedily to the least busy eligible runner.
	for digest, configInfo := range baseline.configs {
		// Adding a runner of another group would make it a destination.
		if _, eligible := runners[configInfo.Runner]; !eligible {
			continue
		}
		// Configs that stay are placed first so the greedy pass accounts for their load.
		if configInfo.Pinned || configInfo.Resources >= minResources {
			proposedCohort.addConfig(digest, configInfo.CheckName, configInfo.WorkersNeeded, configInfo.Runner, configInfo.Pinned)
			proposedCohort.addResources(digest, configInfo.Resources)
		}
	}
	for _, digest := range baseline.configsSortedByWorkersNeeded() {
		configInfo := baseline.configs[digest]
		if configInfo.Pinned || configInfo.Resources >= minResources {
			continue
		}
		proposedCohort.addToLeastBusy(digest, configInfo.CheckName, configInfo.WorkersNeeded, configInfo.Runner, false)
	}

	currentStdDev, proposedStdDev := currentCohort.utilizationStdDev(), proposedCohort.utilizationStdDev()
	worthIt := force || rebalanceIsWorthIt(baseline, proposedCohort, d.rebalanceMinPercImprovement)
	if !worthIt {
		log.Debugf("Cohort rebalance not worth it (current stddev: %.3f, proposed: %.3f)", currentStdDev, proposedStdDev)
		proposedCohort = baseline
		proposedStdDev = proposedCohort.utilizationStdDev()
	}
	if filled := cohort.fillEmptyRunners(proposedCohort); filled > 0 {
		log.Debugf("Cohort rebalance: filling %d empty runners in runner group %q", filled, cmp.Or(cohort.group, "general"))
		proposedStdDev = proposedCohort.utilizationStdDev()
	} else if !worthIt && !resourcesMoved {
		setPredictedUtilization(currentCohort)
		return nil
	}

	moves := d.applyDistribution(proposedCohort, currentCohort)
	prefix := "Cohort rebalance: moved"
	if force {
		prefix = "Forced cohort rebalance: moved"
	}
	log.Infof("%s %d of %d checks in runner group %q on %d runners (stddev %.3f -> %.3f)", prefix, len(moves), len(proposedCohort.configs), cmp.Or(cohort.group, "general"), len(proposedCohort.runners), currentStdDev, proposedStdDev)
	setPredictedUtilization(proposedCohort)
	return moves
}

// minResources is the memory cost, in KB, below which a config is balanced by
// utilization, like the checks without cost, and the difference between two
// runners below which it isn't worth listing resources again.
const minResources = 10000

// rebalanceResources spreads the configs that hold many resources, the largest
// first, over the runners of a cohort. It returns the resulting placement, with
// the other configs on their current runner, and whether it differs from the
// current one.
func (d *dispatcher) rebalanceResources(force bool, cohort *cohort, runners map[string]int) (configsDistribution, bool) {
	current := cohort.currentPlacement(runners, d.stickiness)
	proposed := newConfigsDistribution(runners, d.stickiness)

	var digests []string
	misplaced := false
	for digest, config := range current.configs {
		if config.Resources >= minResources && cohort.isMovable(digest) {
			digests = append(digests, digest)
			if _, eligible := runners[config.Runner]; !eligible {
				misplaced = true
			}
		} else {
			proposed.addConfig(digest, config.CheckName, config.WorkersNeeded, config.Runner, config.Pinned)
			proposed.addResources(digest, config.Resources)
		}
	}
	if len(digests) == 0 {
		return current, false
	}
	slices.SortFunc(digests, func(a, b string) int {
		return cmp.Or(cmp.Compare(current.configs[b].Resources, current.configs[a].Resources), cmp.Compare(a, b))
	})
	moved := false
	for _, digest := range digests {
		config := current.configs[digest]
		runner := proposed.runnerWithFewestResources(config, current, runners)
		proposed.addConfig(digest, config.CheckName, config.WorkersNeeded, runner, false)
		proposed.addResources(digest, config.Resources)
		moved = moved || runner != config.Runner
	}

	fewest, most := current.resourcesRange()
	newFewest, newMost := proposed.resourcesRange()
	group := cmp.Or(cohort.group, "general")
	improves := func(proposed, current float64) bool {
		return proposed < current*(100-float64(d.rebalanceMinPercImprovement))/100
	}
	overloaded, newOverloaded := current.numRunnersWithHighUtilization(), proposed.numRunnersWithHighUtilization()
	worthIt := force || misplaced || newOverloaded < overloaded ||
		newOverloaded == overloaded &&
			(most-fewest >= minResources && improves(proposed.resourcesStdDev(), current.resourcesStdDev()) ||
				overloaded > 0 && improves(proposed.utilizationStdDev(), current.utilizationStdDev()))
	if !moved || !worthIt {
		log.Debugf("Resources of runner group %q stay as they are (per runner: %d to %d, proposed: %d to %d)", group, fewest, most, newFewest, newMost)
		return current, false
	}

	log.Infof("Balancing the resources of %d checks in runner group %q on %d runners (per runner: %d to %d -> %d to %d)", len(digests), group, len(runners), fewest, most, newFewest, newMost)
	return proposed, true
}

func (d *dispatcher) currentDistribution() configsDistribution {
	currentWorkersPerRunner := map[string]int{}

	d.store.RLock()
	defer d.store.RUnlock()

	for nodeName, nodeInfo := range d.store.nodes {
		currentWorkersPerRunner[nodeName] = nodeInfo.workers
	}

	// Only records the current placement: stickiness never applies.
	distribution := newConfigsDistribution(currentWorkersPerRunner, stickinessConfig{})

	instances := map[string]int{}                 // that report their resources
	resources := map[string]map[string]struct{}{} // that are reported
	sources := map[string]string{}                // runners whose stats are used

	// A runner can still report a config that was just moved away: only use
	// that report, on behalf of the new runner, when that one has none.
	for _, stale := range []bool{false, true} {
		for nodeName, nodeStoreInfo := range d.store.nodes {
			nodeStoreInfo.RLock()
			for checkID, stats := range nodeStoreInfo.clcRunnerStats {
				if !stats.IsClusterCheck {
					continue
				}

				// Group by digest so the algorithm operates on whole configs.
				// Skip checkIDs the dispatcher doesn't own.
				digest, ok := d.store.idToDigest[checkid.ID(checkID)]
				if !ok {
					log.Debugf("No digest registered for check ID %s on node %s; skipping in distribution", checkID, nodeName)
					continue
				}
				assigned := d.store.digestToNode[digest]
				if assigned == "" || (assigned != nodeName) != stale {
					continue
				}
				if source, found := sources[digest]; found && source != nodeName {
					continue
				}
				sources[digest] = nodeName
				conf := d.store.digestToConfig[digest]

				workersNeeded := checkWorkersNeeded(checkID, conf, stats)
				cost := d.resourceCost(conf.Name, stats.ResourceCounts)

				// Pin if the check is explicitly excluded from rebalancing or if
				// this instance has no execution time and holds few resources.
				// A config that was just moved stays until its new runner reports it.
				_, excluded := d.excludedChecksFromDispatching[conf.Name]
				pinned := excluded || stale || (workersNeeded == 0 && cost < minResources)

				distribution.addConfig(digest, conf.Name, workersNeeded, assigned, pinned)
				distribution.addResources(digest, cost)
				if len(stats.ResourceCounts) > 0 {
					instances[digest]++
					if resources[digest] == nil {
						resources[digest] = map[string]struct{}{}
					}
					for resource := range stats.ResourceCounts {
						resources[digest][resource] = struct{}{}
					}
				}
			}
			nodeStoreInfo.RUnlock()
		}
	}
	for digest, config := range distribution.configs {
		conf := d.store.digestToConfig[digest]
		estimate := d.store.estimates[digest]
		unreported := maps.Clone(estimate.counts)
		maps.DeleteFunc(unreported, func(resource string, _ int) bool {
			_, found := resources[digest][resource]
			return found
		})
		missing := d.resourceCost(conf.Name, unreported)
		if instances[digest] < len(conf.Instances) {
			missing = max(missing, estimate.cost-config.Resources)
		}
		config.Reported = instances[digest] > 0
		config.Estimated = !config.Reported || missing > 0
		if missing > 0 {
			distribution.addResources(digest, missing)
		}
	}
	// Configs that no runner reports at all still take memory where they are.
	for digest, nodeName := range d.store.digestToNode {
		conf := d.store.digestToConfig[digest]
		if _, found := distribution.configs[digest]; found {
			continue
		}
		if resources := d.configResources(digest, conf); resources > 0 {
			distribution.addConfig(digest, conf.Name, 0, nodeName, true)
			distribution.configs[digest].Estimated = true
			distribution.addResources(digest, resources)
		}
	}

	return distribution
}

// checkWorkersNeeded returns the share of a worker that a check instance uses.
func checkWorkersNeeded(checkID string, conf integration.Config, stats types.CLCRunnerStats) float64 {
	minCollectionInterval := defaults.DefaultCheckInterval
	if len(conf.Instances) > 0 {
		commonOptions := integration.CommonInstanceConfig{}
		err := yaml.Unmarshal(conf.Instances[0], &commonOptions)
		if err != nil {
			log.Errorf("error getting min collection interval for check ID %s: %v", checkID, err)
		} else if commonOptions.MinCollectionInterval != 0 {
			minCollectionInterval = time.Duration(commonOptions.MinCollectionInterval) * time.Second
		}
	}

	workersNeeded := (float64)(stats.AverageExecutionTime) / (float64)(minCollectionInterval.Milliseconds())
	return min(workersNeeded, 1)
}

// updateConfigCosts saves the measured cost of each config, used to place new
// configs until the next rebalance.
func (d *dispatcher) updateConfigCosts() {
	configCost, medianCost := d.measureConfigCosts()

	d.store.Lock()
	defer d.store.Unlock()
	d.store.configCost = configCost
	d.store.medianCost = medianCost
	for _, node := range d.store.nodes {
		node.workersUsed = 0
		for digest, config := range node.digestToConfig {
			node.workersUsed += d.configCost(digest, config)
		}
	}
}

// minCheckCost is the placement cost of checks too fast for their execution
// time, in whole milliseconds, to be measured. At zero cost, a batch of them
// would all go to the same runner.
var minCheckCost = 1 / float64(defaults.DefaultCheckInterval.Milliseconds())

// measureConfigCosts returns the cost of each config with runner stats, and the
// median cost per instance of each runner group. Instances that haven't run yet
// count as the median.
func (d *dispatcher) measureConfigCosts() (configCost, medianCost map[string]float64) {
	d.store.RLock()
	defer d.store.RUnlock()

	configCost = make(map[string]float64)
	measuredInstances := make(map[string]int)
	groupCosts := make(map[string][]float64)
	for nodeName, node := range d.store.nodes {
		node.RLock()
		for checkID, stats := range node.clcRunnerStats {
			digest, found := d.store.idToDigest[checkid.ID(checkID)]
			// A runner can still report a config that was just moved away.
			if !found || d.store.digestToNode[digest] != nodeName {
				continue
			}
			if stats.AverageExecutionTime == 0 && stats.TotalRuns == 0 {
				continue
			}
			config := d.store.digestToConfig[digest]
			cost := max(checkWorkersNeeded(checkID, config, stats), minCheckCost)
			configCost[digest] += cost
			measuredInstances[digest]++
			group := d.checkGroup[config.Name]
			groupCosts[group] = append(groupCosts[group], cost)
		}
		node.RUnlock()
	}

	medianCost = make(map[string]float64, len(groupCosts))
	for group, costs := range groupCosts {
		slices.Sort(costs)
		medianCost[group] = (costs[(len(costs)-1)/2] + costs[len(costs)/2]) / 2
	}
	for digest, measured := range measuredInstances {
		config := d.store.digestToConfig[digest]
		missing := max(len(config.Instances)-measured, 0)
		configCost[digest] += float64(missing) * medianCost[d.checkGroup[config.Name]]
	}
	return configCost, medianCost
}

// configCost returns the workers a config needs: measured by the last
// rebalance, or else estimated from the median instance of its runner group.
// The store must be read-locked.
func (d *dispatcher) configCost(digest string, config integration.Config) float64 {
	if cost, measured := d.store.configCost[digest]; measured {
		return cost
	}
	return d.store.medianCost[d.checkGroup[config.Name]] * float64(max(len(config.Instances), 1))
}

// updateConfigResources saves the resources of each config that reports some,
// used to place configs until the next rebalance. The others keep their estimate.
func (d *dispatcher) updateConfigResources(distribution configsDistribution) {
	configResources := make(map[string]int)
	byCheck := make(map[string][]int)
	for digest, config := range distribution.configs {
		if !config.Reported {
			continue
		}
		configResources[digest] = config.Resources
		if config.Resources > 0 {
			byCheck[config.CheckName] = append(byCheck[config.CheckName], config.Resources)
		}
	}
	medianResources := make(map[string]int, len(byCheck))
	for checkName, resources := range byCheck {
		slices.Sort(resources)
		medianResources[checkName] = resources[len(resources)/2]
	}

	d.store.Lock()
	defer d.store.Unlock()
	d.store.configResources = configResources
	d.store.medianResources = medianResources
}

// configResources returns the resources a config holds: reported at the last
// rebalance, or else estimated. While the estimate is incomplete, it's at least
// the median of the configs of the same check. The store must be read-locked.
func (d *dispatcher) configResources(digest string, config integration.Config) int {
	if resources, reported := d.store.configResources[digest]; reported {
		return resources
	}
	estimate := d.store.estimates[digest]
	if _, measured := d.store.configCost[digest]; estimate.complete || measured {
		return estimate.cost
	}
	return max(estimate.cost, d.store.medianResources[config.Name])
}

func (d *dispatcher) applyDistribution(proposedDistribution configsDistribution, currentDistribution configsDistribution) []types.RebalanceResponse {
	var checksMoved []types.RebalanceResponse

	for digest, config := range proposedDistribution.configs {
		currentNode := currentDistribution.runnerForConfig(digest)
		proposedNode := config.Runner

		if proposedNode == currentNode {
			continue
		}

		rebalancingDecisions.Inc(le.JoinLeaderValue)

		err := d.moveConfig(currentNode, proposedNode, digest)
		if err != nil {
			log.Warnf("Cannot move config %s: %v", digest, err)
			continue
		}

		successfulRebalancing.Inc(le.JoinLeaderValue)

		checksMoved = append(
			checksMoved,
			types.RebalanceResponse{
				Digest:         digest,
				CheckName:      config.CheckName,
				SourceNodeName: currentNode,
				DestNodeName:   proposedNode,
			},
		)
	}

	return checksMoved
}

func setPredictedUtilization(distribution configsDistribution) {
	for runnerName, runnerStatus := range distribution.runners {
		predictedUtilization.Set(runnerStatus.utilization(), runnerName, le.JoinLeaderValue)
	}
}

func rebalanceIsWorthIt(currentDistribution configsDistribution, proposedDistribution configsDistribution, minPercImprovement int) bool {
	// If the current utilization stddev is already good enough, consider that
	// rescheduling checks is not worth it, unless the new distribution has
	// fewer runners with a high utilization or leaves fewer runners empty.
	if currentDistribution.utilizationStdDev() < 0.1 {
		return proposedDistribution.numRunnersWithHighUtilization() < currentDistribution.numRunnersWithHighUtilization() ||
			proposedDistribution.numEmptyRunners() < currentDistribution.numEmptyRunners()
	}

	maxStdDevAccepted := currentDistribution.utilizationStdDev() * ((100 - float64(minPercImprovement)) / 100)
	return proposedDistribution.utilizationStdDev() < maxStdDevAccepted
}
