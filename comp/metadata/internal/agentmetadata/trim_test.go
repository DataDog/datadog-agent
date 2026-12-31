// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package agentmetadata

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"

	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	"github.com/DataDog/datadog-agent/pkg/serializer/sizeguard"
	"github.com/DataDog/datadog-agent/pkg/util/scrubber"
)

// filterPolicyYAML returns a configuration layer with metric filter settings of n entries each.
func filterPolicyYAML(t testing.TB, n int, extra map[string]interface{}) string {
	conf := map[string]interface{}{"api_key": "***************************aaaaa", "site": "datadoghq.com"}
	var names, tags []interface{}
	for i := 0; i < n; i++ {
		names = append(names, fmt.Sprintf("custom.metric.name_%05d<&>", i))
		tags = append(tags, map[string]interface{}{"metric_name": fmt.Sprintf("custom.metric.name_%05d", i), "tags": []string{"pod_name", "container_id"}, "action": "exclude"})
	}
	conf["metric_filterlist"] = names
	conf["metric_tag_filterlist"] = tags
	conf["metric_filterlist_match_prefix"] = false
	for k, v := range extra {
		conf[k] = v
	}
	b, err := yaml.Marshal(conf)
	require.NoError(t, err)
	return string(b)
}

func trimTestPayload(t testing.TB, n int) *Payload {
	layer := filterPolicyYAML(t, n, nil)
	return &Payload{
		Hostname:  "host",
		Timestamp: 1,
		Metadata: agentMetadata{
			"agent_version":          "7.99.0",
			"remote_configuration":   layer,
			"provided_configuration": filterPolicyYAML(t, n, map[string]interface{}{"logs_enabled": true}),
			"full_configuration":     filterPolicyYAML(t, n, map[string]interface{}{"logs_enabled": true, "hostname": ""}),
			"file_configuration":     "api_key: '***************************aaaaa'\n",
		},
		FilesMetadata: map[string]RawFile{
			"/etc/datadog-agent/datadog.yaml": {RawConfig: strings.Repeat("# comment\n", 1000), Hash: "abc"},
		},
		UUID: "uuid",
	}
}

func marshalSize(t testing.TB, p *Payload) int {
	b, err := p.MarshalJSON()
	require.NoError(t, err)
	return len(b)
}

func TestTrimLadderSavingsAreExact(t *testing.T) {
	p := trimTestPayload(t, 500)
	size := marshalSize(t, p)
	wantItems := []int{4, 2, 1, 1}
	for i, step := range p.TrimLadder() {
		saved, items, err := step.Apply()
		require.NoError(t, err, step.Name)
		after := marshalSize(t, p)
		assert.Equal(t, size-after, saved, "step %s", step.Name)
		assert.Equal(t, wantItems[i], items, "step %s", step.Name)
		assert.Equal(t, sizeguard.ActionRemove, step.Action)
		size = after
	}
	// every step only removes what it targets
	assert.NotContains(t, p.Metadata, "full_configuration")
	assert.Nil(t, p.FilesMetadata)
	assert.Equal(t, "7.99.0", p.Metadata["agent_version"])
	assert.Contains(t, p.Metadata["provided_configuration"], "logs_enabled: true")
	assert.Contains(t, p.Metadata["remote_configuration"], "metric_filterlist_match_prefix: false")
	assert.NotContains(t, p.Metadata["remote_configuration"], "metric_filterlist:")
	assert.Equal(t, "api_key: '***************************aaaaa'\n", p.Metadata["file_configuration"], "a layer without the settings is unchanged")
}

func TestTrimLadderStepsAreNoopsTheSecondTime(t *testing.T) {
	p := trimTestPayload(t, 10)
	for _, step := range p.TrimLadder() {
		_, _, err := step.Apply()
		require.NoError(t, err)
	}
	for _, step := range p.TrimLadder() {
		saved, items, err := step.Apply()
		require.NoError(t, err)
		assert.Zero(t, saved, step.Name)
		assert.Zero(t, items, step.Name)
	}
}

func TestTrimLadderInvalidLayer(t *testing.T) {
	// The scan doesn't recognize a flow mapping, so the layer is parsed, which fails.
	p := &Payload{Metadata: agentMetadata{"full_configuration": "{a: [", "other": 1}}
	_, _, err := p.TrimLadder()[0].Apply()
	assert.Error(t, err)
}

// TestRemoveTopLevelKeysMatchesParsing checks that the scan removes what parsing removes, from
// layers written as the agent writes them.
func TestRemoveTopLevelKeysMatchesParsing(t *testing.T) {
	ia := &Data{log: logmock.New(t)}
	conf := map[string]interface{}{
		"api_key":                        "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		"metric_filterlist":              []interface{}{"a.b", "c<&>", "- d", "e: f", "metric_tag_filterlist: x"},
		"metric_filterlist_match_prefix": true,
		"metric_filterlist_prefix":       []interface{}{},
		"metric_tag_filterlist": []interface{}{
			map[string]interface{}{"metric_name": "m", "tags": []string{"a", "b"}, "action": "exclude"},
		},
		"multiline":   "first line\n\nthird line after an empty one\nmetric_filterlist: not a key\n",
		"long":        strings.Repeat("word ", 40) + "metric_filterlist: still not a key",
		"quoted":      "\"metric_filterlist\": 1",
		"nested":      map[string]interface{}{"metric_filterlist": []interface{}{"kept"}, "deep": map[string]interface{}{"x": 1}},
		"empty_map":   map[string]interface{}{},
		"empty_list":  []interface{}{},
		"null":        nil,
		"proxy":       map[string]interface{}{"https": "http://user:password@host:3128"},
		"z_last_list": []interface{}{1, 2},
	}
	for _, keys := range [][]string{
		metricFilterSettings,
		{"metric_filterlist"},
		{"z_last_list"},
		{"absent"},
	} {
		layer, err := ia.marshalAndScrub(scrubber.NewWithDefaults(), conf)
		require.NoError(t, err)

		scanned, removed, ok := removeTopLevelKeys(layer, keys)
		require.True(t, ok, "the scan recognizes a layer written by the agent:\n%s", layer)
		parsed, wantRemoved, err := removeTopLevelKeysParsed(layer, keys)
		require.NoError(t, err)
		assert.Equal(t, wantRemoved, removed, "keys %v", keys)

		var got, want map[string]interface{}
		require.NoError(t, yaml.Unmarshal([]byte(scanned), &got), "keys %v:\n%s", keys, scanned)
		require.NoError(t, yaml.Unmarshal([]byte(parsed), &want))
		assert.Equal(t, want, got, "keys %v", keys)
	}
}

