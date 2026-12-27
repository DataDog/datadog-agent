// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build clusterchecks

package clusterchecks

import (
	"math"
	"sort"

	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// configStatus is one config's entry in a distribution.
// WorkersNeeded is summed across the config's instances.
// Pinned configs are kept on their current runner during rebalancing.
type configStatus struct {
	WorkersNeeded float64
	Runner        string
	CheckName     string
	Pinned        bool
}

// runnerStatus represents the status of a check runner
type runnerStatus struct {
	Workers     int
	WorkersUsed float64
	// Note: this is different from the number of configs
	// because a config can contain multiple check instances
	NumChecks int
}

func (ns runnerStatus) utilization() float64 {
	if ns.Workers == 0 {
		return 0
	}

	return ns.WorkersUsed / (float64)(ns.Workers)
}

// configsDistribution represents the placement of cluster check configs
// across the runners of a cluster. Each entry is keyed by config digest.
type configsDistribution struct {
	configs    map[string]*configStatus
	runners    map[string]*runnerStatus
	stickiness stickinessConfig
	// shardGroup maps the digest of each shard config to the digest of the
	// config it was sharded from; groupSize counts the shards of each group.
	shardGroup map[string]string
	groupSize  map[string]int
}

// stickinessConfig holds the cluster_checks.stickiness_* settings, which bias
// the placement of a config towards the runner it is already on.
type stickinessConfig struct {
	enabled    bool
	factor     float64
	upperLimit float64
	lowerLimit float64
}

func newConfigsDistribution(workersPerRunner map[string]int, stickiness stickinessConfig) configsDistribution {
	runners := map[string]*runnerStatus{}
	for runnerName, runnerWorkers := range workersPerRunner {
		runners[runnerName] = &runnerStatus{
			Workers:     runnerWorkers,
			WorkersUsed: 0.0,
			NumChecks:   0,
		}
	}

	return configsDistribution{
		configs:    map[string]*configStatus{},
		runners:    runners,
		stickiness: stickiness,
	}
}

// leastBusyRunner returns the runner with the lowest utilization. If there are
// several options, it gives preference to preferredRunner. If preferredRunner
// is not among the runners with the lowest utilization, it gives precedence to
// the runner with the lowest number of configs deployed.
//
// Runners already holding their cap of shardGroup siblings are skipped, before
// stickiness applies, so a shard is never kept stacked with its siblings.
func (distribution *configsDistribution) leastBusyRunner(preferredRunner string, workersNeeded float64, shardGroup string) string {
	if shardGroup != "" {
		if runner := distribution.leastBusyRunnerWithCap(preferredRunner, workersNeeded, shardGroup); runner != "" {
			return runner
		}
	}
	return distribution.leastBusyRunnerWithCap(preferredRunner, workersNeeded, "")
}

func (distribution *configsDistribution) leastBusyRunnerWithCap(preferredRunner string, workersNeeded float64, shardGroup string) string {
	leastBusyRunner := ""
	minUtilization := 0.0
	numChecksLeastBusyRunner := 0

	for runnerName, runnerStatus := range distribution.runners {
		if shardGroup != "" && distribution.siblingsOn(runnerName, shardGroup) >= distribution.shardCap(shardGroup) {
			continue
		}
		runnerUtilization := runnerStatus.utilization()
		runnerNumChecks := runnerStatus.NumChecks

		if distribution.stickiness.enabled && runnerName == preferredRunner {
			bias := max(min(workersNeeded*distribution.stickiness.factor, distribution.stickiness.upperLimit), distribution.stickiness.lowerLimit)
			runnerUtilization -= bias
		}

		selectRunner := (leastBusyRunner == "") ||
			(runnerUtilization < minUtilization) ||
			(runnerUtilization == minUtilization && runnerName == preferredRunner) ||
			(runnerUtilization == minUtilization && leastBusyRunner != preferredRunner && runnerNumChecks < numChecksLeastBusyRunner)

		if selectRunner {
			leastBusyRunner = runnerName
			minUtilization = runnerUtilization
			numChecksLeastBusyRunner = runnerNumChecks
		}
	}

	return leastBusyRunner
}

// addToLeastBusy places a config on the least busy runner of the distribution.
// Eligibility is implied by the distribution's runner set: cohort
// distributions only contain the cohort's eligible runners.
func (distribution *configsDistribution) addToLeastBusy(digest, checkName string, workersNeeded float64, preferredRunner string, pinned bool) {
	leastBusy := distribution.leastBusyRunner(preferredRunner, workersNeeded, distribution.shardGroup[digest])
	if leastBusy == "" {
		return
	}

	distribution.addConfig(digest, checkName, workersNeeded, leastBusy, pinned)
}

// setShardGroups records which of digests are shards of the same config, from
// shardGroups (shard digest -> original config digest).
func (distribution *configsDistribution) setShardGroups(shardGroups map[string]string, digests []string) {
	distribution.shardGroup = make(map[string]string)
	distribution.groupSize = make(map[string]int)
	for _, digest := range digests {
		if group, ok := shardGroups[digest]; ok {
			distribution.shardGroup[digest] = group
			distribution.groupSize[group]++
		}
	}
}

// shardCap is the most shards of group one runner should hold: the group
// spread evenly over every runner.
func (distribution *configsDistribution) shardCap(group string) int {
	runners := len(distribution.runners)
	if runners == 0 {
		return distribution.groupSize[group]
	}
	return (distribution.groupSize[group] + runners - 1) / runners
}

// siblingsOn counts the shards of group placed on runner.
func (distribution *configsDistribution) siblingsOn(runner, group string) int {
	n := 0
	for digest, config := range distribution.configs {
		if config.Runner == runner && distribution.shardGroup[digest] == group {
			n++
		}
	}
	return n
}

// breaksShardCap reports whether a runner holds more shards of one group than
// shardCap allows.
func (distribution *configsDistribution) breaksShardCap() bool {
	held := make(map[[2]string]int)
	for digest, config := range distribution.configs {
		group, ok := distribution.shardGroup[digest]
		if !ok {
			continue
		}
		key := [2]string{config.Runner, group}
		held[key]++
		if held[key] > distribution.shardCap(group) {
			return true
		}
	}
	return false
}

// addConfig records a config instance in the distribution.
func (distribution *configsDistribution) addConfig(digest, checkName string, workersNeeded float64, runner string, pinned bool) {
	// Initialize the runner and attribute work
	runnerInfo, runnerExists := distribution.runners[runner]
	if !runnerExists {
		runnerInfo = &runnerStatus{}
		distribution.runners[runner] = runnerInfo
	}
	runnerInfo.WorkersUsed += workersNeeded
	runnerInfo.NumChecks++

	// Initialize the config and attribute work
	configInfo, configExists := distribution.configs[digest]
	if !configExists {
		configInfo = &configStatus{
			Runner:    runner,
			CheckName: checkName,
		}
		distribution.configs[digest] = configInfo
	}

	// Prioritize the new assigned runner over the existing one
	// Note: this edge case should never happen in practice
	if configInfo.Runner != runner {
		log.Warnf("digest %s already placed on runner %q, but received conflicting assignment to %q",
			digest, configInfo.Runner, runner)
		distribution.runners[configInfo.Runner].WorkersUsed -= configInfo.WorkersNeeded
		runnerInfo.WorkersUsed += configInfo.WorkersNeeded
		configInfo.Runner = runner
	}

	configInfo.WorkersNeeded += workersNeeded

	// Cumulate Pinned: Pin the entire config if any of its instances are pinned
	configInfo.Pinned = configInfo.Pinned || pinned
}

func (distribution *configsDistribution) runnerForConfig(digest string) string {
	if info, found := distribution.configs[digest]; found {
		return info.Runner
	}
	return ""
}

// configsSortedByWorkersNeeded returns config digests by descending
// workersNeeded, with ties broken alphabetically to keep placement stable.
func (distribution *configsDistribution) configsSortedByWorkersNeeded() []string {
	var configs []struct {
		digest        string
		workersNeeded float64
	}

	for digest, info := range distribution.configs {
		configs = append(configs, struct {
			digest        string
			workersNeeded float64
		}{
			digest:        digest,
			workersNeeded: info.WorkersNeeded,
		})
	}

	sort.Slice(configs, func(i, j int) bool {
		if configs[i].workersNeeded == configs[j].workersNeeded {
			return configs[i].digest < configs[j].digest
		}
		return configs[i].workersNeeded > configs[j].workersNeeded
	})

	res := make([]string, 0, len(configs))
	for _, c := range configs {
		res = append(res, c.digest)
	}
	return res
}

func (distribution *configsDistribution) numEmptyRunners() int {
	empty := 0
	for _, runnerStatus := range distribution.runners {
		if runnerStatus.NumChecks == 0 {
			empty++
		}
	}
	return empty
}

func (distribution *configsDistribution) numRunnersWithHighUtilization() int {
	withHighUtilization := 0
	for _, runnerStatus := range distribution.runners {
		if runnerStatus.utilization() > 0.8 {
			withHighUtilization++
		}
	}
	return withHighUtilization
}

func (distribution *configsDistribution) utilizationStdDev() float64 {
	totalUtilization := 0.0
	for _, runnerStatus := range distribution.runners {
		totalUtilization += runnerStatus.utilization()
	}

	avgUtilization := totalUtilization / float64(len(distribution.runners))

	sumSquaredDeviations := 0.0
	for _, runnerStatus := range distribution.runners {
		sumSquaredDeviations += math.Pow(runnerStatus.utilization()-avgUtilization, 2)
	}

	variance := sumSquaredDeviations / float64(len(distribution.runners))

	return math.Sqrt(variance)
}
