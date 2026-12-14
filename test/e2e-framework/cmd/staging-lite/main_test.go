// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package main

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	helminstaller "github.com/DataDog/datadog-agent/test/e2e-framework/testing/installers/kubernetes/helm"
)

func TestAgentClusterName(t *testing.T) {
	assert.Equal(t, "staging-lite-my-env", agentClusterName("My_Env"))

	// Long names stay valid and distinct, and keep the prefix the dddev log index filters on.
	a := agentClusterName("regression-investigation-team-a")
	b := agentClusterName("regression-investigation-team-b")
	assert.NotEqual(t, a, b)
	for _, n := range []string{a, b} {
		assert.LessOrEqual(t, len(n), 40)
		assert.True(t, strings.HasPrefix(n, "staging-lite-"), n)
	}
}

func TestSplitImage(t *testing.T) {
	for image, want := range map[string][2]string{
		"registry.datadoghq.com/agent:7.86.0":      {"registry.datadoghq.com/agent", "7.86.0"},
		"localhost:5000/agent":                     {"localhost:5000/agent", "latest"},
		"localhost:5000/agent:dev":                 {"localhost:5000/agent", "dev"},
		"staging-lite/agent:overlay-1796045239459": {"staging-lite/agent", "overlay-1796045239459"},
	} {
		repo, tag := splitImage(image)
		assert.Equal(t, want, [2]string{repo, tag}, image)
	}
}

func TestDeployFlagsCheck(t *testing.T) {
	for _, tc := range []struct {
		name  string
		flags deployFlags
		ok    bool
	}{
		{"helm", deployFlags{installer: installerHelm, values: "v.yaml", chartVersion: "3.269.1"}, true},
		{"operator", deployFlags{installer: installerOperator, datadogAgent: "dda.yaml", operatorChart: "2.10.0"}, true},
		{"helm with an operator flag", deployFlags{installer: installerHelm, datadogAgent: "dda.yaml"}, false},
		{"operator with Helm values", deployFlags{installer: installerOperator, values: "v.yaml"}, false},
		{"operator with a scenario's Helm values", deployFlags{installer: installerOperator, extraValues: map[string]any{}}, false},
		{"unknown installer", deployFlags{installer: "kustomize"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.flags.check()
			if tc.ok && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !tc.ok && err == nil {
				t.Fatal("expected an error")
			}
		})
	}
}

func TestIsVersionTag(t *testing.T) {
	for tag, want := range map[string]bool{
		"7.86.0": true, "7.86.0-rc.2": true, "7.86.0-jmx": true, "latest": true, "7": true, "7-jmx": true,
		"157135425-415f40cb": false, "overlay-1796205563": false, "dev": false, "": false,
	} {
		if got := isVersionTag(tag); got != want {
			t.Errorf("isVersionTag(%q) = %v, want %v", tag, got, want)
		}
	}
}

func TestChurnObservationError(t *testing.T) {
	outage := errors.New("fakeintake unreachable")
	for _, tc := range []struct {
		name        string
		seen, pods  int
		lastErr     error
		wantVerdict bool
	}{
		{"every line seen, whatever the last query", 10, 10, outage, true},
		{"the last query succeeded: a low coverage is a verdict", 3, 10, nil, true},
		// An early query succeeded before the lines arrived, then fakeintake went away until the deadline.
		{"the last query failed with lines missing", 3, 10, outage, false},
		{"no query ever succeeded", 0, 10, outage, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := churnObservationError(tc.seen, tc.pods, tc.lastErr)
			if tc.wantVerdict && err != nil {
				t.Fatalf("expected a verdict, got %v", err)
			}
			if !tc.wantVerdict && !errors.Is(err, outage) {
				t.Fatalf("expected an inconclusive run wrapping the query error, got %v", err)
			}
		})
	}
}

// An overlay adding a variable to the node Agent keeps the DogStatsD stream socket the workloads send to.
func TestOverlayEnvKeepsTheStreamSocket(t *testing.T) {
	values := map[string]any{"agents": map[string]any{"containers": map[string]any{"agent": map[string]any{"env": dogstatsdStreamEnv()}}}}
	helminstaller.MergeValues(values, map[string]any{"agents": map[string]any{"containers": map[string]any{"agent": map[string]any{
		"env": []any{map[string]any{"name": "DD_LOG_LEVEL", "value": "debug"}},
	}}}})
	env := values["agents"].(map[string]any)["containers"].(map[string]any)["agent"].(map[string]any)["env"].([]any)
	var names []string
	for _, e := range env {
		names = append(names, e.(map[string]any)["name"].(string))
	}
	if !slices.Contains(names, "DD_DOGSTATSD_STREAM_SOCKET") || !slices.Contains(names, "DD_LOG_LEVEL") {
		t.Fatalf("env lost a variable: %v", names)
	}
}
