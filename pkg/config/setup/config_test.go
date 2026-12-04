// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package setup

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"

	delegatedauth "github.com/DataDog/datadog-agent/comp/core/delegatedauth/def"
	delegatedauthmock "github.com/DataDog/datadog-agent/comp/core/delegatedauth/mock"
	secretsmock "github.com/DataDog/datadog-agent/comp/core/secrets/mock"
	pkgconfigmodel "github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/config/nodetreemodel"
	"github.com/DataDog/datadog-agent/pkg/config/setup/constants"
	"github.com/DataDog/datadog-agent/pkg/config/setup/generatedsettings"
	"github.com/DataDog/datadog-agent/pkg/util/defaultpaths"
	"github.com/DataDog/datadog-agent/pkg/util/scrubber"
)

// noopSchemaValidator is a pkgconfigmodel.SchemaValidator that never reports any violation
type noopSchemaValidator struct{}

func (noopSchemaValidator) ValidateConfig(pkgconfigmodel.Reader) ([]*pkgconfigmodel.Violation, error) {
	return nil, nil
}

// hostnameViolationValidator is a pkgconfigmodel.SchemaValidator reporting the hostname as invalid
type hostnameViolationValidator struct{}

func (hostnameViolationValidator) ValidateConfig(pkgconfigmodel.Reader) ([]*pkgconfigmodel.Violation, error) {
	return []*pkgconfigmodel.Violation{{Message: "invalid hostname", Path: "/hostname", SettingKey: "hostname"}}, nil
}

func TestLoadCustomSchemaEnforcement(t *testing.T) {
	for _, tc := range []struct {
		name     string
		yaml     string
		hostname string
	}{
		{"disabled by default", "hostname: invalid\n", "invalid"},
		{"enabled in the file", "hostname: invalid\nschema:\n  enforce: true\n", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := newTestConf(t)
			configPath := filepath.Join(t.TempDir(), "datadog.yaml")
			require.NoError(t, os.WriteFile(configPath, []byte(tc.yaml), 0o600))
			config.SetConfigFile(configPath)

			// schema.enforce is read once the file is loaded, so it can come from the file itself
			require.NoError(t, loadCustom(config, hostnameViolationValidator{}, config, false))
			assert.Equal(t, tc.hostname, config.GetString("hostname"))
		})
	}
}

func TestLoadCustomSchemaEnforcementFromAnotherConfig(t *testing.T) {
	// like system-probe.yaml, whose enforcement is configured in datadog.yaml
	for _, enforce := range []bool{true, false} {
		t.Run(strconv.FormatBool(enforce), func(t *testing.T) {
			ddConf := newTestConf(t)
			ddConf.SetInTest("schema.enforce", enforce)

			config := newTestConf(t)
			configPath := filepath.Join(t.TempDir(), "datadog.yaml")
			require.NoError(t, os.WriteFile(configPath, []byte("hostname: invalid\n"), 0o600))
			config.SetConfigFile(configPath)

			require.NoError(t, loadCustom(config, hostnameViolationValidator{}, ddConf, false))
			if enforce {
				assert.Equal(t, "", config.GetString("hostname"))
			} else {
				assert.Equal(t, "invalid", config.GetString("hostname"))
			}
		})
	}
}

func TestConfigureDelegatedAuthAllowsAsyncStartupOnlyForPrimaryKey(t *testing.T) {
	config := newTestConf(t)
	config.SetInTest("delegated_auth.org_uuid", "primary-org")
	config.SetInTest("logs_config.delegated_auth.org_uuid", "logs-org")

	paramsByKey := map[string]delegatedauth.InstanceParams{}
	comp := &delegatedauthmock.Mock{AddInstanceFunc: func(_ context.Context, params delegatedauth.InstanceParams) error {
		paramsByKey[params.APIKeyConfigKey] = params
		return nil
	}}

	require.NoError(t, configureDelegatedAuth(t.Context(), config, comp))
	require.Contains(t, paramsByKey, "api_key")
	require.Contains(t, paramsByKey, "logs_config.api_key")
	assert.True(t, paramsByKey["api_key"].AllowAsyncStartup)
	assert.False(t, paramsByKey["logs_config.api_key"].AllowAsyncStartup)
}

func TestConfigureDelegatedAuthSharesStartupBudgetAndAllowsEndpointRecovery(t *testing.T) {
	startupCtx := &expiringDeadlineContext{done: make(chan struct{})}
	paramsByKey := map[string]delegatedauth.InstanceParams{}
	var sharedCtx context.Context
	comp := &delegatedauthmock.Mock{AddInstanceFunc: func(ctx context.Context, params delegatedauth.InstanceParams) error {
		if sharedCtx == nil {
			sharedCtx = ctx
			startupCtx.expire()
		} else {
			assert.Same(t, sharedCtx, ctx)
		}
		paramsByKey[params.APIKeyConfigKey] = params
		return ctx.Err()
	}}
	config := confFromYAML(t, `
delegated_auth:
  org_uuid: flat-org
  startup_timeout_secs: 5
additional_endpoints:
  https://metrics.datadoghq.com:
    - DELA[map-org, aws]
logs_config:
  force_use_http: true
  additional_endpoints:
    - host: logs.datadoghq.com
      api_key: DELA[list-org, aws]
`)
	startedAt := time.Now()
	require.ErrorIs(t, configureDelegatedAuth(startupCtx, config, comp), context.DeadlineExceeded)
	require.NotNil(t, sharedCtx)
	assert.NotSame(t, startupCtx, sharedCtx)
	deadline, ok := sharedCtx.Deadline()
	require.True(t, ok)
	assert.WithinDuration(t, startedAt.Add(5*time.Second), deadline, time.Second)

	for _, key := range []string{
		"api_key",
		"additional_endpoints[https://metrics.datadoghq.com][0][map-org]",
		"logs_config.additional_endpoints[0][list-org]",
	} {
		require.Contains(t, paramsByKey, key)
		assert.True(t, paramsByKey[key].AllowAsyncStartup)
	}
}

func TestDelegatedAuthScansStartupTimeout(t *testing.T) {
	for _, scan := range []struct {
		name string
		run  func(context.Context, pkgconfigmodel.Config, delegatedauth.Component) error
	}{
		{"initial", configureDelegatedAuth},
		{"rescan", func(ctx context.Context, config pkgconfigmodel.Config, comp delegatedauth.Component) error {
			ConfigureDelegatedAuthEndpoints(ctx, config, comp)
			return nil
		}},
	} {
		for _, timeout := range []int{-1, 0, 5} {
			t.Run(fmt.Sprintf("%s/timeout_%d", scan.name, timeout), func(t *testing.T) {
				config := confFromYAML(t, `
additional_endpoints:
  https://metrics.datadoghq.com:
    - DELA[map-org, aws]
logs_config:
  force_use_http: true
  additional_endpoints:
    - host: logs.datadoghq.com
      api_key: DELA[list-org, aws]
`)
				config.SetInTest("delegated_auth.startup_timeout_secs", timeout)
				parent, cancelParent := context.WithCancel(t.Context())
				defer cancelParent()
				var contexts []context.Context
				comp := &delegatedauthmock.Mock{AddInstanceFunc: func(ctx context.Context, _ delegatedauth.InstanceParams) error {
					require.NoError(t, ctx.Err())
					contexts = append(contexts, ctx)
					return nil
				}}

				startedAt := time.Now()
				require.NoError(t, scan.run(parent, config, comp))
				require.Len(t, contexts, 2)
				assert.Same(t, contexts[0], contexts[1])
				require.NoError(t, parent.Err())
				if timeout > 0 {
					deadline, ok := contexts[0].Deadline()
					require.True(t, ok)
					assert.WithinDuration(t, startedAt.Add(time.Duration(timeout)*time.Second), deadline, time.Second)
					assert.ErrorIs(t, contexts[0].Err(), context.Canceled)
				} else {
					assert.Same(t, parent, contexts[0])
					cancelParent()
					assert.ErrorIs(t, contexts[0].Err(), context.Canceled)
				}
			})
		}
	}
}

type expiringDeadlineContext struct {
	done chan struct{}
	once sync.Once
}

func (c *expiringDeadlineContext) Deadline() (time.Time, bool) { return time.Time{}, false }
func (c *expiringDeadlineContext) Done() <-chan struct{}       { return c.done }
func (c *expiringDeadlineContext) Value(any) any               { return nil }
func (c *expiringDeadlineContext) Err() error {
	select {
	case <-c.done:
		return context.DeadlineExceeded
	default:
		return nil
	}
}
func (c *expiringDeadlineContext) expire() { c.once.Do(func() { close(c.done) }) }

func confFromYAML(t *testing.T, yamlConfig string) pkgconfigmodel.BuildableConfig {
	conf := newTestConf(t)
	conf.SetConfigType("yaml")
	err := conf.ReadConfig(strings.NewReader(yamlConfig))
	require.NoError(t, err)
	return conf
}

// can be used to ensure proxy tests are isolated from proxy env vars set by CI
func unsetProxyEnvForTest(t *testing.T) {
	t.Helper()

	for _, key := range []string{
		"DD_PROXY_HTTP",
		"DD_PROXY_HTTPS",
		"DD_PROXY_NO_PROXY",
		"HTTP_PROXY",
		"HTTPS_PROXY",
		"NO_PROXY",
		"http_proxy",
		"https_proxy",
		"no_proxy",
	} {
		t.Setenv(key, "")
		require.NoError(t, os.Unsetenv(key))
	}
}

func TestDefaults(t *testing.T) {
	config := newTestConf(t)

	// site and dd_url now have defaults; IsConfigured stays false until the user sets them
	assert.False(t, config.IsConfigured("site"))
	assert.False(t, config.IsConfigured("dd_url"))
	assert.Equal(t, constants.DefaultSite, config.GetString("site"))
	assert.Equal(t, "https://app.datadoghq.com", config.GetString("dd_url"))
	assert.Equal(t, []string{"aws", "gcp", "azure", "alibaba", "oracle", "ibm"}, config.GetStringSlice("cloud_provider_metadata"))

	// Testing process-agent defaults
	assert.Equal(t, map[string]interface{}{
		"enabled":        true,
		"hint_frequency": 60,
		"interval":       4 * time.Hour,
	}, config.GetStringMap("process_config.process_discovery"))

	assert.True(t, config.GetBool("logs_config.tag_multi_line_logs"))
	assert.True(t, config.GetBool("logs_config.tag_truncated_logs"))

	assert.True(t, config.GetBool("process_manager.enabled"))
}

func TestRelativePathResolvedByDefault(t *testing.T) {
	config := newTestConf(t)

	// Defaults expressed with the ${...}/ relative-path notation must be resolved
	// to concrete paths once the schema is built. If resolution were not enabled by
	// default, these settings would still contain the literal ${...} token.
	logFile := config.GetString("log_file")
	assert.Equal(t, filepath.Join(defaultpaths.GetDefaultLogPath(), "agent.log"), logFile)
	assert.NotContains(t, logFile, "${", "relative path was not resolved")

	assert.Equal(t, filepath.Join(defaultpaths.GetDefaultLogPath(), "jmxfetch.log"), config.GetString("jmx_log_file"))
	assert.Equal(t, filepath.Join(defaultpaths.GetDefaultConfPath(), "conf.d"), config.GetString("confd_path"))
	assert.Equal(t, filepath.Join(defaultpaths.GetDefaultConfPath(), "checks.d"), config.GetString("additional_checksd"))
	assert.Equal(t, filepath.Join(defaultpaths.GetDefaultRunPath(), "sbom-agent"), config.GetString("sbom.cache_directory"))
}

func TestProcessManagerEnabledEnvOverride(t *testing.T) {
	t.Setenv("DD_PROCESS_MANAGER_ENABLED", "false")
	cfg := newTestConf(t)
	assert.False(t, cfg.GetBool("process_manager.enabled"))
}

func TestProcessManagerEnabledYAML(t *testing.T) {
	cfg := confFromYAML(t, "process_manager:\n  enabled: false\n")
	assert.False(t, cfg.GetBool("process_manager.enabled"))
}

func TestMetricLookbackDefaults(t *testing.T) {
	config := newTestConf(t)

	assert.False(t, config.GetBool("metric_lookback.enabled"))
	assert.Empty(t, config.GetStringSlice("metric_lookback.enabled_checks"))
	assert.Equal(t, time.Second, config.GetDuration("metric_lookback.collection_interval"))
	assert.Equal(t, "disabled", config.GetString("metric_lookback.monitor.mode"))
	assert.Equal(t, 30*time.Second, config.GetDuration("metric_lookback.monitor.evaluation_interval"))
	assert.Equal(t, 0.0, config.GetFloat64("metric_lookback.monitor.range_epsilon"))
	assert.Empty(t, config.GetStringSlice("metric_lookback.monitor.partition_tags"))
	assert.Equal(t, 0*time.Second, config.GetDuration("metric_lookback.egress.pre_trigger_window"))
	assert.Equal(t, 30*time.Second, config.GetDuration("metric_lookback.egress.post_recovery_window"))
}

