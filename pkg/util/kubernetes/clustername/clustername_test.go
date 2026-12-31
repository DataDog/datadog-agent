// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package clustername

import (
	"cmp"
	"context"
	"errors"
	"net/url"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/DataDog/datadog-agent/pkg/config/env"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/config/setup/constants"
	"github.com/DataDog/datadog-agent/pkg/util/cache"
	"github.com/DataDog/datadog-agent/pkg/util/flavor"
)

func TestGetClusterName(t *testing.T) {
	ctx := t.Context()
	mockConfig := configmock.New(t)
	// Disable cloud provider metadata detection to avoid real HTTP calls to
	// EC2/GCE/Azure metadata endpoints.
	mockConfig.SetInTest("cloud_provider_metadata", []string{})
	env.SetFeatures(t, env.Kubernetes)
	data := newClusterNameData()

	testClusterName := "laika"
	mockConfig.SetInTest("cluster_name", testClusterName)
	defer mockConfig.SetInTest("cluster_name", nil)

	assert.Equal(t, testClusterName, getClusterName(ctx, data, "hostname"))

	// Test caching and reset
	newClusterName := "youri"
	mockConfig.SetInTest("cluster_name", newClusterName)
	assert.Equal(t, testClusterName, getClusterName(ctx, data, "hostname"))
	freshData := newClusterNameData()
	assert.Equal(t, newClusterName, getClusterName(ctx, freshData, "hostname"))

	dotClusterName := "aclusternamewitha.dot"
	mockConfig.SetInTest("cluster_name", dotClusterName)
	data = newClusterNameData()
	assert.Equal(t, dotClusterName, getClusterName(ctx, data, "hostname"))

	dotsClusterName := "a.cluster.name.with.dots"
	mockConfig.SetInTest("cluster_name", dotsClusterName)
	data = newClusterNameData()
	assert.Equal(t, dotsClusterName, getClusterName(ctx, data, "hostname"))

	startsWithNumberName := "1cluster"
	mockConfig.SetInTest("cluster_name", startsWithNumberName)
	data = newClusterNameData()
	assert.Equal(t, startsWithNumberName, getClusterName(ctx, data, "hostname"))

	underscoreClusterName := "cluster_with_underscore"
	mockConfig.SetInTest("cluster_name", underscoreClusterName)
	data = newClusterNameData()
	assert.Equal(t, MakeClusterNameRFC1123Compliant(underscoreClusterName), getClusterName(ctx, data, "hostname"))

	digitLeadingDottedClusterName := "1a.cluster.name"
	mockConfig.SetInTest("cluster_name", digitLeadingDottedClusterName)
	data = newClusterNameData()
	assert.Equal(t, digitLeadingDottedClusterName, getClusterName(ctx, data, "hostname"))

	// Test invalid cluster names
	for _, invalidClusterName := range []string{
		"Capital",
		"with_dot._underscore",
		"toolongtoolongtoolongtoolongtoolongtoolongtoolongtoolongtoolongtoolongtoolongtoolongtoolongtoolongtoolongtoolongtoolongtoolongtoolongtoolongtoolongtoolongtoolongtoolongtoolongtoolongtoolongtoolongtoolongtoolongtoolongtoolongtoolongtoolongtoolongtoo",
		"a..a",
		"mx.gmail.com.",
	} {
		mockConfig.SetInTest("cluster_name", invalidClusterName)
		freshData = newClusterNameData()
		assert.Equal(t, "", getClusterName(ctx, freshData, "hostname"))
	}

	mockConfig.SetInTest("cluster_name", "")

	// Test lowercase
	wantedClustername := "foo"
	discoveredClustername := "FoO"
	dummyFunc := func(context.Context) (string, error) { return discoveredClustername, nil }
	setProviderCatalog(map[string]Provider{"dummyProvider": dummyFunc})
	assert.Equal(t, wantedClustername, getClusterName(ctx, newClusterNameData(), "hostname"))
}

// TestGetClusterNameCLCRunner ensures that a Cluster Checks Runner (which
// never has a locally-reachable kubelet) still honors a cluster name provided
// via config, without needing the node-label based auto discovery.
func TestGetClusterNameCLCRunner(t *testing.T) {
	ctx := t.Context()
	mockConfig := configmock.New(t)
	env.SetFeatures(t, env.Kubernetes)

	mockConfig.SetInTest("clc_runner_enabled", true)
	mockConfig.SetInTest("config_providers", []map[string]interface{}{{"name": "clusterchecks"}})

	testClusterName := "laika"
	mockConfig.SetInTest("cluster_name", testClusterName)

	assert.Equal(t, testClusterName, getClusterName(ctx, newClusterNameData(), "hostname"))
}