// TestRemoveTopLevelKeysEmptiesLayer checks that a layer left without settings decodes as an empty
// mapping, as parsing leaves it.
func TestRemoveTopLevelKeysEmptiesLayer(t *testing.T) {
	ia := &Data{log: logmock.New(t)}
	layer, err := ia.marshalAndScrub(scrubber.NewWithDefaults(), map[string]interface{}{
		"metric_tag_filterlist": []interface{}{map[string]interface{}{"metric_name": "m", "tags": []string{"a"}}},
	})
	require.NoError(t, err)

	scanned, removed, ok := removeTopLevelKeys(layer, metricFilterSettings)
	require.True(t, ok)
	assert.Equal(t, 1, removed)
	parsed, _, err := removeTopLevelKeysParsed(layer, metricFilterSettings)
	require.NoError(t, err)
	assert.Equal(t, parsed, scanned)

	var got map[string]interface{}
	require.NoError(t, yaml.Unmarshal([]byte(scanned), &got))
	assert.NotNil(t, got)
	assert.Empty(t, got)
}

func TestRemoveTopLevelKeysUnrecognized(t *testing.T) {
	for _, doc := range []string{
		"{a: 1}\n",
		"---\na: 1\n",
		"\"metric_filterlist\": [a]\n",
		"'metric_tag_filterlist': [a]\n",
		"# comment\na: 1\n",
		"? complex\n: 1\n",
		"\ta: 1\n",
		"plain scalar\n",
	} {
		_, _, ok := removeTopLevelKeys(doc, metricFilterSettings)
		assert.False(t, ok, doc)
	}
	out, removed, ok := removeTopLevelKeys("a: 1\nmetric_filterlist:\n- x\n-\n  - y\nmetric_filterlist_x: 2\nb:\n  c: 3\n", metricFilterSettings)
	require.True(t, ok)
	assert.Equal(t, 1, removed)
	assert.Equal(t, "a: 1\nmetric_filterlist_x: 2\nb:\n  c: 3\n", out)
	out, removed, ok = removeTopLevelKeys("\"null\": 1\nmetric_filterlist: []\n'yes': 2\n", metricFilterSettings)
	require.True(t, ok)
	assert.Equal(t, 1, removed)
	assert.Equal(t, "\"null\": 1\n'yes': 2\n", out)
	out, removed, ok = removeTopLevelKeys("metric_filterlist: []", metricFilterSettings)
	require.True(t, ok)
	assert.Equal(t, 1, removed)
	assert.Equal(t, "{}\n", out, "a layer left without settings stays a mapping")
}

// TestTrimThroughGuard runs the trim through the size guard, as the serializer does.
func TestTrimThroughGuard(t *testing.T) {
	tests := []struct {
		name  string
		steps []string
	}{
		{"merged layers suffice", []string{"metric_filters_merged_layers"}},
		{"all layers", []string{"metric_filters_merged_layers", "metric_filters_all_layers"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// size the target from a reference payload trimmed with the expected steps
			ref := trimTestPayload(t, 2000)
			for _, step := range ref.TrimLadder()[:len(tc.steps)] {
				_, _, err := step.Apply()
				require.NoError(t, err)
			}
			target := marshalSize(t, ref) + 512 // room for the _trimmed marker

			p := trimTestPayload(t, 2000)
			body, err := p.MarshalJSON()
			require.NoError(t, err)
			require.Greater(t, len(body), target)

			plan, err := sizeguard.New().Evaluate(p, body, sizeguard.Policy{Target: target, Mode: sizeguard.ModeReshape, MaxChunks: 32})
			require.NoError(t, err)
			require.Equal(t, sizeguard.DecisionTrim, plan.Decision)
			parts, err := plan.Collect()
			require.NoError(t, err)
			require.Len(t, parts, 1)
			assert.LessOrEqual(t, len(parts[0].Body), target)
			assert.Zero(t, plan.Mismatches)

			var got struct {
				Trimmed []sizeguard.TrimRecord `json:"_trimmed"`
			}
			require.NoError(t, json.Unmarshal(parts[0].Body, &got))
			var steps []string
			for _, r := range got.Trimmed {
				steps = append(steps, r.Step)
			}
			assert.Equal(t, tc.steps, steps)
		})
	}
}

func BenchmarkTrim(b *testing.B) {
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		p := trimTestPayload(b, 10000) // the size of the policy of AGENT-16470
		body, err := p.MarshalJSON()
		require.NoError(b, err)
		b.ReportMetric(float64(len(body)), "body_bytes")
		b.StartTimer()
		plan, err := sizeguard.New().Evaluate(p, body, sizeguard.Policy{Target: len(body) / 2, Mode: sizeguard.ModeReshape, MaxChunks: 32})
		if err != nil {
			b.Fatal(err)
		}
		if _, err := plan.Collect(); err != nil {
			b.Fatal(err)
		}
	}
}