func TestMetricLookbackEnvOverride(t *testing.T) {
	t.Setenv("DD_METRIC_LOOKBACK_ENABLED", "true")
	t.Setenv("DD_METRIC_LOOKBACK_ENABLED_CHECKS", `["cpu","disk"]`)
	t.Setenv("DD_METRIC_LOOKBACK_COLLECTION_INTERVAL", "3s")
	t.Setenv("DD_METRIC_LOOKBACK_MONITOR_MODE", "dry_run")
	t.Setenv("DD_METRIC_LOOKBACK_MONITOR_EVALUATION_INTERVAL", "10s")
	t.Setenv("DD_METRIC_LOOKBACK_MONITOR_RANGE_EPSILON", "0.05")
	t.Setenv("DD_METRIC_LOOKBACK_MONITOR_PARTITION_TAGS", `["az","instance_type"]`)
	t.Setenv("DD_METRIC_LOOKBACK_EGRESS_PRE_TRIGGER_WINDOW", "5s")
	t.Setenv("DD_METRIC_LOOKBACK_EGRESS_POST_RECOVERY_WINDOW", "20s")

	config := newTestConf(t)

	assert.True(t, config.GetBool("metric_lookback.enabled"))
	assert.Equal(t, []string{"cpu", "disk"}, config.GetStringSlice("metric_lookback.enabled_checks"))
	assert.Equal(t, 3*time.Second, config.GetDuration("metric_lookback.collection_interval"))
	assert.Equal(t, "dry_run", config.GetString("metric_lookback.monitor.mode"))
	assert.Equal(t, 10*time.Second, config.GetDuration("metric_lookback.monitor.evaluation_interval"))
	assert.Equal(t, 0.05, config.GetFloat64("metric_lookback.monitor.range_epsilon"))
	assert.Equal(t, []string{"az", "instance_type"}, config.GetStringSlice("metric_lookback.monitor.partition_tags"))
	assert.Equal(t, 5*time.Second, config.GetDuration("metric_lookback.egress.pre_trigger_window"))
	assert.Equal(t, 20*time.Second, config.GetDuration("metric_lookback.egress.post_recovery_window"))
}

func TestMetricLookbackYAML(t *testing.T) {
	cfg := confFromYAML(t, `
metric_lookback:
  enabled: true
  collection_interval: 5s
  enabled_checks:
    - cpu
    - disk
  monitor:
    mode: dry_run
    evaluation_interval: 15s
    range_epsilon: 0.05
    partition_tags:
      - az
      - instance_type
  egress:
    pre_trigger_window: 7s
    post_recovery_window: 21s
`)

	assert.True(t, cfg.GetBool("metric_lookback.enabled"))
	assert.Equal(t, []string{"cpu", "disk"}, cfg.GetStringSlice("metric_lookback.enabled_checks"))
	assert.Equal(t, 5*time.Second, cfg.GetDuration("metric_lookback.collection_interval"))
	assert.Equal(t, "dry_run", cfg.GetString("metric_lookback.monitor.mode"))
	assert.Equal(t, 15*time.Second, cfg.GetDuration("metric_lookback.monitor.evaluation_interval"))
	assert.Equal(t, 0.05, cfg.GetFloat64("metric_lookback.monitor.range_epsilon"))
	assert.Equal(t, []string{"az", "instance_type"}, cfg.GetStringSlice("metric_lookback.monitor.partition_tags"))
	assert.Equal(t, 7*time.Second, cfg.GetDuration("metric_lookback.egress.pre_trigger_window"))
	assert.Equal(t, 21*time.Second, cfg.GetDuration("metric_lookback.egress.post_recovery_window"))
}

func TestDefaultTraceManagedServicesEnvVarValue(t *testing.T) {
	testConfig := newTestConf(t)
	assert.Equal(t, true, testConfig.Get("serverless.trace_managed_services"))
}

func TestExplicitFalseTraceManagedServicesEnvVar(t *testing.T) {
	t.Setenv("DD_TRACE_MANAGED_SERVICES", "false")
	testConfig := newTestConf(t)
	assert.Equal(t, false, testConfig.Get("serverless.trace_managed_services"))
}

func TestDDHostnameFileEnvVar(t *testing.T) {
	t.Setenv("DD_API_KEY", "fakeapikey")
	t.Setenv("DD_HOSTNAME_FILE", "somefile")
	testConfig := newTestConf(t)

	assert.Equal(t, "somefile", testConfig.Get("hostname_file"))
}

func TestEnvNestedConfig(t *testing.T) {
	config := newTestConf(t)
	config.BindEnvAndSetDefault("foo.bar.nested", "")
	t.Setenv("DD_FOO_BAR_NESTED", "baz")

	assert.Equal(t, "baz", config.GetString("foo.bar.nested"))
}

func TestProxy(t *testing.T) {
	type testCase struct {
		name                  string
		setup                 func(t *testing.T, config pkgconfigmodel.Config)
		tests                 func(t *testing.T, config pkgconfigmodel.Config)
		proxyForCloudMetadata bool
	}

	expectedProxy := &pkgconfigmodel.Proxy{
		HTTP:    "http_url",
		HTTPS:   "https_url",
		NoProxy: []string{"a", "b", "c"},
	}

	cases := []testCase{
		{
			name: "no values",
			tests: func(t *testing.T, config pkgconfigmodel.Config) {
				proxyMap := config.Get("proxy").(map[string]interface{})
				assert.Equal(t, "", proxyMap["http"])
				assert.Equal(t, "", proxyMap["https"])
				assert.Empty(t, proxyMap["no_proxy"])
				assert.Nil(t, config.GetProxies())
			},
			proxyForCloudMetadata: true,
		},
		{
			name: "from configuration",
			setup: func(_ *testing.T, config pkgconfigmodel.Config) {
				config.SetInTest("proxy.http", expectedProxy.HTTP)
				config.SetInTest("proxy.https", expectedProxy.HTTPS)
				config.SetInTest("proxy.no_proxy", expectedProxy.NoProxy)
			},
			tests: func(t *testing.T, config pkgconfigmodel.Config) {
				assert.Equal(t, expectedProxy, config.GetProxies())
			},
			proxyForCloudMetadata: true,
		},
		{
			name: "from UNIX env only upper case",
			setup: func(t *testing.T, _ pkgconfigmodel.Config) {
				t.Setenv("HTTP_PROXY", "http_url")
				t.Setenv("HTTPS_PROXY", "https_url")
				t.Setenv("NO_PROXY", "a,b,c") // comma-separated list
			},
			tests: func(t *testing.T, config pkgconfigmodel.Config) {
				assert.Equal(t, expectedProxy, config.GetProxies())
			},
			proxyForCloudMetadata: true,
		},
		{
			name: "from env only lower case",
			setup: func(t *testing.T, _ pkgconfigmodel.Config) {
				t.Setenv("http_proxy", "http_url")
				t.Setenv("https_proxy", "https_url")
				t.Setenv("no_proxy", "a,b,c") // comma-separated list
			},
			tests: func(t *testing.T, config pkgconfigmodel.Config) {
				assert.Equal(t, expectedProxy, config.GetProxies())
			},
			proxyForCloudMetadata: true,
		},
		{
			name: "from DD env vars only",
			setup: func(t *testing.T, _ pkgconfigmodel.Config) {
				t.Setenv("DD_PROXY_HTTP", "http_url")
				t.Setenv("DD_PROXY_HTTPS", "https_url")
				t.Setenv("DD_PROXY_NO_PROXY", "a b c") // space-separated list
			},
			tests: func(t *testing.T, config pkgconfigmodel.Config) {
				assert.Equal(t, expectedProxy, config.GetProxies())
			},
			proxyForCloudMetadata: true,
		},
		{
			name: "from DD env vars comma or space usage",
			setup: func(t *testing.T, _ pkgconfigmodel.Config) {
				t.Setenv("DD_PROXY_HTTP", "http_url")
				t.Setenv("DD_PROXY_HTTPS", "https_url")
				t.Setenv("DD_PROXY_NO_PROXY", "a,b c") // space and comma-separated list
			},
			tests: func(t *testing.T, config pkgconfigmodel.Config) {
				assert.Equal(t, expectedProxy, config.GetProxies())
			},
			proxyForCloudMetadata: true,
		},
		{
			name: "from DD env vars mixed comma space usage",
			setup: func(t *testing.T, _ pkgconfigmodel.Config) {
				t.Setenv("DD_PROXY_HTTP", "http_url")
				t.Setenv("DD_PROXY_HTTPS", "https_url")
				t.Setenv("DD_PROXY_NO_PROXY", "a ,b, c") // space and comma-separated list
			},
			tests: func(t *testing.T, config pkgconfigmodel.Config) {
				assert.Equal(t, expectedProxy, config.GetProxies())
			},
			proxyForCloudMetadata: true,
		},
		{
			name: "from DD env vars precedence over UNIX env vars",
			setup: func(t *testing.T, _ pkgconfigmodel.Config) {
				t.Setenv("DD_PROXY_HTTP", "dd_http_url")
				t.Setenv("DD_PROXY_HTTPS", "dd_https_url")
				t.Setenv("DD_PROXY_NO_PROXY", "a b c")
				t.Setenv("HTTP_PROXY", "env_http_url")
				t.Setenv("HTTPS_PROXY", "env_https_url")
				t.Setenv("NO_PROXY", "d,e,f")
			},
			tests: func(t *testing.T, config pkgconfigmodel.Config) {
				assert.Equal(t,
					&pkgconfigmodel.Proxy{
						HTTP:    "dd_http_url",
						HTTPS:   "dd_https_url",
						NoProxy: []string{"a", "b", "c"},
					},
					config.GetProxies())
			},
			proxyForCloudMetadata: true,
		},
		{
			name: "from UNIX env vars and conf",
			setup: func(t *testing.T, config pkgconfigmodel.Config) {
				t.Setenv("HTTP_PROXY", "http_env")
				config.SetInTest("proxy.no_proxy", []string{"d", "e", "f"})
				config.SetInTest("proxy.http", "http_conf")
			},
			tests: func(t *testing.T, config pkgconfigmodel.Config) {
				assert.Equal(t,
					&pkgconfigmodel.Proxy{
						HTTP:    "http_env",
						HTTPS:   "",
						NoProxy: []string{"d", "e", "f"},
					},
					config.GetProxies())
			},
			proxyForCloudMetadata: true,
		},
		{
			name: "from DD env vars and conf",
			setup: func(t *testing.T, config pkgconfigmodel.Config) {
				t.Setenv("DD_PROXY_HTTP", "http_env")
				config.SetInTest("proxy.no_proxy", []string{"d", "e", "f"})
				config.SetInTest("proxy.http", "http_conf")
			},
			tests: func(t *testing.T, config pkgconfigmodel.Config) {
				assert.Equal(t,
					&pkgconfigmodel.Proxy{
						HTTP:    "http_env",
						HTTPS:   "",
						NoProxy: []string{"d", "e", "f"},
					},
					config.GetProxies())
			},
			proxyForCloudMetadata: true,
		},
		{
			name: "empty values precedence",
			setup: func(t *testing.T, config pkgconfigmodel.Config) {
				t.Setenv("DD_PROXY_HTTP", "")
				t.Setenv("DD_PROXY_NO_PROXY", "a b c")
				t.Setenv("HTTP_PROXY", "env_http_url")
				t.Setenv("HTTPS_PROXY", "")
				t.Setenv("NO_PROXY", "")
				config.SetInTest("proxy.https", "https_conf")
			},
			tests: func(t *testing.T, config pkgconfigmodel.Config) {
				assert.Equal(t,
					&pkgconfigmodel.Proxy{
						HTTP:    "",
						HTTPS:   "",
						NoProxy: []string{"a", "b", "c"},
					},
					config.GetProxies())
			},
			proxyForCloudMetadata: true,
		},
		{
			name: "proxy without no_proxy",
			setup: func(t *testing.T, _ pkgconfigmodel.Config) {
				t.Setenv("DD_PROXY_HTTP", "http_url")
				t.Setenv("DD_PROXY_HTTPS", "https_url")
			},
			tests: func(t *testing.T, config pkgconfigmodel.Config) {
				assert.Equal(t,
					&pkgconfigmodel.Proxy{
						HTTP:    "http_url",
						HTTPS:   "https_url",
						NoProxy: []string{},
					},
					config.GetProxies())
				fmt.Printf("%#v\n", config.Get("proxy.no_proxy"))
				assert.Equal(t, []string{}, config.Get("proxy.no_proxy"))
			},
			proxyForCloudMetadata: true,
		},
		{
			name:  "empty config with use_proxy_for_cloud_metadata",
			setup: func(*testing.T, pkgconfigmodel.Config) {},
			tests: func(t *testing.T, config pkgconfigmodel.Config) {
				assert.Equal(t,
					&pkgconfigmodel.Proxy{
						HTTP:    "",
						HTTPS:   "",
						NoProxy: []string{"169.254.169.254", "100.100.100.200"},
					},
					config.GetProxies())
			},
			proxyForCloudMetadata: false,
		},
		{
			name: "use proxy for cloud metadata",
			setup: func(t *testing.T, _ pkgconfigmodel.Config) {
				t.Setenv("DD_PROXY_HTTP", "http_url")
				t.Setenv("DD_PROXY_HTTPS", "https_url")
				t.Setenv("DD_PROXY_NO_PROXY", "a b c")
			},
			tests: func(t *testing.T, config pkgconfigmodel.Config) {
				assert.Equal(t,
					&pkgconfigmodel.Proxy{
						HTTP:    "http_url",
						HTTPS:   "https_url",
						NoProxy: []string{"a", "b", "c", "169.254.169.254", "100.100.100.200"},
					},
					config.GetProxies())
			},
			proxyForCloudMetadata: false,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			unsetProxyEnvForTest(t)

			config := newTestConf(t)
			config.SetInTest("use_proxy_for_cloud_metadata", c.proxyForCloudMetadata)

			path := t.TempDir()
			configPath := filepath.Join(path, "empty_conf.yaml")
			os.WriteFile(configPath, nil, 0o600)
			config.SetConfigFile(configPath)

			resolver := secretsmock.New(t)
			if c.setup != nil {
				c.setup(t, config)
			}

			err := LoadDatadog(config, resolver, delegatedauthmock.New(t), noopSchemaValidator{}, false)
			require.NoError(t, err)

			c.tests(t, config)
		})
	}
}

