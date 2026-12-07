// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package ksm

import (
	"maps"
	"slices"
	"strings"

	ksmstore "github.com/DataDog/datadog-agent/pkg/kubestatemetrics/store"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

/*
   labelJoiner ingests all the metrics used by label joins to build a tree that can then be used to efficiently find which labels should be added to other metrics.

   For ex., for the following JoinsConfig:

     "kube_deployment_labels":
       LabelsToMatch: ["namespace", "deployment"]
       LabelsToGet:   ["chart_name", "chart_version"]

   and the following metrics:

     kube_deployment_labels {"namespace": "ns-a", "deployment": "foo", "chart_name": "foo", "chart_version": "1.0"}
     kube_deployment_labels {"namespace": "ns-a", "deployment": "bar", "chart_name": "bar", "chart_version": "1.1"}
     kube_deployment_labels {"namespace": "ns-b", "deployment": "foo", "chart_name": "foo", "chart_version": "2.0"}

   it will create the following tree:

   kube_deployment_labels
     ├─ ns-a
     │    ├─ foo
     │    │    └─ [ chart_name:foo, chart_version:1.0 ]
     │    └─ bar
     │         └─ [ chart_name:bar, chart_version:1.1 ]
     └─ ns-b
          └─ foo
               └─ [ chart_name:foo, chart_version:2.0 ]

   At the first level of the tree, there are the different values for the "namespace" label (because it’s the first label to match)
   At the second level of the tree, there are all the different values for the "deployment" label (because it’s the first label to match)
   At the third level of the tree, there are the lists of labels to add with the keys and the values.

   When a metric like the following needs to be decorated:

     kube_pod_container_status_running {"namespace": "ns-a", "deployment": "bar", "container": "agent", "pod": "XXX"}

   We first extract the "namespace" value because it’s the first label to match.
   This value is used to lookup the first level node in the tree.
   The "deployment" value is then extracted because it’s the second label to match.
   This value is used to lookup the second level node in the tree.
   That node contains the list of labels to add.
*/

type joinsConfig struct {
	labelsToMatch    []string
	labelsToGet      map[string]string
	getAllLabels     bool
	wildcardTemplate string
}

type labelJoiner struct {
	metricsToJoin map[string]metricToJoin
	// joins are the values of metricsToJoin, which matchingLeaves goes through
	// for every series: ranging over a slice is cheaper than over a map.
	joins []metricToJoin
	// leaves is the buffer that matchingLeaves reuses for every series.
	leaves []*joinLeaf
	// labels, joined and tags hold the labels to add and the joined tags of
	// the leaves, so that they don't need an allocation each.
	labels chunk[label]
	joined chunk[joinedTags]
	tags   chunk[string]
}

// chunkSize is the number of elements of the arrays that chunk allocates.
const chunkSize = 512

// chunk hands out slices of shared arrays, so that the many small slices of a
// run don't need an allocation each.
type chunk[T any] struct {
	free []T
}

// next returns an empty slice to append the elements of the next slice to,
// with room for at least n of them.
func (c *chunk[T]) next(n int) []T {
	if cap(c.free) < n {
		c.free = make([]T, 0, max(n, chunkSize))
	}
	return c.free
}

// done ends the slice s that next started: it keeps the elements appended to s
// in the chunk, and returns s clipped, so that appending to it never overwrites
// the next slices.
func (c *chunk[T]) done(s []T) []T {
	// Appending to s moves it out of the array only when it outgrows it
	if len(s) <= cap(c.free) {
		c.free = c.free[len(s):len(s)]
	}
	return slices.Clip(s)
}

// one returns a zero element taken from the chunk.
func (c *chunk[T]) one() *T {
	var zero T
	return &c.done(append(c.next(1), zero))[0]
}

// argoRolloutLabelName is the KSM-normalized name of the rollouts-pod-template-hash label.
const argoRolloutLabelName = "label_rollouts_pod_template_hash"

// argoRolloutLabelFamilies are the label joins argoRolloutLabelName is read from.
var argoRolloutLabelFamilies = []string{"kube_pod_labels", "kube_replicaset_labels"}

type metricToJoin struct {
	config               *joinsConfig
	tree                 *node
	keepArgoRolloutLabel bool
}

type label struct {
	key   string
	value string
}

// node is a node of the tree of a label join. An inner node has children, by
// the value of their label to match, and a leaf has a joinLeaf.
type node struct {
	labelValues map[string]*node
	leaf        *joinLeaf
}

// joinLeaf holds the labels that a label join adds to the series that match a
// leaf.
type joinLeaf struct {
	labelsToAdd []label
	// joined is what labelsToAdd lead to, which leafTags builds. It is nil
	// until a series matches the leaf, and matchedOnce until another one does.
	// It stays nil for the leaves of at most one label, whose tags aren't
	// cached.
	joined *joinedTags
}

// matchedOnce is the joined tags of the leaves that a single series matched so
// far. It is never written to.
var matchedOnce joinedTags

// joinedTags are the tags that the labels that a label join adds to a series
// lead to, and what else these labels set.
type joinedTags struct {
	// lMapperOverride is the labels mapper override that tags are built with.
	lMapperOverride map[string]string
	tags            []string
	// hostname is the hostname that the labels set, if any.
	hostname string
	// hasOwnerLabels tells whether some labels are recorded by the owner of
	// the series.
	hasOwnerLabels bool
}

func newLabelJoiner(config map[string]*joinsConfig) *labelJoiner {
	metricsToJoin := make(map[string]metricToJoin)

	for key, joinsConfig := range config {
		keepArgoRolloutLabel := slices.Contains(argoRolloutLabelFamilies, key)
		if len(joinsConfig.labelsToMatch) > 0 {
			metricsToJoin[key] = metricToJoin{
				config:               joinsConfig,
				tree:                 newInnerNode(),
				keepArgoRolloutLabel: keepArgoRolloutLabel,
			}
		} else {
			metricsToJoin[key] = metricToJoin{
				config:               joinsConfig,
				tree:                 newLeafNode(),
				keepArgoRolloutLabel: keepArgoRolloutLabel,
			}
		}
	}

	return &labelJoiner{
		metricsToJoin: metricsToJoin,
		joins:         slices.Collect(maps.Values(metricsToJoin)),
	}
}

// newInnerNode creates a non-leaf node for the tree.
// a non-leaf node has child nodes in the `labelValues` map.
// a non-leaf node has no `leaf`.
func newInnerNode() *node {
	return &node{
		labelValues: make(map[string]*node),
	}
}

// newLeafNode creates a leaf node for the tree.
// a leaf node has no children. So, the `labelValues` map can remain `nil`.
// a leaf node holds a list of labels to add in the `labelsToAdd` of its `leaf`.
// But this slice is taken from the chunk of the joiner later, when we know its
// expected final size.
func newLeafNode() *node {
	// The node and its leaf are allocated together
	n := &struct {
		node
		joinLeaf
	}{}
	n.node.leaf = &n.joinLeaf
	return &n.node
}

// resolveTag resolves the tag key for a given label name and config.
// It substitutes the %%label%% or %%annotation%% placeholder with the label name.
// If the label isn't a "matching label", it will be prefixed by either "label_" or "annotation_",
// if the label is NOT a "matching label", so we can use that to determine which substitution to do.
func resolveTag(labelName string, config *joinsConfig) string {
	if label, ok := strings.CutPrefix(labelName, "label_"); ok {
		return strings.ReplaceAll(
			config.wildcardTemplate,
			"%%label%%",
			label,
		)
	}
	return strings.ReplaceAll(
		config.wildcardTemplate,
		"%%annotation%%",
		strings.TrimPrefix(labelName, "annotation_"),
	)
}

// appendLabel appends the joined label. If keepArgoRolloutLabel is set, a
// renamed Argo Rollout label is also kept under its KSM name, which
// hostnameAndTags uses to detect Argo Rollouts.
func appendLabel(labels []label, ksmLabel, tagKey, value string, keepArgoRolloutLabel bool) []label {
	labels = append(labels, label{tagKey, value})
	if keepArgoRolloutLabel && ksmLabel == argoRolloutLabelName && tagKey != argoRolloutLabelName {
		labels = append(labels, label{argoRolloutLabelName, value})
	}
	return labels
}

// maxLabelsToGetByLookup is the number of labels to get up to which a label join
// looks them up in the labels of a metric, rather than looking the labels of
// the metric up in the labels to get.
const maxLabelsToGetByLookup = 4

func (lj *labelJoiner) insertMetric(metric ksmstore.DDMetric, config *joinsConfig, tree *node, keepArgoRolloutLabel bool) {
	current := tree

	// Parse the tree from the root to the leaf and add missing nodes on the way.
	nbLabelsToMatch := len(config.labelsToMatch)
	for i, labelToMatch := range config.labelsToMatch {
		labelValue, found := metric.Labels.Lookup(labelToMatch)
		if !found {
			return
		}

		child, found := current.labelValues[labelValue]
		if !found {
			// If the node hasn’t been found in the tree, a node for the current `labelValue` needs to be added.
			// The current depth is checked to know if the node will be a leaf or not.
			if i < nbLabelsToMatch-1 {
				child = newInnerNode()
			} else {
				child = newLeafNode()
			}
			current.labelValues[labelValue] = child
		}

		current = child
	}

	// Fill the `labelsToAdd` on the leaf node. The labels of its first metric
	// are appended to the chunk of the joiner.
	leaf := current.leaf
	firstMetric := leaf.labelsToAdd == nil
	if firstMetric {
		expectedLabels := len(config.labelsToGet)
		if config.getAllLabels {
			expectedLabels = max(0, metric.Labels.Len()-len(config.labelsToMatch))
		}
		leaf.labelsToAdd = lj.labels.next(expectedLabels)
	}

	if config.getAllLabels {
		for labelName, labelValue := range metric.Labels.All() {
			isALabelToMatch := slices.Contains(config.labelsToMatch, labelName)
			if !isALabelToMatch {
				if ddTagKey, found := config.labelsToGet[labelName]; found {
					leaf.labelsToAdd = appendLabel(leaf.labelsToAdd, labelName, ddTagKey, labelValue, keepArgoRolloutLabel)
				} else if config.wildcardTemplate != "" {
					leaf.labelsToAdd = appendLabel(leaf.labelsToAdd, labelName, resolveTag(labelName, config), labelValue, keepArgoRolloutLabel)
				} else {
					leaf.labelsToAdd = append(leaf.labelsToAdd, label{labelName, labelValue})
				}
			}
		}
	} else {
		// A lookup in the labels is a linear scan: when the join gets more
		// than a few labels, the labels of the metric are looked up in
		// labelsToGet, a map, instead.
		if len(config.labelsToGet) <= maxLabelsToGetByLookup {
			for labelToGet, ddTagKey := range config.labelsToGet {
				if labelValue, found := metric.Labels.Lookup(labelToGet); found && labelValue != "" {
					leaf.labelsToAdd = appendLabel(leaf.labelsToAdd, labelToGet, ddTagKey, labelValue, keepArgoRolloutLabel)
				}
			}
		} else {
			for labelName, labelValue := range metric.Labels.All() {
				if ddTagKey, found := config.labelsToGet[labelName]; found && labelValue != "" {
					leaf.labelsToAdd = appendLabel(leaf.labelsToAdd, labelName, ddTagKey, labelValue, keepArgoRolloutLabel)
				}
			}
		}
	}

	if firstMetric {
		leaf.labelsToAdd = lj.labels.done(leaf.labelsToAdd)
	}
}

func (lj *labelJoiner) insertFamily(metricFamily ksmstore.DDMetricsFam) {
	// The metricsToJoin map has been created in newLabelJoiner and contains one entry per label join config.
	// insertFamily is then called with the metrics to use to do the label join.
	// The metrics passed to insertFamily are retrieved by (*KSMCheck)Run() and are filtered by (*KSMCheck)familyFilter
	// And (*KSMCheck)familyFilter keeps only the metrics that are in the label join config.
	// That’s why we cannot have a miss here.
	metricToJoin, found := lj.metricsToJoin[metricFamily.Name]
	if !found {
		log.Error("BUG in label joins")
		return
	}

	for _, metric := range metricFamily.ListMetrics {
		lj.insertMetric(metric, metricToJoin.config, metricToJoin.tree, metricToJoin.keepArgoRolloutLabel)
	}
}

func (lj *labelJoiner) insertFamilies(metrics map[string][]ksmstore.DDMetricsFam) {
	for _, metricsList := range metrics {
		for _, metricFamily := range metricsList {
			lj.insertFamily(metricFamily)
		}
	}
}

// matchingLeaf returns the leaf of tree that matches inputLabels, or nil.
func matchingLeaf(inputLabels ksmstore.Labels, config *joinsConfig, tree *node) *joinLeaf {
	node := tree
	for _, labelToMatch := range config.labelsToMatch {
		labelValue, found := inputLabels.Lookup(labelToMatch)
		if !found {
			return nil
		}

		node, found = node.labelValues[labelValue]
		if !found {
			return nil
		}
	}
	return node.leaf
}

// matchingLeaves returns the leaves of the label joins that match a series of
// inputLabels, whose labelsToAdd the joins add to it. The result is only valid
// until the next call, which reuses it.
func (lj *labelJoiner) matchingLeaves(inputLabels ksmstore.Labels) []*joinLeaf {
	leaves := lj.leaves[:0]
	for _, metricToJoin := range lj.joins {
		if leaf := matchingLeaf(inputLabels, metricToJoin.config, metricToJoin.tree); leaf != nil {
			leaves = append(leaves, leaf)
		}
	}
	lj.leaves = leaves
	return leaves
}
