// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package config

import (
	"bufio"
	"bytes"
	"errors"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	statsdcomp "github.com/DataDog/datadog-agent/comp/dogstatsd/statsd/def"
	"github.com/DataDog/datadog-go/v5/statsd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/util/sets"

	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	par "github.com/DataDog/datadog-agent/pkg/privateactionrunner"
	"github.com/DataDog/datadog-agent/pkg/util/flavor"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

func TestGetBundleInheritedAllowedActions(t *testing.T) {
	tests := []struct {
		name                     string
		actionsAllowlist         map[string]sets.Set[string]
		expectedInheritedActions map[string]sets.Set[string]
	}{
		{
			name: "returns special actions for existing bundle",
			actionsAllowlist: map[string]sets.Set[string]{
				"com.datadoghq.script": sets.New[string]("action1"),
			},
			expectedInheritedActions: map[string]sets.Set[string]{
				"com.datadoghq.script": sets.New[string]("testConnection", "enrichScript"),
			},
		},
		{
			name: "returns special actions for sibling bundles",
			actionsAllowlist: map[string]sets.Set[string]{
				"com.datadoghq.kubernetes.apps": sets.New[string]("action3"),
			},
			expectedInheritedActions: map[string]sets.Set[string]{
				"com.datadoghq.kubernetes.core": sets.New[string]("testConnection"),
			},
		},
		{
			name: "returns empty when bundle not in allowlist",
			actionsAllowlist: map[string]sets.Set[string]{
				"com.other.bundle": sets.New[string]("action1"),
			},
			expectedInheritedActions: map[string]sets.Set[string]{},
		},
		{
			name: "returns empty when bundle has empty set",
			actionsAllowlist: map[string]sets.Set[string]{
				"com.datadoghq.script": sets.New[string](),
			},
			expectedInheritedActions: map[string]sets.Set[string]{},
		},
		{
			name:                     "returns empty for empty allowlist",
			actionsAllowlist:         map[string]sets.Set[string]{},
			expectedInheritedActions: map[string]sets.Set[string]{},
		},
		{
			name: "returns special actions for multiple matching bundles",
			actionsAllowlist: map[string]sets.Set[string]{
				"com.other.bundle":              sets.New[string]("otherAction"),
				"com.datadoghq.script":          sets.New[string]("action1"),
				"com.datadoghq.gitlab.users":    sets.New[string]("action2"),
				"com.datadoghq.kubernetes.core": sets.New[string]("action3"),
				"com.datadoghq.kubernetes.apps": sets.New[string]("action4"),
				"com.datadoghq.remoteaction":    sets.New[string]("action5"),
				"com.datadoghq.mongodb":         sets.New[string]("action6"),
			},
			expectedInheritedActions: map[string]sets.Set[string]{
				"com.datadoghq.script":                sets.New[string]("testConnection", "enrichScript"),
				"com.datadoghq.gitlab.users":          sets.New[string]("testConnection"),
				"com.datadoghq.kubernetes.core":       sets.New[string]("testConnection"),
				"com.datadoghq.mongodb":               sets.New[string]("testConnection"),
				"com.datadoghq.remoteaction":          sets.New[string]("testConnection"),
				"com.datadoghq.remoteaction.internal": sets.New[string]("prepareEncryption"),
			},
		},
		{
			name: "returns empty for similar looking integrations",
			actionsAllowlist: map[string]sets.Set[string]{
				"com.datadoghq.mongodbother":       sets.New[string]("find"),
				"com.datadoghq.gitlabother.issues": sets.New[string]("getIssue"),
			},
			expectedInheritedActions: map[string]sets.Set[string]{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := GetBundleInheritedAllowedActions(tt.actionsAllowlist)
			assert.Equal(t, tt.expectedInheritedActions, result)
		})
	}
}

func TestIsActionAllowed(t *testing.T) {
	tests := []struct {
		name      string
		allowlist []string
		bundleID  string
		action    string
		allowed   bool
	}{
		{"exact action", []string{"com.datadoghq.kubernetes.core.getPod"}, "com.datadoghq.kubernetes.core", "getPod", true},
		{"different action", []string{"com.datadoghq.kubernetes.core.getPod"}, "com.datadoghq.kubernetes.core", "deletePod", false},
		{"bundle wildcard", []string{"com.datadoghq.kubernetes.core.*"}, "com.datadoghq.kubernetes.core", "deletePod", true},
		{"kubernetes wildcard", []string{"com.datadoghq.kubernetes.*"}, "com.datadoghq.kubernetes.core", "deletePod", true},
		{"gitlab wildcard", []string{"com.datadoghq.gitlab.*"}, "com.datadoghq.gitlab.projects", "listProjects", true},
		{"root bundle wildcard", []string{"com.datadoghq.http.*"}, "com.datadoghq.http", "request", true},
		{"nested bundle wildcard", []string{"com.datadoghq.authoredscripts.*"}, "com.datadoghq.authoredscripts.helm.repo", "add", true},
		{"parent wildcard with exact bundle entry", []string{"com.datadoghq.kubernetes.*", "com.datadoghq.kubernetes.core.getPod"}, "com.datadoghq.kubernetes.core", "deletePod", true},
		{"other integration", []string{"com.datadoghq.kubernetes.*"}, "com.datadoghq.gitlab.projects", "listProjects", false},
		{"similar integration prefix", []string{"com.datadoghq.kubernetes.*"}, "com.datadoghq.kubernetesother.core", "getPod", false},
		{"sibling bundle", []string{"com.datadoghq.kubernetes.core.*"}, "com.datadoghq.kubernetes.apps", "listDeployment", false},
		{"exact action does not cover children", []string{"com.datadoghq.kubernetes.getPod"}, "com.datadoghq.kubernetes.core", "getPod", false},
		{"global wildcard", []string{"*"}, "com.datadoghq.kubernetes.core", "getPod", false},
		{"namespace wildcard", []string{"com.datadoghq.*"}, "com.datadoghq.kubernetes.core", "getPod", false},
		{"namespace wildcard on namespace", []string{"com.datadoghq.*"}, "com.datadoghq", "getPod", false},
		{"empty integration", []string{"com.datadoghq..*"}, "com.datadoghq..core", "getPod", false},
		{"other namespace", []string{"com.other.kubernetes.*"}, "com.other.kubernetes.core", "getPod", false},
		{"embedded wildcard", []string{"com.datadoghq.kube*.*"}, "com.datadoghq.kubernetes.core", "getPod", false},
		{"empty allowlist", nil, "com.datadoghq.kubernetes.core", "getPod", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockConfig := configmock.New(t)
			mockConfig.SetInTest(par.DefaultActionsEnabled, false)
			mockConfig.SetInTest(par.ActionsAllowlist, tt.allowlist)
			config := &Config{ActionsAllowlist: MakeActionsAllowlist(mockConfig)}
			assert.Equal(t, tt.allowed, config.IsActionAllowed(tt.bundleID, tt.action))
		})
	}
}

