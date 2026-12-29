// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package operator

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/fakeintake"
)

func envValues(t *testing.T, component map[string]interface{}) map[string]string {
	t.Helper()
	list, ok := component["env"].([]interface{})
	require.True(t, ok, "env is a list")
	values := map[string]string{}
	for _, e := range list {
		m := e.(map[string]interface{})
		values[m["name"].(string)] = m["value"].(string)
	}
	return values
}

func override(t *testing.T, dda map[string]interface{}, component string) map[string]interface{} {
	t.Helper()
	c, ok := dda["spec"].(map[string]interface{})["override"].(map[string]interface{})[component].(map[string]interface{})
	require.True(t, ok, "spec.override.%s is a map", component)
	return c
}

func TestBuildDatadogAgentPointsEveryProductAtFakeintake(t *testing.T) {
	fi := &fakeintake.FakeintakeOutput{URL: "http://fakeintake:80"}
	dda := buildDatadogAgent(Params{Namespace: "datadog"}, "my-cluster", fi, "{}", "")

	assert.Equal(t, "DatadogAgent", dda["kind"])
	assert.Equal(t, "dda", dda["metadata"].(map[string]interface{})["name"])
	for _, component := range []string{"nodeAgent", "clusterAgent"} {
		env := envValues(t, override(t, dda, component))
		for _, name := range []string{"DD_DD_URL", "DD_LOGS_CONFIG_LOGS_DD_URL", "DD_APM_DD_URL", "DD_PROCESS_CONFIG_PROCESS_DD_URL", "DD_ORCHESTRATOR_EXPLORER_ORCHESTRATOR_DD_URL"} {
			assert.Equal(t, fi.URL, env[name], "%s of %s", name, component)
		}
		assert.Equal(t, "true", env["DD_LOGS_CONFIG_USE_HTTP"], component)
	}
	global := dda["spec"].(map[string]interface{})["global"].(map[string]interface{})
	assert.Equal(t, "my-cluster", global["clusterName"])
}

func TestBuildDatadogAgentWithoutFakeintakeSetsNoEnv(t *testing.T) {
	dda := buildDatadogAgent(Params{Namespace: "datadog"}, "my-cluster", nil, "", "")
	assert.NotContains(t, override(t, dda, "nodeAgent"), "env")
}

func TestBuildDatadogAgentImages(t *testing.T) {
	dda := buildDatadogAgent(Params{
		Namespace:         "datadog",
		AgentImage:        Image{Repository: "registry.datadoghq.com/agent", Tag: "7.86.0", PullPolicy: "Never"},
		ClusterAgentImage: Image{Tag: "7.86.0"},
	}, "c", nil, "", "")
	// With a tag, the operator takes the name as is, instead of prefixing it with its registry.
	assert.Equal(t, map[string]interface{}{"name": "registry.datadoghq.com/agent:7.86.0", "pullPolicy": "Never"}, override(t, dda, "nodeAgent")["image"])
	assert.Equal(t, map[string]interface{}{"tag": "7.86.0"}, override(t, dda, "clusterAgent")["image"])

	// No image: the operator's default.
	dda = buildDatadogAgent(Params{Namespace: "datadog"}, "c", nil, "", "")
	assert.NotContains(t, override(t, dda, "nodeAgent"), "image")
}

func TestBuildDatadogAgentOverlayAddsToEnv(t *testing.T) {
	fi := &fakeintake.FakeintakeOutput{URL: "http://fakeintake:80"}
	dda := buildDatadogAgent(Params{
		Namespace: "datadog",
		DatadogAgent: map[string]interface{}{
			"spec": map[string]interface{}{
				"features": map[string]interface{}{"logCollection": map[string]interface{}{"enabled": true}},
				"override": map[string]interface{}{
					"nodeAgent": map[string]interface{}{
						"env": []interface{}{
							map[string]interface{}{"name": "DD_LOG_LEVEL", "value": "debug"},
							map[string]interface{}{"name": "DD_APM_DD_URL", "value": "http://elsewhere"},
						},
					},
				},
			},
		},
	}, "c", fi, "{}", "")

	env := envValues(t, override(t, dda, "nodeAgent"))
	assert.Equal(t, "debug", env["DD_LOG_LEVEL"], "the overlay's variable is added")
	assert.Equal(t, "http://elsewhere", env["DD_APM_DD_URL"], "the overlay's value wins")
	assert.Equal(t, fi.URL, env["DD_LOGS_CONFIG_LOGS_DD_URL"], "the installer's other variables stay")
	features := dda["spec"].(map[string]interface{})["features"].(map[string]interface{})
	assert.Equal(t, map[string]interface{}{"enabled": true}, features["logCollection"])
}

func TestRolledOut(t *testing.T) {
	ds := &appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Generation: 2}}
	ds.Status = appsv1.DaemonSetStatus{ObservedGeneration: 2, DesiredNumberScheduled: 1, UpdatedNumberScheduled: 1, NumberAvailable: 1}
	assert.True(t, daemonSetRolledOut(ds))
	ds.Status.ObservedGeneration = 1
	assert.False(t, daemonSetRolledOut(ds), "the controller hasn't seen the last spec")
	ds.Status = appsv1.DaemonSetStatus{ObservedGeneration: 2, DesiredNumberScheduled: 1, UpdatedNumberScheduled: 0, NumberAvailable: 1}
	assert.False(t, daemonSetRolledOut(ds), "the old pod still runs")
	ds.Status = appsv1.DaemonSetStatus{ObservedGeneration: 2}
	assert.False(t, daemonSetRolledOut(ds), "no pod scheduled yet")

	one := int32(1)
	dep := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Generation: 3}, Spec: appsv1.DeploymentSpec{Replicas: &one}}
	dep.Status = appsv1.DeploymentStatus{ObservedGeneration: 3, Replicas: 1, UpdatedReplicas: 1, AvailableReplicas: 1}
	assert.True(t, deploymentRolledOut(dep))
	dep.Status.Replicas = 2
	assert.False(t, deploymentRolledOut(dep), "an old replica is still terminating")
}