// TestGetClusterNameOTelResourceAttributes verifies that otel-agent falls
// back on the k8s.cluster.name attribute of its telemetry resource, from
// service.telemetry.resource in the collector config or else from
// OTEL_RESOURCE_ATTRIBUTES, in standalone mode only, and that other flavors
// ignore it.
func TestGetClusterNameOTelResourceAttributes(t *testing.T) {
	tests := []struct {
		name   string
		flavor string
		// connected runs otel-agent in connected mode rather than standalone.
		connected         bool
		configClusterName string
		cloudClusterName  string
		// nodeLabelClusterName is what an EKS or AKS node label holds: it only
		// applies when no cluster name was found before.
		nodeLabelClusterName string
		// telemetryResourceClusterName is what otel-agent read from
		// service.telemetry.resource in the collector config.
		telemetryResourceClusterName string
		resourceAttributes           string
		want                         string
	}{
		{
			name:               "otel-agent reads k8s.cluster.name",
			flavor:             flavor.OTelAgent,
			resourceAttributes: "k8s.pod.name=pod,k8s.cluster.name=laika,k8s.node.name=node",
			want:               "laika",
		},
		{
			name:               "the OTel Helm chart default is made RFC 1123 compliant",
			flavor:             flavor.OTelAgent,
			resourceAttributes: "k8s.cluster.name=unknown_k8s_cluster",
			want:               "unknown-k8s-cluster",
		},
		{
			name:               "parsed as the OTel SDK does",
			flavor:             flavor.OTelAgent,
			resourceAttributes: " k8s.cluster.name = first , k8s.cluster.name = My%2ECluster ",
			want:               "my.cluster",
		},
		{
			name:               "an invalid name is ignored",
			flavor:             flavor.OTelAgent,
			resourceAttributes: "k8s.cluster.name=my cluster",
			want:               "",
		},
		{
			name:               "cluster_name takes precedence",
			flavor:             flavor.OTelAgent,
			configClusterName:  "youri",
			resourceAttributes: "k8s.cluster.name=laika",
			want:               "youri",
		},
		{
			name:               "a cloud provider takes precedence over the chart's placeholder",
			flavor:             flavor.OTelAgent,
			cloudClusterName:   "eks-cluster",
			resourceAttributes: "k8s.cluster.name=unknown_k8s_cluster",
			want:               "eks-cluster",
		},
		{
			name:                 "a node label takes precedence over the chart's placeholder",
			flavor:               flavor.OTelAgent,
			nodeLabelClusterName: "eks-cluster",
			resourceAttributes:   "k8s.cluster.name=unknown_k8s_cluster",
			want:                 "eks-cluster",
		},
		{
			name:                         "service.telemetry.resource alone",
			flavor:                       flavor.OTelAgent,
			telemetryResourceClusterName: "From-Config",
			want:                         "from-config",
		},
		{
			name:                         "service.telemetry.resource takes precedence over OTEL_RESOURCE_ATTRIBUTES",
			flavor:                       flavor.OTelAgent,
			telemetryResourceClusterName: "from-config",
			resourceAttributes:           "k8s.cluster.name=unknown_k8s_cluster",
			want:                         "from-config",
		},
		{
			name:                         "a cloud provider takes precedence over service.telemetry.resource",
			flavor:                       flavor.OTelAgent,
			cloudClusterName:             "eks-cluster",
			telemetryResourceClusterName: "from-config",
			want:                         "eks-cluster",
		},
		{
			name:               "unset",
			flavor:             flavor.OTelAgent,
			resourceAttributes: "k8s.node.name=node",
			want:               "",
		},
		{
			name:                         "otel-agent in connected mode ignores it",
			flavor:                       flavor.OTelAgent,
			connected:                    true,
			telemetryResourceClusterName: "from-config",
			resourceAttributes:           "k8s.cluster.name=laika",
			want:                         "",
		},
		{
			name:               "other flavors ignore it",
			flavor:             flavor.DefaultAgent,
			resourceAttributes: "k8s.cluster.name=laika",
			want:               "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockConfig := configmock.New(t)
			mockConfig.SetInTest("cloud_provider_metadata", []string{})
			mockConfig.SetInTest("cluster_name", tt.configClusterName)
			mockConfig.SetInTest("otelcollector.standalone.telemetry_resource_cluster_name", tt.telemetryResourceClusterName)
			mockConfig.SetInTest("otel_standalone", !tt.connected)
			env.SetFeatures(t, env.Kubernetes)
			flavor.SetTestFlavor(t, tt.flavor)
			catalog := map[string]Provider{}
			if tt.cloudClusterName != "" {
				catalog["dummyProvider"] = func(context.Context) (string, error) { return tt.cloudClusterName, nil }
			}
			setProviderCatalog(catalog)
			stubNodeClusterNameLabel(t, func(_ context.Context, clusterName string) (string, error) {
				if clusterName == "" {
					return tt.nodeLabelClusterName, nil
				}
				return clusterName, nil
			})
			t.Setenv("OTEL_RESOURCE_ATTRIBUTES", tt.resourceAttributes)

			assert.Equal(t, tt.want, getClusterName(t.Context(), newClusterNameData(), "hostname"))
		})
	}
}