func TestFromDDConfig(t *testing.T) {
	tests := []struct {
		name           string
		site           string
		ddURL          string
		expectedDDSite string
	}{
		{
			name:           "US site (datadoghq.com)",
			site:           "datadoghq.com",
			ddURL:          "",
			expectedDDSite: "datadoghq.com",
		},
		{
			name:           "EU site (datadoghq.eu)",
			site:           "datadoghq.eu",
			ddURL:          "",
			expectedDDSite: "datadoghq.eu",
		},
		{
			name:           "Gov site (ddog-gov.com)",
			site:           "ddog-gov.com",
			ddURL:          "",
			expectedDDSite: "ddog-gov.com",
		},
		{
			name:           "dd_url does not override site",
			site:           "datadoghq.com",
			ddURL:          "https://api.datadoghq.eu.",
			expectedDDSite: "datadoghq.com",
		},
		{
			name:           "metrics proxy does not override default site",
			site:           "",
			ddURL:          "https://custom.endpoint.example.com.",
			expectedDDSite: "datadoghq.com",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockConfig := configmock.New(t)

			// Set required configuration values
			if tt.site != "" {
				mockConfig.SetInTest("site", tt.site)
			}
			if tt.ddURL != "" {
				mockConfig.SetInTest("dd_url", tt.ddURL)
			}

			// Set minimal required PAR config to avoid errors
			mockConfig.SetInTest(par.PrivateKey, "")
			mockConfig.SetInTest(par.URN, "")

			// Call FromDDConfig
			cfg, err := FromDDConfig(mockConfig, nil)
			require.NoError(t, err)

			assert.Equal(t, tt.expectedDDSite, cfg.DatadogSite)
			assert.Equal(t, "https://api."+tt.expectedDDSite, cfg.APIBaseURL)
		})
	}
}

func TestFromDDConfigActionTimeouts(t *testing.T) {
	ptrInt32 := func(v int32) *int32 { return &v }
	for _, tc := range []struct {
		name           string
		defaultTimeout *int32
		ceiling        *int32
		wantDefault    int32
		wantCeiling    int32
		wantError      bool
	}{
		{name: "shipped defaults", wantDefault: 60, wantCeiling: 600},
		{name: "longer ceiling keeps ordinary default", ceiling: ptrInt32(900), wantDefault: 60, wantCeiling: 900},
		{name: "configured default", defaultTimeout: ptrInt32(120), ceiling: ptrInt32(900), wantDefault: 120, wantCeiling: 900},
		{name: "zero default rejected", defaultTimeout: ptrInt32(0), wantError: true},
		{name: "negative default rejected", defaultTimeout: ptrInt32(-1), wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mockConfig := configmock.New(t)
			if tc.defaultTimeout != nil {
				mockConfig.SetInTest(par.TaskTimeoutSeconds, *tc.defaultTimeout)
			}
			if tc.ceiling != nil {
				mockConfig.SetInTest(par.MaxTaskTimeoutSeconds, *tc.ceiling)
			}
			cfg, err := FromDDConfig(mockConfig, nil)
			if tc.wantError {
				require.ErrorContains(t, err, par.TaskTimeoutSeconds+" must be positive")
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.wantDefault, cfg.TaskTimeoutSeconds)
			require.NotNil(t, cfg.MaxTaskTimeoutSeconds)
			require.Equal(t, tc.wantCeiling, *cfg.MaxTaskTimeoutSeconds)
		})
	}
}

func TestFromDDConfigManagedScriptsMaxCacheSize(t *testing.T) {
	ptrInt64 := func(v int64) *int64 { return &v }
	for _, tc := range []struct {
		name      string
		sizeMiB   *int64
		wantBytes int64
		wantError bool
	}{
		{name: "unset defaults to 4 GiB", wantBytes: int64(4 << 30)},
		{name: "custom size in MiB", sizeMiB: ptrInt64(512), wantBytes: int64(512 << 20)},
		{name: "zero disables eviction", sizeMiB: ptrInt64(0), wantBytes: 0},
		{name: "negative disables eviction", sizeMiB: ptrInt64(-10), wantBytes: 0},
		{name: "overflow rejected", sizeMiB: ptrInt64(math.MaxInt64/(1<<20) + 1), wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mockConfig := configmock.New(t)
			if tc.sizeMiB != nil {
				mockConfig.SetInTest(par.ManagedScriptsMaxCacheSizeMiB, *tc.sizeMiB)
			}
			cfg, err := FromDDConfig(mockConfig, nil)
			if tc.wantError {
				require.ErrorContains(t, err, par.ManagedScriptsMaxCacheSizeMiB)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantBytes, cfg.ManagedScriptsMaxCacheBytes)
		})
	}
}

func TestFromDDConfigWarnsForRCWithoutPARURL(t *testing.T) {
	t.Setenv("DD_INTERNAL_PAR_USE_DD_URL_FOR_OPMS", "false")
	cfg := configmock.New(t)
	cfg.SetInTest(par.Enabled, true)
	cfg.SetInTest("site", "datad0g.com")
	for _, rcURL := range []string{"https://config.datad0g.com.", "https://config.datadoghq.com."} {
		cfg.SetInTest("remote_configuration.rc_dd_url", rcURL)
		warnings := captureTransformWarnings(t, func() {
			runner, err := FromDDConfig(cfg, nil)
			require.NoError(t, err)
			require.Equal(t, "https://api.datad0g.com", runner.APIBaseURL)
		})
		require.Contains(t, warnings, "[WARN]")
		require.Contains(t, warnings, "the RC override does not change PAR routing")
		require.Contains(t, warnings, "Set private_action_runner.par_dd_url explicitly")
		require.NotContains(t, warnings, "nonstandard")
	}

	cfg.SetInTest(par.RunnerURL, "https://par-proxy.example.com/prefix")
	warnings := captureTransformWarnings(t, func() {
		runner, err := FromDDConfig(cfg, nil)
		require.NoError(t, err)
		require.Equal(t, "https://par-proxy.example.com/prefix", runner.APIBaseURL)
	})
	require.NotContains(t, warnings, "remote_configuration.rc_dd_url")
}

