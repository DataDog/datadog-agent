// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package ksm

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"sync"
	"time"

	ksmstore "github.com/DataDog/datadog-agent/pkg/kubestatemetrics/store"
	"github.com/DataDog/datadog-agent/pkg/util/clusteragent"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

const (
	nodeInfoFamily        = "kube_node_info"
	nodeLabelsFamily      = "kube_node_labels"
	nodeAnnotationsFamily = "kube_node_annotations"

	// nodeKey represents the KSM label key node
	nodeKey = "node"

	// nodeTagsRefreshInterval is how long the metadata of a node is used before
	// it is read again.
	nodeTagsRefreshInterval = 5 * time.Minute
	// nodeTagsMinRetryDelay and nodeTagsMaxRetryDelay bound the exponential
	// backoff between failed reads of a node.
	nodeTagsMinRetryDelay = 15 * time.Second
	nodeTagsMaxRetryDelay = time.Minute
	// nodeTagsRetention is how long a node is kept once it has no more pods.
	nodeTagsRetention = 10 * time.Minute

	// nodeTagsMaxReaders is the number of nodes read at the same time.
	nodeTagsMaxReaders = 16
	// nodeTagsReadBudget is how long a check run can start new reads. The nodes
	// that are left are read by the next runs.
	nodeTagsReadBudget = 5 * time.Second

	defaultNodeTagsFallbackTimeout = 5 * time.Minute
)

// nodeMetadata is what the label joins need to know about a node.
type nodeMetadata struct {
	info        clusteragent.NodeSystemInfo
	labels      map[string]string
	annotations map[string]string
}

// nodeMetadataSource reads the metadata of a node. annotationKeys are the only
// annotations to return. It must be safe for concurrent use.
type nodeMetadataSource interface {
	nodeMetadata(nodeName string, annotationKeys []string) (*nodeMetadata, error)
}

// clusterAgentNodeSource reads the metadata of nodes from the Cluster Agent.
type clusterAgentNodeSource struct {
	clientMutex sync.Mutex
}

// client serializes GetClusterAgentClient, whose first call is not safe for
// concurrent use.
func (s *clusterAgentNodeSource) client() (*clusteragent.DCAClient, error) {
	s.clientMutex.Lock()
	defer s.clientMutex.Unlock()
	return clusteragent.GetClusterAgentClient()
}

func (s *clusterAgentNodeSource) nodeMetadata(nodeName string, annotationKeys []string) (*nodeMetadata, error) {
	client, err := s.client()
	if err != nil {
		return nil, err
	}

	info, err := client.GetNodeInfo(nodeName)
	if err != nil {
		return nil, fmt.Errorf("reading node info: %w", err)
	}
	if info == nil {
		return nil, errors.New("reading node info: empty answer")
	}

	labels, err := client.GetNodeLabels(nodeName)
	if err != nil {
		return nil, fmt.Errorf("reading node labels: %w", err)
	}

	// Without a filter the Cluster Agent returns the host alias annotations,
	// so don't ask when there is nothing to ask for.
	var annotations map[string]string
	if len(annotationKeys) > 0 {
		annotations, err = client.GetNodeAnnotations(nodeName, annotationKeys...)
		if err != nil {
			return nil, fmt.Errorf("reading node annotations: %w", err)
		}
	}

	return &nodeMetadata{info: *info, labels: labels, annotations: annotations}, nil
}

type nodeTagsEntry struct {
	// families are the label join sources of the node, nil until the first
	// successful read. They are kept when a later read fails.
	families []ksmstore.DDMetricsFam
	// firstSeen is when the node was first requested.
	firstSeen time.Time
	// lastSeen is when the node last had pods.
	lastSeen   time.Time
	nextRead   time.Time
	retryDelay time.Duration
	lastErr    error
	// sendWithoutTags is set when the fallback timeout is reached before the
	// first successful read.
	sendWithoutTags bool
}

