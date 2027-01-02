// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package agenthealth

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/agent-payload/v5/healthplatform"

	"github.com/DataDog/datadog-agent/test/fakeintake/aggregator"
	fakeintakeclient "github.com/DataDog/datadog-agent/test/fakeintake/client"
)

const (
	// agentTelemetryEndpoint is where the Agent sends its agent telemetry (COAT) payloads.
	agentTelemetryEndpoint = "/api/v2/apmtelemetry"
	// activeIssuesMetric is the store's gauge, as named in the COAT payload.
	activeIssuesMetric = "health_platform.active_issues"
	// agentTelemetryTimeout bounds the wait for the checks profile's first collection, 30s after
	// the Agent starts (start_after in comp/core/agenttelemetry/impl/defaultProfiles.yaml).
	agentTelemetryTimeout = 3 * time.Minute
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

// getAgentTelemetryMetrics returns the series of the agent telemetry metric name in every payload
// fakeintake received. fakeintake has no typed aggregator for agent-metrics messages, so this
// decodes the raw payloads. A metric with several tag sets is spread across several messages, one
// tag set per message.
func getAgentTelemetryMetrics(fi *fakeintakeclient.Client, name string) ([]atelMetric, error) {
	payloads, err := fi.GetRawPayloads(agentTelemetryEndpoint)
	if err != nil {
		return nil, err
	}
	var series []atelMetric
	for _, p := range payloads {
		data, err := aggregator.Inflate(p.Data, p.Encoding)
		if err != nil {
			return nil, fmt.Errorf("failed to inflate agent telemetry payload: %w", err)
		}
		var top atelMessage
		if err := json.Unmarshal(data, &top); err != nil {
			// The endpoint also receives payloads that are not agent telemetry JSON.
			continue
		}
		messages := []atelMessage{top}
		if top.RequestType == "message-batch" {
			messages = nil
			if err := json.Unmarshal(top.Payload, &messages); err != nil {
				return nil, fmt.Errorf("failed to parse agent telemetry batch: %w", err)
			}
		}
		for _, msg := range messages {
			if msg.RequestType != "agent-metrics" {
				continue
			}
			var body struct {
				Metrics map[string]json.RawMessage `json:"metrics"`
			}
			if err := json.Unmarshal(msg.Payload, &body); err != nil {
				return nil, fmt.Errorf("failed to parse agent telemetry metrics: %w", err)
			}
			raw, ok := body.Metrics[name]
			if !ok {
				continue
			}
			var m atelMetric
			if err := json.Unmarshal(raw, &m); err != nil {
				return nil, fmt.Errorf("failed to parse agent telemetry metric %s: %w", name, err)
			}
			series = append(series, m)
		}
	}
	return series, nil
}

// TestActiveIssuesInAgentTelemetry verifies that a running Agent sends the store's
// health_platform.active_issues gauge through agent telemetry, tagged with the issue's type and
// severity. The store and profile unit tests use mock telemetry, so this covers the default
// profile's tag filtering and the payload serialization on a real host.
//
// The Docker check runs at startup and then every 15 minutes, so the test breaks the socket and
// restarts the Agent for the check to report the issue. It then restarts the Agent again: a
// graceful stop saves the issue with its severity, and the store restores it, setting the gauge,
// in its start hook. The checks profile first collects 30s after agent telemetry's own start hook,
// so the gauge is included as long as the Agent's startup reaches the store within those 30s,
// whatever the Docker check does. The check also reports the issue again at startup, so this does
// not prove that severity survives a restart: the store's unit tests cover that.
func (suite *dockerPermissionSuite) TestActiveIssuesInAgentTelemetry() {
	host := suite.Env().RemoteHost
	agent := suite.Env().Agent
	fakeIntake := suite.Env().Fakeintake.Client()
	// Testify points suite.T() back at the parent suite before cleanups run, so keep this test's.
	t := suite.T()

	// issueID is a prefix: the actual id is scoped by a host discriminator.
	const issueID = "docker-socket-permissions"

	waitReady := func() {
		require.EventuallyWithT(t, func(ct *assert.CollectT) {
			assert.True(ct, agent.Client.IsReady())
		}, 2*time.Minute, 10*time.Second, "agent not ready after restart")
	}
	restartAgent := func() {
		require.NoError(t, agent.Client.Restart())
		waitReady()
	}

	// Leave the shared environment as this test found it, so later tests in the suite don't see
	// its socket mode, active issue or payloads.
	originalMode := strings.TrimSpace(host.MustExecute("stat -c '%a' /var/run/docker.sock"))
	t.Cleanup(func() {
		host.MustExecute("sudo chmod " + originalMode + " /var/run/docker.sock")
		restartAgent()
		assert.NoError(t, fakeIntake.FlushServerAndResetAggregators())
	})

	host.MustExecute("sudo chmod 660 /var/run/docker.sock")
	// Reset so a payload from an earlier test can't satisfy the wait below.
	require.NoError(t, fakeIntake.FlushServerAndResetAggregators())
	restartAgent()

	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		payloads, err := fakeIntake.GetAgentHealth()
		assert.NoError(ct, err)
		var found bool
		for _, p := range payloads {
			for _, iss := range findIssuesByPrefix(p, issueID) {
				if iss.PersistedIssue != nil && iss.PersistedIssue.State == healthplatform.IssueState_ISSUE_STATE_ACTIVE {
					found = true
				}
			}
		}
		assert.True(ct, found, "docker permission issue not found as ACTIVE in fakeintake")
	}, defaultIssueTimeout, defaultIssuePollInterval, "docker permission issue not detected as ACTIVE after restart")

	// Stop the Agent before resetting, so a scheduled collection from the first process can't land
	// after the reset and satisfy the assertion below: only the second process's payloads count.
	host.MustExecute("sudo systemctl stop datadog-agent")
	require.NoError(t, fakeIntake.FlushServerAndResetAggregators())
	host.MustExecute("sudo systemctl start datadog-agent")
	waitReady()

	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		series, err := getAgentTelemetryMetrics(fakeIntake, activeIssuesMetric)
		if !assert.NoError(ct, err) {
			return
		}
		var values []float64
		for _, s := range series {
			if s.Tags["issue_type"] == "docker_socket_permission" && s.Tags["severity"] == "ISSUE_SEVERITY_HIGH" {
				values = append(values, s.Value)
			}
		}
		assert.Contains(ct, values, 1.0,
			"%s{issue_type:docker_socket_permission,severity:ISSUE_SEVERITY_HIGH} = 1 not received; got %v", activeIssuesMetric, series)
	}, agentTelemetryTimeout, defaultIssuePollInterval, "active_issues gauge with severity not received through agent telemetry")
}
