// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package preflightmode

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// atelMetric is one series of an agent telemetry metric.
type atelMetric struct {
	Value float64           `json:"value"`
	Tags  map[string]string `json:"tags"`
}

type atelMessage struct {
	RequestType string          `json:"request_type"`
	Payload     json.RawMessage `json:"payload"`
}

// parseAgentTelemetryMetrics returns the metrics in the output of
// `agent diagnose show-metadata agent-telemetry`, grouped by name. A metric with several tag sets
// is spread across several messages, one tag set per message.
//
// Copied from parseCOATMetrics in test/new-e2e/tests/gpu rather than shared, so that this suite
// does not have to depend on, or change, an unrelated one.
func parseAgentTelemetryMetrics(output string) (map[string][]atelMetric, error) {
	// The command output can contain log lines around the JSON payload.
	start := strings.Index(output, "{")
	end := strings.LastIndex(output, "}")
	if start < 0 || end < start {
		return nil, fmt.Errorf("no JSON payload in output: %s", output)
	}

	var top atelMessage
	if err := json.Unmarshal([]byte(output[start:end+1]), &top); err != nil {
		return nil, fmt.Errorf("failed to parse agent telemetry payload: %w", err)
	}

	var messages []atelMessage
	switch top.RequestType {
	case "agent-metrics":
		messages = []atelMessage{top}
	case "message-batch":
		if err := json.Unmarshal(top.Payload, &messages); err != nil {
			return nil, fmt.Errorf("failed to parse agent telemetry batch: %w", err)
		}
	default:
		return nil, fmt.Errorf("unexpected agent telemetry request type %q in output: %s", top.RequestType, output)
	}

	metrics := make(map[string][]atelMetric)
	for _, msg := range messages {
		if msg.RequestType != "agent-metrics" {
			continue
		}
		var payload struct {
			Metrics map[string]json.RawMessage `json:"metrics"`
		}
		if err := json.Unmarshal(msg.Payload, &payload); err != nil {
			return nil, fmt.Errorf("failed to parse agent telemetry metrics: %w", err)
		}
		for name, raw := range payload.Metrics {
			if name == "agent_metadata" {
				continue
			}
			var m atelMetric
			if err := json.Unmarshal(raw, &m); err != nil {
				return nil, fmt.Errorf("failed to parse agent telemetry metric %s: %w", name, err)
			}
			metrics[name] = append(metrics[name], m)
		}
	}
	return metrics, nil
}

// tagKeys returns the keys of tags, so that a series' tag set can be compared without its values.
func tagKeys(tags map[string]string) []string {
	keys := make([]string, 0, len(tags))
	for k := range tags {
		keys = append(keys, k)
	}
	return keys
}

// assertFindingTagSet asserts the tag set of one data_plane.preflight_mode_finding series: it
// carries emitter and finding, every other key is one the profile preserves, and no value is empty.
// Agent telemetry does not send a preserved tag whose value is empty, so the labels that do not
// apply to a finding are absent rather than present with an empty value.
func assertFindingTagSet(t assert.TestingT, tags map[string]string) bool {
	ok := true
	for _, key := range preflightModeFindingRequiredTagKeys {
		ok = assert.Containsf(t, tags, key, "%s series is missing %s: %v", preflightModeFindingMetric, key, tags) && ok
	}
	ok = assert.Subsetf(t, preflightModeFindingTagKeys, tagKeys(tags), "unexpected tag set on %s", preflightModeFindingMetric) && ok
	for key, value := range tags {
		ok = assert.NotEmptyf(t, value, "%s series has an empty %s tag: %v", preflightModeFindingMetric, key, tags) && ok
	}
	return ok
}

// TestAssertFindingTagSet checks that assertFindingTagSet accepts the tag sets agent telemetry
// sends and rejects the ones it must not.
func TestAssertFindingTagSet(t *testing.T) {
	for _, tc := range []struct {
		name string
		tags map[string]string
		want bool
	}{
		{"log finding", map[string]string{"emitter": "agent", "finding": "warnings_in_log", "source_file": "src/config.rs", "source_line": "42", "config_key": preflightModeWarningKey}, true},
		{"spawn_failed", map[string]string{"emitter": "agent", "finding": "spawn_failed", "spawn_stage": "workdir", "spawn_error": "read_only"}, true},
		{"finding without location", map[string]string{"emitter": "agent", "finding": "probe_failed"}, true},
		{"empty value", map[string]string{"emitter": "agent", "finding": "warnings_in_log", "source_file": "src/config.rs", "source_line": "42", "spawn_stage": ""}, false},
		{"missing finding", map[string]string{"emitter": "agent", "source_file": "src/config.rs"}, false},
		{"tag not in profile", map[string]string{"emitter": "agent", "finding": "errors_in_log", "message": "boom"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, assertFindingTagSet(new(assert.CollectT), tc.tags))
		})
	}
}