func TestGetClusterID(t *testing.T) {
	clearClusterIDCache(t)
	// missing env
	cid, err := GetClusterID()
	assert.Empty(t, cid)
	assert.NotNil(t, err)

	// too short
	t.Setenv(clusterIDEnv, "foo")
	cid, err = GetClusterID()
	assert.Empty(t, cid)
	assert.NotNil(t, err)

	// too long
	t.Setenv(clusterIDEnv, "d801b2b1-4811-11ea-8618-121d4d0938a44444444")
	cid, err = GetClusterID()
	assert.Empty(t, cid)
	assert.NotNil(t, err)

	// just right
	testID := "d801b2b1-4811-11ea-8618-121d4d0938a3"
	t.Setenv(clusterIDEnv, testID)
	cid, err = GetClusterID()
	assert.Equal(t, testID, cid)
	assert.Nil(t, err)
}

func TestGetClusterIDClusterAgent(t *testing.T) {
	flavor.SetTestFlavor(t, flavor.ClusterAgent)
	// The env variable must not be used by the Cluster Agent.
	t.Setenv(clusterIDEnv, "d801b2b1-4811-11ea-8618-121d4d0938a3")
	previousLookup := getClusterAgentClusterID
	t.Cleanup(func() { getClusterAgentClusterID = previousLookup })

	lookupError := errors.New("Kubernetes unavailable")
	for name, tc := range map[string]struct {
		id  string
		err error
	}{
		"success": {id: "226430c6-5e57-11ea-91d5-42010a8400c6"},
		"failure": {err: lookupError},
	} {
		t.Run(name, func(t *testing.T) {
			clearClusterIDCache(t)
			getClusterAgentClusterID = func() (string, error) { return tc.id, tc.err }

			id, err := GetClusterID()
			require.ErrorIs(t, err, tc.err)
			assert.Equal(t, tc.id, id)
		})
	}
}