func TestDatabaseMonitoringAurora(t *testing.T) {
	testCases := []struct {
		name  string
		setup func(t *testing.T, config pkgconfigmodel.Config)
		tests func(t *testing.T, config pkgconfigmodel.Config)
	}{
		{
			name:  "auto discovery is disabled by default",
			setup: func(_ *testing.T, _ pkgconfigmodel.Config) {},
			tests: func(t *testing.T, config pkgconfigmodel.Config) {
				assert.False(t, config.GetBool("database_monitoring.autodiscovery.aurora.enabled"))
			},
		},
		{
			name: "default auto discovery configuration is enabled from DD env vars",
			setup: func(t *testing.T, _ pkgconfigmodel.Config) {
				t.Setenv("DD_DATABASE_MONITORING_AUTODISCOVERY_AURORA_ENABLED", "true")
			},
			tests: func(t *testing.T, config pkgconfigmodel.Config) {
				assert.True(t, config.GetBool("database_monitoring.autodiscovery.aurora.enabled"))
				assert.Equal(t, config.GetInt("database_monitoring.autodiscovery.aurora.discovery_interval"), 300)
				assert.Equal(t, config.GetInt("database_monitoring.autodiscovery.aurora.query_timeout"), 10)
				assert.Equal(t, config.Get("database_monitoring.autodiscovery.aurora.tags"), []string{"datadoghq.com/scrape:true"})
				assert.Equal(t, config.Get("database_monitoring.autodiscovery.aurora.dbm_tag"), "datadoghq.com/dbm:true")
				assert.Equal(t, config.GetString("database_monitoring.autodiscovery.aurora.global_view_db_tag"), "datadoghq.com/global_view_db")
				assert.Equal(t, config.GetString("database_monitoring.autodiscovery.aurora.region"), "")
			},
		},
		{
			name: "auto discovery query timeout, region and discovery interval are set from DD env vars",
			setup: func(t *testing.T, _ pkgconfigmodel.Config) {
				t.Setenv("DD_DATABASE_MONITORING_AUTODISCOVERY_AURORA_ENABLED", "true")
				t.Setenv("DD_DATABASE_MONITORING_AUTODISCOVERY_AURORA_DISCOVERY_INTERVAL", "15")
				t.Setenv("DD_DATABASE_MONITORING_AUTODISCOVERY_AURORA_QUERY_TIMEOUT", "1")
				t.Setenv("DD_DATABASE_MONITORING_AUTODISCOVERY_AURORA_REGION", "us-west-2")
			},
			tests: func(t *testing.T, config pkgconfigmodel.Config) {
				assert.True(t, config.GetBool("database_monitoring.autodiscovery.aurora.enabled"))
				assert.Equal(t, config.GetInt("database_monitoring.autodiscovery.aurora.discovery_interval"), 15)
				assert.Equal(t, config.GetInt("database_monitoring.autodiscovery.aurora.query_timeout"), 1)
				assert.Equal(t, config.GetString("database_monitoring.autodiscovery.aurora.region"), "us-west-2")
				assert.Equal(t, config.Get("database_monitoring.autodiscovery.aurora.tags"), []string{"datadoghq.com/scrape:true"})
				assert.Equal(t, config.Get("database_monitoring.autodiscovery.aurora.dbm_tag"), "datadoghq.com/dbm:true")
				assert.Equal(t, config.GetString("database_monitoring.autodiscovery.aurora.global_view_db_tag"), "datadoghq.com/global_view_db")
			},
		},
		{
			name: "auto discovery tag configuration set through DD env vars",
			setup: func(t *testing.T, _ pkgconfigmodel.Config) {
				t.Setenv("DD_DATABASE_MONITORING_AUTODISCOVERY_AURORA_ENABLED", "true")
				t.Setenv("DD_DATABASE_MONITORING_AUTODISCOVERY_AURORA_TAGS", "foo:bar other:tag")
				t.Setenv("DD_DATABASE_MONITORING_AUTODISCOVERY_AURORA_DBM_TAG", "usedbm")
				t.Setenv("DD_DATABASE_MONITORING_AUTODISCOVERY_AURORA_GLOBAL_VIEW_DB_TAG", "dbtag")
			},
			tests: func(t *testing.T, config pkgconfigmodel.Config) {
				assert.True(t, config.GetBool("database_monitoring.autodiscovery.aurora.enabled"))
				assert.Equal(t, config.GetInt("database_monitoring.autodiscovery.aurora.discovery_interval"), 300)
				assert.Equal(t, config.GetInt("database_monitoring.autodiscovery.aurora.query_timeout"), 10)
				assert.Equal(t, config.Get("database_monitoring.autodiscovery.aurora.tags"), []string{"foo:bar", "other:tag"})
				assert.Equal(t, config.Get("database_monitoring.autodiscovery.aurora.dbm_tag"), "usedbm")
				assert.Equal(t, config.GetString("database_monitoring.autodiscovery.aurora.global_view_db_tag"), "dbtag")
			},
		},
		{
			name: "default auto discovery is enabled from configuration",
			setup: func(_ *testing.T, config pkgconfigmodel.Config) {
				config.SetInTest("database_monitoring.autodiscovery.aurora.enabled", true)
			},
			tests: func(t *testing.T, config pkgconfigmodel.Config) {
				assert.True(t, config.GetBool("database_monitoring.autodiscovery.aurora.enabled"))
				assert.Equal(t, config.GetInt("database_monitoring.autodiscovery.aurora.discovery_interval"), 300)
				assert.Equal(t, config.GetInt("database_monitoring.autodiscovery.aurora.query_timeout"), 10)
				assert.Equal(t, config.Get("database_monitoring.autodiscovery.aurora.tags"), []string{"datadoghq.com/scrape:true"})
			},
		},
		{
			name: "auto discovery interval and tags are set from configuration",
			setup: func(_ *testing.T, config pkgconfigmodel.Config) {
				config.SetInTest("database_monitoring.autodiscovery.aurora.enabled", true)
				config.SetInTest("database_monitoring.autodiscovery.aurora.discovery_interval", 10)
				config.SetInTest("database_monitoring.autodiscovery.aurora.query_timeout", 4)
				config.SetInTest("database_monitoring.autodiscovery.aurora.tags", []string{"foo:bar"})
				config.SetInTest("database_monitoring.autodiscovery.aurora.dbm_tag", "usedbm")
				config.SetInTest("database_monitoring.autodiscovery.aurora.global_view_db_tag", "dbtag")
			},
			tests: func(t *testing.T, config pkgconfigmodel.Config) {
				assert.True(t, config.GetBool("database_monitoring.autodiscovery.aurora.enabled"))
				assert.Equal(t, config.GetInt("database_monitoring.autodiscovery.aurora.discovery_interval"), 10)
				assert.Equal(t, config.GetInt("database_monitoring.autodiscovery.aurora.query_timeout"), 4)
				assert.Equal(t, config.Get("database_monitoring.autodiscovery.aurora.tags"), []string{"foo:bar"})
				assert.Equal(t, config.Get("database_monitoring.autodiscovery.aurora.dbm_tag"), "usedbm")
				assert.Equal(t, config.GetString("database_monitoring.autodiscovery.aurora.global_view_db_tag"), "dbtag")
			},
		},
	}
	for _, c := range testCases {
		t.Run(c.name, func(t *testing.T) {
			config := newTestConf(t)

			path := t.TempDir()
			configPath := filepath.Join(path, "empty_conf.yaml")
			os.WriteFile(configPath, nil, 0o600)
			config.SetConfigFile(configPath)

			resolver := secretsmock.New(t)
			if c.setup != nil {
				c.setup(t, config)
			}

			err := LoadDatadog(config, resolver, delegatedauthmock.New(t), noopSchemaValidator{}, false)
			require.NoError(t, err)

			c.tests(t, config)
		})
	}
}

func TestSanitizeAPIKeyConfig(t *testing.T) {
	config := newTestConf(t)

	config.SetInTest("api_key", "foo")
	sanitizeAPIKeyConfig(config, "api_key")
	assert.Equal(t, "foo", config.GetString("api_key"))

	config.SetInTest("api_key", "foo\n")
	sanitizeAPIKeyConfig(config, "api_key")
	assert.Equal(t, "foo", config.GetString("api_key"))

	config.SetInTest("api_key", "foo\n\n")
	sanitizeAPIKeyConfig(config, "api_key")
	assert.Equal(t, "foo", config.GetString("api_key"))

	config.SetInTest("api_key", " \n  foo   \n")
	sanitizeAPIKeyConfig(config, "api_key")
	assert.Equal(t, "foo", config.GetString("api_key"))
}

func TestNumWorkers(t *testing.T) {
	config := newTestConf(t)

	config.SetInTest("check_runners", 4)
	config.SetInTest("tracemalloc_debug", false)

	setNumWorkers(config)
	workers := config.GetInt("check_runners")
	assert.Equal(t, workers, config.GetInt("check_runners"))

	config.SetInTest("tracemalloc_debug", true)
	setNumWorkers(config)
	workers = config.GetInt("check_runners")
	assert.Equal(t, workers, 1)
}

func TestNetworkDevicesNamespace(t *testing.T) {
	datadogYaml := `
network_devices:
`
	config := confFromYAML(t, datadogYaml)
	assert.Equal(t, "default", config.GetString("network_devices.namespace"))

	datadogYaml = `
network_devices:
  namespace: dev
`
	config = confFromYAML(t, datadogYaml)
	assert.Equal(t, "dev", config.GetString("network_devices.namespace"))
}

func TestNetworkPathDefaults(t *testing.T) {
	datadogYaml := ""
	config := confFromYAML(t, datadogYaml)

	assert.Equal(t, false, config.GetBool("network_path.connections_monitoring.enabled"))
	assert.Equal(t, true, config.GetBool("network_path.connections_monitoring.basic_tests_enabled"))
	assert.Equal(t, true, config.GetBool("network_path.connections_monitoring.eudm_basic_tests_enabled"))
	assert.Equal(t, 80, config.GetInt("network_path.connections_monitoring.eudm_basic_candidate_limit"))
	assert.Equal(t, false, config.GetBool("network_path.remote_config.enabled"))
	assert.Equal(t, 4, config.GetInt("network_path.collector.workers"))
	assert.Equal(t, 1000, config.GetInt("network_path.collector.timeout"))
	assert.Equal(t, 30, config.GetInt("network_path.collector.max_ttl"))
	assert.Equal(t, 1000, config.GetInt("network_path.collector.input_chan_size"))
	assert.Equal(t, 1000, config.GetInt("network_path.collector.processing_chan_size"))
	assert.Equal(t, 1000, config.GetInt("network_path.collector.pathtest_contexts_limit"))
	assert.Equal(t, 70*time.Minute, config.GetDuration("network_path.collector.pathtest_ttl"))
	assert.Equal(t, 30*time.Minute, config.GetDuration("network_path.collector.pathtest_interval"))
	assert.Equal(t, 10*time.Second, config.GetDuration("network_path.collector.flush_interval"))
	assert.Equal(t, true, config.GetBool("network_path.collector.reverse_dns_enrichment.enabled"))
	assert.Equal(t, 5000, config.GetInt("network_path.collector.reverse_dns_enrichment.timeout"))
	assert.Equal(t, false, config.GetBool("network_path.collector.disable_windows_driver"))
	assert.Equal(t, false, config.GetBool("network_path.netflow_monitoring.enabled"))
}