// TestParseAgentTelemetryMetrics runs without any infrastructure. The fixtures are trimmed from
// what comp/core/agenttelemetry's getAsJSON produces for the data-plane-preflight-mode profile:
// a payload with nothing to report is an empty batch, and one with several metrics is a single
// agent-metrics message keyed by the profile's metric names. Preserved tags with an empty value
// are not in the payload.
func TestParseAgentTelemetryMetrics(t *testing.T) {
	t.Run("empty batch", func(t *testing.T) {
		metrics, err := parseAgentTelemetryMetrics(`{"api_version":"v2","payload":[],"request_type":"message-batch"}`)
		require.NoError(t, err)
		assert.Empty(t, metrics)
	})

	t.Run("single message surrounded by log lines", func(t *testing.T) {
		output := `2026-11-24 17:31:48 UTC | CORE | INFO | some log line
{
	"api_version": "v2",
	"payload": {
		"message": "Agent metrics",
		"metrics": {
			"agent_metadata": {"hostname": "h", "os": "linux"},
			"data_plane.preflight_mode_duration_seconds": {"tags": {"emitter": "agent"}, "type": "gauge", "value": 181.5},
			"data_plane.preflight_mode_finding": {
				"tags": {"emitter": "agent", "finding": "spawn_failed", "spawn_error": "read_only", "spawn_stage": "workdir"},
				"type": "counter",
				"value": 1
			},
			"data_plane.preflight_mode_result": {"tags": {"emitter": "agent", "result": "spawn_failed"}, "type": "counter", "value": 1}
		}
	},
	"request_type": "agent-metrics"
}
`
		metrics, err := parseAgentTelemetryMetrics(output)
		require.NoError(t, err)
		assert.NotContains(t, metrics, "agent_metadata")

		require.Len(t, metrics[preflightModeFindingMetric], 1)
		finding := metrics[preflightModeFindingMetric][0]
		assertFindingTagSet(t, finding.Tags)
		assert.ElementsMatch(t, []string{"emitter", "finding", "spawn_stage", "spawn_error"}, tagKeys(finding.Tags))
		assert.Equal(t, "workdir", finding.Tags["spawn_stage"])

		require.Len(t, metrics[preflightModeResultMetric], 1)
		assert.ElementsMatch(t, preflightModeResultTagKeys, tagKeys(metrics[preflightModeResultMetric][0].Tags))

		require.Len(t, metrics[preflightModeDurationMetric], 1)
		assert.InDelta(t, 181.5, metrics[preflightModeDurationMetric][0].Value, 0.001)
	})

	t.Run("skipped result carries its reason", func(t *testing.T) {
		output := `{"request_type":"agent-metrics","payload":{"metrics":{
			"data_plane.preflight_mode_result":{"tags":{"emitter":"agent","result":"skipped","skip_reason":"no_writable_dir"},"type":"counter","value":1}
		}}}`
		metrics, err := parseAgentTelemetryMetrics(output)
		require.NoError(t, err)

		require.Len(t, metrics[preflightModeResultMetric], 1)
		result := metrics[preflightModeResultMetric][0]
		assert.ElementsMatch(t, append([]string{"skip_reason"}, preflightModeResultTagKeys...), tagKeys(result.Tags))
		assert.Equal(t, "no_writable_dir", result.Tags["skip_reason"])
		assert.NotContains(t, acceptableHealthyResults, result.Tags["result"])
	})

	t.Run("batch with one tag set per message", func(t *testing.T) {
		output := `{"payload":[
			{"request_type":"agent-metrics","payload":{"metrics":{"data_plane.preflight_mode_finding":{"tags":{"finding":"errors_in_log"},"value":1}}}},
			{"request_type":"agent-metrics","payload":{"metrics":{"data_plane.preflight_mode_finding":{"tags":{"finding":"warnings_in_log"},"value":2}}}},
			{"request_type":"agent-logs","payload":{}}
		],"request_type":"message-batch"}`
		metrics, err := parseAgentTelemetryMetrics(output)
		require.NoError(t, err)
		assert.Len(t, metrics[preflightModeFindingMetric], 2)
	})

	t.Run("no JSON", func(t *testing.T) {
		_, err := parseAgentTelemetryMetrics("Error: agent-telemetry is not enabled")
		assert.Error(t, err)
	})
}
