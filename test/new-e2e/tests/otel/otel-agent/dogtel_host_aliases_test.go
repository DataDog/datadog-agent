// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package otelagent

import (
	"context"
	"encoding/json"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"

	provlocal "github.com/DataDog/datadog-agent/test/e2e-framework/testing/provisioners/local/kubernetes"
	"github.com/DataDog/datadog-agent/test/fakeintake/aggregator"
	"github.com/DataDog/datadog-agent/test/new-e2e/tests/otel/utils"
)

// ec2InstanceID matches an EC2 instance ID, the host alias that ties the
// otel-agent's hostname to the one the OTLP mapping gives telemetry with an
// EC2 host.id.
var ec2InstanceID = regexp.MustCompile(`^i-[0-9a-f]{8,17}$`)

// TestDogtelHostAliases checks that the otel-agent sends, for the hostname it
// resolves, a host metadata payload with its host aliases and nothing else.
// The cluster runs on an EC2 instance, so the aliases include its instance ID,
// which differs from the <node>-<cluster> hostname.
func (s *dogtelNodefilterTestSuite) TestDogtelHostAliases() {
	if provlocal.IsKindLocal() {
		s.T().Skip("a local kind cluster runs on no cloud provider, so the otel-agent has no host alias to send")
	}
	want := getPodByAppLabel(s, "datadog", s.Env().Agent.LinuxNodeAgent.LabelSelectors["app"]).Spec.NodeName + "-" + dogtelNodefilterClusterName

	// dogtel-standalone.yml has the otel-agent send them every minute.
	require.EventuallyWithT(s.T(), func(c *assert.CollectT) {
		payloads, err := intakePayloads(s)
		require.NoError(c, err)
		var aliases []string
		var instanceID string
		for _, p := range hostAliasesPayloads(payloads) {
			if p.InternalHostname == want {
				assert.Equal(c, want, p.Meta.Hostname)
				aliases = p.Meta.HostAliases
				instanceID = p.Meta.InstanceID
			}
		}
		require.NotEmpty(c, aliases, "no host aliases payload for hostname %q among the /intake/ payloads with the keys %v", want, payloadKeys(payloads))
		assert.NotContains(c, aliases, want, "the hostname itself isn't an alias to send")
		assert.True(c, slices.ContainsFunc(aliases, ec2InstanceID.MatchString), "host aliases %v should include the EC2 instance ID", aliases)
		// The instance ID comes from the EC2 metadata endpoint, which the
		// otel-agent pod may not reach, where the alias falls back on DMI.
		if instanceID != "" {
			assert.Contains(c, aliases, instanceID, "instance-id should be the EC2 instance ID among the aliases")
		}
	}, 3*time.Minute, 10*time.Second)
}

// Logged by the otel-agent when it starts leaving the host aliases to the core
// Agent, and when it stops.
const (
	leavesHostAliasesLog = "Not sending host aliases: the core Agent pod"
	takesHostAliasesLog  = "no longer runs on this node, or isn't ready: sending host aliases"
)

// TestDogtelLeavesHostAliasesToCoreAgent checks that the otel-agent detects
// the core Agent on its node, whose pod the Datadog Helm chart labels
// agent.datadoghq.com/component=agent, and then sends no host aliases: that
// Agent sends them with its full host metadata, and the backend would replace
// one alias set with the other.
func (s *dogtelCoexistTestSuite) TestDogtelLeavesHostAliasesToCoreAgent() {
	otelAgentApp := s.Env().Agent.LinuxNodeAgent.LabelSelectors["app"]
	otelAgentPod := getPodByAppLabel(s, "datadog", otelAgentApp)
	// The logs below are the current otel-agent container's only.
	restarts := restartCount(s, otelAgentPod, "otel-agent")

	var detected time.Time
	require.EventuallyWithT(s.T(), func(c *assert.CollectT) {
		logs, err := containerLogs(s, otelAgentPod, "otel-agent")
		require.NoError(c, err)
		lines := linesWith(logs, leavesHostAliasesLog)
		require.NotEmpty(c, lines, "the otel-agent hasn't logged %q yet. Its host aliases logs: %q", leavesHostAliasesLog, linesWith(logs, "host aliases"))
		detected, err = logTime(lines[0])
		require.NoError(c, err)
	}, 5*time.Minute, 10*time.Second)

	// Host aliases the otel-agent sent before it detected the core Agent can
	// still reach fakeintake shortly after.
	since := detected.Add(30 * time.Second)
	// Wait for two more sending intervals (1 minute in dogtel-standalone.yml),
	// which would bring host aliases if the otel-agent sent them, from now at
	// the earliest: when the test is retried on the same infrastructure, the
	// detection can be long past, and fakeintake reset since.
	start := since
	if now := time.Now(); now.After(start) {
		start = now
	}
	until := start.Add(2 * time.Minute)
	require.EventuallyWithT(s.T(), func(c *assert.CollectT) {
		assert.True(c, time.Now().After(until), "waiting until %s for the otel-agent to have had two chances to send host aliases", until.Format(time.RFC3339))
	}, time.Until(until)+time.Minute, 15*time.Second)

	logs, err := containerLogs(s, otelAgentPod, "otel-agent")
	require.NoError(s.T(), err)
	assert.Empty(s.T(), linesWith(logs, takesHostAliasesLog), "the otel-agent stopped leaving the host aliases to the core Agent")
	assert.Equal(s.T(), restarts, restartCount(s, getPodByAppLabel(s, "datadog", otelAgentApp), "otel-agent"), "the otel-agent restarted, so its logs may miss lines")

	payloads, err := intakePayloads(s)
	require.NoError(s.T(), err)
	var sent []hostAliasesPayload
	for _, p := range hostAliasesPayloads(payloads) {
		if p.received.After(since) {
			sent = append(sent, p)
		}
	}
	assert.Empty(s.T(), sent, "the otel-agent sent host aliases after %s although the core Agent runs on its node", since.Format(time.RFC3339))
}