func TestFromDDConfigKubernetesAllowedCustomResources(t *testing.T) {
	t.Run("unset selects compatibility mode", func(t *testing.T) {
		mockConfig := configmock.New(t)
		cfg, err := FromDDConfig(mockConfig, nil)
		require.NoError(t, err)
		assert.Nil(t, cfg.KubernetesAllowedCustomResources)
	})

	t.Run("configured list selects exact-match mode", func(t *testing.T) {
		mockConfig := configmock.New(t)
		mockConfig.SetInTest(par.KubernetesAllowedCustomResources, []string{"cert-manager.io/v1/certificates"})
		cfg, err := FromDDConfig(mockConfig, nil)
		require.NoError(t, err)
		assert.Equal(t, []string{"cert-manager.io/v1/certificates"}, cfg.KubernetesAllowedCustomResources)
	})

	t.Run("configured empty list selects deny-all mode", func(t *testing.T) {
		mockConfig := configmock.New(t)
		mockConfig.SetInTest(par.KubernetesAllowedCustomResources, []string{})
		cfg, err := FromDDConfig(mockConfig, nil)
		require.NoError(t, err)
		assert.NotNil(t, cfg.KubernetesAllowedCustomResources)
		assert.Empty(t, cfg.KubernetesAllowedCustomResources)
	})
}

func TestFromDDConfigMetricsClient(t *testing.T) {
	providedClient := &statsd.NoOpClient{}
	tests := []struct {
		name     string
		client   statsd.ClientInterface
		wantSame statsd.ClientInterface
		wantNoOp bool
	}{
		{
			name:     "uses provided metrics client",
			client:   providedClient,
			wantSame: providedClient,
		},
		{
			name:     "defaults nil metrics client to no-op",
			wantNoOp: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockConfig := configmock.New(t)
			mockConfig.SetInTest(par.PrivateKey, "")
			mockConfig.SetInTest(par.URN, "")

			cfg, err := FromDDConfig(mockConfig, tt.client)

			require.NoError(t, err)
			if tt.wantSame != nil {
				assert.Same(t, tt.wantSame, cfg.MetricsClient)
			}
			if tt.wantNoOp {
				assert.IsType(t, &statsd.NoOpClient{}, cfg.MetricsClient)
			}
		})
	}
}

func TestFromDDConfigAgentHTTPClientUsesAgentProxy(t *testing.T) {
	mockConfig := configmock.New(t)
	mockConfig.SetInTest(par.PrivateKey, "")
	mockConfig.SetInTest(par.URN, "")
	mockConfig.SetInTest("proxy.https", "http://proxy.example.test:3128")
	mockConfig.SetInTest("proxy.no_proxy", []string{})

	cfg, err := FromDDConfig(mockConfig, nil)
	require.NoError(t, err)
	require.NotNil(t, cfg.AgentHTTPClient)

	transport, ok := cfg.AgentHTTPClient.Transport.(*http.Transport)
	require.True(t, ok)
	t.Cleanup(transport.CloseIdleConnections)
	require.NotNil(t, transport.Proxy)

	request, err := http.NewRequest(http.MethodGet, "https://registry.example.test/v2/", nil)
	require.NoError(t, err)
	proxyURL, err := transport.Proxy(request)
	require.NoError(t, err)
	require.Equal(t, "http://proxy.example.test:3128", proxyURL.String())
}

func TestMakeActionsAllowlistDefaultActionsEnabled(t *testing.T) {
	t.Run("cluster agent default actions are included when default_actions_enabled is true", func(t *testing.T) {
		flavor.SetFlavor(flavor.ClusterAgent)
		defer flavor.SetFlavor(flavor.DefaultAgent)

		mockConfig := configmock.New(t)
		mockConfig.SetInTest(par.ActionsAllowlist, []string{})
		mockConfig.SetInTest(par.DefaultActionsEnabled, true)

		allowlist := MakeActionsAllowlist(mockConfig)

		assert.True(t, allowlist["com.datadoghq.kubernetes.apps"].Has("listDeployment"))
		assert.True(t, allowlist["com.datadoghq.kubernetes.core"].Has("getPod"))
		assert.True(t, allowlist["com.datadoghq.kubernetes.core"].Has("getPodLogs"))
		assert.True(t, allowlist["com.datadoghq.kubernetes.batch"].Has("getJob"))
		// common actions should also be present
		assert.True(t, allowlist["com.datadoghq.remoteaction.networks"].Has("runNetworkPath"))
		assert.True(t, allowlist["com.datadoghq.remoteaction.rshell"].Has("runCommand"))
		// agent read-only diagnostics are node-agent only and must NOT be present
		_, hasAgentBundle := allowlist["com.datadoghq.remoteaction.datadogagent"]
		assert.False(t, hasAgentBundle)
		// inherited actions should also be present for the kubernetes prefix
		assert.True(t, allowlist["com.datadoghq.kubernetes.core"].Has("testConnection"))
	})

	t.Run("non-cluster-agent flavor returns common default actions only", func(t *testing.T) {
		flavor.SetFlavor(flavor.DefaultAgent)

		mockConfig := configmock.New(t)
		mockConfig.SetInTest(par.ActionsAllowlist, []string{})
		mockConfig.SetInTest(par.DefaultActionsEnabled, true)

		allowlist := MakeActionsAllowlist(mockConfig)

		// common actions should be present
		assert.True(t, allowlist["com.datadoghq.remoteaction.networks"].Has("runNetworkPath"))
		assert.True(t, allowlist["com.datadoghq.remoteaction.rshell"].Has("runCommand"))
		// agent read-only diagnostics should be present
		assert.True(t, allowlist["com.datadoghq.remoteaction.datadogagent"].Has("getStatus"))
		assert.True(t, allowlist["com.datadoghq.remoteaction.datadogagent"].Has("getConfig"))
		assert.True(t, allowlist["com.datadoghq.remoteaction.datadogagent"].Has("getDiagnose"))
		// cluster-agent-specific actions should NOT be present
		_, hasK8sApps := allowlist["com.datadoghq.kubernetes.apps"]
		assert.False(t, hasK8sApps)
	})

	t.Run("default actions are excluded when default_actions_enabled is false", func(t *testing.T) {
		flavor.SetFlavor(flavor.ClusterAgent)
		defer flavor.SetFlavor(flavor.DefaultAgent)

		mockConfig := configmock.New(t)
		mockConfig.SetInTest(par.ActionsAllowlist, []string{})
		mockConfig.SetInTest(par.DefaultActionsEnabled, false)

		allowlist := MakeActionsAllowlist(mockConfig)

		assert.Empty(t, allowlist)
	})

	t.Run("cluster agent default actions merge with explicit allowlist", func(t *testing.T) {
		flavor.SetFlavor(flavor.ClusterAgent)
		defer flavor.SetFlavor(flavor.DefaultAgent)

		mockConfig := configmock.New(t)
		mockConfig.SetInTest(par.ActionsAllowlist, []string{"com.datadoghq.http.sendRequest"})
		mockConfig.SetInTest(par.DefaultActionsEnabled, true)

		allowlist := MakeActionsAllowlist(mockConfig)

		assert.True(t, allowlist["com.datadoghq.kubernetes.apps"].Has("listDeployment"))
		assert.True(t, allowlist["com.datadoghq.http"].Has("sendRequest"))
	})

	t.Run("explicit allowlist works without default actions", func(t *testing.T) {
		mockConfig := configmock.New(t)
		mockConfig.SetInTest(par.ActionsAllowlist, []string{"com.datadoghq.http.sendRequest"})
		mockConfig.SetInTest(par.DefaultActionsEnabled, false)

		allowlist := MakeActionsAllowlist(mockConfig)

		assert.True(t, allowlist["com.datadoghq.http"].Has("sendRequest"))
		_, hasK8sApps := allowlist["com.datadoghq.kubernetes.apps"]
		assert.False(t, hasK8sApps)
	})

	t.Run("kubeactions bundle is auto-allowed when kubeactions.enabled is true", func(t *testing.T) {
		mockConfig := configmock.New(t)
		mockConfig.SetInTest(par.ActionsAllowlist, []string{})
		mockConfig.SetInTest(par.DefaultActionsEnabled, false)
		mockConfig.SetInTest("kubeactions.enabled", true)

		allowlist := MakeActionsAllowlist(mockConfig)

		for _, action := range []string{"deletePod", "restartDeployment", "patchDeployment", "rollbackDeployment", "getResource"} {
			assert.True(t, allowlist["com.datadoghq.kubernetes.kubeactions"].Has(action), "expected %s to be allowed", action)
		}
	})

	t.Run("kubeactions bundle is not allowed when kubeactions.enabled is false", func(t *testing.T) {
		mockConfig := configmock.New(t)
		mockConfig.SetInTest(par.ActionsAllowlist, []string{})
		mockConfig.SetInTest(par.DefaultActionsEnabled, false)
		mockConfig.SetInTest("kubeactions.enabled", false)

		allowlist := MakeActionsAllowlist(mockConfig)

		_, has := allowlist["com.datadoghq.kubernetes.kubeactions"]
		assert.False(t, has)
	})

	t.Run("kubeactions bundle is not allowed when its private action runner path is disabled", func(t *testing.T) {
		mockConfig := configmock.New(t)
		mockConfig.SetInTest(par.ActionsAllowlist, []string{})
		mockConfig.SetInTest(par.DefaultActionsEnabled, false)
		mockConfig.SetInTest("kubeactions.enabled", true)
		mockConfig.SetInTest("kubeactions.private_action_runner.enabled", false)

		allowlist := MakeActionsAllowlist(mockConfig)

		_, has := allowlist["com.datadoghq.kubernetes.kubeactions"]
		assert.False(t, has)
	})

	t.Run("explicit allowlist entries still apply when the kubeactions private action runner path is disabled", func(t *testing.T) {
		mockConfig := configmock.New(t)
		mockConfig.SetInTest(par.ActionsAllowlist, []string{"com.datadoghq.kubernetes.kubeactions.getResource"})
		mockConfig.SetInTest(par.DefaultActionsEnabled, false)
		mockConfig.SetInTest("kubeactions.enabled", true)
		mockConfig.SetInTest("kubeactions.private_action_runner.enabled", false)

		allowlist := MakeActionsAllowlist(mockConfig)

		assert.True(t, allowlist["com.datadoghq.kubernetes.kubeactions"].Has("getResource"))
		assert.False(t, allowlist["com.datadoghq.kubernetes.kubeactions"].Has("deletePod"))
	})
}