func TestHealthPlatformDefaults(t *testing.T) {
	config := confFromYAML(t, "")

	assert.Equal(t, true, config.GetBool("health_platform.enabled"))
	assert.Equal(t, 15*time.Minute, config.GetDuration("health_platform.forwarder.interval"))
	assert.Equal(t, true, config.GetBool("health_platform.invalidconfig_check.enabled"))
	assert.Equal(t, true, config.GetBool("dogstatsd_client_drop_detection.enabled"))
}

func TestInfrastructureModeNoneDisablesECSTaskCollection(t *testing.T) {
	datadogYaml := `
infrastructure_mode: none
`
	config := confFromYAML(t, datadogYaml)
	applyInfrastructureModeOverrides(config)

	assert.False(t, config.GetBool("ecs_task_collection_enabled"))
	assert.False(t, config.GetBool("integration.enabled"))
}

func TestInfrastructureModeUnknownValueAppliesNoOverride(t *testing.T) {
	// A typo must apply no overrides rather than silently picking up those of
	// the mode the operator meant to set.
	config := confFromYAML(t, "infrastructure_mode: nonee")
	applyInfrastructureModeOverrides(config)

	assert.True(t, config.GetBool("integration.enabled"))
	assert.False(t, config.GetBool("software_inventory.enabled"))
}

func TestInfrastructureModeLegacyAliases(t *testing.T) {
	// Test that legacy allowed_additional_checks is aliased to mode-specific
	// key via applyInfrastructureModeOverrides
	datadogYaml := `
infrastructure_mode: basic
allowed_additional_checks:
  - prometheus
  - redis
`
	config := confFromYAML(t, datadogYaml)
	applyInfrastructureModeOverrides(config)

	// Legacy allowed_additional_checks should be merged into integration.additional
	additional := config.GetStringSlice("integration.additional")
	assert.Contains(t, additional, "prometheus")
	assert.Contains(t, additional, "redis")
}

func TestNetworkPathFiltersEndUserDeviceModeUnchanged(t *testing.T) {
	t.Run("default filters remain empty", func(t *testing.T) {
		config := confFromYAML(t, "infrastructure_mode: end_user_device")
		filtersBefore := config.Get("network_path.collector.filters")

		applyInfrastructureModeOverrides(config)

		assert.Empty(t, config.Get("network_path.collector.filters"))
		assert.Equal(t, filtersBefore, config.Get("network_path.collector.filters"))
	})

	t.Run("user filters remain unchanged", func(t *testing.T) {
		config := confFromYAML(t, `
infrastructure_mode: end_user_device
network_path:
  collector:
    filters:
      - match_ip: 0.0.0.0/0
        type: include
`)
		filtersBefore := config.Get("network_path.collector.filters")

		applyInfrastructureModeOverrides(config)

		assert.Equal(t, filtersBefore, config.Get("network_path.collector.filters"))
	})
}

func TestInfrastructureModeEndUserDeviceEnablesLogonDuration(t *testing.T) {
	datadogYaml := `
infrastructure_mode: end_user_device
`
	config := confFromYAML(t, datadogYaml)
	applyInfrastructureModeOverrides(config)

	assert.True(t, config.GetBool("logon_duration.enabled"),
		"end_user_device mode should auto-enable logon_duration")
}

func TestInfrastructureModeNonEUDLeavesLogonDurationDefault(t *testing.T) {
	datadogYaml := `
infrastructure_mode: none
`
	config := confFromYAML(t, datadogYaml)
	applyInfrastructureModeOverrides(config)

	assert.False(t, config.GetBool("logon_duration.enabled"),
		"non-EUD modes should leave logon_duration at its default (false)")
}

func TestInfrastructureModeEndUserDeviceLogonDurationUserOverride(t *testing.T) {
	// An explicit user setting must win over the EUD default, since SourceInfraMode
	// sits below file config in priority.
	datadogYaml := `
infrastructure_mode: end_user_device
logon_duration:
  enabled: false
`
	config := confFromYAML(t, datadogYaml)
	applyInfrastructureModeOverrides(config)

	assert.False(t, config.GetBool("logon_duration.enabled"),
		"explicit user logon_duration.enabled=false should override the EUD default")
}

// System-probe clears its env layer and applies the core config stream snapshot on startup,
// which rebuilds the config from its layers. The end_user_device defaults must survive that,
// otherwise the software_inventory module is never registered.
func TestInfrastructureModeEndUserDeviceSurvivesLayerRebuild(t *testing.T) {
	config := confFromYAML(t, `
infrastructure_mode: end_user_device
`)
	applyInfrastructureModeOverrides(config)

	control, ok := config.(pkgconfigmodel.EnvVarControl)
	require.True(t, ok)
	control.ClearEnvVars()

	for _, key := range []string{
		"software_inventory.enabled",
		"notable_events.enabled",
		"logon_duration.enabled",
		"process_config.process_collection.enabled",
	} {
		assert.True(t, config.GetBool(key), "%s should stay enabled after a layer rebuild", key)
		assert.Equal(t, pkgconfigmodel.SourceInfraMode, config.GetSource(key), key)
	}

	// The flare's runtime_config_dump.yaml is built from AllSettingsWithoutSecrets.
	softwareInventory, ok := config.AllSettingsWithoutSecrets()["software_inventory"].(map[string]interface{})
	require.True(t, ok)
	assert.Equal(t, true, softwareInventory["enabled"])
}

func TestApplyUseDogstatsdSuppression(t *testing.T) {
	t.Run("use_dogstatsd=false forces data_plane.dogstatsd.enabled=false", func(t *testing.T) {
		cfg := confFromYAML(t, `
use_dogstatsd: false
data_plane:
  enabled: true
  dogstatsd:
    enabled: true
`)

		ApplyUseDogstatsdSuppression(cfg)

		assert.False(t, cfg.GetBool("data_plane.dogstatsd.enabled"),
			"data_plane.dogstatsd.enabled must be forced false when use_dogstatsd=false")
		assert.True(t, cfg.GetBool("data_plane.enabled"),
			"data_plane.enabled must not be touched by the suppression override")
	})

	t.Run("use_dogstatsd=true leaves data_plane.dogstatsd.enabled untouched", func(t *testing.T) {
		cfg := confFromYAML(t, `
use_dogstatsd: true
data_plane:
  enabled: true
  dogstatsd:
    enabled: true
`)

		ApplyUseDogstatsdSuppression(cfg)

		assert.True(t, cfg.GetBool("data_plane.dogstatsd.enabled"))
	})

	t.Run("use_dogstatsd unset leaves data_plane.dogstatsd.enabled untouched", func(t *testing.T) {
		cfg := confFromYAML(t, `
data_plane:
  enabled: true
  dogstatsd:
    enabled: true
`)

		ApplyUseDogstatsdSuppression(cfg)

		assert.True(t, cfg.GetBool("data_plane.dogstatsd.enabled"))
	})

	t.Run("use_dogstatsd=false suppresses default-true data_plane.dogstatsd.enabled (fleet policy scenario)", func(t *testing.T) {
		// Simulates the fleet policy case: data_plane.dogstatsd.enabled is at its
		// default (true) when the first override pass runs, but a fleet policy
		// subsequently sets use_dogstatsd=false. ApplyUseDogstatsdSuppression is
		// called again after fleet policy merging to handle this.
		cfg := confFromYAML(t, `
data_plane:
  enabled: true
`)
		cfg.Set("use_dogstatsd", false, pkgconfigmodel.SourceAgentRuntime)

		ApplyUseDogstatsdSuppression(cfg)

		assert.False(t, cfg.GetBool("data_plane.dogstatsd.enabled"),
			"data_plane.dogstatsd.enabled must be suppressed when fleet policy sets use_dogstatsd=false")
		assert.True(t, cfg.GetBool("data_plane.enabled"),
			"data_plane.enabled must not be touched by the suppression override")
	})
}

func TestComputeDataPlaneStopTimeout(t *testing.T) {
	t.Run("unset stop timeout derives from component timeouts", func(t *testing.T) {
		cfg := confFromYAML(t, "")

		ComputeDataPlaneStopTimeout(cfg)

		assert.Equal(t, 4, cfg.GetInt("data_plane.stop_timeout"))
		assert.Equal(t, pkgconfigmodel.SourceDefault, cfg.GetSource("data_plane.stop_timeout"))
	})

	t.Run("explicit stop timeout is preserved", func(t *testing.T) {
		cfg := confFromYAML(t, `
data_plane:
  stop_timeout: 11
`)

		ComputeDataPlaneStopTimeout(cfg)

		assert.Equal(t, 11, cfg.GetInt("data_plane.stop_timeout"))
		assert.Equal(t, pkgconfigmodel.SourceFile, cfg.GetSource("data_plane.stop_timeout"))
	})

	t.Run("recomputes default after component timeout changes", func(t *testing.T) {
		cfg := confFromYAML(t, "")
		cfg.Set("aggregator_stop_timeout", 3, pkgconfigmodel.SourceFleetPolicies)
		cfg.Set("forwarder_stop_timeout", 7, pkgconfigmodel.SourceFleetPolicies)

		ComputeDataPlaneStopTimeout(cfg)

		assert.Equal(t, 10, cfg.GetInt("data_plane.stop_timeout"))
		assert.Equal(t, pkgconfigmodel.SourceDefault, cfg.GetSource("data_plane.stop_timeout"))
	})
}

func TestDataPlaneAPIListenAddressDefault(t *testing.T) {
	for _, tc := range []struct {
		name          string
		dockerDDAgent string
		expected      string
	}{
		{name: "host", dockerDDAgent: "", expected: "tcp://127.0.0.1:5100"},
		// Kubernetes HTTP probes connect to the pod IP, so loopback isn't reachable.
		{name: "container", dockerDDAgent: "true", expected: "tcp://0.0.0.0:5100"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("DOCKER_DD_AGENT", tc.dockerDDAgent)
			cfg := confFromYAML(t, "")
			assert.Equal(t, tc.expected, cfg.GetString("data_plane.api_listen_address"))
			assert.Equal(t, "tcp://127.0.0.1:5101", cfg.GetString("data_plane.secure_api_listen_address"))
		})
	}
}

func TestDataPlaneDefaults(t *testing.T) {
	cfg := confFromYAML(t, "")

	assert.True(t, cfg.GetBool("data_plane.use_new_config_stream_endpoint"))
	assert.True(t, cfg.GetBool("data_plane.remote_agent_enabled"))
	assert.Equal(t, 3, cfg.GetInt("data_plane.serializer_zstd_compressor_level"))
	assert.False(t, cfg.GetBool("data_plane.telemetry_enabled"))
	assert.Equal(t, "tcp://0.0.0.0:5102", cfg.GetString("data_plane.telemetry_listen_addr"))
	assert.Equal(t, defaultpaths.GetDefaultDataPlaneLogFile(), cfg.GetString("data_plane.log_file"))
	assert.False(t, cfg.GetBool(DataPlaneOTLPEnabled))
	assert.Equal(t, "127.0.0.1:4319", cfg.GetString(DataPlaneExperimentalOTLPProxyAgentReceiverGRPCEndpoint))
	assert.Equal(t, "127.0.0.1:4320", cfg.GetString(DataPlaneExperimentalOTLPProxyAgentReceiverHTTPEndpoint))
	for _, signal := range []string{"logs", "metrics", "traces"} {
		key := DataPlaneExperimentalOTLPProxySection + "." + signal
		assert.True(t, cfg.IsKnown(key))
		assert.False(t, cfg.GetBool(key))
		assert.False(t, cfg.IsConfigured(key))
	}
	for _, key := range []string{
		"data_plane.otlp.proxy.enabled",
		"data_plane.otlp.proxy.logs.enabled",
		"data_plane.otlp.proxy.metrics.enabled",
		"data_plane.otlp.proxy.traces.enabled",
		"data_plane.otlp.proxy.receiver.protocols.grpc.endpoint",
	} {
		assert.False(t, cfg.IsKnown(key), "%s must not have a compatibility alias", key)
	}
}

func TestUsePodmanLogsAndDockerPathOverride(t *testing.T) {
	// If use_podman_logs is true and docker_path_override is set, the config should return an error
	datadogYaml := `
logs_config:
  use_podman_logs: true
  docker_path_override: "/custom/path"
`

	config := confFromYAML(t, datadogYaml)
	err := checkConflictingOptions(config)

	assert.NotNil(t, err)
}

func TestUsePodmanLogs(t *testing.T) {
	// If use_podman_logs is true and docker_path_override is not set, the config should not return an error
	datadogYaml := `
logs_config:
  use_podman_logs: true
`

	config := confFromYAML(t, datadogYaml)
	err := checkConflictingOptions(config)

	assert.NoError(t, err)
}

