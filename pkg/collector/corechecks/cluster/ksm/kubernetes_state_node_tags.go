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

	defaultNodeTagsFallbackTimeout = 5 * time.Minute
)

// nodeMetadata is what the label joins need to know about a node.
type nodeMetadata struct {
	info        clusteragent.NodeSystemInfo
	labels      map[string]string
	annotations map[string]string
}

// nodeMetadataSource reads the metadata of a node. annotationKeys are the only
// annotations to return.
type nodeMetadataSource interface {
	nodeMetadata(nodeName string, annotationKeys []string) (*nodeMetadata, error)
}

// clusterAgentNodeSource reads the metadata of nodes from the Cluster Agent.
type clusterAgentNodeSource struct{}

func (clusterAgentNodeSource) nodeMetadata(nodeName string, annotationKeys []string) (*nodeMetadata, error) {
	client, err := clusteragent.GetClusterAgentClient()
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
	firstSeen  time.Time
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

	nodes map[string]*nodeTagsEntry
	// withheld is whether series were withheld since the last takeWithheld.
	withheld bool
}

func newNodeTagsCache(source nodeMetadataSource, fallbackTimeout time.Duration) *nodeTagsCache {
	return &nodeTagsCache{
		source:          source,
		fallbackTimeout: fallbackTimeout,
		nodes:           make(map[string]*nodeTagsEntry),
	}
}

// update reads the metadata of the nodes that are new or due for a refresh.
func (c *nodeTagsCache) update(nodeNames map[string]struct{}, now time.Time) {
	for name := range nodeNames {
		entry, found := c.nodes[name]
		if !found {
			entry = &nodeTagsEntry{firstSeen: now}
			c.nodes[name] = entry
		}
		if !now.Before(entry.nextRead) {
			c.read(name, entry, now)
		}
		entry.sendWithoutTags = entry.families == nil &&
			c.fallbackTimeout > 0 && now.Sub(entry.firstSeen) >= c.fallbackTimeout
	}
}

func (c *nodeTagsCache) read(name string, entry *nodeTagsEntry, now time.Time) {
	metadata, err := c.source.nodeMetadata(name, c.annotationKeys)
	if err != nil {
		entry.retryDelay = min(max(2*entry.retryDelay, nodeTagsMinRetryDelay), nodeTagsMaxRetryDelay)
		entry.nextRead = now.Add(entry.retryDelay)
		entry.lastErr = err
		log.Debugf("Unable to read the metadata of node %q from the Cluster Agent, next attempt in %s: %v", name, entry.retryDelay, err)
		return
	}

	entry.families = nodeFamilies(name, metadata)
	entry.nextRead = now.Add(nodeTagsRefreshInterval)
	entry.retryDelay = 0
	entry.lastErr = nil
}

// insertInto adds the known nodes to the label joiner, as if the check
// collected them.
func (c *nodeTagsCache) insertInto(lj *labelJoiner) {
	for _, entry := range c.nodes {
		for _, family := range entry.families {
			if _, joined := lj.metricsToJoin[family.Name]; joined {
				lj.insertFamily(family)
			}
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
// exposes it, so the label joins configuration applies unchanged.
func nodeFamilies(nodeName string, metadata *nodeMetadata) []ksmstore.DDMetricsFam {
	family := func(name string, labels map[string]string) ksmstore.DDMetricsFam {
		labels[nodeKey] = nodeName
		return ksmstore.DDMetricsFam{
			Name:        name,
			ListMetrics: []ksmstore.DDMetric{{Labels: labels, Val: 1}},
		}
	}

	return []ksmstore.DDMetricsFam{
		family(nodeInfoFamily, map[string]string{
			"kernel_version":            metadata.info.KernelVersion,
			"os_image":                  metadata.info.OSImage,
			"container_runtime_version": metadata.info.ContainerRuntimeVersion,
			"kubelet_version":           metadata.info.KubeletVersion,
		}),
		family(nodeLabelsFamily, toKSMLabels("label", metadata.labels)),
		family(nodeAnnotationsFamily, toKSMLabels("annotation", metadata.annotations)),
	}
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
	if !k.isRunningOnNodeAgent || k.instance.PodCollectionMode != nodeKubeletPodCollection {
		log.Warnf("node_tags_from_cluster_agent is only supported on node agents with pod_collection_mode: %s, so the option will be ignored", nodeKubeletPodCollection)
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
	k.nodeTags = newNodeTagsCache(clusterAgentNodeSource{}, fallbackTimeout)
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
	k.nodeTags.update(nodeNames, now)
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
	if withheld, err := k.nodeTags.takeWithheld(); withheld {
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