func TestGetClusterNameNodeLabelRetry(t *testing.T) {
	const recovers = 5 * time.Second
	unreachable := &url.Error{Op: "Get", URL: "https://127.0.0.1", Err: errors.New("connection refused")}
	forbidden := apierrors.NewForbidden(schema.GroupResource{Resource: "nodes"}, "node", errors.New("rbac"))
	unavailable := apierrors.NewServiceUnavailable("starting")

	tests := []struct {
		name           string
		noNodeName     bool
		standalone     bool
		noClusterAgent bool
		// clusterAgentURL replaces the valid default one.
		clusterAgentURL string
		configName      string
		cloudName       string
		customLabel     string
		// err is what the lookup returns until readyAfter.
		err        error
		readyAfter time.Duration
		want       string
		wantWait   time.Duration
	}{
		{name: "succeeds after a failure", readyAfter: recovers, want: "from-label", wantWait: recovers},
		{name: "gives up", readyAfter: time.Hour, wantWait: nodeLabelTimeout},
		{name: "cloud provider's name, which a label can override", cloudName: "cloud", readyAfter: recovers, want: "from-label", wantWait: recovers},
		{name: "cloud provider's name, kept when it gives up", cloudName: "cloud", readyAfter: time.Hour, want: "cloud", wantWait: nodeLabelTimeout},
		{name: "configured name", configName: "configured", readyAfter: recovers, want: "configured"},
		{name: "configured name and label", configName: "configured", customLabel: "label", readyAfter: recovers, want: "from-label", wantWait: recovers},
		{name: "invalid configured name", configName: "invalid_", readyAfter: recovers, want: "from-label", wantWait: recovers},
		{name: "invalid configured name, cloud provider's name", configName: "invalid_", cloudName: "cloud", readyAfter: recovers, want: "from-label", wantWait: recovers},
		{name: "invalid Cluster Agent URL", clusterAgentURL: "http://127.0.0.1", readyAfter: recovers},
		{name: "no Cluster Agent, API server unreachable", noClusterAgent: true, err: unreachable, readyAfter: recovers, want: "from-label", wantWait: recovers},
		{name: "no Cluster Agent, API server unavailable", noClusterAgent: true, err: unavailable, readyAfter: recovers, want: "from-label", wantWait: recovers},
		{name: "no Cluster Agent, missing permission", noClusterAgent: true, err: forbidden, readyAfter: recovers},
		{name: "node name not configured", noNodeName: true, readyAfter: recovers},
		{name: "DDOT standalone", standalone: true, readyAfter: recovers},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env.SetFeatures(t, env.Kubernetes)
			mockConfig := configmock.New(t)
			if tt.standalone {
				flavor.SetTestFlavor(t, flavor.OTelAgent)
				mockConfig.SetInTest("otel_standalone", true)
			}
			if !tt.noNodeName {
				mockConfig.SetInTest("kubernetes_kubelet_nodename", "node")
			}
			mockConfig.SetInTest("cluster_agent.enabled", !tt.noClusterAgent)
			mockConfig.SetInTest("cluster_agent.url", cmp.Or(tt.clusterAgentURL, "https://127.0.0.1"))
			mockConfig.SetInTest("cluster_name", tt.configName)
			mockConfig.SetInTest("kubernetes_node_label_as_cluster_name", tt.customLabel)

			previousCatalog := ProviderCatalog
			t.Cleanup(func() { setProviderCatalog(previousCatalog) })
			setProviderCatalog(map[string]Provider{
				"cloud": func(context.Context) (string, error) { return tt.cloudName, nil },
			})

			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				stubNodeClusterNameLabel(t, func(ctx context.Context, _ string) (string, error) {
					_, hasDeadline := ctx.Deadline()
					assert.Equal(t, !tt.noNodeName && !tt.standalone, hasDeadline)
					if time.Since(start) < tt.readyAfter {
						return "", cmp.Or(tt.err, errors.New("not ready"))
					}
					return "from-label", nil
				})

				assert.Equal(t, tt.want, getClusterName(context.Background(), newClusterNameData(), "node"))
				assert.Equal(t, tt.wantWait, time.Since(start))
			})
		})
	}
}

// Some requests of the lookup don't use its context: they must not hold the
// hostname past the timeout.
func TestGetClusterNameNodeLabelStalled(t *testing.T) {
	env.SetFeatures(t, env.Kubernetes)
	mockConfig := configmock.New(t)
	mockConfig.SetInTest("cloud_provider_metadata", []string{})
	mockConfig.SetInTest("kubernetes_kubelet_nodename", "node")
	mockConfig.SetInTest("cluster_agent.enabled", true)
	mockConfig.SetInTest("cluster_agent.url", "https://127.0.0.1")

	synctest.Test(t, func(t *testing.T) {
		stubNodeClusterNameLabel(t, func(context.Context, string) (string, error) {
			time.Sleep(2 * nodeLabelTimeout)
			return "", errors.New("timeout")
		})
		start := time.Now()
		assert.Empty(t, getClusterName(context.Background(), newClusterNameData(), "node"))
		assert.Equal(t, nodeLabelTimeout, time.Since(start))

		// Let the stalled lookup end: synctest fails when a goroutine outlives the test.
		time.Sleep(2 * nodeLabelTimeout)
	})
}

func TestGetClusterNameNodeLabelCanceled(t *testing.T) {
	configmock.New(t).SetInTest("kubernetes_kubelet_nodename", "node")
	synctest.Test(t, func(t *testing.T) {
		stubNodeClusterNameLabel(t, func(context.Context, string) (string, error) {
			t.Error("the lookup must not start for a caller that gave up")
			return "", nil
		})
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := lookupNodeClusterNameLabel(ctx, "", false)
		assert.ErrorIs(t, err, context.Canceled)
	})
}

// stubNodeClusterNameLabel replaces the node-label discovery with stub for the
// duration of the test.
func stubNodeClusterNameLabel(t *testing.T, stub func(context.Context, string) (string, error)) {
	t.Helper()
	previous := nodeClusterNameLabel
	t.Cleanup(func() { nodeClusterNameLabel = previous })
	nodeClusterNameLabel = stub
}

func clearClusterIDCache(t *testing.T) {
	t.Helper()
	key := cache.BuildAgentKey(constants.ClusterIDCacheKey)
	cache.Cache.Delete(key)
	t.Cleanup(func() { cache.Cache.Delete(key) })
}