func TestSetupFipsEndpoints(t *testing.T) {
	datadogYaml := `
dd_url: https://somehost:1234

skip_ssl_validation: true

apm_config:
  apm_dd_url: https://somehost:1234
  profiling_dd_url: https://somehost:1234
  profiling_receiver_timeout: 30
  telemetry:
    dd_url: https://somehost:1234

process_config:
  process_dd_url:  https://somehost:1234

logs_config:
  use_http: false
  logs_no_ssl: false
  logs_dd_url: somehost:1234

database_monitoring:
  metrics:
    logs_dd_url: somehost:1234
  activity:
    logs_dd_url: somehost:1234
  samples:
    logs_dd_url: somehost:1234

network_devices:
  metadata:
    logs_dd_url: somehost:1234
  snmp_traps:
    forwarder:
      logs_dd_url: somehost:1234
  netflow:
    forwarder:
      logs_dd_url: somehost:1234

orchestrator_explorer:
    orchestrator_dd_url: https://somehost:1234

runtime_security_config:
    endpoints:
        logs_dd_url: somehost:1234

compliance_config:
    endpoints:
        logs_dd_url: somehost:1234

proxy:
  http: http://localhost:1234
  https: https://localhost:1234
`
	expectedURL := "somehost:1234"
	expectedHTTPURL := "https://" + expectedURL
	testConfig := confFromYAML(t, datadogYaml)
	testConfig.SetTestOnlyDynamicSchema(false)
	LoadProxyFromEnv(testConfig)
	err := setupFipsEndpoints(testConfig)
	require.NoError(t, err)

	assertFipsProxyExpectedConfig(t, expectedHTTPURL, expectedURL, false, testConfig)
	assert.Equal(t, false, testConfig.GetBool("logs_config.use_http"))
	assert.Equal(t, false, testConfig.GetBool("logs_config.logs_no_ssl"))
	assert.Equal(t, false, testConfig.GetBool("runtime_security_config.endpoints.logs_no_ssl"))
	assert.Equal(t, false, testConfig.GetBool("compliance_config.endpoints.logs_no_ssl"))
	assert.NotNil(t, testConfig.GetProxies())

	datadogYamlFips := datadogYaml + `
fips:
  enabled: true
  local_address: localhost
  port_range_start: 5000
  https: false
`

	expectedURL = "localhost:50"
	expectedHTTPURL = "http://" + expectedURL
	testConfig = confFromYAML(t, datadogYamlFips)
	testConfig.SetTestOnlyDynamicSchema(false)
	LoadProxyFromEnv(testConfig)
	err = setupFipsEndpoints(testConfig)
	require.NoError(t, err)

	assertFipsProxyExpectedConfig(t, expectedHTTPURL, expectedURL, true, testConfig)
	assert.Equal(t, true, testConfig.GetBool("logs_config.use_http"))
	assert.Equal(t, true, testConfig.GetBool("logs_config.logs_no_ssl"))
	assert.Equal(t, true, testConfig.GetBool("database_monitoring.metrics.logs_no_ssl"))
	assert.Equal(t, true, testConfig.GetBool("runtime_security_config.endpoints.logs_no_ssl"))
	assert.Equal(t, true, testConfig.GetBool("compliance_config.endpoints.logs_no_ssl"))
	assert.Nil(t, testConfig.GetProxies())

	datadogYamlFips = datadogYaml + `
fips:
  enabled: true
  local_address: localhost
  port_range_start: 5000
  https: true
  tls_verify: false
`

	expectedHTTPURL = "https://" + expectedURL
	testConfig = confFromYAML(t, datadogYamlFips)
	testConfig.SetTestOnlyDynamicSchema(false)
	testConfig.Set("skip_ssl_validation", false, pkgconfigmodel.SourceAgentRuntime) // should be overridden by fips.tls_verify
	LoadProxyFromEnv(testConfig)
	err = setupFipsEndpoints(testConfig)
	require.NoError(t, err)

	assertFipsProxyExpectedConfig(t, expectedHTTPURL, expectedURL, true, testConfig)
	assert.Equal(t, true, testConfig.GetBool("logs_config.use_http"))
	assert.Equal(t, false, testConfig.GetBool("logs_config.logs_no_ssl"))
	assert.Equal(t, false, testConfig.GetBool("runtime_security_config.endpoints.logs_no_ssl"))
	assert.Equal(t, true, testConfig.GetBool("skip_ssl_validation"))
	assert.Nil(t, testConfig.GetProxies())

	testConfig.Set("skip_ssl_validation", true, pkgconfigmodel.SourceAgentRuntime) // should be overridden by fips.tls_verify
	testConfig.Set("fips.tls_verify", true, pkgconfigmodel.SourceAgentRuntime)
	LoadProxyFromEnv(testConfig)
	err = setupFipsEndpoints(testConfig)
	require.NoError(t, err)

	assert.Equal(t, false, testConfig.GetBool("skip_ssl_validation"))
	assert.Nil(t, testConfig.GetProxies())
}

func assertFipsProxyExpectedConfig(t *testing.T, expectedBaseHTTPURL, expectedBaseURL string, rng bool, c pkgconfigmodel.Config) {
	if rng {
		assert.Equal(t, expectedBaseHTTPURL+"01", c.GetString("dd_url"))
		assert.Equal(t, expectedBaseHTTPURL+"02", c.GetString("apm_config.apm_dd_url"))
		assert.Equal(t, expectedBaseHTTPURL+"03"+"/api/v2/profile", c.GetString("apm_config.profiling_dd_url"))
		assert.Equal(t, expectedBaseHTTPURL+"10", c.GetString("apm_config.telemetry.dd_url"))
		assert.Equal(t, expectedBaseHTTPURL+"04", c.GetString("process_config.process_dd_url"))
		assert.Equal(t, expectedBaseURL+"05", c.GetString("logs_config.logs_dd_url"))
		assert.Equal(t, expectedBaseURL+"06", c.GetString("database_monitoring.metrics.logs_dd_url"))
		assert.Equal(t, expectedBaseURL+"06", c.GetString("database_monitoring.activity.logs_dd_url"))
		assert.Equal(t, expectedBaseURL+"07", c.GetString("database_monitoring.samples.logs_dd_url"))
		assert.Equal(t, expectedBaseURL+"08", c.GetString("network_devices.metadata.logs_dd_url"))
		assert.Equal(t, expectedBaseURL+"09", c.GetString("network_devices.snmp_traps.forwarder.logs_dd_url"))
		assert.Equal(t, expectedBaseHTTPURL+"12", c.GetString("orchestrator_explorer.orchestrator_dd_url"))
		assert.Equal(t, expectedBaseURL+"13", c.GetString("runtime_security_config.endpoints.logs_dd_url"))
		assert.Equal(t, expectedBaseURL+"14", c.GetString("compliance_config.endpoints.logs_dd_url"))
		assert.Equal(t, expectedBaseURL+"15", c.GetString("network_devices.netflow.forwarder.logs_dd_url"))

	} else {
		assert.Equal(t, expectedBaseHTTPURL, c.GetString("dd_url"))
		assert.Equal(t, expectedBaseHTTPURL, c.GetString("apm_config.apm_dd_url"))
		assert.Equal(t, expectedBaseHTTPURL, c.GetString("apm_config.profiling_dd_url")) // Omitting "/api/v2/profile" as the config is not overwritten
		assert.Equal(t, expectedBaseHTTPURL, c.GetString("apm_config.telemetry.dd_url"))
		assert.Equal(t, expectedBaseHTTPURL, c.GetString("process_config.process_dd_url"))
		assert.Equal(t, expectedBaseURL, c.GetString("logs_config.logs_dd_url"))
		assert.Equal(t, expectedBaseURL, c.GetString("database_monitoring.metrics.logs_dd_url"))
		assert.Equal(t, expectedBaseURL, c.GetString("database_monitoring.activity.logs_dd_url"))
		assert.Equal(t, expectedBaseURL, c.GetString("database_monitoring.samples.logs_dd_url"))
		assert.Equal(t, expectedBaseURL, c.GetString("network_devices.metadata.logs_dd_url"))
		assert.Equal(t, expectedBaseURL, c.GetString("network_devices.snmp_traps.forwarder.logs_dd_url"))
		assert.Equal(t, expectedBaseHTTPURL, c.GetString("orchestrator_explorer.orchestrator_dd_url"))
		assert.Equal(t, expectedBaseURL, c.GetString("runtime_security_config.endpoints.logs_dd_url"))
		assert.Equal(t, expectedBaseURL, c.GetString("compliance_config.endpoints.logs_dd_url"))
		assert.Equal(t, expectedBaseURL, c.GetString("network_devices.netflow.forwarder.logs_dd_url"))
	}
}

func TestSetupFipsEndpointsNonLocalAddress(t *testing.T) {
	datadogYaml := `
fips:
  enabled: true
  local_address: 1.2.3.4
  port_range_start: 5000
`

	testConfig := confFromYAML(t, datadogYaml)
	testConfig.SetTestOnlyDynamicSchema(false)
	err := setupFipsEndpoints(testConfig)
	require.Error(t, err)
}

func TestEnablePeerServiceStatsAggregationYAML(t *testing.T) {
	datadogYaml := `
apm_config:
  peer_service_aggregation: true
`
	testConfig := confFromYAML(t, datadogYaml)
	testConfig.SetTestOnlyDynamicSchema(false)
	err := setupFipsEndpoints(testConfig)
	require.NoError(t, err)
	require.True(t, testConfig.GetBool("apm_config.peer_service_aggregation"))

	datadogYaml = `
apm_config:
  peer_service_aggregation: false
`
	testConfig = confFromYAML(t, datadogYaml)
	testConfig.SetTestOnlyDynamicSchema(false)
	err = setupFipsEndpoints(testConfig)
	require.NoError(t, err)
	require.False(t, testConfig.GetBool("apm_config.peer_service_aggregation"))
}

func TestEnablePeerTagsAggregationYAML(t *testing.T) {
	datadogYaml := `
apm_config:
  peer_tags_aggregation: true
`
	testConfig := confFromYAML(t, datadogYaml)
	testConfig.SetTestOnlyDynamicSchema(false)
	err := setupFipsEndpoints(testConfig)
	require.NoError(t, err)
	require.True(t, testConfig.GetBool("apm_config.peer_tags_aggregation"))

	datadogYaml = `
apm_config:
  peer_tags_aggregation: false
`
	testConfig = confFromYAML(t, datadogYaml)
	testConfig.SetTestOnlyDynamicSchema(false)
	err = setupFipsEndpoints(testConfig)
	require.NoError(t, err)
	require.False(t, testConfig.GetBool("apm_config.peer_tags_aggregation"))
}

func TestEnablePeerServiceStatsAggregationEnv(t *testing.T) {
	t.Setenv("DD_APM_PEER_SERVICE_AGGREGATION", "true")
	testConfig := newTestConf(t)
	require.True(t, testConfig.GetBool("apm_config.peer_service_aggregation"))
	t.Setenv("DD_APM_PEER_SERVICE_AGGREGATION", "false")
	testConfig = newTestConf(t)
	require.False(t, testConfig.GetBool("apm_config.peer_service_aggregation"))
}

func TestEnablePeerTagsAggregationEnv(t *testing.T) {
	testConfig := newTestConf(t)
	require.True(t, testConfig.GetBool("apm_config.peer_tags_aggregation"))

	t.Setenv("DD_APM_PEER_TAGS_AGGREGATION", "true")
	testConfig = newTestConf(t)
	require.True(t, testConfig.GetBool("apm_config.peer_tags_aggregation"))

	t.Setenv("DD_APM_PEER_TAGS_AGGREGATION", "false")
	testConfig = newTestConf(t)
	require.False(t, testConfig.GetBool("apm_config.peer_tags_aggregation"))
}

func TestEnableStatsComputationBySpanKindYAML(t *testing.T) {
	datadogYaml := ""
	testConfig := confFromYAML(t, datadogYaml)
	testConfig.SetTestOnlyDynamicSchema(false)
	err := setupFipsEndpoints(testConfig)
	require.NoError(t, err)
	require.True(t, testConfig.GetBool("apm_config.compute_stats_by_span_kind"))

	datadogYaml = `
apm_config:
  compute_stats_by_span_kind: false
`
	testConfig = confFromYAML(t, datadogYaml)
	testConfig.SetTestOnlyDynamicSchema(false)
	err = setupFipsEndpoints(testConfig)
	require.NoError(t, err)
	require.False(t, testConfig.GetBool("apm_config.compute_stats_by_span_kind"))

	datadogYaml = `
apm_config:
  compute_stats_by_span_kind: true
`
	testConfig = confFromYAML(t, datadogYaml)
	testConfig.SetTestOnlyDynamicSchema(false)
	err = setupFipsEndpoints(testConfig)
	require.NoError(t, err)
	require.True(t, testConfig.GetBool("apm_config.compute_stats_by_span_kind"))
}

func TestComputeStatsBySpanKindEnv(t *testing.T) {
	testConfig := newTestConf(t)
	require.True(t, testConfig.GetBool("apm_config.compute_stats_by_span_kind"))

	t.Setenv("DD_APM_COMPUTE_STATS_BY_SPAN_KIND", "false")
	testConfig = newTestConf(t)
	require.False(t, testConfig.GetBool("apm_config.compute_stats_by_span_kind"))

	t.Setenv("DD_APM_COMPUTE_STATS_BY_SPAN_KIND", "true")
	testConfig = newTestConf(t)
	require.True(t, testConfig.GetBool("apm_config.compute_stats_by_span_kind"))
}