// nodeTagsCache provides the node families used by label joins to check
// instances that collect pods but not nodes. It is not safe for concurrent use:
// it is only used from KSMCheck.Run.
type nodeTagsCache struct {
	source         nodeMetadataSource
	annotationKeys []string
	// fallbackTimeout is how long the series of a node without metadata are
	// withheld. 0 withholds them until the metadata is available.
	fallbackTimeout time.Duration
	readBudget      time.Duration

	nodes map[string]*nodeTagsEntry
	// withheld is whether series were withheld since the last takeWithheld.
	withheld bool
}

func newNodeTagsCache(source nodeMetadataSource, fallbackTimeout time.Duration) *nodeTagsCache {
	return &nodeTagsCache{
		source:          source,
		fallbackTimeout: fallbackTimeout,
		readBudget:      nodeTagsReadBudget,
		nodes:           make(map[string]*nodeTagsEntry),
	}
}

// update reads the metadata of the nodes that are new or due for a refresh, and
// forgets the nodes that are gone. joins are the label joins to prepare.
func (c *nodeTagsCache) update(nodeNames map[string]struct{}, joins map[string]*joinsConfig, now time.Time) {
	var due []string
	for name := range nodeNames {
		entry, found := c.nodes[name]
		if !found {
			entry = &nodeTagsEntry{firstSeen: now}
			c.nodes[name] = entry
		}
		entry.lastSeen = now
		if !now.Before(entry.nextRead) {
			due = append(due, name)
		}
	}

	// The most overdue nodes first, starting with the ones never read, so that
	// every node gets its turn when they can't all be read in a run
	slices.SortFunc(due, func(a, b string) int {
		return c.nodes[a].nextRead.Compare(c.nodes[b].nextRead)
	})
	for name, result := range c.readAll(due) {
		c.nodes[name].store(name, result, joins, now)
	}

	for name, entry := range c.nodes {
		if now.Sub(entry.lastSeen) >= nodeTagsRetention {
			delete(c.nodes, name)
			continue
		}
		entry.sendWithoutTags = entry.families == nil &&
			c.fallbackTimeout > 0 && now.Sub(entry.firstSeen) >= c.fallbackTimeout
	}
}

type nodeReadResult struct {
	metadata *nodeMetadata
	err      error
}

// readAll reads nodes concurrently, in order. It stops starting new reads once
// the read budget is spent, so the result can be incomplete.
func (c *nodeTagsCache) readAll(names []string) map[string]nodeReadResult {
	results := make(map[string]nodeReadResult, len(names))
	if len(names) == 0 {
		return results
	}

	var mutex sync.Mutex
	var wg sync.WaitGroup
	start := time.Now()
	next := 0
	for range min(nodeTagsMaxReaders, len(names)) {
		wg.Go(func() {
			for {
				mutex.Lock()
				// The first read is always done, to make progress
				if next == len(names) || (next > 0 && time.Since(start) >= c.readBudget) {
					mutex.Unlock()
					return
				}
				name := names[next]
				next++
				mutex.Unlock()

				metadata, err := c.source.nodeMetadata(name, c.annotationKeys)

				mutex.Lock()
				results[name] = nodeReadResult{metadata, err}
				mutex.Unlock()
			}
		})
	}
	wg.Wait()

	if len(results) < len(names) {
		log.Debugf("Read the metadata of %d nodes out of %d from the Cluster Agent, the others will be read by the next check runs", len(results), len(names))
	}
	return results
}

func (entry *nodeTagsEntry) store(name string, result nodeReadResult, joins map[string]*joinsConfig, now time.Time) {
	if err := result.err; err != nil {
		entry.retryDelay = min(max(2*entry.retryDelay, nodeTagsMinRetryDelay), nodeTagsMaxRetryDelay)
		entry.nextRead = now.Add(entry.retryDelay)
		entry.lastErr = err
		log.Debugf("Unable to read the metadata of node %q from the Cluster Agent, next attempt in %s: %v", name, entry.retryDelay, err)
		return
	}

	entry.families = nodeFamilies(name, result.metadata, joins)
	entry.nextRead = now.Add(nodeTagsRefreshInterval)
	entry.retryDelay = 0
	entry.lastErr = nil
}

// insertInto adds the known nodes to the label joiner, as if the check
// collected them.
func (c *nodeTagsCache) insertInto(lj *labelJoiner) {
	for _, entry := range c.nodes {
		for _, family := range entry.families {
			lj.insertFamily(family)
		}
	}
}