func TestFromDDConfigPARRestrictedShellAllowedPathsUnset(t *testing.T) {
	// Unset key: the registered default is ["/"], a sentinel that admits
	// every backend-allowed path through containment matching. The
	// transform returns it verbatim.
	mockConfig := configmock.New(t)
	mockConfig.SetInTest(par.PrivateKey, "")
	mockConfig.SetInTest(par.URN, "")

	cfg, err := FromDDConfig(mockConfig, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"/"}, cfg.RShellAllowedPaths)
}

func TestFromDDConfigPARRestrictedShellAllowedPathsSet(t *testing.T) {
	mockConfig := configmock.New(t)
	mockConfig.SetInTest(par.PrivateKey, "")
	mockConfig.SetInTest(par.URN, "")
	mockConfig.SetInTest(par.RestrictedShellAllowedPaths, []string{"/var/log", "/tmp"})

	cfg, err := FromDDConfig(mockConfig, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"/var/log", "/tmp"}, cfg.RShellAllowedPaths)
}

func TestFromDDConfigPARRestrictedShellAllowedPathsEmpty(t *testing.T) {
	mockConfig := configmock.New(t)
	mockConfig.SetInTest(par.PrivateKey, "")
	mockConfig.SetInTest(par.URN, "")
	mockConfig.SetInTest(par.RestrictedShellAllowedPaths, []string{})

	cfg, err := FromDDConfig(mockConfig, nil)
	require.NoError(t, err)
	// Explicit empty list remains distinct from the unset case above.
	assert.NotNil(t, cfg.RShellAllowedPaths)
	assert.Empty(t, cfg.RShellAllowedPaths)
}

func TestFromDDConfigPARRestrictedShellAllowedCommandsUnset(t *testing.T) {
	// Unset key: the registered default is ["rshell:*"], the wildcard
	// sentinel that admits every backend command in the rshell namespace.
	// The transform returns it verbatim.
	mockConfig := configmock.New(t)
	mockConfig.SetInTest(par.PrivateKey, "")
	mockConfig.SetInTest(par.URN, "")

	cfg, err := FromDDConfig(mockConfig, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"rshell:*"}, cfg.RShellAllowedCommands)
}

func TestFromDDConfigPARRestrictedShellPrivilegedDefaultsAndOverrides(t *testing.T) {
	mockConfig := configmock.New(t)
	mockConfig.SetInTest(par.PrivateKey, "")
	mockConfig.SetInTest(par.URN, "")

	cfg, err := FromDDConfig(mockConfig, nil)
	require.NoError(t, err)
	assert.False(t, cfg.RShellPrivilegedEnabled)
	assert.Equal(t, par.RShellPrivilegedSocketDefault, cfg.RShellPrivilegedSocket)

	mockConfig.SetInTest(par.RestrictedShellPrivilegedEnabled, true)
	mockConfig.SetInTest(par.RestrictedShellPrivilegedSocket, "/run/custom-rshell.sock")
	cfg, err = FromDDConfig(mockConfig, nil)
	require.NoError(t, err)
	assert.True(t, cfg.RShellPrivilegedEnabled)
	assert.Equal(t, "/run/custom-rshell.sock", cfg.RShellPrivilegedSocket)
}