func TestLanguageDetectionSettings(t *testing.T) {
	testConfig := newTestConf(t)
	require.False(t, testConfig.GetBool("language_detection.enabled"))

	t.Setenv("DD_LANGUAGE_DETECTION_ENABLED", "true")
	testConfig = newTestConf(t)
	require.True(t, testConfig.GetBool("language_detection.enabled"))
}

func TestPeerTagsYAML(t *testing.T) {
	testConfig := newTestConf(t)
	require.Empty(t, testConfig.GetStringSlice("apm_config.peer_tags"))

	datadogYaml := `
apm_config:
  peer_tags: ["aws.s3.bucket", "db.instance", "db.system"]
`
	testConfig = confFromYAML(t, datadogYaml)
	require.Equal(t, []string{"aws.s3.bucket", "db.instance", "db.system"}, testConfig.GetStringSlice("apm_config.peer_tags"))
}

func TestPeerTagsEnv(t *testing.T) {
	testConfig := newTestConf(t)
	require.Empty(t, testConfig.GetStringSlice("apm_config.peer_tags"))

	t.Setenv("DD_APM_PEER_TAGS", `["aws.s3.bucket","db.instance","db.system"]`)
	testConfig = newTestConf(t)
	require.Equal(t, []string{"aws.s3.bucket", "db.instance", "db.system"}, testConfig.GetStringSlice("apm_config.peer_tags"))
}

func TestAdditionalProfileTagsEnv(t *testing.T) {
	testConfig := newTestConf(t)
	require.Empty(t, testConfig.GetStringMapString("apm_config.additional_profile_tags"))

	t.Setenv("DD_APM_ADDITIONAL_PROFILE_TAGS", `{"_dd.origin":"appservice","env":"staging"}`)
	testConfig = newTestConf(t)
	require.Equal(t, map[string]string{
		"_dd.origin": "appservice",
		"env":        "staging",
	}, testConfig.GetStringMapString("apm_config.additional_profile_tags"))
}

func TestLogDefaults(t *testing.T) {
	// New config
	c := newEmptyMockConf(t)

	require.Equal(t, 0, c.GetInt("log_file_max_rolls"))
	require.Equal(t, "", c.GetString("log_file_max_size"))
	require.Equal(t, "", c.GetString("log_file"))
	require.Equal(t, "", c.GetString("log_level"))
	require.False(t, c.GetBool("log_to_console"))
	require.False(t, c.GetBool("log_format_json"))

	// Test Config (same as Datadog)
	testConfig := newTestConf(t)
	require.Equal(t, 1, testConfig.GetInt("log_file_max_rolls"))
	require.Equal(t, "10Mb", testConfig.GetString("log_file_max_size"))
	require.Equal(t, defaultpaths.GetDefaultLogFile(), testConfig.GetString("log_file"))
	require.Equal(t, "info", testConfig.GetString("log_level"))
	require.True(t, testConfig.GetBool("log_to_console"))
	require.False(t, testConfig.GetBool("log_format_json"))

	// SystemProbe config

	SystemProbe := newEmptyMockConf(t)
	InitSystemProbeConfig(SystemProbe)

	require.Equal(t, 1, SystemProbe.GetInt("log_file_max_rolls"))
	require.Equal(t, "10Mb", SystemProbe.GetString("log_file_max_size"))
	require.Equal(t, defaultpaths.GetDefaultSystemProbeLogFile(), SystemProbe.GetString("log_file"))
	require.Equal(t, "info", SystemProbe.GetString("log_level"))
	require.True(t, SystemProbe.GetBool("log_to_console"))
	require.False(t, SystemProbe.GetBool("log_format_json"))
}

func TestClusterCheckDefaults(t *testing.T) {
	conf := newTestConf(t)
	require.True(t, conf.GetBool("cluster_checks.advanced_dispatching_enabled"))
}

var testExampleConf = []byte(`
secret_backend_command: some command
additional_endpoints:
  https://url1.com:
    - first
    - second
  https://url2.eu:
    - third
process_config:
  additional_endpoints:
    https://url1.com:
      - fourth
      - fifth
    https://url2.eu:
      - sixth
`)

func TestConfigAssignAtPath(t *testing.T) {

	config := newTestConf(t)
	config.SetInTest("use_proxy_for_cloud_metadata", true)

	configPath := filepath.Join(t.TempDir(), "datadog.yaml")
	os.WriteFile(configPath, testExampleConf, 0o600)
	config.SetConfigFile(configPath)

	err := loadCustom(config, noopSchemaValidator{}, config, false)
	assert.NoError(t, err)

	err = configAssignAtPath(config, []string{"secret_backend_command"}, "different")
	assert.NoError(t, err)

	err = configAssignAtPath(config, []string{"additional_endpoints", "https://url1.com", "1"}, "changed")
	assert.NoError(t, err)

	err = configAssignAtPath(config, []string{"process_config", "additional_endpoints", "https://url2.eu", "0"}, "modified")
	assert.NoError(t, err)

	expectedYaml := `additional_endpoints:
    https://url1.com:
        - first
        - changed
    https://url2.eu:
        - third
process_config:
    additional_endpoints:
        https://url1.com:
            - fourth
            - fifth
        https://url2.eu:
            - modified
secret_backend_command: different
use_proxy_for_cloud_metadata: true
`
	yamlConf, err := yaml.Marshal(config.AllSettingsWithoutDefault())
	assert.NoError(t, err)
	yamlText := string(yamlConf)
	assert.Equal(t, expectedYaml, yamlText)

	err = configAssignAtPath(config, []string{"0"}, "invalid")
	assert.Error(t, err)
	assert.Equal(t, err.Error(), "unknown config setting '[0]'")

	err = configAssignAtPath(config, []string{"additional_endpoints", "https://url1.com", "5"}, "invalid")
	assert.Error(t, err)
	assert.Equal(t, err.Error(), "index out of range 5 >= 2")
}

func TestConfigAssignAtPathWorksWithGet(t *testing.T) {
	config := newTestConf(t)
	configPath := filepath.Join(t.TempDir(), "datadog.yaml")
	os.WriteFile(configPath, testExampleConf, 0o600)
	config.SetConfigFile(configPath)

	err := loadCustom(config, noopSchemaValidator{}, config, false)
	assert.NoError(t, err)

	err = configAssignAtPath(config, []string{"secret_backend_command"}, "different")
	assert.NoError(t, err)

	err = configAssignAtPath(config, []string{"additional_endpoints", "https://url1.com", "1"}, "changed")
	assert.NoError(t, err)

	err = configAssignAtPath(config, []string{"process_config", "additional_endpoints", "https://url2.eu", "0"}, "modified")
	assert.NoError(t, err)

	require.Equal(t, "different", config.Get("secret_backend_command"))

	assert.Equal(t,
		map[string][]string{
			"https://url1.com": {"first", "changed"},
			"https://url2.eu":  {"third"},
		},
		config.Get("additional_endpoints"))
	assert.Equal(t,
		map[string][]string{
			"https://url1.com": {"fourth", "fifth"},
			"https://url2.eu":  {"modified"},
		},
		config.Get("process_config.additional_endpoints"))
}

var testSimpleConf = []byte(`secret_backend_command: some command
secret_backend_arguments:
- ENC[pass1]
`)

func TestConfigAssignAtPathSimple(t *testing.T) {

	config := newTestConf(t)
	config.SetInTest("use_proxy_for_cloud_metadata", true)
	configPath := filepath.Join(t.TempDir(), "datadog.yaml")
	os.WriteFile(configPath, testSimpleConf, 0o600)
	config.SetConfigFile(configPath)

	err := loadCustom(config, noopSchemaValidator{}, config, false)
	assert.NoError(t, err)

	err = configAssignAtPath(config, []string{"secret_backend_arguments", "0"}, "password1")
	assert.NoError(t, err)

	expectedYaml := `secret_backend_arguments:
    - password1
secret_backend_command: some command
use_proxy_for_cloud_metadata: true
`
	yamlConf, err := yaml.Marshal(config.AllSettingsWithoutDefault())
	assert.NoError(t, err)
	yamlText := string(yamlConf)
	assert.Equal(t, expectedYaml, yamlText)
}

func TestConfigMustMatchOrigin(t *testing.T) {

	testMinimalConf := []byte(`apm_config:
  apm_dd_url: ENC[some_url]
secret_backend_command: command
use_proxy_for_cloud_metadata: true
`)

	testMinimalDiffConf := []byte(`apm_config:
  apm_dd_url: ENC[diff_url]
secret_backend_command: command
use_proxy_for_cloud_metadata: true
`)

	expectedYaml := `apm_config:
  apm_dd_url: first_value
secret_backend_command: command
use_proxy_for_cloud_metadata: true
`
	expectedDiffYaml := `apm_config:
  apm_dd_url: second_value
secret_backend_command: command
use_proxy_for_cloud_metadata: true
`

	config := newTestConf(t)
	configPath := filepath.Join(t.TempDir(), "datadog.yaml")
	os.WriteFile(configPath, testMinimalConf, 0o600)
	config.SetConfigFile(configPath)

	resolver := secretsmock.New(t)
	resolver.SetSecrets(map[string]string{
		"some_url": "first_value",
		"diff_url": "second_value",
	})

	err := loadCustom(config, noopSchemaValidator{}, config, false)
	assert.NoError(t, err)

	err = resolveSecrets(config, resolver, "unit_test")
	require.NoError(t, err)

	yamlConf, err := yaml.Marshal(config.AllSettingsWithoutDefault())
	assert.NoError(t, err)
	assert.YAMLEq(t, expectedYaml, string(yamlConf))

	// use resolver to modify a 2nd config with a different origin
	diffYaml, err := resolver.Resolve(testMinimalDiffConf, "diff_test", "", "", true)
	assert.NoError(t, err)
	assert.YAMLEq(t, expectedDiffYaml, string(diffYaml))

	// verify that the original config was not changed because origin is different
	yamlConf, err = yaml.Marshal(config.AllSettingsWithoutDefault())
	assert.NoError(t, err)
	assert.YAMLEq(t, expectedYaml, string(yamlConf))

	// use resolver again, but with the original origin now
	diffYaml, err = resolver.Resolve(testMinimalDiffConf, "unit_test", "", "", true)
	assert.NoError(t, err)
	assert.YAMLEq(t, expectedDiffYaml, string(diffYaml))

	// now the original config was modified because of the origin match
	yamlConf, err = yaml.Marshal(config.AllSettingsWithoutDefault())
	assert.NoError(t, err)
	assert.YAMLEq(t, expectedDiffYaml, string(yamlConf))
}

func TestConfigAssignAtPathForIntMapKeys(t *testing.T) {

	// Even if a map is using keys that looks like stringified ints, calling
	// configAssignAtPath will still work correctly
	testIntKeysConf := []byte(`
additional_endpoints:
  0: apple
  1: banana
  2: carrot
`)
	config := newTestConf(t)
	config.SetInTest("use_proxy_for_cloud_metadata", true)
	configPath := filepath.Join(t.TempDir(), "datadog.yaml")
	os.WriteFile(configPath, testIntKeysConf, 0o600)
	config.SetConfigFile(configPath)

	err := loadCustom(config, noopSchemaValidator{}, config, false)
	assert.NoError(t, err)

	err = configAssignAtPath(config, []string{"additional_endpoints", "2"}, "cherry")
	assert.NoError(t, err)

	assert.Equal(t,
		map[string][]string{"0": {"apple"}, "1": {"banana"}, "2": {"cherry"}},
		config.GetStringMapStringSlice("additional_endpoints"),
	)
}

func TestConfigAssignAtPathStringMap(t *testing.T) {
	testStringMapConf := []byte(`
kubernetes_node_labels_as_tags:
  label.one: ENC[tag1]
  label.two: ENC[tag2]
`)
	config := newTestConf(t)
	configPath := filepath.Join(t.TempDir(), "datadog.yaml")
	os.WriteFile(configPath, testStringMapConf, 0o600)
	config.SetConfigFile(configPath)

	err := loadCustom(config, noopSchemaValidator{}, config, false)
	assert.NoError(t, err)

	err = configAssignAtPath(config, []string{"kubernetes_node_labels_as_tags", "label.one"}, "first")
	assert.NoError(t, err)
	err = configAssignAtPath(config, []string{"kubernetes_node_labels_as_tags", "label.two"}, "second")
	assert.NoError(t, err)

	assert.Equal(t,
		map[string]string{"label.one": "first", "label.two": "second"},
		config.GetStringMapString("kubernetes_node_labels_as_tags"),
	)
}

