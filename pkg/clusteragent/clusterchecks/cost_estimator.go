// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build clusterchecks

package clusterchecks

import (
	"cmp"
	"context"
	"maps"
	"math"
	"slices"
	"sync"
	"time"

	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/integration"
	checkid "github.com/DataDog/datadog-agent/pkg/collector/check/id"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// costEstimator knows what a check holds in memory: a number of objects per
// resource, which the runners report with the same names once the check runs.
type costEstimator interface {
	// estimate returns the number of objects that an instance would hold, and
	// whether it has all of them. It must return once ctx is done.
	estimate(ctx context.Context, instance integration.Data) (counts map[string]int, complete bool)
	// weight returns the approximate KB of memory per object of a resource.
	weight(resource string) float64
	// reset forgets what the estimates are based on.
	reset()
}

const (
	// estimateTimeout is the maximum time that estimates delay the dispatching.
	estimateTimeout = 5 * time.Second
	// estimateBackoff is how long estimates don't wait after a timeout: configs
	// can be scheduled one by one, and each would wait.
	estimateBackoff = time.Minute
)

// resourceEstimate is the estimated resource cost of a config.
type resourceEstimate struct {
	counts   map[checkid.ID]map[string]int
	cost     int
	complete bool
}

// resourceCost returns the approximate KB of memory of the objects that a check
// holds, or 0 for a check without estimator.
func (d *dispatcher) resourceCost(checkName string, counts map[string]int) int {
	estimator, found := d.costEstimators[checkName]
	if !found {
		return 0
	}
	cost := 0.0
	for resource, count := range counts {
		cost += float64(count) * estimator.weight(resource)
	}
	return int(math.Round(cost))
}

// updateEstimates estimates the cost of configs. The store must not be locked:
// it can wait for the API server.
func (d *dispatcher) updateEstimates(configs []integration.Config) {
	if len(d.costEstimators) == 0 || !d.advancedDispatching.Load() {
		return
	}

	timeout := estimateTimeout
	if last := d.estimatesTimedOut.Load(); last != nil && time.Since(*last) < estimateBackoff {
		timeout = 0
	}
	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	var wg sync.WaitGroup
	for _, config := range configs {
		estimator, found := d.costEstimators[config.Name]
		if !found {
			continue
		}
		wg.Go(func() {
			start := time.Now()
			estimate := resourceEstimate{counts: make(map[checkid.ID]map[string]int, len(config.Instances)), complete: true}
			for _, instance := range config.Instances {
				counts, complete := estimator.estimate(ctx, instance)
				estimate.counts[checkid.BuildID(config.Name, config.FastDigest(), instance, config.InitConfig)] = counts
				estimate.cost += d.resourceCost(config.Name, counts)
				estimate.complete = estimate.complete && complete
			}
			digest := config.Digest()
			log.Infof("Estimated the objects of %s:%s in %s: %d KB (complete: %t), %v", config.Name, digest, time.Since(start), estimate.cost, estimate.complete, slices.Collect(maps.Values(estimate.counts)))

			d.store.Lock()
			defer d.store.Unlock()
			d.store.estimates[digest] = estimate
		})
	}
	wg.Wait()
	if now := time.Now(); timeout > 0 && now.Sub(start) >= timeout {
		d.estimatesTimedOut.Store(&now)
	}
}

// completeDanglingEstimates retries the incomplete estimates of dangling
// configs: the counts can have arrived since.
func (d *dispatcher) completeDanglingEstimates() {
	var configs []integration.Config
	d.store.RLock()
	for digest, dangling := range d.store.danglingConfigs {
		if !d.store.estimates[digest].complete {
			configs = append(configs, dangling.config)
		}
	}
	d.store.RUnlock()
	d.updateScheduledEstimates(configs)
}

// updateScheduledEstimates updates the estimates of configs that are already in
// the store, unless they are unscheduled in the meantime.
func (d *dispatcher) updateScheduledEstimates(configs []integration.Config) {
	d.updateEstimates(configs)

	d.store.Lock()
	defer d.store.Unlock()
	for _, config := range configs { // unscheduled in the meantime
		if digest := config.Digest(); d.store.digestToConfig[digest].Name == "" {
			delete(d.store.estimates, digest)
		}
	}
}

// refreshEstimates updates the estimates of the configs that need them,
// and reports whether there are any.
func (d *dispatcher) refreshEstimates(distribution configsDistribution) bool {
	var configs []integration.Config
	d.store.RLock()
	for digest, config := range d.store.digestToConfig {
		if _, found := d.costEstimators[config.Name]; !found {
			continue
		}
		if status, found := distribution.configs[digest]; !found || status.Estimated {
			configs = append(configs, config)
		}
	}
	d.store.RUnlock()
	if len(configs) == 0 {
		return false
	}

	d.updateScheduledEstimates(configs)
	return true
}

// byDescendingResources returns configs with the largest first, which spreads
// them more evenly.
func (d *dispatcher) byDescendingResources(configs []integration.Config) []integration.Config {
	if len(d.costEstimators) == 0 {
		return configs
	}
	type sized struct {
		config    integration.Config
		resources int
	}
	d.store.RLock()
	defer d.store.RUnlock()
	bySize := make([]sized, 0, len(configs))
	for _, config := range configs {
		bySize = append(bySize, sized{config, d.configResources(config.Digest(), config)})
	}
	slices.SortStableFunc(bySize, func(a, b sized) int {
		return cmp.Compare(b.resources, a.resources)
	})
	sorted := make([]integration.Config, 0, len(configs))
	for _, c := range bySize {
		sorted = append(sorted, c.config)
	}
	return sorted
}

// ksmWeights is the approximate memory, in KB per object, of the metrics that
// the kubernetes_state_core check keeps for each resource. They are measured on
// synthetic objects, except for those marked as guesses. The _extended stores of
// the workloads are large because they keep the whole object.
var ksmWeights = resourceWeights{
	defaultKB: 2, // guess for the other resources, 0 to 2 for the measured ones without own entry
	kb: map[string]float64{
		"pods":                              16,
		"pods_extended":                     7,
		"nodes":                             13,
		"nodes_extended":                    1, // only has extended resources
		"deployments":                       7,
		"deployments_extended":              15,
		"replicasets":                       3,
		"replicasets_extended":              0.3,
		"statefulsets":                      3,
		"statefulsets_extended":             15,
		"daemonsets":                        4,
		"daemonsets_extended":               14,
		"controllerrevisions":               15, // guess: like the workload that it holds
		"jobs":                              4,
		"jobs_extended":                     1,
		"configmaps":                        0.4,
		"secrets":                           0.8,
		"services":                          0.4,
		"endpoints":                         5,
		"endpointslices":                    3.5,
		"horizontalpodautoscalers":          7,
		"horizontalpodautoscalers_extended": 1, // guess
		"persistentvolumes":                 3.5,
	},
}

// orchestratorWeights is the approximate memory, in KB per object, of the
// objects that the orchestrator check keeps, measured on synthetic objects
// except for those marked as guesses.
var orchestratorWeights = resourceWeights{
	defaultKB: 15, // custom resources, which are unstructured
	kb: map[string]float64{
		"pods":                      16,
		"nodes":                     19,
		"deployments":               15,
		"replicasets":               15,
		"statefulsets":              15,
		"daemonsets":                15,
		"jobs":                      15,
		"cronjobs":                  15,
		"configmaps":                4, // metadata only
		"secrets":                   4, // metadata only
		"services":                  5,
		"horizontalpodautoscalers":  5,
		"ingresses":                 4,
		"networkpolicies":           4, // guess
		"poddisruptionbudgets":      5,
		"persistentvolumeclaims":    4,
		"persistentvolumes":         5,
		"namespaces":                4,
		"serviceaccounts":           4,
		"roles":                     4,
		"rolebindings":              4,   // guess
		"clusterroles":              4,   // guess
		"clusterrolebindings":       4,   // guess
		"limitranges":               4,   // guess
		"storageclasses":            4,   // guess
		"customresourcedefinitions": 100, // guess: mostly their OpenAPI schema
		"helm-releases-configmaps":  100, // guess: they hold the chart
	},
}

type resourceWeights struct {
	kb        map[string]float64
	defaultKB float64
}

func (w resourceWeights) weight(resource string) float64 {
	if kb, found := w.kb[resource]; found {
		return kb
	}
	return w.defaultKB
}