func TestFromDDConfigPARRestrictedShellAllowedCommandsSet(t *testing.T) {
	mockConfig := configmock.New(t)
	mockConfig.SetInTest(par.PrivateKey, "")
	mockConfig.SetInTest(par.URN, "")
	mockConfig.SetInTest(par.RestrictedShellAllowedCommands, []string{"cat", "ls"})

	cfg, err := FromDDConfig(mockConfig, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"cat", "ls"}, cfg.RShellAllowedCommands)
}

func TestFromDDConfigPARRestrictedShellPrivilegedElevatableCommandsUnset(t *testing.T) {
	mockConfig := configmock.New(t)
	mockConfig.SetInTest(par.PrivateKey, "")
	mockConfig.SetInTest(par.URN, "")

	cfg, err := FromDDConfig(mockConfig, nil)
	require.NoError(t, err)
	assert.Nil(t, cfg.RShellPrivilegedElevatableCommands)
}

func TestFromDDConfigPARRestrictedShellPrivilegedElevatableCommandsEmpty(t *testing.T) {
	mockConfig := configmock.New(t)
	mockConfig.SetInTest(par.PrivateKey, "")
	mockConfig.SetInTest(par.URN, "")
	mockConfig.SetInTest(par.RestrictedShellPrivilegedElevatableCommands, []string{})

	cfg, err := FromDDConfig(mockConfig, nil)
	require.NoError(t, err)
	assert.NotNil(t, cfg.RShellPrivilegedElevatableCommands)
	assert.Empty(t, cfg.RShellPrivilegedElevatableCommands)
}

func TestFromDDConfigPARRestrictedShellPrivilegedElevatableCommandsSet(t *testing.T) {
	mockConfig := configmock.New(t)
	mockConfig.SetInTest(par.PrivateKey, "")
	mockConfig.SetInTest(par.URN, "")
	mockConfig.SetInTest(par.RestrictedShellPrivilegedElevatableCommands, []string{"rshell:journalctl", "rshell:systemctl"})

	cfg, err := FromDDConfig(mockConfig, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"rshell:journalctl", "rshell:systemctl"}, cfg.RShellPrivilegedElevatableCommands)
}

func TestFromDDConfigPARRestrictedShellPrivilegedElevatableCommandsWarnsForUnnamespaced(t *testing.T) {
	mockConfig := configmock.New(t)
	mockConfig.SetInTest(par.PrivateKey, "")
	mockConfig.SetInTest(par.URN, "")
	mockConfig.SetInTest(par.RestrictedShellPrivilegedElevatableCommands, []string{"truncate", "rshell:journalctl"})

	logs := captureTransformWarnings(t, func() {
		_, err := FromDDConfig(mockConfig, nil)
		require.NoError(t, err)
	})

	assert.Contains(t, logs, par.RestrictedShellPrivilegedElevatableCommands)
	assert.Contains(t, logs, `"truncate"`)
	assert.Contains(t, logs, `"rshell:"`)
	assert.Contains(t, logs, `"rshell:truncate"`)
	assert.NotContains(t, logs, `"rshell:journalctl"`)
}

func TestFromDDConfigDomainAllowlist(t *testing.T) {
	t.Run("unset allows every domain", func(t *testing.T) {
		mockConfig := configmock.New(t)
		cfg, err := FromDDConfig(mockConfig, nil)
		require.NoError(t, err)
		assert.Nil(t, cfg.DomainAllowlist)
		assert.True(t, cfg.IsDomainAllowed("api.example.com"))
	})

	t.Run("configured list allows only matching domains", func(t *testing.T) {
		mockConfig := configmock.New(t)
		mockConfig.SetInTest(par.DomainAllowlist, []string{"api.example.com"})
		cfg, err := FromDDConfig(mockConfig, nil)
		require.NoError(t, err)
		assert.Equal(t, []string{"api.example.com"}, cfg.DomainAllowlist)
		assert.True(t, cfg.IsDomainAllowed("api.example.com"))
		assert.False(t, cfg.IsDomainAllowed("127.0.0.1"))
	})

	t.Run("configured empty list allows no domain", func(t *testing.T) {
		mockConfig := configmock.New(t)
		mockConfig.SetInTest(par.DomainAllowlist, []string{})
		cfg, err := FromDDConfig(mockConfig, nil)
		require.NoError(t, err)
		assert.NotNil(t, cfg.DomainAllowlist)
		assert.False(t, cfg.IsDomainAllowed("api.example.com"))
	})

	t.Run("entries are trimmed", func(t *testing.T) {
		mockConfig := configmock.New(t)
		mockConfig.SetInTest(par.DomainAllowlist, []string{"api.example.com", " ci.example.com ", " "})
		cfg, err := FromDDConfig(mockConfig, nil)
		require.NoError(t, err)
		assert.Equal(t, []string{"api.example.com", "ci.example.com"}, cfg.DomainAllowlist)
		assert.True(t, cfg.IsDomainAllowed("ci.example.com"))
	})

	t.Run("blank entries only allow no domain", func(t *testing.T) {
		mockConfig := configmock.New(t)
		mockConfig.SetInTest(par.DomainAllowlist, []string{" "})
		cfg, err := FromDDConfig(mockConfig, nil)
		require.NoError(t, err)
		assert.NotNil(t, cfg.DomainAllowlist)
		assert.False(t, cfg.IsDomainAllowed(""))
	})

	t.Run("invalid entries are ignored", func(t *testing.T) {
		mockConfig := configmock.New(t)
		mockConfig.SetInTest(par.DomainAllowlist, []string{"api.example.com", "*example.com", "api.example.com:8080", "https://ci.example.com", "b\u00fccher.example.com"})
		cfg, err := FromDDConfig(mockConfig, nil)
		require.NoError(t, err)
		assert.Equal(t, []string{"api.example.com"}, cfg.DomainAllowlist)
	})

	t.Run("only invalid entries allow no domain", func(t *testing.T) {
		mockConfig := configmock.New(t)
		mockConfig.SetInTest(par.DomainAllowlist, []string{"https://api.example.com"})
		cfg, err := FromDDConfig(mockConfig, nil)
		require.NoError(t, err)
		assert.NotNil(t, cfg.DomainAllowlist)
		assert.False(t, cfg.IsDomainAllowed("api.example.com"))
	})

	t.Run("read from datadog.yaml", func(t *testing.T) {
		mockConfig := configmock.NewFromYAML(t, `
private_action_runner:
  domain_allowlist:
    - api.example.com
    - "*.ci.example.com"
`)
		cfg, err := FromDDConfig(mockConfig, nil)
		require.NoError(t, err)
		assert.Equal(t, []string{"api.example.com", "*.ci.example.com"}, cfg.DomainAllowlist)
		assert.True(t, cfg.IsDomainAllowed("build.ci.example.com"))
		assert.False(t, cfg.IsDomainAllowed("127.0.0.1"))
	})

	t.Run("empty list in datadog.yaml allows no domain", func(t *testing.T) {
		mockConfig := configmock.NewFromYAML(t, `
private_action_runner:
  domain_allowlist: []
`)
		cfg, err := FromDDConfig(mockConfig, nil)
		require.NoError(t, err)
		assert.NotNil(t, cfg.DomainAllowlist)
		assert.False(t, cfg.IsDomainAllowed("api.example.com"))
	})

	t.Run("read from comma-separated env var", func(t *testing.T) {
		t.Setenv("DD_PRIVATE_ACTION_RUNNER_DOMAIN_ALLOWLIST", "api.example.com, ci.example.com")
		mockConfig := configmock.New(t)
		cfg, err := FromDDConfig(mockConfig, nil)
		require.NoError(t, err)
		assert.Equal(t, []string{"api.example.com", "ci.example.com"}, cfg.DomainAllowlist)
	})

	t.Run("http_allowlist alone is reported deprecated", func(t *testing.T) {
		mockConfig := configmock.New(t)
		mockConfig.SetInTest(par.HTTPAllowlist, []string{"api.example.com"})
		logs := captureTransformWarnings(t, func() {
			_, err := FromDDConfig(mockConfig, nil)
			require.NoError(t, err)
		})
		assert.Contains(t, logs, par.HTTPAllowlist+" is deprecated")
	})

	t.Run("http_allowlist is reported ignored when domain_allowlist is set", func(t *testing.T) {
		mockConfig := configmock.New(t)
		mockConfig.SetInTest(par.HTTPAllowlist, []string{"api.example.com"})
		mockConfig.SetInTest(par.DomainAllowlist, []string{"api.example.com"})
		logs := captureTransformWarnings(t, func() {
			_, err := FromDDConfig(mockConfig, nil)
			require.NoError(t, err)
		})
		assert.Contains(t, logs, par.HTTPAllowlist+" is ignored")
	})

	t.Run("domain_allowlist alone is not reported", func(t *testing.T) {
		mockConfig := configmock.New(t)
		mockConfig.SetInTest(par.DomainAllowlist, []string{"api.example.com"})
		logs := captureTransformWarnings(t, func() {
			_, err := FromDDConfig(mockConfig, nil)
			require.NoError(t, err)
		})
		assert.NotContains(t, logs, par.HTTPAllowlist)
	})

	t.Run("http_allowlist does not set it", func(t *testing.T) {
		mockConfig := configmock.New(t)
		mockConfig.SetInTest(par.HTTPAllowlist, []string{"api.example.com"})
		cfg, err := FromDDConfig(mockConfig, nil)
		require.NoError(t, err)
		assert.Nil(t, cfg.DomainAllowlist)
	})
}