func TestBuildDatadogAgentOverlayTagWins(t *testing.T) {
	dda := buildDatadogAgent(Params{
		Namespace:  "datadog",
		AgentImage: Image{Repository: "registry.datadoghq.com/agent", Tag: "latest"},
		DatadogAgent: map[string]interface{}{"spec": map[string]interface{}{"override": map[string]interface{}{
			"nodeAgent": map[string]interface{}{"image": map[string]interface{}{"tag": "7.86.0"}},
		}}},
	}, "c", nil, "", "")
	assert.Equal(t, map[string]interface{}{"name": "registry.datadoghq.com/agent:7.86.0"}, override(t, dda, "nodeAgent")["image"])
}

func TestResolveImage(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   map[string]interface{}
		want map[string]interface{}
	}{
		{"full repository", map[string]interface{}{"name": "registry.datadoghq.com/agent", "tag": "7.86.0"}, map[string]interface{}{"name": "registry.datadoghq.com/agent:7.86.0"}},
		{"registry with a port", map[string]interface{}{"name": "localhost:5000/agent", "tag": "dev"}, map[string]interface{}{"name": "localhost:5000/agent:dev"}},
		{"short name, for the operator's registry", map[string]interface{}{"name": "agent", "tag": "7.86.0"}, map[string]interface{}{"name": "agent", "tag": "7.86.0"}},
		{"name with a tag already", map[string]interface{}{"name": "registry.datadoghq.com/agent:7.85.0", "tag": "7.86.0"}, map[string]interface{}{"name": "registry.datadoghq.com/agent:7.85.0", "tag": "7.86.0"}},
		{"tag only", map[string]interface{}{"tag": "7.86.0"}, map[string]interface{}{"tag": "7.86.0"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resolveImage(tc.in)
			assert.Equal(t, tc.want, tc.in)
		})
	}
}

func TestExpectedWorkloads(t *testing.T) {
	dda := buildDatadogAgent(Params{Namespace: "datadog"}, "c", nil, "", "")
	assert.Equal(t, workloads{agent: "dda-agent", clusterAgent: "dda-cluster-agent"}, expectedWorkloads(dda))

	dda = buildDatadogAgent(Params{Namespace: "datadog", AgentImage: Image{Repository: "registry.datadoghq.com/agent", Tag: "7.86.0"}}, "c", nil, "", "")
	assert.Equal(t, "registry.datadoghq.com/agent:7.86.0", expectedWorkloads(dda).agentImage, "a full image is checked on the DaemonSet")
	dda = buildDatadogAgent(Params{Namespace: "datadog", AgentImage: Image{Tag: "7.86.0"}}, "c", nil, "", "")
	assert.Empty(t, expectedWorkloads(dda).agentImage, "the operator builds the name of a tag alone")

	dda = buildDatadogAgent(Params{Namespace: "datadog", DatadogAgent: map[string]interface{}{"spec": map[string]interface{}{"override": map[string]interface{}{
		"nodeAgent":    map[string]interface{}{"name": "my-agent"},
		"clusterAgent": map[string]interface{}{"disabled": true},
	}}}}, "c", nil, "", "")
	assert.Equal(t, workloads{agent: "my-agent"}, expectedWorkloads(dda))
}

func TestSameHashes(t *testing.T) {
	assert.True(t, sameHashes(map[string]string{"a": "1"}, map[string]string{"a": "1"}))
	assert.False(t, sameHashes(map[string]string{"a": "1"}, map[string]string{"a": "2"}))
	assert.False(t, sameHashes(map[string]string{"a": "1"}, map[string]string{}), "a workload appeared")
	assert.False(t, sameHashes(map[string]string{"a": "1"}, map[string]string{"b": "1"}))
}

func TestBuildDatadogAgentOverlayReplacingOverride(t *testing.T) {
	// The API server rejects it: building it must not panic.
	dda := buildDatadogAgent(Params{Namespace: "datadog", DatadogAgent: map[string]interface{}{
		"spec": map[string]interface{}{"override": nil},
	}}, "c", nil, "", "")
	assert.Nil(t, dda["spec"].(map[string]interface{})["override"])
	assert.Equal(t, workloads{agent: "dda-agent", clusterAgent: "dda-cluster-agent"}, expectedWorkloads(dda))
}

func TestRunsImage(t *testing.T) {
	ds := &appsv1.DaemonSet{}
	ds.Spec.Template.Spec.Containers = []corev1.Container{{Name: "trace-agent", Image: "a:1"}, {Name: "agent", Image: "a:2"}}
	assert.True(t, runsImage(ds, "a:2"))
	assert.False(t, runsImage(ds, "a:1"), "the previous image")
	assert.True(t, runsImage(ds, ""), "nothing to check")
}

func TestBuildDatadogAgentPullSecret(t *testing.T) {
	dda := buildDatadogAgent(Params{Namespace: "datadog"}, "c", nil, "", "registry-credentials")
	want := []interface{}{map[string]interface{}{"name": "registry-credentials"}}
	for _, component := range []string{"nodeAgent", "clusterAgent"} {
		image := override(t, dda, component)["image"].(map[string]interface{})
		assert.Equal(t, want, image["pullSecrets"], component)
	}
}