func TestServerlessConfigInit(t *testing.T) {
	conf := newEmptyMockConf(t)
	generatedsettings.InitCommonBase(conf)

	// ensure some core configs are declared
	assert.True(t, conf.IsKnown("api_key"))
	assert.True(t, conf.IsKnown("use_dogstatsd"))
	assert.True(t, conf.IsKnown("forwarder_timeout"))

	// ensure some non-serverless configs are not declared
	assert.False(t, conf.IsKnown("sbom.enabled"))

	// serverless-init collects metadata only when the serverless-only
	// serverless.metadata_enabled key is true.
	assert.True(t, conf.IsKnown("inventories_enabled"))
	assert.True(t, conf.IsKnown("inventories_first_run_delay"))
	assert.True(t, conf.IsKnown("serverless.metadata_enabled"))
	assert.True(t, conf.IsKnown("serverless.metadata_wrapped_command_enabled"))
	assert.True(t, conf.IsKnown("serverless.metadata_runtime"))

	// comp/trace/config reads these unconditionally; serverless builds only run
	// initCommonConfigComponents, so the defaults must be reachable from here.
	assert.True(t, conf.GetBool("evp_proxy_config.enabled"))
	assert.Equal(t, int64(10*1024*1024), conf.GetInt64("evp_proxy_config.max_payload_size"))
	assert.True(t, conf.GetBool("ol_proxy_config.enabled"))
	assert.Equal(t, 2, conf.GetInt("ol_proxy_config.api_version"))
}

func TestServerlessMetadataEnabled(t *testing.T) {
	for _, setting := range []struct {
		key            string
		envVar         string
		defaultEnabled bool
	}{
		{"serverless.metadata_enabled", "DD_SERVERLESS_INIT_METADATA_ENABLED", true},
		{"serverless.aas_extension_metadata_enabled", "DD_SERVERLESS_AAS_EXTENSION_METADATA_ENABLED", true},
		{"serverless.metadata_wrapped_command_enabled", "DD_SERVERLESS_INIT_METADATA_WRAPPED_COMMAND_ENABLED", false},
	} {
		t.Run(setting.key, func(t *testing.T) {
			for _, tt := range []struct {
				name string
				env  string
				want bool
			}{
				{name: "unset", want: setting.defaultEnabled},
				{name: "disabled", env: "false"},
				{name: "enabled", env: "true", want: true},
			} {
				t.Run(tt.name, func(t *testing.T) {
					t.Setenv(setting.envVar, tt.env)
					if tt.env == "" {
						require.NoError(t, os.Unsetenv(setting.envVar))
					}
					conf := newEmptyMockConf(t)
					generatedsettings.InitCommonBase(conf)

					assert.True(t, conf.IsKnown(setting.key))
					assert.Equal(t, tt.want, conf.GetBool(setting.key))
				})
			}
		})
	}
}

func TestDisableCoreAgent(t *testing.T) {
	pkgconfigmodel.CleanOverride(t)
	conf := newEmptyMockConf(t)
	pkgconfigmodel.AddOverrideFunc(toggleDefaultPayloads)

	InitConfig(conf)
	assert.True(t, conf.GetBool("core_agent.enabled"))
	pkgconfigmodel.ApplyOverrideFuncs(conf)
	// ensure events default payloads are enabled
	assert.True(t, conf.GetBool("enable_payloads.events"))
	assert.True(t, conf.GetBool("enable_payloads.series"))
	assert.True(t, conf.GetBool("enable_payloads.service_checks"))
	assert.True(t, conf.GetBool("enable_payloads.sketches"))

	conf.BindEnvAndSetDefault("core_agent.enabled", false)
	pkgconfigmodel.ApplyOverrideFuncs(conf)
	// ensure events default payloads are disabled
	assert.False(t, conf.GetBool("enable_payloads.events"))
	assert.False(t, conf.GetBool("enable_payloads.series"))
	assert.False(t, conf.GetBool("enable_payloads.service_checks"))
	assert.False(t, conf.GetBool("enable_payloads.sketches"))
}

func TestAPMObfuscationDefaultValue(t *testing.T) {
	pkgconfigmodel.CleanOverride(t)
	conf := newEmptyMockConf(t)

	InitConfig(conf)
	assert.True(t, conf.GetBool("apm_config.obfuscation.elasticsearch.enabled"))
	assert.Len(t, conf.GetStringSlice("apm_config.obfuscation.elasticsearch.keep_values"), 0)
	assert.Len(t, conf.GetStringSlice("apm_config.obfuscation.elasticsearch.obfuscate_sql_values"), 0)
	assert.True(t, conf.GetBool("apm_config.obfuscation.opensearch.enabled"))
	assert.Len(t, conf.GetStringSlice("apm_config.obfuscation.opensearch.keep_values"), 0)
	assert.Len(t, conf.GetStringSlice("apm_config.obfuscation.opensearch.obfuscate_sql_values"), 0)
	assert.True(t, conf.GetBool("apm_config.obfuscation.mongodb.enabled"))
	assert.Len(t, conf.GetStringSlice("apm_config.obfuscation.mongodb.keep_values"), 0)
	assert.Len(t, conf.GetStringSlice("apm_config.obfuscation.mongodb.obfuscate_sql_values"), 0)
	assert.False(t, conf.GetBool("apm_config.obfuscation.sql_exec_plan.enabled"))
	assert.Len(t, conf.GetStringSlice("apm_config.obfuscation.sql_exec_plan.keep_values"), 0)
	assert.Len(t, conf.GetStringSlice("apm_config.obfuscation.sql_exec_plan.obfuscate_sql_values"), 0)
	assert.False(t, conf.GetBool("apm_config.obfuscation.sql_exec_plan_normalize.enabled"))
	assert.Len(t, conf.GetStringSlice("apm_config.obfuscation.sql_exec_plan_normalize.keep_values"), 0)
	assert.Len(t, conf.GetStringSlice("apm_config.obfuscation.sql_exec_plan_normalize.obfuscate_sql_values"), 0)
	assert.False(t, conf.GetBool("apm_config.obfuscation.http.remove_query_string"))
	assert.False(t, conf.GetBool("apm_config.obfuscation.http.remove_paths_with_digits"))
	assert.True(t, conf.GetBool("apm_config.obfuscation.redis.enabled"))
	assert.False(t, conf.GetBool("apm_config.obfuscation.redis.remove_all_args"))
	assert.True(t, conf.GetBool("apm_config.obfuscation.memcached.enabled"))
	assert.False(t, conf.GetBool("apm_config.obfuscation.memcached.keep_command"))
	assert.True(t, conf.GetBool("apm_config.obfuscation.credit_cards.enabled"))
	assert.False(t, conf.GetBool("apm_config.obfuscation.credit_cards.luhn"))
	assert.Len(t, conf.GetStringSlice("apm_config.obfuscation.credit_cards.keep_values"), 0)
	assert.True(t, conf.GetBool("apm_config.obfuscation.cache.enabled"))
	assert.Equal(t, int64(5000000), conf.GetInt64("apm_config.obfuscation.cache.max_size"))
}

func TestAgentConfigInit(t *testing.T) {
	conf := newTestConf(t)

	assert.True(t, conf.IsKnown("api_key"))
	assert.True(t, conf.IsKnown("use_dogstatsd"))
	assert.True(t, conf.IsKnown("forwarder_timeout"))
	assert.True(t, conf.IsKnown("sbom.enabled"))
	assert.True(t, conf.IsKnown("inventories_enabled"))
}

func TestENVAdditionalKeysToScrubber(t *testing.T) {
	// Test that the scrubber is correctly configured with the expected keys
	cfg := newEmptyMockConf(t)

	data := `
scrubber:
  additional_keys:
  - yet_another_key
flare_stripped_keys:
- some_other_key`

	path := t.TempDir()
	configPath := filepath.Join(path, "empty_conf.yaml")
	err := os.WriteFile(configPath, []byte(data), 0o600)
	require.NoError(t, err)
	cfg.SetConfigFile(configPath)

	err = LoadDatadog(cfg, secretsmock.New(t), delegatedauthmock.New(t), noopSchemaValidator{}, false)
	require.NoError(t, err)

	stringToScrub := `api_key: 'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa'
some_other_key: 'bbbb'
app_key: 'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaacccc'
yet_another_key: 'dddd'`

	scrubbed, err := scrubber.ScrubYamlString(stringToScrub)
	assert.Nil(t, err)
	expected := `api_key: '****************************aaaa'
some_other_key: "********"
app_key: '************************************cccc'
yet_another_key: "********"`
	assert.YAMLEq(t, expected, scrubbed)
}

func TestLoadProxyFromEnv(t *testing.T) {
	cfg := nodetreemodel.NewNodeTreeConfig("test", pkgconfigmodel.CoreSchema)
	cfg.SetEnvPrefix("TEST")
	cfg.SetDefault("proxy.http", "")
	cfg.SetDefault("proxy.https", "")
	cfg.SetDefault("proxy.no_proxy", []string{})
	t.Setenv("DD_PROXY_HTTP", "http://www.example.com/")
	cfg.BuildSchema()

	LoadProxyFromEnv(cfg)
	assert.Equal(t, "http://www.example.com/", cfg.Get("proxy.http"))
	assert.Equal(t, pkgconfigmodel.SourceConfigPostInit, cfg.GetSource("proxy.http"))
}

// adpInstalled stands in for dataPlaneBinaryInstalled where a test is not about the
// binary being missing.
func adpInstalled() bool { return true }

func TestSanitizeDataPlaneConfig(t *testing.T) {
	tests := []struct {
		name                  string
		goos                  string
		forceEnable           string // value of DD_DATA_PLANE_FORCE_ENABLE
		processManagerEnabled *bool
		initialValue          bool
		wantValue             bool
		wantSource            pkgconfigmodel.Source
		priorRuntimeLock      bool // simulate LoadDatadog lock before fleet merge
	}{
		{
			name:         "linux preserves true",
			goos:         "linux",
			initialValue: true,
			wantValue:    true,
			wantSource:   pkgconfigmodel.SourceFile,
		},
		{
			name:         "windows preserves true",
			goos:         "windows",
			initialValue: true,
			wantValue:    true,
			wantSource:   pkgconfigmodel.SourceFile,
		},
		{
			name:         "darwin preserves true",
			goos:         "darwin",
			initialValue: true,
			wantValue:    true,
			wantSource:   pkgconfigmodel.SourceFile,
		},
		{
			name:         "aix preserves true",
			goos:         "aix",
			initialValue: true,
			wantValue:    true,
			wantSource:   pkgconfigmodel.SourceFile,
		},
		{
			name:                  "windows procmgr disabled resets true to false",
			goos:                  "windows",
			processManagerEnabled: boolPtr(false),
			initialValue:          true,
			wantValue:             false,
			wantSource:            pkgconfigmodel.SourceAgentRuntime,
		},
		{
			name:                  "windows procmgr disabled locks false via SourceAgentRuntime",
			goos:                  "windows",
			processManagerEnabled: boolPtr(false),
			initialValue:          false,
			wantValue:             false,
			wantSource:            pkgconfigmodel.SourceAgentRuntime,
		},
		{
			name:                  "windows procmgr disabled bypass: force-enable=true preserves true",
			goos:                  "windows",
			processManagerEnabled: boolPtr(false),
			forceEnable:           "true",
			initialValue:          true,
			wantValue:             true,
			wantSource:            pkgconfigmodel.SourceFile,
		},
		{
			name:         "windows preserves false",
			goos:         "windows",
			initialValue: false,
			wantValue:    false,
			wantSource:   pkgconfigmodel.SourceFile,
		},
		{
			name:                  "windows clears runtime lock when procmgr enabled after fleet merge",
			goos:                  "windows",
			processManagerEnabled: boolPtr(true),
			initialValue:          true,
			wantValue:             true,
			wantSource:            pkgconfigmodel.SourceFleetPolicies,
			priorRuntimeLock:      true,
		},
		{
			name:         "darwin preserves false",
			goos:         "darwin",
			initialValue: false,
			wantValue:    false,
			wantSource:   pkgconfigmodel.SourceFile,
		},
		{
			name:         "darwin bypass: force-enable=true preserves true",
			goos:         "darwin",
			forceEnable:  "true",
			initialValue: true,
			wantValue:    true,
			wantSource:   pkgconfigmodel.SourceFile,
		},
		{
			name:         "windows bypass: force-enable=true preserves true",
			goos:         "windows",
			forceEnable:  "true",
			initialValue: true,
			wantValue:    true,
			wantSource:   pkgconfigmodel.SourceFile,
		},
		{
			// Garbage value in the env var has no effect on Darwin because Darwin is supported.
			name:         "darwin force-enable=yes has no effect",
			goos:         "darwin",
			forceEnable:  "yes",
			initialValue: true,
			wantValue:    true,
			wantSource:   pkgconfigmodel.SourceFile,
		},
		{
			// When bypass is active and value is already false, gate is still skipped —
			// SourceAgentRuntime override is not applied.
			name:         "darwin bypass: force-enable=true preserves false",
			goos:         "darwin",
			forceEnable:  "true",
			initialValue: false,
			wantValue:    false,
			wantSource:   pkgconfigmodel.SourceFile,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := newTestConfWithoutOverrides(t)
			if tt.priorRuntimeLock {
				cfg.Set("process_manager.enabled", false, pkgconfigmodel.SourceFile)
				cfg.Set("data_plane.enabled", tt.initialValue, pkgconfigmodel.SourceFleetPolicies)
				sanitizeDataPlaneConfig(cfg, tt.goos, func(string) string { return "" }, adpInstalled)
			}
			cfg.Set("data_plane.enabled", tt.initialValue, pkgconfigmodel.SourceFile)
			if tt.priorRuntimeLock {
				cfg.Set("data_plane.enabled", tt.initialValue, pkgconfigmodel.SourceFleetPolicies)
			}
			if tt.processManagerEnabled != nil {
				cfg.Set("process_manager.enabled", *tt.processManagerEnabled, pkgconfigmodel.SourceFile)
				if tt.priorRuntimeLock {
					cfg.Set("process_manager.enabled", *tt.processManagerEnabled, pkgconfigmodel.SourceFleetPolicies)
				}
			}

			envLookup := func(key string) string {
				if key == "DD_DATA_PLANE_FORCE_ENABLE" {
					return tt.forceEnable
				}
				return ""
			}
			sanitizeDataPlaneConfig(cfg, tt.goos, envLookup, adpInstalled)

			assert.Equal(t, tt.wantValue, cfg.GetBool("data_plane.enabled"))
			assert.Equal(t, tt.wantSource, cfg.GetSource("data_plane.enabled"))
		})
	}
}