// shouldWithhold returns whether a series must not be sent yet because it would
// lack the tags of its node. Sending it would create a timeseries that is
// replaced by another one as soon as the tags are known.
func (c *nodeTagsCache) shouldWithhold(labels map[string]string) bool {
	nodeName := labels[nodeKey]
	if nodeName == "" {
		// Not related to a node, or a pod that isn't scheduled
		return false
	}

	if entry, found := c.nodes[nodeName]; found && (entry.families != nil || entry.sendWithoutTags) {
		return false
	}

	c.withheld = true
	return true
}

// takeWithheld returns whether series were withheld since the last call, and the
// last error of a node without metadata, if any.
func (c *nodeTagsCache) takeWithheld() (bool, error) {
	withheld := c.withheld
	c.withheld = false
	for _, entry := range c.nodes {
		if entry.families == nil && entry.lastErr != nil {
			return withheld, entry.lastErr
		}
	}
	return withheld, nil
}

// nodeFamilies returns the metadata of a node in the form kube-state-metrics
// exposes it, so the label joins configuration applies unchanged. Only what the
// label joins use is returned, because it is kept for every node of the cluster.
// The result is never nil.
func nodeFamilies(nodeName string, metadata *nodeMetadata, joins map[string]*joinsConfig) []ksmstore.DDMetricsFam {
	families := make([]ksmstore.DDMetricsFam, 0, 3)
	add := func(name string, labels map[string]string) {
		config, joined := joins[name]
		if !joined {
			return
		}
		if !config.getAllLabels {
			maps.DeleteFunc(labels, func(label, _ string) bool {
				_, used := config.labelsToGet[label]
				return !used
			})
			// Give back the memory of the deleted labels
			labels = maps.Collect(maps.All(labels))
		}
		labels[nodeKey] = nodeName
		families = append(families, ksmstore.DDMetricsFam{
			Name:        name,
			ListMetrics: []ksmstore.DDMetric{{Labels: labels, Val: 1}},
		})
	}

	add(nodeInfoFamily, map[string]string{
		"kernel_version":            metadata.info.KernelVersion,
		"os_image":                  metadata.info.OSImage,
		"container_runtime_version": metadata.info.ContainerRuntimeVersion,
		"kubelet_version":           metadata.info.KubeletVersion,
	})
	add(nodeLabelsFamily, toKSMLabels("label", metadata.labels))
	add(nodeAnnotationsFamily, toKSMLabels("annotation", metadata.annotations))
	return families
}

// toKSMLabels names Kubernetes labels or annotations the way kube-state-metrics
// does. Names that become identical once normalized get a _conflictN suffix.
// Ref: mapToPrometheusLabels in kube-state-metrics internal/store/utils.go
func toKSMLabels(prefix string, metadata map[string]string) map[string]string {
	keysByName := make(map[string][]string, len(metadata))
	for _, key := range slices.Sorted(maps.Keys(metadata)) {
		name := ksmLabelName(prefix, key)
		keysByName[name] = append(keysByName[name], key)
	}

	labels := make(map[string]string, len(metadata)+1)
	for name, keys := range keysByName {
		if len(keys) == 1 {
			labels[name] = metadata[keys[0]]
			continue
		}
		for i, key := range keys {
			labels[name+"_conflict"+strconv.Itoa(i+1)] = metadata[key]
		}
	}
	return labels
}

