// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build clusterchecks

package clusterchecks

import (
	"fmt"
	"slices"
	"sync"

	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/integration"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/clusterchecks/types"
	checkid "github.com/DataDog/datadog-agent/pkg/collector/check/id"
	le "github.com/DataDog/datadog-agent/pkg/util/kubernetes/apiserver/leaderelection/metrics"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// clusterStore holds the state of cluster-check management.
// Lock is to be held by the dispatcher so it can make atomic
// operations involving several calls.
type clusterStore struct {
	sync.RWMutex
	active           bool
	digestToConfig   map[string]integration.Config            // All configurations to dispatch
	digestToNode     map[string]string                        // Node running a config
	nodes            map[string]*nodeStore                    // All nodes known to the cluster-agent
	danglingConfigs  map[string]*danglingConfigWrapper        // Configs we could not dispatch to any node
	endpointsConfigs map[string]map[string]integration.Config // Endpoints configs to be consumed by node agents
	idToDigest       map[checkid.ID]string                    // link check IDs to check configs
}

func newClusterStore() *clusterStore {
	s := &clusterStore{}
	s.reset()
	return s
}

// reset empties the store and resets all states
func (s *clusterStore) reset() {
	s.clearDangling()
	for digest := range s.digestToConfig {
		s.remove(digest)
	}
	for name := range s.nodes {
		s.removeNode(name)
	}

	s.active = false
	s.digestToConfig = make(map[string]integration.Config)
	s.digestToNode = make(map[string]string)
	s.nodes = make(map[string]*nodeStore)
	s.endpointsConfigs = make(map[string]map[string]integration.Config)
	s.idToDigest = make(map[checkid.ID]string)
}

// getNodeStore retrieves the store struct for a given node name, if it exists
func (s *clusterStore) getNodeStore(nodeName string) (*nodeStore, bool) {
	node, ok := s.nodes[nodeName]
	return node, ok
}

// countNodeTypes returns the number of nodes with NodeTypeCLCRunner and NodeTypeNodeAgent.
func (s *clusterStore) countNodeTypes() (clcRunnerCount, nodeAgentCount int) {
	s.RLock()
	defer s.RUnlock()
	for _, node := range s.nodes {
		if node == nil {
			continue
		}
		node.RLock()
		nodetype := node.nodetype
		node.RUnlock()
		switch nodetype {
		case types.NodeTypeCLCRunner:
			clcRunnerCount++
		case types.NodeTypeNodeAgent:
			nodeAgentCount++
		}
	}
	return
}

// getOrCreateNodeStore retrieves the store struct for a given node name.
// If the node is not yet in the store, an entry will be inserted and returned.
func (s *clusterStore) getOrCreateNodeStore(nodeName, clientIP string) *nodeStore {
	node, ok := s.nodes[nodeName]
	if ok {
		if node.clientIP != clientIP && clientIP != "" {
			log.Debugf("Client IP changed for node %s: updating %s to %s", nodeName, node.clientIP, clientIP)
			node.clientIP = clientIP
		}
		return node
	}
	node = newNodeStore(nodeName, clientIP)
	nodeAgents.Inc(le.JoinLeaderValue)
	s.nodes[nodeName] = node
	return node
}

// clearDangling resets the danglingConfigs map to a new empty one, cleaning up
// the telemetry tracked for the configs it held.
func (s *clusterStore) clearDangling() {
	for _, c := range s.danglingConfigs {
		if c.unscheduledCheck {
			unscheduledCheck.Delete(le.JoinLeaderValue, c.config.Name, c.config.Source)
		}
	}
	danglingConfigs.Delete(le.JoinLeaderValue)
	s.danglingConfigs = make(map[string]*danglingConfigWrapper)
}

// put, assign, remove and removeNode are the only methods that change where a
// config is. They keep each config either on exactly one node or dangling,
// with digestToNode, the nodes' digestToConfig, danglingConfigs, idToDigest
// and the telemetry in step. The store must be locked.

// put registers a config, or refreshes a registered one, and places it on
// node, or in danglingConfigs when node is "".
func (s *clusterStore) put(config integration.Config, node string) {
	digest := config.Digest()
	ids := configCheckIDs(config)
	// Digest normalizes instances but check IDs hash their raw bytes, so a
	// refreshed config can bring new IDs for the same digest.
	if _, registered := s.digestToConfig[digest]; registered {
		s.dropCheckIDs(digest, ids)
	}
	s.digestToConfig[digest] = config
	for _, id := range ids {
		s.idToDigest[id] = digest
	}
	s.assign(digest, node)
}

// assign places a registered config on node, or in danglingConfigs when node
// is "". An unknown node is created.
func (s *clusterStore) assign(digest, node string) {
	config, found := s.digestToConfig[digest]
	if !found {
		return
	}

	if current, assigned := s.digestToNode[digest]; assigned && current == node {
		if target, found := s.nodes[node]; found {
			target.Lock()
			// Runners only reschedule a config whose FastDigest changed.
			if stored := target.digestToConfig[digest]; stored.FastDigest() != config.FastDigest() {
				target.lastConfigChange = timestampNowNano()
			}
			target.digestToConfig[digest] = config
			target.Unlock()
			for _, id := range s.checkIDs(digest) {
				configsInfo.Set(1.0, node, config.Name, string(id), le.JoinLeaderValue)
			}
			return
		}
	}
	if _, dangling := s.danglingConfigs[digest]; dangling && node == "" {
		return
	}

	ids := s.checkIDs(digest)
	s.unplace(digest, config, ids)

	if node == "" {
		s.danglingConfigs[digest] = createDanglingConfig(config)
		danglingConfigs.Inc(le.JoinLeaderValue)
		return
	}

	target := s.getOrCreateNodeStore(node, "")
	target.Lock()
	target.addConfig(config)
	target.Unlock()
	s.digestToNode[digest] = node
	for _, id := range ids {
		configsInfo.Set(1.0, node, config.Name, string(id), le.JoinLeaderValue)
	}
}

// remove unregisters a config.
func (s *clusterStore) remove(digest string) {
	config, found := s.digestToConfig[digest]
	if !found {
		return
	}

	ids := s.checkIDs(digest)
	s.unplace(digest, config, ids)
	for _, id := range ids {
		delete(s.idToDigest, id)
	}
	delete(s.digestToConfig, digest)
}

// removeNode deletes a node and moves its configs to danglingConfigs.
func (s *clusterStore) removeNode(name string) {
	node, found := s.nodes[name]
	if !found {
		return
	}

	for digest, config := range node.digestToConfig {
		log.Debugf("Adding %s:%s as a dangling Cluster Check config", config.Name, digest)
		s.assign(digest, "")
	}
	delete(s.nodes, name)

	nodeAgents.Dec(le.JoinLeaderValue)
	dispatchedConfigs.Delete(name, le.JoinLeaderValue)
	statsCollectionFails.Delete(name, le.JoinLeaderValue)
	busyness.Delete(name, le.JoinLeaderValue)
}

// unplace takes a config off its node, or out of danglingConfigs.
func (s *clusterStore) unplace(digest string, config integration.Config, ids []checkid.ID) {
	if current, assigned := s.digestToNode[digest]; assigned {
		if node, found := s.nodes[current]; found {
			node.Lock()
			node.removeConfig(digest)
			node.Unlock()
		}
		delete(s.digestToNode, digest)
		for _, id := range ids {
			configsInfo.Delete(current, config.Name, string(id), le.JoinLeaderValue)
		}
		return
	}

	if c, dangling := s.danglingConfigs[digest]; dangling {
		delete(s.danglingConfigs, digest)
		danglingConfigs.Dec(le.JoinLeaderValue)
		if c.unscheduledCheck {
			unscheduledCheck.Dec(le.JoinLeaderValue, c.config.Name, c.config.Source)
		}
	}
}

// dropCheckIDs unregisters the check IDs of a registered config that aren't in keep.
func (s *clusterStore) dropCheckIDs(digest string, keep []checkid.ID) {
	node, assigned := s.digestToNode[digest]
	name := s.digestToConfig[digest].Name
	kept := make(map[checkid.ID]struct{}, len(keep))
	for _, id := range keep {
		kept[id] = struct{}{}
	}
	for _, id := range s.checkIDs(digest) {
		if _, found := kept[id]; found {
			continue
		}
		delete(s.idToDigest, id)
		if assigned {
			configsInfo.Delete(node, name, string(id), le.JoinLeaderValue)
		}
	}
}

// checkIDs returns the check IDs of a registered config's instances. An ID
// shared with a config registered later belongs to that config.
func (s *clusterStore) checkIDs(digest string) []checkid.ID {
	return slices.DeleteFunc(configCheckIDs(s.digestToConfig[digest]), func(id checkid.ID) bool {
		return s.idToDigest[id] != digest
	})
}

func configCheckIDs(config integration.Config) []checkid.ID {
	fastDigest := config.FastDigest()
	ids := make([]checkid.ID, 0, len(config.Instances))
	seen := make(map[checkid.ID]struct{}, len(config.Instances))
	for _, instance := range config.Instances {
		id := checkid.BuildID(config.Name, fastDigest, instance, config.InitConfig)
		if _, found := seen[id]; !found {
			seen[id] = struct{}{}
			ids = append(ids, id)
		}
	}
	return ids
}

// nodeStore holds the state store for one node.
// Lock is to be held by the user (dispatcher)
type nodeStore struct {
	sync.RWMutex
	name             string
	heartbeat        int64
	lastConfigChange int64
	digestToConfig   map[string]integration.Config
	clientIP         string
	clcRunnerStats   types.CLCRunnersStats
	workers          int
	nodetype         types.NodeType
	group            string // runner group, "" for a general worker
}

func newNodeStore(name, clientIP string) *nodeStore {
	return &nodeStore{
		name:           name,
		clientIP:       clientIP,
		digestToConfig: make(map[string]integration.Config),
		clcRunnerStats: types.CLCRunnersStats{},
	}
}

func (s *nodeStore) addConfig(config integration.Config) {
	s.lastConfigChange = timestampNowNano()
	s.digestToConfig[config.Digest()] = config
	dispatchedConfigs.Inc(s.name, le.JoinLeaderValue)
}

func (s *nodeStore) removeConfig(digest string) {
	_, found := s.digestToConfig[digest]
	if !found {
		log.Debugf("unknown digest %s, skipping", digest)
		return
	}
	s.lastConfigChange = timestampNowNano()
	delete(s.digestToConfig, digest)
	dispatchedConfigs.Dec(s.name, le.JoinLeaderValue)
}

// AddRunnerStats stores runner stats for a check
// The nodeStore handles thread safety for this public method
func (s *nodeStore) AddRunnerStats(checkID string, stats types.CLCRunnerStats) {
	s.Lock()
	defer s.Unlock()
	s.clcRunnerStats[checkID] = stats
}

// RemoveRunnerStats deletes runner stats for a check
// The nodeStore handles thread safety for this public method
func (s *nodeStore) RemoveRunnerStats(checkID string) {
	s.Lock()
	defer s.Unlock()
	if _, found := s.clcRunnerStats[checkID]; !found {
		log.Debugf("unknown check ID %s, skipping", checkID)
		return
	}
	delete(s.clcRunnerStats, checkID)
}

// GetRunnerStats returns the runner stats of a given check
// The nodeStore handles thread safety for this public method
func (s *nodeStore) GetRunnerStats(checkID string) (types.CLCRunnerStats, error) {
	s.RLock()
	defer s.RUnlock()
	stats, found := s.clcRunnerStats[checkID]
	if !found {
		log.Debugf("unknown check ID %s", checkID)
		return stats, fmt.Errorf("check ID not found: %s", checkID)
	}
	return stats, nil
}
