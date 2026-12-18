// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubeapiserver

package ksm

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	ksmstore "github.com/DataDog/datadog-agent/pkg/kubestatemetrics/store"
)

func Test_labelJoiner(t *testing.T) {
	tests := []struct {
		name     string
		config   map[string]*joinsConfig
		families map[string][]ksmstore.DDMetricsFam
		expected []struct {
			inputLabels map[string]string
			labelsToAdd []label
		}
	}{
		{
			name: "One label to match, one label to get",
			config: map[string]*joinsConfig{
				"kube_pod_info": {
					labelsToMatch: []string{"foo_key"},
					labelsToGet:   map[string]string{"qux_key": "qux_tag"},
				},
			},
			families: map[string][]ksmstore.DDMetricsFam{
				"uuid1": {
					{
						Name: "kube_pod_info",
						ListMetrics: []ksmstore.DDMetric{
							{
								Labels: ksmstore.LabelsFromMap(map[string]string{
									"foo_key":  "foo_value1",
									"qux_key":  "qux_value1",
									"quux_key": "quux_value1",
								}),
							},
						},
					},
				},
				"uuid2": {
					{
						Name: "kube_pod_info",
						ListMetrics: []ksmstore.DDMetric{
							{
								Labels: ksmstore.LabelsFromMap(map[string]string{
									"foo_key":  "foo_value2",
									"qux_key":  "qux_value2",
									"quux_key": "quux_value2",
								}),
							},
						},
					},
				},
			},
			expected: []struct {
				inputLabels map[string]string
				labelsToAdd []label
			}{
				{
					inputLabels: map[string]string{"foo_key": "foo_different_value"},
					labelsToAdd: []label{},
				},
				{
					inputLabels: map[string]string{"foo_key": "foo_value1"},
					labelsToAdd: []label{
						{key: "qux_tag", value: "qux_value1"},
					},
				},
				{
					inputLabels: map[string]string{"foo_key": "foo_value2"},
					labelsToAdd: []label{
						{key: "qux_tag", value: "qux_value2"},
					},
				},
			},
		},
		{
			name: "Two labels to match, two labels to get",
			config: map[string]*joinsConfig{
				"kube_pod_info": {
					labelsToMatch: []string{"foo_key", "bar_key"},
					labelsToGet:   map[string]string{"qux_key": "qux_tag", "quux_key": "quux_tag"},
				},
			},
			families: map[string][]ksmstore.DDMetricsFam{
				"uuid1": {
					{
						Name: "kube_pod_info",
						ListMetrics: []ksmstore.DDMetric{
							{
								Labels: ksmstore.LabelsFromMap(map[string]string{
									"foo_key":  "foo_value1",
									"bar_key":  "bar_value1",
									"qux_key":  "qux_value1",
									"quux_key": "quux_value1",
								}),
							},
						},
					},
				},
				"uuid2": {
					{
						Name: "kube_pod_info",
						ListMetrics: []ksmstore.DDMetric{
							{
								Labels: ksmstore.LabelsFromMap(map[string]string{
									"foo_key":  "foo_value2",
									"bar_key":  "bar_value2",
									"qux_key":  "qux_value2",
									"quux_key": "quux_value2",
								}),
							},
						},
					},
				},
				"uuid12": {
					{
						Name: "kube_pod_info",
						ListMetrics: []ksmstore.DDMetric{
							{
								Labels: ksmstore.LabelsFromMap(map[string]string{
									"foo_key":  "foo_value1",
									"bar_key":  "bar_value2",
									"qux_key":  "qux_value12",
									"quux_key": "quux_value12",
								}),
							},
						},
					},
				},
			},
			expected: []struct {
				inputLabels map[string]string
				labelsToAdd []label
			}{
				{
					inputLabels: map[string]string{"foo_key": "foo_different_value"},
					labelsToAdd: []label{},
				},
				{
					inputLabels: map[string]string{"foo_key": "foo_value1"},
					labelsToAdd: []label{},
				},
				{
					inputLabels: map[string]string{"bar_key": "bar_value1"},
					labelsToAdd: []label{},
				},
				{
					inputLabels: map[string]string{
						"foo_key": "foo_value2",
						"bar_key": "bar_value1",
					},
					labelsToAdd: []label{},
				},
				{
					inputLabels: map[string]string{
						"foo_key": "foo_value1",
						"bar_key": "bar_value1",
					},
					labelsToAdd: []label{
						{key: "qux_tag", value: "qux_value1"},
						{key: "quux_tag", value: "quux_value1"},
					},
				},
				{
					inputLabels: map[string]string{
						"foo_key": "foo_value2",
						"bar_key": "bar_value2",
					},
					labelsToAdd: []label{
						{key: "qux_tag", value: "qux_value2"},
						{key: "quux_tag", value: "quux_value2"},
					},
				},
				{
					inputLabels: map[string]string{
						"foo_key": "foo_value1",
						"bar_key": "bar_value2",
					},
					labelsToAdd: []label{
						{key: "qux_tag", value: "qux_value12"},
						{key: "quux_tag", value: "quux_value12"},
					},
				},
			},
		},
		{
			name: "Three labels to match, all labels to get",
			config: map[string]*joinsConfig{
				"kube_pod_info": {
					labelsToMatch: []string{"foo_key", "bar_key", "baz_key"},
					getAllLabels:  true,
				},
			},
			families: map[string][]ksmstore.DDMetricsFam{
				"uuid1": {
					{
						Name: "kube_pod_info",
						ListMetrics: []ksmstore.DDMetric{
							{
								Labels: ksmstore.LabelsFromMap(map[string]string{
									"foo_key":  "foo_value1",
									"bar_key":  "bar_value1",
									"baz_key":  "baz_value1",
									"qux_key":  "qux_value1",
									"quux_key": "quux_value1",
								}),
							},
						},
					},
				},
				"uuid2": {
					{
						Name: "kube_pod_info",
						ListMetrics: []ksmstore.DDMetric{
							{
								Labels: ksmstore.LabelsFromMap(map[string]string{
									"foo_key":  "foo_value2",
									"bar_key":  "bar_value2",
									"baz_key":  "baz_value2",
									"qux_key":  "qux_value2",
									"quux_key": "quux_value2",
								}),
							},
						},
					},
				},
				"uuid12": {
					{
						Name: "kube_pod_info",
						ListMetrics: []ksmstore.DDMetric{
							{
								Labels: ksmstore.LabelsFromMap(map[string]string{
									"foo_key":  "foo_value1",
									"bar_key":  "bar_value1",
									"baz_key":  "baz_value2",
									"qux_key":  "qux_value12",
									"quux_key": "quux_value12",
								}),
							},
						},
					},
				},
			},
			expected: []struct {
				inputLabels map[string]string
				labelsToAdd []label
			}{
				{
					inputLabels: map[string]string{"foo_key": "foo_different_value"},
					labelsToAdd: []label{},
				},
				{
					inputLabels: map[string]string{"foo_key": "foo_value1"},
					labelsToAdd: []label{},
				},
				{
					inputLabels: map[string]string{
						"foo_key": "foo_value1",
						"bar_key": "bar_value1",
					},
					labelsToAdd: []label{},
				},
				{
					inputLabels: map[string]string{
						"foo_key": "foo_value1",
						"baz_key": "baz_value1",
					},
					labelsToAdd: []label{},
				},
				{
					inputLabels: map[string]string{
						"foo_key": "foo_value1",
						"bar_key": "bar_value2",
						"baz_key": "baz_value2",
					},
					labelsToAdd: []label{},
				},
				{
					inputLabels: map[string]string{
						"foo_key": "foo_value1",
						"bar_key": "bar_value1",
						"baz_key": "baz_value1",
					},
					labelsToAdd: []label{
						{key: "qux_key", value: "qux_value1"},
						{key: "quux_key", value: "quux_value1"},
					},
				},
				{
					inputLabels: map[string]string{
						"foo_key": "foo_value2",
						"bar_key": "bar_value2",
						"baz_key": "baz_value2",
					},
					labelsToAdd: []label{
						{key: "qux_key", value: "qux_value2"},
						{key: "quux_key", value: "quux_value2"},
					},
				},
				{
					inputLabels: map[string]string{
						"foo_key": "foo_value1",
						"bar_key": "bar_value1",
						"baz_key": "baz_value2",
					},
					labelsToAdd: []label{
						{key: "qux_key", value: "qux_value12"},
						{key: "quux_key", value: "quux_value12"},
					},
				},
			},
		},
		{
			name: "Several metrics with the same value for labels to match",
			config: map[string]*joinsConfig{
				"kube_pod_info": {
					labelsToMatch: []string{"foo_key"},
					labelsToGet:   map[string]string{"qux_key": "qux_tag"},
				},
			},
			families: map[string][]ksmstore.DDMetricsFam{
				"uuid1": {
					{
						Name: "kube_pod_info",
						ListMetrics: []ksmstore.DDMetric{
							{
								Labels: ksmstore.LabelsFromMap(map[string]string{
									"foo_key":  "foo_value",
									"qux_key":  "qux_value1",
									"quux_key": "quux_value1",
								}),
							},
						},
					},
				},
				"uuid2": {
					{
						Name: "kube_pod_info",
						ListMetrics: []ksmstore.DDMetric{
							{
								Labels: ksmstore.LabelsFromMap(map[string]string{
									"foo_key":  "foo_value",
									"qux_key":  "qux_value2",
									"quux_key": "quux_value2",
								}),
							},
						},
					},
				},
			},
			expected: []struct {
				inputLabels map[string]string
				labelsToAdd []label
			}{
				{
					inputLabels: map[string]string{"foo_key": "foo_different_value"},
					labelsToAdd: []label{},
				},
				{
					inputLabels: map[string]string{
						"foo_key": "foo_value",
						"bar_key": "no_matter",
					},
					labelsToAdd: []label{
						{key: "qux_tag", value: "qux_value1"},
						{key: "qux_tag", value: "qux_value2"},
					},
				},
			},
		},
		{
			name: "Skip tags with empty value",
			config: map[string]*joinsConfig{
				"kube_pod_info": {
					labelsToMatch: []string{"foo_key"},
					labelsToGet:   map[string]string{"qux_key": "qux_tag"},
				},
			},
			families: map[string][]ksmstore.DDMetricsFam{
				"uuid1": {
					{
						Name: "kube_pod_info",
						ListMetrics: []ksmstore.DDMetric{
							{
								Labels: ksmstore.LabelsFromMap(map[string]string{
									"foo_key": "foo_value1",
									"qux_key": "qux_value1",
								}),
							},
						},
					},
				},
				"uuid2": {
					{
						Name: "kube_pod_info",
						ListMetrics: []ksmstore.DDMetric{
							{
								Labels: ksmstore.LabelsFromMap(map[string]string{
									"foo_key": "foo_value2",
									"qux_key": "",
								}),
							},
						},
					},
				},
			},
			expected: []struct {
				inputLabels map[string]string
				labelsToAdd []label
			}{
				{
					inputLabels: map[string]string{"foo_key": "foo_value1"},
					labelsToAdd: []label{
						{key: "qux_tag", value: "qux_value1"},
					},
				},
				{
					inputLabels: map[string]string{"foo_key": "foo_value2"},
					labelsToAdd: []label{},
				},
			},
		},
		{
			// Regression test for a crash (`makeslice: cap out of range`) triggered by a
			// wildcard annotations-as-tags/labels-as-tags config on an un-annotated namespace,
			// when labelsToMatch has more entries than metric.Labels (e.g. due to a duplicated
			// "namespace" entry in labelsToMatch).
			name: "Wildcard join with more labels to match than metric labels doesn't panic",
			config: map[string]*joinsConfig{
				"kube_namespace_annotations": {
					labelsToMatch: []string{"namespace", "namespace"},
					getAllLabels:  true,
				},
			},
			families: map[string][]ksmstore.DDMetricsFam{
				"uuid1": {
					{
						Name: "kube_namespace_annotations",
						ListMetrics: []ksmstore.DDMetric{
							{
								Labels: ksmstore.LabelsFromMap(map[string]string{
									"namespace": "default",
								}),
							},
						},
					},
				},
			},
			expected: []struct {
				inputLabels map[string]string
				labelsToAdd []label
			}{
				{
					inputLabels: map[string]string{"namespace": "default"},
					labelsToAdd: []label{},
				},
			},
		},
		{
			name: "Renamed Argo Rollout label is also kept under its KSM name",
			config: map[string]*joinsConfig{
				"kube_pod_labels": {
					labelsToMatch: []string{"pod"},
					labelsToGet: map[string]string{
						argoRolloutLabelName: "rollouts-pod-template-hash",
						"label_app":          "app",
					},
				},
				"kube_replicaset_labels": {
					labelsToMatch: []string{"replicaset"},
					labelsToGet:   map[string]string{argoRolloutLabelName: argoRolloutLabelName},
				},
			},
			families: map[string][]ksmstore.DDMetricsFam{
				"uuid1": {
					{
						Name: "kube_pod_labels",
						ListMetrics: []ksmstore.DDMetric{
							{Labels: ksmstore.LabelsFromMap(map[string]string{"pod": "my-pod", argoRolloutLabelName: "7f59c78c9b", "label_app": "foo"})},
						},
					},
					{
						Name: "kube_replicaset_labels",
						ListMetrics: []ksmstore.DDMetric{
							{Labels: ksmstore.LabelsFromMap(map[string]string{"replicaset": "my-rs", argoRolloutLabelName: "7f59c78c9b"})},
						},
					},
				},
			},
			expected: []struct {
				inputLabels map[string]string
				labelsToAdd []label
			}{
				{
					inputLabels: map[string]string{"pod": "my-pod"},
					labelsToAdd: []label{
						{key: "rollouts-pod-template-hash", value: "7f59c78c9b"},
						{key: argoRolloutLabelName, value: "7f59c78c9b"},
						{key: "app", value: "foo"},
					},
				},
				{
					inputLabels: map[string]string{"replicaset": "my-rs"},
					labelsToAdd: []label{
						{key: argoRolloutLabelName, value: "7f59c78c9b"},
					},
				},
			},
		},
		{
			name: "Argo Rollout label renamed by a wildcard template is also kept under its KSM name",
			config: map[string]*joinsConfig{
				"kube_pod_labels": {
					labelsToMatch:    []string{"pod"},
					labelsToGet:      map[string]string{},
					getAllLabels:     true,
					wildcardTemplate: "%%label%%",
				},
			},
			families: map[string][]ksmstore.DDMetricsFam{
				"uuid1": {
					{
						Name: "kube_pod_labels",
						ListMetrics: []ksmstore.DDMetric{
							{Labels: ksmstore.LabelsFromMap(map[string]string{"pod": "my-pod", argoRolloutLabelName: "7f59c78c9b"})},
						},
					},
				},
			},
			expected: []struct {
				inputLabels map[string]string
				labelsToAdd []label
			}{
				{
					inputLabels: map[string]string{"pod": "my-pod"},
					labelsToAdd: []label{
						{key: "rollouts_pod_template_hash", value: "7f59c78c9b"},
						{key: argoRolloutLabelName, value: "7f59c78c9b"},
					},
				},
			},
		},
		{
			name: "Renamed Argo Rollout label is not kept under its KSM name for other joins",
			config: map[string]*joinsConfig{
				"kube_namespace_labels": {
					labelsToMatch: []string{"namespace"},
					labelsToGet:   map[string]string{argoRolloutLabelName: "rollout_hash"},
				},
			},
			families: map[string][]ksmstore.DDMetricsFam{
				"uuid1": {
					{
						Name: "kube_namespace_labels",
						ListMetrics: []ksmstore.DDMetric{
							{Labels: ksmstore.LabelsFromMap(map[string]string{"namespace": "my-ns", argoRolloutLabelName: "7f59c78c9b"})},
						},
					},
				},
			},
			expected: []struct {
				inputLabels map[string]string
				labelsToAdd []label
			}{
				{
					inputLabels: map[string]string{"namespace": "my-ns"},
					labelsToAdd: []label{
						{key: "rollout_hash", value: "7f59c78c9b"},
					},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			labelJoiner := newLabelJoiner(tt.config)
			labelJoiner.insertFamilies(tt.families)
			for _, expected := range tt.expected {
				assert.ElementsMatch(t, joinedLabels(labelJoiner, ksmstore.LabelsFromMap(expected.inputLabels)), expected.labelsToAdd)
			}
		})
	}
}

// joinedLabels returns the labels that the label joins of lj add to a series of
// inputLabels.
func joinedLabels(lj *labelJoiner, inputLabels ksmstore.Labels) []label {
	var labels []label
	for _, leaf := range lj.matchingLeaves(inputLabels) {
		labels = append(labels, leaf.labelsToAdd...)
	}
	return labels
}

func TestChunk(t *testing.T) {
	var c chunk[int]

	first := append(c.next(2), 1, 2)
	first = c.done(first)
	second := append(c.next(2), 3, 4)
	second = c.done(second)
	assert.Equal(t, []int{1, 2}, first)
	assert.Equal(t, []int{3, 4}, second)

	// Appending to a slice never overwrites the next ones
	first = append(first, 5)
	assert.Equal(t, []int{1, 2, 5}, first)
	assert.Equal(t, []int{3, 4}, second)

	// More elements than reserved, within the chunk
	third := c.done(append(c.next(1), 6, 7, 8))
	fourth := c.done(append(c.next(1), 9))
	assert.Equal(t, []int{6, 7, 8}, third)
	assert.Equal(t, []int{9}, fourth)

	// More elements than the chunk has room for
	fifth := c.next(1)
	for i := range chunkSize {
		fifth = append(fifth, i)
	}
	fifth = c.done(fifth)
	sixth := c.done(append(c.next(1), -1))
	require.Len(t, fifth, chunkSize)
	assert.Equal(t, chunkSize-1, fifth[chunkSize-1])
	assert.Equal(t, []int{-1}, sixth)
	assert.Equal(t, []int{6, 7, 8}, third)
	assert.Equal(t, []int{9}, fourth)

	// Single elements, each in its own slot
	one, two := c.one(), c.one()
	*one, *two = 10, 11
	assert.Equal(t, 10, *one)
	assert.Equal(t, 11, *two)
	assert.Equal(t, []int{-1}, sixth)
}

func Test_labelJoinerSecondMetricOfLeaf(t *testing.T) {
	lj := newLabelJoiner(map[string]*joinsConfig{
		"kube_pod_labels": {
			labelsToMatch: []string{"pod"},
			labelsToGet:   map[string]string{"label_app": "app"},
		},
	})
	insert := func(pod, app string) {
		lj.insertFamily(ksmstore.DDMetricsFam{Name: "kube_pod_labels", ListMetrics: []ksmstore.DDMetric{
			{Labels: ksmstore.LabelsFromMap(map[string]string{"pod": pod, "label_app": app})},
		}})
	}
	insert("pod-a", "a")
	insert("pod-b", "b")
	insert("pod-a", "a2")

	assert.Equal(t, []label{{"app", "a"}, {"app", "a2"}}, joinedLabels(lj, ksmstore.LabelsFromMap(map[string]string{"pod": "pod-a"})))
	assert.Equal(t, []label{{"app", "b"}}, joinedLabels(lj, ksmstore.LabelsFromMap(map[string]string{"pod": "pod-b"})))
}

func Test_resolveTag(t *testing.T) {
	testCases := []struct {
		tmpl, label, expected string
	}{
		{
			"kube_%%label%%", "label_app", "kube_app",
		},
		{
			"foo_%%label%%_bar", "label_app", "foo_app_bar",
		},
		{
			"%%label%%%%label%%", "label_app", "appapp",
		},
		{
			"kube_%%annotation%%", "annotation_app", "kube_app",
		},
		{
			"foo_%%annotation%%_bar", "annotation_app", "foo_app_bar",
		},
		{
			"%%annotation%%%%annotation%%", "annotation_app", "appapp",
		},
		{
			"kube_", "label_app", "kube_", // no template variable
		},
		{
			"kube_%%foo%%", "label_app", "kube_%%foo%%", // unsupported template variable
		},
	}

	for i, testCase := range testCases {
		t.Run(fmt.Sprintf("#%d", i), func(t *testing.T) {
			cfg := &joinsConfig{wildcardTemplate: testCase.tmpl}
			tagName := resolveTag(testCase.label, cfg)
			assert.Equal(t, testCase.expected, tagName)
		})
	}
}