// containerLogs returns the logs of containerName in pod so far, each line
// prefixed with the time the kubelet received it.
func containerLogs(s utils.OTelTestSuite, pod corev1.Pod, containerName string) (string, error) {
	logs, err := s.Env().KubernetesCluster.Client().CoreV1().Pods(pod.Namespace).
		GetLogs(pod.Name, &corev1.PodLogOptions{Container: containerName, Timestamps: true}).
		DoRaw(context.Background())
	return string(logs), err
}

// restartCount returns how many times containerName of pod restarted.
func restartCount(s utils.OTelTestSuite, pod corev1.Pod, containerName string) int32 {
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.Name == containerName {
			return cs.RestartCount
		}
	}
	require.Failf(s.T(), "container not found", "no status for container %s in pod %s", containerName, pod.Name)
	return 0
}

// logTime returns the time the kubelet prefixes a line of containerLogs with.
func logTime(line string) (time.Time, error) {
	timestamp, _, _ := strings.Cut(line, " ")
	return time.Parse(time.RFC3339Nano, timestamp)
}

// intakePayload is a JSON payload fakeintake received on /intake/, where the
// Agent posts host metadata and events alike.
type intakePayload struct {
	received time.Time
	fields   map[string]json.RawMessage
}

// intakePayloads returns the JSON objects fakeintake received on /intake/,
// skipping any other payload.
func intakePayloads(s utils.OTelTestSuite) ([]intakePayload, error) {
	raw, err := s.Env().FakeIntake.Client().GetRawPayloads("/intake/")
	if err != nil {
		return nil, err
	}
	payloads := make([]intakePayload, 0, len(raw))
	for _, p := range raw {
		inflated, err := aggregator.Inflate(p.Data, p.Encoding)
		if err != nil {
			continue
		}
		var fields map[string]json.RawMessage
		if json.Unmarshal(inflated, &fields) != nil {
			continue
		}
		payloads = append(payloads, intakePayload{received: p.Timestamp, fields: fields})
	}
	return payloads, nil
}

// hostAliasesPayload is the payload the dogtel extension sends: the
// otel-agent's hostname and the other names of its host.
type hostAliasesPayload struct {
	received         time.Time
	InternalHostname string `json:"internalHostname"`
	Meta             struct {
		Hostname    string   `json:"hostname"`
		HostAliases []string `json:"host_aliases"`
		InstanceID  string   `json:"instance-id"`
		EC2Hostname string   `json:"ec2-hostname"`
	} `json:"meta"`
}

// hostAliasesPayloads returns the payloads shaped like the dogtel extension's:
// internalHostname and meta only, with hostname and host_aliases in meta, and
// possibly instance-id, ec2-hostname and agent-hostname, but nothing else. The core Agent's host
// metadata carries many more fields.
func hostAliasesPayloads(payloads []intakePayload) []hostAliasesPayload {
	var found []hostAliasesPayload
	for _, p := range payloads {
		if !hasKeys(p.fields, "internalHostname", "meta") {
			continue
		}
		var meta map[string]json.RawMessage
		if json.Unmarshal(p.fields["meta"], &meta) != nil {
			continue
		}
		delete(meta, "instance-id")
		delete(meta, "ec2-hostname")
		delete(meta, "agent-hostname")
		if !hasKeys(meta, "hostname", "host_aliases") {
			continue
		}
		hap := hostAliasesPayload{received: p.received}
		if json.Unmarshal(p.fields["internalHostname"], &hap.InternalHostname) != nil ||
			json.Unmarshal(p.fields["meta"], &hap.Meta) != nil {
			continue
		}
		found = append(found, hap)
	}
	return found
}

// hasKeys reports whether the keys of m are exactly keys.
func hasKeys(m map[string]json.RawMessage, keys ...string) bool {
	return len(m) == len(keys) && !slices.ContainsFunc(keys, func(k string) bool {
		_, ok := m[k]
		return !ok
	})
}

// payloadKeys lists the sorted top-level keys of each payload, for failure messages.
func payloadKeys(payloads []intakePayload) [][]string {
	keys := make([][]string, 0, len(payloads))
	for _, p := range payloads {
		keys = append(keys, slices.Sorted(maps.Keys(p.fields)))
	}
	return keys
}
