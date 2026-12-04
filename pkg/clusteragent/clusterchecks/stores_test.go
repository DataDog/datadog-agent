// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build clusterchecks

package clusterchecks

import (
	"errors"
	"fmt"
	"math/rand"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/integration"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/clusterchecks/types"
	le "github.com/DataDog/datadog-agent/pkg/util/kubernetes/apiserver/leaderelection/metrics"
)

// checkStoreInvariants reports every way the store's maps disagree on where a
// config is.
func checkStoreInvariants(s *clusterStore) error {
	var errs []error
	for digest, config := range s.digestToConfig {
		if config.Digest() != digest {
			errs = append(errs, fmt.Errorf("config %s is registered under digest %s", config.Digest(), digest))
		}
		node, assigned := s.digestToNode[digest]
		_, dangling := s.danglingConfigs[digest]
		switch {
		case assigned && dangling:
			errs = append(errs, fmt.Errorf("config %s is both on node %q and dangling", digest, node))
		case !assigned && !dangling:
			errs = append(errs, fmt.Errorf("config %s is neither on a node nor dangling", digest))
		case assigned:
			if n, found := s.nodes[node]; !found {
				errs = append(errs, fmt.Errorf("config %s is on unknown node %q", digest, node))
			} else if _, found := n.digestToConfig[digest]; !found {
				errs = append(errs, fmt.Errorf("config %s is on node %q, which doesn't hold it", digest, node))
			}
		}
		for _, id := range configCheckIDs(config) {
			if _, found := s.idToDigest[id]; !found {
				errs = append(errs, fmt.Errorf("check ID %s of config %s isn't registered", id, digest))
			}
		}
	}
	for digest, node := range s.digestToNode {
		if _, found := s.digestToConfig[digest]; !found {
			errs = append(errs, fmt.Errorf("unregistered config %s is on node %q", digest, node))
		}
	}
	for digest := range s.danglingConfigs {
		if _, found := s.digestToConfig[digest]; !found {
			errs = append(errs, fmt.Errorf("unregistered config %s is dangling", digest))
		}
	}
	for name, node := range s.nodes {
		if node.name != name {
			errs = append(errs, fmt.Errorf("node %q is stored as %q", node.name, name))
		}
		for digest := range node.digestToConfig {
			if owner := s.digestToNode[digest]; owner != name {
				errs = append(errs, fmt.Errorf("node %q holds config %s, which is on node %q", name, digest, owner))
			}
		}
	}
	for id, digest := range s.idToDigest {
		config, found := s.digestToConfig[digest]
		if !found {
			errs = append(errs, fmt.Errorf("check ID %s points to unregistered config %s", id, digest))
		} else if !slices.Contains(configCheckIDs(config), id) {
			errs = append(errs, fmt.Errorf("check ID %s isn't an instance of config %s", id, digest))
		}
	}
	return errors.Join(errs...)
}

// checkStoreTelemetry reports every gauge that disagrees with the store, for
// the given nodes and configs.
func checkStoreTelemetry(s *clusterStore, nodeNames []string, configs []integration.Config) error {
	var errs []error
	expect := func(metric string, got float64, want int) {
		if got != float64(want) {
			errs = append(errs, fmt.Errorf("%s is %v, want %d", metric, got, want))
		}
	}

	expect("configs_dangling", danglingConfigs.WithValues(le.JoinLeaderValue).Get(), len(s.danglingConfigs))
	expect("nodes_reporting", nodeAgents.WithValues(le.JoinLeaderValue).Get(), len(s.nodes))

	for _, name := range nodeNames {
		want := 0
		if node, found := s.nodes[name]; found {
			want = len(node.digestToConfig)
		}
		expect("configs_dispatched{node:"+name+"}", dispatchedConfigs.WithValues(name, le.JoinLeaderValue).Get(), want)
	}

	stuck := map[[2]string]int{}
	for _, c := range s.danglingConfigs {
		if c.unscheduledCheck {
			stuck[[2]string{c.config.Name, c.config.Source}]++
		}
	}
	for _, config := range configs {
		key := [2]string{config.Name, config.Source}
		expect(fmt.Sprintf("unscheduled_check{%s}", config.Name), unscheduledCheck.WithValues(le.JoinLeaderValue, config.Name, config.Source).Get(), stuck[key])

		digest := config.Digest()
		for _, id := range configCheckIDs(config) {
			for _, name := range nodeNames {
				want := 0
				if s.digestToNode[digest] == name && s.idToDigest[id] == digest && slices.Contains(configCheckIDs(s.digestToConfig[digest]), id) {
					want = 1
				}
				expect(fmt.Sprintf("configs_info{node:%s,check_id:%s}", name, id), configsInfo.WithValues(name, config.Name, string(id), le.JoinLeaderValue).Get(), want)
			}
		}
	}
	return errors.Join(errs...)
}

