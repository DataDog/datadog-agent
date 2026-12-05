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
	configs map[string]*configStatus
	runners map[string]*runnerStatus
	// shardParents maps the digest of each shard config to the digest of the
	// original config it was produced from. Shards of one original config are
	// kept on different runners when possible.
	shardParents map[string]string
	stickiness   stickinessConfig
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

// leastBusyRunner returns the runner with the lowest utilization, leaving out
// the runners in avoid unless every runner is in it. If there are several
// options, it gives preference to preferredRunner. If preferredRunner is not
// among the runners with the lowest utilization, it gives precedence to the
// runner with the lowest number of configs deployed.
func (distribution *configsDistribution) leastBusyRunner(preferredRunner string, workersNeeded float64, avoid map[string]struct{}) string {
	leastBusyRunner := ""
	minUtilization := 0.0
	numChecksLeastBusyRunner := 0
	avoidAll := true
	for runnerName := range distribution.runners {
		if _, avoided := avoid[runnerName]; !avoided {
			avoidAll = false
			break
		}
	}

	for runnerName, runnerStatus := range distribution.runners {
		if _, avoided := avoid[runnerName]; avoided && !avoidAll {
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
	leastBusy := distribution.leastBusyRunner(preferredRunner, workersNeeded, distribution.runnersWithSiblings(digest))
	if leastBusy == "" {
		return
	}

	distribution.addConfig(digest, checkName, workersNeeded, leastBusy, pinned)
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

// runnersWithSiblings returns the runners of the distribution that already run
// another shard of the same original config as digest.
func (distribution *configsDistribution) runnersWithSiblings(digest string) map[string]struct{} {
	parent, isShard := distribution.shardParents[digest]
	if !isShard {
		return nil
	}
	runners := make(map[string]struct{})
	for otherDigest, status := range distribution.configs {
		if otherDigest != digest && distribution.shardParents[otherDigest] == parent {
			runners[status.Runner] = struct{}{}
		}
	}
	return runners
}

// numColocatedShards returns how many shard configs share their runner with an
// earlier-counted shard of the same original config.
func (distribution *configsDistribution) numColocatedShards() int {
	type placement struct{ parent, runner string }
	shardsPerPlacement := make(map[placement]int)
	for digest, status := range distribution.configs {
		if parent, isShard := distribution.shardParents[digest]; isShard {
			shardsPerPlacement[placement{parent, status.Runner}]++
		}
	}
	colocated := 0
	for _, count := range shardsPerPlacement {
		colocated += count - 1
	}
	return colocated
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