// setupNodeTags prepares the enrichment of pod series with node tags read from
// the Cluster Agent. It must be called once the pod collection mode is resolved.
func (k *KSMCheck) setupNodeTags() {
	if !k.instance.NodeTagsFromClusterAgent || k.nodeTags != nil {
		return
	}
	// Sharded instances all get the option, but only the one with the pods needs
	// it. An empty list of collectors enables both pods and nodes.
	if !slices.Contains(k.instance.Collectors, "pods") || slices.Contains(k.instance.Collectors, "nodes") {
		log.Debugf("node_tags_from_cluster_agent is not needed by the check instance %s: it doesn't collect pods without nodes", k.ID())
		return
	}
	switch k.instance.PodCollectionMode {
	case clusterUnassignedPodCollection, clusterAggregatesOnlyPodCollection:
		// These modes don't send series with a node
		return
	}
	if !k.isRunningOnNodeAgent && !k.isCLCRunner {
		log.Warn("node_tags_from_cluster_agent is only supported on node agents and cluster check runners, so the option will be ignored")
		return
	}
	if !k.agentConfig.GetBool("cluster_agent.enabled") {
		log.Warn("node_tags_from_cluster_agent is enabled but the Cluster Agent is not, so the option will be ignored")
		return
	}

	var fallbackTimeout time.Duration
	if k.instance.NodeTagsFallback {
		fallbackTimeout = defaultNodeTagsFallbackTimeout
		if k.instance.NodeTagsFallbackTimeout > 0 {
			fallbackTimeout = time.Duration(k.instance.NodeTagsFallbackTimeout) * time.Second
		}
	}
	k.nodeTags = newNodeTagsCache(&clusterAgentNodeSource{}, fallbackTimeout)
}

// setupNodeMetadataAsTags applies the node labels and annotations as tags of the
// Agent configuration to the nodes read from the Cluster Agent.
func (k *KSMCheck) setupNodeMetadataAsTags() {
	if k.nodeTags == nil {
		return
	}

	k.instance.LabelsAsTags = mergeNodesIntoNode(k.instance.LabelsAsTags)
	k.instance.AnnotationsAsTags = mergeNodesIntoNode(k.instance.AnnotationsAsTags)

	k.nodeTags.annotationKeys = nil
	for _, key := range slices.Sorted(maps.Keys(k.instance.AnnotationsAsTags["node"])) {
		if key == "*" {
			log.Warn("node_tags_from_cluster_agent doesn't support wildcards in node annotations as tags, only the annotations listed by name will be used")
			continue
		}
		k.nodeTags.annotationKeys = append(k.nodeTags.annotationKeys, key)
	}
}

// mergeNodesIntoNode adds the mapping of the "nodes" resource, the name used in
// the Agent configuration, to "node", the name used by label joins. Node agents
// don't translate resource names because that requires the API server.
func mergeNodesIntoNode(metadataAsTags map[string]map[string]string) map[string]map[string]string {
	nodes := metadataAsTags["nodes"]
	if len(nodes) == 0 {
		return metadataAsTags
	}
	// The mappings can be shared with the Agent configuration: don't modify them
	merged := maps.Clone(nodes)
	maps.Copy(merged, metadataAsTags["node"])
	result := maps.Clone(metadataAsTags)
	result["node"] = merged
	return result
}

// joinNodeTags adds the nodes of the collected pods to the label joiner.
func (k *KSMCheck) joinNodeTags(lj *labelJoiner, nodeNames map[string]struct{}, now time.Time) {
	if k.nodeTags == nil {
		return
	}
	k.nodeTags.update(nodeNames, k.instance.labelJoins, now)
	k.nodeTags.insertInto(lj)
}

// shouldWithhold returns whether a series must not be sent because the tags of
// its node aren't known yet.
func (k *KSMCheck) shouldWithhold(labels map[string]string) bool {
	return k.nodeTags != nil && k.nodeTags.shouldWithhold(labels)
}

// reportWithheld warns, in the logs and the agent status, about the series
// withheld by the current run.
func (k *KSMCheck) reportWithheld() {
	if k.nodeTags == nil {
		return
	}
	// Without an error the nodes are only waiting for their turn to be read
	if withheld, err := k.nodeTags.takeWithheld(); withheld && err != nil {
		_ = k.Warnf("The pod metrics that have a node tag were not sent because the node is not available from the Cluster Agent (7.87 or later is required): %v", err)
	}
}

// addPodNodes adds to nodeNames the nodes the pods of metrics are assigned to.
func addPodNodes(nodeNames map[string]struct{}, metrics map[string][]ksmstore.DDMetricsFam) {
	for _, family := range metrics["kube_pod_info"] {
		for _, m := range family.ListMetrics {
			if nodeName := m.Labels[nodeKey]; nodeName != "" {
				nodeNames[nodeName] = struct{}{}
			}
		}
	}
}
