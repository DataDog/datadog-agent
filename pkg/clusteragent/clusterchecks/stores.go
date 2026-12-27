// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build clusterchecks

package clusterchecks

import (
	"fmt"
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
	configCost       map[string]float64                       // Workers needed by each config, measured at the last rebalance
	medianCost       map[string]float64                       // Median cost per instance of each runner group with measured configs
	configResources  map[string]int                           // Memory cost of the Kubernetes objects held by each config that reports them, at the last rebalance
	medianResources  map[string]int                           // Median of configResources per check name
	estimates        map[string]resourceEstimate              // Same cost before the config reports it, estimated from its definition
}

func newClusterStore() *clusterStore {
	s := &clusterStore{}
	s.reset()
	return s
}

// reset empties the store and resets all states
func (s *clusterStore) reset() {
	for _, node := range s.nodes {
		dispatchedConfigs.Delete(node.name, le.JoinLeaderValue)
		nodeAgents.Dec(le.JoinLeaderValue)
	}

	s.active = false
	s.digestToConfig = make(map[string]integration.Config)
	s.digestToNode = make(map[string]string)
	s.nodes = make(map[string]*nodeStore)
	s.clearDangling()
	s.endpointsConfigs = make(map[string]map[string]integration.Config)
	s.idToDigest = make(map[checkid.ID]string)
	s.configCost = nil
	s.medianCost = nil
	s.configResources = nil
	s.medianResources = nil
	s.estimates = make(map[string]resourceEstimate)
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
	danglingConfigs.DeletePartialMatch(map[string]string{le.JoinLeaderLabel: le.JoinLeaderValue})
	s.danglingConfigs = make(map[string]*danglingConfigWrapper)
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
	workersUsed      float64 // total cost of digestToConfig, guarded by the store lock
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

func (s *nodeStore) addConfig(config integration.Config, cost float64) {
	s.lastConfigChange = timestampNowNano()
	digest := config.Digest()
	if _, found := s.digestToConfig[digest]; !found {
		s.workersUsed += cost
	}
	s.digestToConfig[digest] = config
	dispatchedConfigs.Inc(s.name, le.JoinLeaderValue)
}

func (s *nodeStore) removeConfig(digest string, cost float64) {
	_, found := s.digestToConfig[digest]
	if !found {
		log.Debugf("unknown digest %s, skipping", digest)
		return
	}
	s.lastConfigChange = timestampNowNano()
	delete(s.digestToConfig, digest)
	s.workersUsed -= cost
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