func deleteStoreTelemetry(nodeNames []string, configs []integration.Config) {
	danglingConfigs.Delete(le.JoinLeaderValue)
	nodeAgents.Delete(le.JoinLeaderValue)
	for _, name := range nodeNames {
		dispatchedConfigs.Delete(name, le.JoinLeaderValue)
	}
	for _, config := range configs {
		unscheduledCheck.Delete(le.JoinLeaderValue, config.Name, config.Source)
		for _, id := range configCheckIDs(config) {
			for _, name := range nodeNames {
				configsInfo.Delete(name, config.Name, string(id), le.JoinLeaderValue)
			}
		}
	}
}

func newStoreTestDispatcher() *dispatcher {
	return &dispatcher{
		store:                 newClusterStore(),
		shards:                newShardTracker(),
		nodeExpirationSeconds: 30,
	}
}

func storeTestConfigs() []integration.Config {
	configs := []integration.Config{{Name: "no-instance", Source: "file:no-instance"}}
	for i := range 7 {
		config := integration.Config{
			Name:       fmt.Sprintf("check-%d", i%3),
			Source:     fmt.Sprintf("file:%d", i%2),
			InitConfig: integration.Data(fmt.Sprintf("init: %d", i)),
		}
		for j := range 1 + i%3 {
			config.Instances = append(config.Instances, integration.Data(fmt.Sprintf("tags: [\"config:%d\", \"instance:%d\"]", i, j)))
		}
		configs = append(configs, config)
	}

	reordered := configs[5]
	reordered.Instances = nil
	for j := range 2 {
		reordered.Instances = append(reordered.Instances, integration.Data(fmt.Sprintf("tags: [\"instance:%d\", \"config:4\"]", j)))
	}
	return append(configs, reordered)
}

func TestStoreInvariantsUnderRandomOperations(t *testing.T) {
	nodeNames := []string{"node-a", "node-b", "node-c", "node-d"}
	configs := storeTestConfigs()

	for seed := int64(1); seed <= 25; seed++ {
		t.Run(fmt.Sprintf("seed-%d", seed), func(t *testing.T) {
			deleteStoreTelemetry(nodeNames, configs)
			rng := rand.New(rand.NewSource(seed))
			d := newStoreTestDispatcher()
			d.advancedDispatching.Store(seed%2 == 0)

			randomNode := func() string { return nodeNames[rng.Intn(len(nodeNames))] }
			randomConfig := func() integration.Config { return configs[rng.Intn(len(configs))] }
			ops := []struct {
				name string
				run  func()
			}{
				{"heartbeat", func() { d.processNodeStatus(randomNode(), "10.0.0.1", types.NodeStatus{}) }},
				{"add", func() { d.add(randomConfig()) }},
				{"add to node", func() { d.addConfig(randomConfig(), randomNode()) }},
				{"add dangling", func() { d.addConfig(randomConfig(), "") }},
				{"remove", func() { config := randomConfig(); d.removeConfig(config.Digest()) }},
				{"dispatch dangling", d.dispatchDangling},
				{"scan unscheduled", d.scanUnscheduledChecks},
				{"expire", func() {
					d.store.Lock()
					if node, found := d.store.nodes[randomNode()]; found {
						node.Lock()
						node.heartbeat = 0
						node.Unlock()
					}
					d.store.Unlock()
					d.expireNodes()
				}},
				{"move", func() {
					config := randomConfig()
					digest := config.Digest()
					d.store.Lock()
					src, assigned := d.store.digestToNode[digest]
					if assigned {
						for _, id := range d.store.checkIDs(digest) {
							d.store.nodes[src].AddRunnerStats(string(id), types.CLCRunnerStats{AverageExecutionTime: 100})
						}
					}
					d.store.Unlock()
					if assigned {
						_ = d.moveConfig(src, randomNode(), digest)
					}
				}},
				{"reset", d.reset},
			}

			for step := range 400 {
				op := ops[rng.Intn(len(ops))]
				op.run()
				d.store.RLock()
				err := errors.Join(checkStoreInvariants(d.store), checkStoreTelemetry(d.store, nodeNames, configs))
				d.store.RUnlock()
				require.NoError(t, err, "after step %d (%s)", step, op.name)
			}
		})
	}
	deleteStoreTelemetry(nodeNames, configs)
}