func TestIsDomainAllowed(t *testing.T) {
	tests := []struct {
		name      string
		allowlist []string
		hostname  string
		expected  bool
	}{
		{name: "nil allows any", allowlist: nil, hostname: "127.0.0.1", expected: true},
		{name: "empty allows none", allowlist: []string{}, hostname: "api.example.com", expected: false},
		{name: "exact", allowlist: []string{"api.example.com"}, hostname: "api.example.com", expected: true},
		{name: "case-insensitive", allowlist: []string{"Api.Example.com"}, hostname: "API.example.COM", expected: true},
		{name: "wildcard subdomain", allowlist: []string{"*.example.com"}, hostname: "ci.api.example.com", expected: true},
		{name: "wildcard excludes parent", allowlist: []string{"*.example.com"}, hostname: "example.com", expected: false},
		{name: "wildcard needs a label boundary", allowlist: []string{"*.example.com"}, hostname: "notexample.com", expected: false},
		{name: "suffix is not a match", allowlist: []string{"example.com"}, hostname: "api.example.com.other.net", expected: false},
		{name: "other host", allowlist: []string{"api.example.com"}, hostname: "localhost", expected: false},
		{name: "trailing dot", allowlist: []string{"api.example.com"}, hostname: "api.example.com.", expected: true},
		{name: "ip literal", allowlist: []string{"10.0.0.5"}, hostname: "10.0.0.5", expected: true},
		{name: "ipv6 canonical form", allowlist: []string{"::1"}, hostname: "0:0:0:0:0:0:0:1", expected: true},
		{name: "glob characters are literal", allowlist: []string{"*example.com", "api*"}, hostname: "api.otherexample.com", expected: false},
		{name: "unicode hostname is matched in the form net/http dials", allowlist: []string{"kibana.example.com"}, hostname: "\u212Aibana.example.com", expected: true},
		{name: "unicode hostname that lowercases to a listed one but dials another", allowlist: []string{"api.example.com"}, hostname: "ap\u0130.example.com", expected: false},
		{name: "fullwidth dot maps to a listed hostname", allowlist: []string{"api.example.com"}, hostname: "api\uFF0Eexample.com", expected: true},
		{name: "punycode entry matches its unicode hostname", allowlist: []string{"xn--bcher-kva.example.com"}, hostname: "B\u00dcCHER.example.com", expected: true},
		{name: "unmappable unicode hostname", allowlist: []string{"*.example.com"}, hostname: "a\u00ad\u200d.example.com", expected: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &Config{DomainAllowlist: tt.allowlist}
			assert.Equal(t, tt.expected, cfg.IsDomainAllowed(tt.hostname))
		})
	}
}

func TestFromDDConfigPARRestrictedShellPrivilegedNarrowingConfiguredFlags(t *testing.T) {
	mockConfig := configmock.New(t)
	mockConfig.SetInTest(par.PrivateKey, "")
	mockConfig.SetInTest(par.URN, "")

	cfg, err := FromDDConfig(mockConfig, nil)
	require.NoError(t, err)
	assert.False(t, cfg.RShellAllowedCommandsConfigured)
	assert.False(t, cfg.RShellAllowedPathsConfigured)

	mockConfig.SetInTest(par.RestrictedShellAllowedCommands, []string{"rshell:*"})
	mockConfig.SetInTest(par.RestrictedShellAllowedPaths, []string{"/"})
	cfg, err = FromDDConfig(mockConfig, nil)
	require.NoError(t, err)
	assert.True(t, cfg.RShellAllowedCommandsConfigured)
	assert.True(t, cfg.RShellAllowedPathsConfigured)
}