// ADP subscribes to the core Agent's config stream through the remote agent registry, so with the
// registry disabled ADP can't start and a default-on data_plane.enabled would leave nothing serving
// DogStatsD.
func TestSanitizeDataPlaneConfigRegistryDisabled(t *testing.T) {
	noEnv := func(string) string { return "" }
	installed := func() bool { return true }

	t.Run("default turns off", func(t *testing.T) {
		cfg := newTestConfWithoutOverrides(t)
		cfg.Set("remote_agent.registry.enabled", false, pkgconfigmodel.SourceFile)
		sanitizeDataPlaneConfig(cfg, "linux", noEnv, installed)
		assert.False(t, cfg.GetBool("data_plane.enabled"))
		assert.Equal(t, pkgconfigmodel.SourceDefault, cfg.GetSource("data_plane.enabled"))
	})

	t.Run("explicit true is kept", func(t *testing.T) {
		cfg := newTestConfWithoutOverrides(t)
		cfg.Set("remote_agent.registry.enabled", false, pkgconfigmodel.SourceFile)
		cfg.Set("data_plane.enabled", true, pkgconfigmodel.SourceFile)
		sanitizeDataPlaneConfig(cfg, "linux", noEnv, installed)
		assert.True(t, cfg.GetBool("data_plane.enabled"))
	})
}

// TestSanitizeDataPlaneConfigNotRunnable covers installs that do not ship the ADP binary (IoT,
// Heroku, standalone DogStatsD). A default-on data_plane.enabled there would hand DogStatsD to an
// ADP that never starts.
func TestSanitizeDataPlaneConfigNotRunnable(t *testing.T) {
	tests := []struct {
		name       string
		goos       string
		installed  bool
		explicit   *bool // value set from file, nil leaves the default
		wantValue  bool
		wantSource pkgconfigmodel.Source
	}{
		{
			name:       "linux default stays on when ADP is installed",
			goos:       "linux",
			installed:  true,
			wantValue:  true,
			wantSource: pkgconfigmodel.SourceDefault,
		},
		{
			name:       "linux default turns off when ADP is not installed",
			goos:       "linux",
			installed:  false,
			wantValue:  false,
			wantSource: pkgconfigmodel.SourceDefault,
		},
		{
			name:       "darwin default turns off when ADP is not installed",
			goos:       "darwin",
			installed:  false,
			wantValue:  false,
			wantSource: pkgconfigmodel.SourceDefault,
		},
		{
			name:       "aix default turns off when ADP is not installed",
			goos:       "aix",
			installed:  false,
			wantValue:  false,
			wantSource: pkgconfigmodel.SourceDefault,
		},
		{
			name:       "windows default turns off when ADP is not installed",
			goos:       "windows",
			installed:  false,
			wantValue:  false,
			wantSource: pkgconfigmodel.SourceDefault,
		},
		{
			// ADP can run in its own container next to the core Agent, so an explicit
			// true is honoured even though the binary is not on this filesystem.
			name:       "explicit true is kept when ADP is not installed",
			goos:       "linux",
			installed:  false,
			explicit:   boolPtr(true),
			wantValue:  true,
			wantSource: pkgconfigmodel.SourceFile,
		},
		{
			name:       "explicit false is kept when ADP is installed",
			goos:       "linux",
			installed:  true,
			explicit:   boolPtr(false),
			wantValue:  false,
			wantSource: pkgconfigmodel.SourceFile,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := newTestConfWithoutOverrides(t)
			if tt.explicit != nil {
				cfg.Set("data_plane.enabled", *tt.explicit, pkgconfigmodel.SourceFile)
			}
			require.Equal(t, tt.explicit == nil, cfg.GetSource("data_plane.enabled") == pkgconfigmodel.SourceDefault)

			noEnv := func(string) string { return "" }
			sanitizeDataPlaneConfig(cfg, tt.goos, noEnv, func() bool { return tt.installed })

			assert.Equal(t, tt.wantValue, cfg.GetBool("data_plane.enabled"))
			assert.Equal(t, tt.wantSource, cfg.GetSource("data_plane.enabled"))
		})
	}
}

func TestDataPlaneExplicitlyEnabled(t *testing.T) {
	cfg := newTestConfWithoutOverrides(t)
	assert.False(t, dataPlaneExplicitlyEnabled(cfg), "the default must not count as explicit")

	cfg.Set("data_plane.enabled", true, pkgconfigmodel.SourceFile)
	assert.True(t, dataPlaneExplicitlyEnabled(cfg))

	cfg.Set("data_plane.enabled", false, pkgconfigmodel.SourceAgentRuntime)
	assert.False(t, dataPlaneExplicitlyEnabled(cfg))
}

func TestDataPlaneEnabledDefaultsOn(t *testing.T) {
	cfg := newTestConfWithoutOverrides(t)
	assert.True(t, cfg.GetBool("data_plane.enabled"))
	assert.Equal(t, pkgconfigmodel.SourceDefault, cfg.GetSource("data_plane.enabled"))
}

// In a container, ADP runs next to the core Agent only when the entrypoint starts it, which the
// entrypoint signals with DOCKER_DD_DATA_PLANE_SUPERVISED. ENTRYPOINT=agent or a custom
// `agent run` command runs only the core Agent, so the default must turn off there.
func TestSanitizeDataPlaneConfigInContainers(t *testing.T) {
	tests := []struct {
		name       string
		goos       string
		supervised bool
		installed  bool
		explicit   *bool // value set from file, nil leaves the default
		wantValue  bool
	}{
		{name: "linux default stays on when the entrypoint starts ADP", goos: "linux", supervised: true, installed: true, wantValue: true},
		{name: "linux default turns off when only the core Agent runs", goos: "linux", installed: true, wantValue: false},
		{name: "linux default turns off when the image does not ship ADP", goos: "linux", supervised: true, wantValue: false},
		// No Windows entrypoint sets the marker yet.
		{name: "windows default turns off without the marker", goos: "windows", installed: true, wantValue: false},
		// Helm and the Operator run ADP in its own container and set this explicitly.
		{name: "explicit true is kept without the marker", goos: "linux", explicit: boolPtr(true), wantValue: true},
		{name: "explicit false is kept with the marker", goos: "linux", supervised: true, installed: true, explicit: boolPtr(false), wantValue: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := newTestConfWithoutOverrides(t)
			cfg.Set("process_manager.enabled", true, pkgconfigmodel.SourceFile)
			if tt.explicit != nil {
				cfg.Set("data_plane.enabled", *tt.explicit, pkgconfigmodel.SourceFile)
			}
			env := map[string]string{"DOCKER_DD_AGENT": "true"}
			if tt.supervised {
				env["DOCKER_DD_DATA_PLANE_SUPERVISED"] = "true"
			}

			sanitizeDataPlaneConfig(cfg, tt.goos, func(k string) string { return env[k] }, func() bool { return tt.installed })

			assert.Equal(t, tt.wantValue, cfg.GetBool("data_plane.enabled"))
			wantSource := pkgconfigmodel.SourceDefault
			if tt.explicit != nil {
				wantSource = pkgconfigmodel.SourceFile
			}
			assert.Equal(t, wantSource, cfg.GetSource("data_plane.enabled"))
		})
	}
}

func TestIsRunnableFile(t *testing.T) {
	dir := t.TempDir()
	executable := filepath.Join(dir, "executable")
	require.NoError(t, os.WriteFile(executable, nil, 0o755))
	notExecutable := filepath.Join(dir, "not-executable")
	require.NoError(t, os.WriteFile(notExecutable, nil, 0o644))

	if runtime.GOOS != "windows" {
		// Windows file modes carry no exec bit, so these files only differ on other hosts.
		assert.True(t, isRunnableFile(executable, "linux"))
		assert.False(t, isRunnableFile(notExecutable, "linux"))
	}
	assert.True(t, isRunnableFile(notExecutable, "windows"), "windows has no exec bit")
	assert.False(t, isRunnableFile(dir, "linux"), "directory")
	assert.False(t, isRunnableFile(dir, "windows"), "directory")
	assert.False(t, isRunnableFile(filepath.Join(dir, "missing"), "linux"))
}

func TestApplyKubernetesContainerDefaults(t *testing.T) {
	keys := []string{"apm_config.apm_non_local_traffic", "jmx_use_container_support"}

	t.Run("non-kubernetes leaves defaults false", func(t *testing.T) {
		t.Setenv("KUBERNETES", "")
		t.Setenv("KUBERNETES_SERVICE_PORT", "")
		t.Setenv("DD_EKS_FARGATE", "")
		config := newTestConf(t)
		applyKubernetesContainerDefaults(config)
		for _, k := range keys {
			assert.False(t, config.GetBool(k), k)
		}
	})

	t.Run("kubernetes enables defaults", func(t *testing.T) {
		t.Setenv("KUBERNETES_SERVICE_PORT", "")
		t.Setenv("DD_EKS_FARGATE", "")
		t.Setenv("KUBERNETES", "yes")
		config := newTestConf(t)
		applyKubernetesContainerDefaults(config)
		for _, k := range keys {
			assert.True(t, config.GetBool(k), k)
			// Kept at SourceDefault so consumers relying on IsConfigured (e.g. the trace-agent
			// containerized fallback) keep their existing behavior.
			assert.False(t, config.IsConfigured(k), k)
		}
	})

	t.Run("eks fargate enables defaults without kubernetes service env", func(t *testing.T) {
		// The EKS Fargate sidecar sets DD_EKS_FARGATE but not KUBERNETES; the defaults must
		// still apply (jmx_use_container_support has no consumption-side fallback).
		t.Setenv("KUBERNETES", "")
		t.Setenv("KUBERNETES_SERVICE_PORT", "")
		t.Setenv("DD_EKS_FARGATE", "true")
		config := newTestConf(t)
		applyKubernetesContainerDefaults(config)
		for _, k := range keys {
			assert.True(t, config.GetBool(k), k)
		}
	})

	t.Run("config file overrides kubernetes default", func(t *testing.T) {
		t.Setenv("KUBERNETES_SERVICE_PORT", "")
		t.Setenv("KUBERNETES", "yes")
		config := confFromYAML(t, "apm_config:\n  apm_non_local_traffic: false\njmx_use_container_support: false\n")
		applyKubernetesContainerDefaults(config)
		for _, k := range keys {
			assert.False(t, config.GetBool(k), k)
		}
	})

	t.Run("env var overrides kubernetes default", func(t *testing.T) {
		t.Setenv("KUBERNETES_SERVICE_PORT", "")
		t.Setenv("KUBERNETES", "yes")
		t.Setenv("DD_APM_NON_LOCAL_TRAFFIC", "false")
		t.Setenv("DD_JMX_USE_CONTAINER_SUPPORT", "false")
		config := newTestConf(t)
		applyKubernetesContainerDefaults(config)
		assert.False(t, config.GetBool("apm_config.apm_non_local_traffic"))
		assert.False(t, config.GetBool("jmx_use_container_support"))
	})
}

func boolPtr(b bool) *bool {
	return &b
}

// gpu.kai_scheduler.enabled moved to gpu.schedulers.kai.gpu_sharing.enabled; the former name must keep working.
func TestGPUKAISchedulerRenamedFromYAML(t *testing.T) {
	cfg := confFromYAML(t, "gpu:\n  kai_scheduler:\n    enabled: true\n")
	assert.True(t, cfg.GetBool("gpu.schedulers.kai.gpu_sharing.enabled"))
}

func TestGPUKAISchedulerRenamedFromEnv(t *testing.T) {
	t.Setenv("DD_GPU_KAI_SCHEDULER_ENABLED", "true")
	cfg := newTestConf(t)
	assert.True(t, cfg.GetBool("gpu.schedulers.kai.gpu_sharing.enabled"))
}