func TestStorePutOnNodeClearsDangling(t *testing.T) {
	d := newStoreTestDispatcher()
	config := storeTestConfigs()[1]
	deleteStoreTelemetry([]string{"node1"}, []integration.Config{config})

	d.addConfig(config, "")
	d.addConfig(config, "node1")

	assert.Empty(t, d.store.danglingConfigs)
	assert.Equal(t, "node1", d.store.digestToNode[config.Digest()])
	assert.Zero(t, danglingConfigs.WithValues(le.JoinLeaderValue).Get())
	assert.NoError(t, checkStoreInvariants(d.store))
}

func TestStorePutWithoutNodeTakesConfigOffItsNode(t *testing.T) {
	d := newStoreTestDispatcher()
	config := storeTestConfigs()[1]
	deleteStoreTelemetry([]string{"node1"}, []integration.Config{config})

	d.addConfig(config, "node1")
	d.addConfig(config, "")

	assert.Contains(t, d.store.danglingConfigs, config.Digest())
	assert.Empty(t, d.store.nodes["node1"].digestToConfig)
	assert.NoError(t, checkStoreInvariants(d.store))
	assert.NoError(t, checkStoreTelemetry(d.store, []string{"node1"}, []integration.Config{config}))
}

func TestStorePutOnSameNodeKeepsItsVersion(t *testing.T) {
	d := newStoreTestDispatcher()
	config := storeTestConfigs()[1]
	deleteStoreTelemetry([]string{"node1"}, []integration.Config{config})

	d.addConfig(config, "node1")
	node := d.store.nodes["node1"]
	version := node.lastConfigChange
	d.addConfig(config, "node1")

	assert.Equal(t, version, node.lastConfigChange, "the node must not poll for an unchanged config")
	assert.Equal(t, 1.0, dispatchedConfigs.WithValues("node1", le.JoinLeaderValue).Get())
}

func TestStoreMovingConfigDeletesItsOldConfigsInfo(t *testing.T) {
	d := newStoreTestDispatcher()
	config := storeTestConfigs()[1]
	nodes := []string{"node1", "node2"}
	deleteStoreTelemetry(nodes, []integration.Config{config})

	d.addConfig(config, "node1")
	d.addConfig(config, "node2")

	assert.NoError(t, checkStoreTelemetry(d.store, nodes, []integration.Config{config}))
}

func TestStoreResetDeletesTelemetry(t *testing.T) {
	d := newStoreTestDispatcher()
	configs := storeTestConfigs()
	nodes := []string{"node1", "node2"}
	deleteStoreTelemetry(nodes, configs)

	d.addConfig(configs[1], "node1")
	d.addConfig(configs[2], "node2")
	d.addConfig(configs[3], "")
	d.store.danglingConfigs[configs[3].Digest()].timeCreated = time.Now().Add(-time.Minute)
	d.scanUnscheduledChecks()
	require.Equal(t, 1.0, unscheduledCheck.WithValues(le.JoinLeaderValue, configs[3].Name, configs[3].Source).Get())
	d.reset()

	assert.NoError(t, checkStoreInvariants(d.store))
	assert.NoError(t, checkStoreTelemetry(d.store, nodes, configs))
}

func TestStorePutReorderedConfigReplacesItsCheckIDs(t *testing.T) {
	d := newStoreTestDispatcher()
	configs := storeTestConfigs()
	original, reordered := configs[5], configs[len(configs)-1]
	require.Equal(t, original.Digest(), reordered.Digest())
	require.NotEqual(t, configCheckIDs(original), configCheckIDs(reordered))
	nodes := []string{"node1"}
	deleteStoreTelemetry(nodes, []integration.Config{original, reordered})

	d.addConfig(original, "node1")
	node := d.store.nodes["node1"]
	version := node.lastConfigChange
	d.addConfig(reordered, "node1")

	assert.NotEqual(t, version, node.lastConfigChange, "the node must pull the new instances")
	assert.NoError(t, checkStoreInvariants(d.store))
	assert.NoError(t, checkStoreTelemetry(d.store, nodes, []integration.Config{original, reordered}))

	d.removeConfig(original.Digest())

	assert.Empty(t, d.store.idToDigest)
	assert.NoError(t, checkStoreTelemetry(d.store, nodes, []integration.Config{original, reordered}))
}