func TestFromDDConfigPARRestrictedShellAllowedCommandsEmpty(t *testing.T) {
	mockConfig := configmock.New(t)
	mockConfig.SetInTest(par.PrivateKey, "")
	mockConfig.SetInTest(par.URN, "")
	mockConfig.SetInTest(par.RestrictedShellAllowedCommands, []string{})

	cfg, err := FromDDConfig(mockConfig, nil)
	require.NoError(t, err)
	// Explicit empty list remains distinct from the unset case above.
	assert.NotNil(t, cfg.RShellAllowedCommands)
	assert.Empty(t, cfg.RShellAllowedCommands)
}

func TestFromDDConfigPARRestrictedShellAllowedSystemServicesSet(t *testing.T) {
	mockConfig := configmock.New(t)
	mockConfig.SetInTest(par.PrivateKey, "")
	mockConfig.SetInTest(par.URN, "")
	mockConfig.SetInTest(par.RestrictedShellAllowedSystemServices, map[string][]string{
		"mysql.service": {"read", "restart"},
		"nginx.service": {"read"},
	})

	cfg, err := FromDDConfig(mockConfig, nil)
	require.NoError(t, err)
	assert.Equal(t, map[string][]string{
		"mysql.service": {"read", "restart"},
		"nginx.service": {"read"},
	}, cfg.RShellAllowedSystemServices)
}

func TestFromDDConfigPARRestrictedShellAllowedSystemServicesEmptyYAML(t *testing.T) {
	yaml := `
private_action_runner:
  restricted_shell:
    allowed_system_services: {}
`
	mockConfig := configmock.NewFromYAML(t, yaml)
	assert.True(t, mockConfig.IsConfigured(par.RestrictedShellAllowedSystemServices))

	cfg, err := FromDDConfig(mockConfig, nil)
	require.NoError(t, err)
	assert.NotNil(t, cfg.RShellAllowedSystemServices)
	assert.Empty(t, cfg.RShellAllowedSystemServices)
}

// TestFromDDConfigPARRestrictedShellAllowedPathsEmptyYAML pins the
// transform contract for `allowed_paths: []`: GetStringSlice returns a
// nil slice for the explicit YAML empty list, and the transform forwards
// that as-is.
// The slice value here is "no entries" regardless of nil/non-nil shape.
func TestFromDDConfigPARRestrictedShellAllowedPathsEmptyYAML(t *testing.T) {
	yaml := `
private_action_runner:
  restricted_shell:
    allowed_paths: []
`
	mockConfig := configmock.NewFromYAML(t, yaml)

	cfg, err := FromDDConfig(mockConfig, nil)
	require.NoError(t, err)
	assert.Empty(t, cfg.RShellAllowedPaths, "YAML [] must surface as an empty slice")
}

func TestFromDDConfigPARRestrictedShellAllowedCommandsEmptyYAML(t *testing.T) {
	yaml := `
private_action_runner:
  restricted_shell:
    allowed_commands: []
`
	mockConfig := configmock.NewFromYAML(t, yaml)

	cfg, err := FromDDConfig(mockConfig, nil)
	require.NoError(t, err)
	assert.Empty(t, cfg.RShellAllowedCommands, "YAML [] must surface as an empty slice")
}

func TestFromDDConfigPARRestrictedShellAllowedPathsPassesThroughFileEntries(t *testing.T) {
	// Config entries are parsed and returned as written; path normalization and
	// containment matching happen in the rshell bundle.
	tmpDir := t.TempDir()
	fp := filepath.Join(tmpDir, "file.txt")
	require.NoError(t, os.WriteFile(fp, []byte("x"), 0o600))

	mockConfig := configmock.New(t)
	mockConfig.SetInTest(par.PrivateKey, "")
	mockConfig.SetInTest(par.URN, "")
	mockConfig.SetInTest(par.RestrictedShellAllowedPaths, []string{tmpDir, fp})

	cfg, err := FromDDConfig(mockConfig, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{tmpDir, fp}, cfg.RShellAllowedPaths)
}

func TestFromDDConfigPARRestrictedShellAllowedPathsPassesThroughBackslash(t *testing.T) {
	// Backslash-containing entries are preserved in the returned slice.
	mockConfig := configmock.New(t)
	mockConfig.SetInTest(par.PrivateKey, "")
	mockConfig.SetInTest(par.URN, "")
	mockConfig.SetInTest(par.RestrictedShellAllowedPaths, []string{`C:\Data`, "/var/log"})

	cfg, err := FromDDConfig(mockConfig, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{`C:\Data`, "/var/log"}, cfg.RShellAllowedPaths)
}

func TestFromDDConfigPARRestrictedShellAllowedPathsWarnsForBackslash(t *testing.T) {
	mockConfig := configmock.New(t)
	mockConfig.SetInTest(par.PrivateKey, "")
	mockConfig.SetInTest(par.URN, "")
	mockConfig.SetInTest(par.RestrictedShellAllowedPaths, []string{`C:\Data`, "/var/log"})

	logs := captureTransformWarnings(t, func() {
		_, err := FromDDConfig(mockConfig, nil)
		require.NoError(t, err)
	})

	assert.Contains(t, logs, par.RestrictedShellAllowedPaths)
	assert.Contains(t, logs, `C:\\Data`)
	assert.Contains(t, logs, "contains a backslash")
	assert.Contains(t, logs, "only forward-slash paths are supported")
	assert.NotContains(t, logs, "/var/log")
}

func TestFromDDConfigPARRestrictedShellAllowedPathsWarnsForNonDirectory(t *testing.T) {
	tmpDir := filepath.ToSlash(t.TempDir())
	fp := filepath.ToSlash(filepath.Join(tmpDir, "file.txt"))
	require.NoError(t, os.WriteFile(fp, []byte("x"), 0o600))

	mockConfig := configmock.New(t)
	mockConfig.SetInTest(par.PrivateKey, "")
	mockConfig.SetInTest(par.URN, "")
	mockConfig.SetInTest(par.RestrictedShellAllowedPaths, []string{tmpDir, fp})

	logs := captureTransformWarnings(t, func() {
		_, err := FromDDConfig(mockConfig, nil)
		require.NoError(t, err)
	})

	assert.Contains(t, logs, par.RestrictedShellAllowedPaths)
	assert.Contains(t, logs, fp)
	assert.Contains(t, logs, "is not a directory")
	assert.Contains(t, logs, "Use the containing directory instead")
	assert.NotContains(t, logs, `entry "`+tmpDir+`" is not a directory`)
}

func TestFromDDConfigPARRestrictedShellAllowedCommandsPassesThroughUnnamespaced(t *testing.T) {
	// Unnamespaced entries are preserved in the returned slice.
	mockConfig := configmock.New(t)
	mockConfig.SetInTest(par.PrivateKey, "")
	mockConfig.SetInTest(par.URN, "")
	mockConfig.SetInTest(par.RestrictedShellAllowedCommands, []string{"cat", "rshell:ls"})

	cfg, err := FromDDConfig(mockConfig, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"cat", "rshell:ls"}, cfg.RShellAllowedCommands)
}

func TestFromDDConfigPARRestrictedShellAllowedCommandsWarnsForUnnamespaced(t *testing.T) {
	mockConfig := configmock.New(t)
	mockConfig.SetInTest(par.PrivateKey, "")
	mockConfig.SetInTest(par.URN, "")
	mockConfig.SetInTest(par.RestrictedShellAllowedCommands, []string{"cat", "rshell:ls"})

	logs := captureTransformWarnings(t, func() {
		_, err := FromDDConfig(mockConfig, nil)
		require.NoError(t, err)
	})

	assert.Contains(t, logs, par.RestrictedShellAllowedCommands)
	assert.Contains(t, logs, `"cat"`)
	assert.Contains(t, logs, `"rshell:"`)
	assert.Contains(t, logs, `"rshell:cat"`)
	assert.NotContains(t, logs, `"rshell:ls"`)
}

func TestFromDDConfigPARRestrictedShellAllowedCommandsDefaultDoesNotWarn(t *testing.T) {
	mockConfig := configmock.New(t)
	mockConfig.SetInTest(par.PrivateKey, "")
	mockConfig.SetInTest(par.URN, "")

	logs := captureTransformWarnings(t, func() {
		_, err := FromDDConfig(mockConfig, nil)
		require.NoError(t, err)
	})

	assert.Empty(t, logs)
}

func TestFromDDConfigPARRestrictedShellAllowedAbsentYAML(t *testing.T) {
	yaml := `
private_action_runner:
  enabled: true
`
	mockConfig := configmock.NewFromYAML(t, yaml)

	cfg, err := FromDDConfig(mockConfig, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"/"}, cfg.RShellAllowedPaths)
	assert.Equal(t, []string{"rshell:*"}, cfg.RShellAllowedCommands)
	assert.Nil(t, cfg.RShellAllowedSystemServices)
	assert.False(t, cfg.RShellDisableDetailedTelemetry)
}

func TestFromDDConfigPARRestrictedShellDisableDetailedTelemetryUnset(t *testing.T) {
	mockConfig := configmock.New(t)
	mockConfig.SetInTest(par.PrivateKey, "")
	mockConfig.SetInTest(par.URN, "")

	cfg, err := FromDDConfig(mockConfig, nil)
	require.NoError(t, err)
	assert.False(t, cfg.RShellDisableDetailedTelemetry)
}

func TestFromDDConfigPARRestrictedShellDisableDetailedTelemetrySet(t *testing.T) {
	mockConfig := configmock.New(t)
	mockConfig.SetInTest(par.PrivateKey, "")
	mockConfig.SetInTest(par.URN, "")
	mockConfig.SetInTest(par.RestrictedShellDisableDetailedTelemetry, true)

	cfg, err := FromDDConfig(mockConfig, nil)
	require.NoError(t, err)
	assert.True(t, cfg.RShellDisableDetailedTelemetry)
}

func TestNewMetricsClient(t *testing.T) {
	createErr := errors.New("permission denied")
	tests := []struct {
		name           string
		port           int
		bindHost       string
		createErr      error
		wantErr        string
		wantNoOp       bool
		wantHost       string
		wantPort       int
		wantSameClient bool
	}{
		{
			name:           "uses configured bind host and dogstatsd port",
			port:           8126,
			bindHost:       "127.0.0.1",
			wantHost:       "127.0.0.1",
			wantPort:       8126,
			wantSameClient: true,
		},
		{
			name:      "returns no-op and error when DogStatsD client creation fails",
			port:      8126,
			bindHost:  "127.0.0.1",
			createErr: createErr,
			wantErr:   "failed to create DogStatsD client",
			wantNoOp:  true,
			wantHost:  "127.0.0.1",
			wantPort:  8126,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("STATSD_URL", "")
			mockConfig := configmock.New(t)
			mockConfig.SetInTest("dogstatsd_port", tt.port)
			if tt.bindHost != "" {
				mockConfig.SetInTest("bind_host", tt.bindHost)
			}

			wantClient := &statsd.NoOpClient{}
			statsdComp := &recordingStatsdComponent{client: wantClient, err: tt.createErr}
			got, err := NewMetricsClient(mockConfig, statsdComp)

			if tt.wantErr != "" {
				require.Error(t, err)
				assert.ErrorContains(t, err, tt.wantErr)
				assert.ErrorIs(t, err, tt.createErr)
			} else {
				require.NoError(t, err)
			}
			if tt.wantSameClient {
				assert.Same(t, wantClient, got)
			}
			if tt.wantNoOp {
				assert.IsType(t, &statsd.NoOpClient{}, got)
			}
			assert.Equal(t, "host_port", statsdComp.call)
			assert.Equal(t, tt.wantHost, statsdComp.host)
			assert.Equal(t, tt.wantPort, statsdComp.port)
			assert.Empty(t, statsdComp.addr)
		})
	}
}

type recordingStatsdComponent struct {
	client statsd.ClientInterface
	err    error
	call   string
	addr   string
	host   string
	port   int
}

var _ statsdcomp.Component = (*recordingStatsdComponent)(nil)

func (r *recordingStatsdComponent) Get() (statsd.ClientInterface, error) {
	r.call = "get"
	return r.client, r.err
}

func (r *recordingStatsdComponent) Create(_ ...statsd.Option) (statsd.ClientInterface, error) {
	r.call = "create"
	return r.client, r.err
}

func (r *recordingStatsdComponent) CreateForAddr(addr string, _ ...statsd.Option) (statsd.ClientInterface, error) {
	r.call = "addr"
	r.addr = addr
	return r.client, r.err
}

func (r *recordingStatsdComponent) CreateForHostPort(host string, port int, _ ...statsd.Option) (statsd.ClientInterface, error) {
	r.call = "host_port"
	r.host = host
	r.port = port
	return r.client, r.err
}

func captureTransformWarnings(t *testing.T, fn func()) string {
	t.Helper()

	var logBuffer bytes.Buffer
	logWriter := bufio.NewWriter(&logBuffer)
	logger, err := log.LoggerFromWriterWithMinLevelAndLvlMsgFormat(logWriter, log.WarnLvl)
	require.NoError(t, err)

	previousLogger := log.Default()
	t.Cleanup(func() {
		log.SetupLogger(previousLogger, "debug")
	})
	log.SetupLogger(logger, "warn")

	fn()

	require.NoError(t, logWriter.Flush())
	return logBuffer.String()
}
