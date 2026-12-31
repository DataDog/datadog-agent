// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build !windows

package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/cmd/serverless-init/apikey"
	"github.com/DataDog/datadog-agent/cmd/serverless-init/cloudservice"
	serverlessInitLog "github.com/DataDog/datadog-agent/cmd/serverless-init/log"
	"github.com/DataDog/datadog-agent/cmd/serverless-init/mode"
	serverlessInitTag "github.com/DataDog/datadog-agent/cmd/serverless-init/tag"
	delegatedauthmock "github.com/DataDog/datadog-agent/comp/core/delegatedauth/mock"
	delegatedauthnooptypes "github.com/DataDog/datadog-agent/comp/core/delegatedauth/noop-impl/types"
	schemanoopimpl "github.com/DataDog/datadog-agent/comp/core/schema/noop-impl"
	secretsmock "github.com/DataDog/datadog-agent/comp/core/secrets/mock"
	secretnooptypes "github.com/DataDog/datadog-agent/comp/core/secrets/noop-impl/types"
	taggerfxmock "github.com/DataDog/datadog-agent/comp/core/tagger/fx-mock"
	agentmock "github.com/DataDog/datadog-agent/comp/logs/agent/mock"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	pkgconfigsetup "github.com/DataDog/datadog-agent/pkg/config/setup"
	pkgmetrics "github.com/DataDog/datadog-agent/pkg/metrics"
	"github.com/DataDog/datadog-agent/pkg/serverless/metrics"
	"github.com/DataDog/datadog-agent/pkg/serverless/metrics/metricstest"
	serverlessTag "github.com/DataDog/datadog-agent/pkg/serverless/tags"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
	httputils "github.com/DataDog/datadog-agent/pkg/util/http"
	pkglog "github.com/DataDog/datadog-agent/pkg/util/log"
)

// TestMetricAgentNoOpWithoutDemux verifies that the methods called by the
// lifecycle server on the metric agent are safe when the agent has not been
// started (Demux is nil). In the no-API-key path the agent is never started,
// so /suspend and /terminate must not panic when they call Flush.
func TestMetricAgentNoOpWithoutDemux(t *testing.T) {
	agent := &metrics.ServerlessMetricAgent{}
	assert.NotPanics(t, func() {
		agent.Flush()
	})
}

func TestTagsSetup(t *testing.T) {
	configmock.New(t)

	modeConf = mode.DetectMode()

	t.Setenv("DD_TAGS", "key1:value1 key2:value2 key3:value3:4")
	t.Setenv("DD_EXTRA_TAGS", "key22:value22 key23:value23")

	t.Setenv("DD_SERVICE", "test-service")
	t.Setenv("DD_ENV", "test-env")
	t.Setenv("DD_VERSION", "1.0.0")

	cloudService := &cloudservice.LocalService{}
	tagConfig := configureTags(cloudService)

	baseTags := serverlessTag.MapToArray(serverlessInitTag.GetBaseTagsMap())
	cloudServiceTags := cloudService.GetTags()
	enhancedFromCloudService := cloudService.GetEnhancedMetricTags(cloudServiceTags)
	cloudServiceEnhancedMetricTags := enhancedFromCloudService.Base
	cloudServiceEnhancedUsageMetricTags := enhancedFromCloudService.Usage

	versionTag := "_dd.datadog_init_version:xxx"
	enhancedMetricVersionTags := []string{"datadog_init_version:xxx", "sidecar:false"}

	assert.ElementsMatch(t, slices.Concat(tagConfig.ConfiguredTags, baseTags, serverlessTag.MapToArray(cloudServiceTags), []string{versionTag}), serverlessTag.MapToArray(tagConfig.Tags))
	assert.ElementsMatch(t, slices.Concat(tagConfig.ConfiguredTags, baseTags, serverlessTag.MapToArray(cloudServiceEnhancedMetricTags), enhancedMetricVersionTags), serverlessTag.MapToArray(tagConfig.EnhancedMetricTags))
	// The usage metric gets env, service, and version, but not other configured tags.
	assert.ElementsMatch(t, slices.Concat(baseTags, serverlessTag.MapToArray(cloudServiceEnhancedUsageMetricTags), enhancedMetricVersionTags), serverlessTag.MapToArray(tagConfig.EnhancedUsageMetricTags))
	// Function tags on traces get configured tags plus env, service, and version, sorted.
	expectedFunctionTags := slices.Concat(tagConfig.ConfiguredTags, baseTags)
	slices.Sort(expectedFunctionTags)
	assert.Equal(t, expectedFunctionTags, tagConfig.FunctionTags)
}

// TestApplyCloudServiceOverrides verifies that AWS Lambda MicroVM keeps the 1ms
// DogStatsD packet buffer flush timeout while other cloud services use the default.
func TestApplyCloudServiceOverrides(t *testing.T) {
	const key = "dogstatsd_packet_buffer_flush_timeout"

	tests := []struct {
		name         string
		cloudService cloudservice.CloudService
		keepsDefault bool
	}{
		{name: "MicroVM keeps 1ms", cloudService: &cloudservice.MicroVM{}, keepsDefault: false},
		{name: "LocalService uses the default", cloudService: &cloudservice.LocalService{}, keepsDefault: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := configmock.New(t)
			defaultTimeout := cfg.GetDuration(key)
			// The test is only meaningful if the default differs from the override.
			assert.NotEqual(t, time.Millisecond, defaultTimeout)

			applyCloudServiceOverrides(tt.cloudService)

			if tt.keepsDefault {
				assert.Equal(t, defaultTimeout, cfg.GetDuration(key))
			} else {
				assert.Equal(t, time.Millisecond, cfg.GetDuration(key))
			}
		})
	}
}

func TestUnreliableMountDefault(t *testing.T) {
	tests := []struct {
		name         string
		cloudService cloudservice.CloudService
		env          map[string]string
		yaml         string
		want         bool
	}{
		{name: "App Service turns it on", cloudService: &cloudservice.AppService{}, want: true},
		{
			name:         "App Service keeps false from the environment",
			cloudService: &cloudservice.AppService{},
			env:          map[string]string{"DD_LOGS_CONFIG_UNRELIABLE_MOUNT_ENABLED": "false"},
			want:         false,
		},
		{
			name:         "App Service keeps false from datadog.yaml",
			cloudService: &cloudservice.AppService{},
			yaml:         "logs_config:\n  unreliable_mount:\n    enabled: false\n",
			want:         false,
		},
		{name: "Cloud Run keeps the default", cloudService: &cloudservice.CloudRun{}, want: false},
		{name: "Container Apps keeps the default", cloudService: &cloudservice.ContainerApp{}, want: false},
		{name: "LocalService keeps the default", cloudService: &cloudservice.LocalService{}, want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for key, value := range tt.env {
				t.Setenv(key, value)
			}
			cfg := configmock.NewFromYAML(t, tt.yaml)

			applyCloudServiceOverrides(tt.cloudService)

			assert.Equal(t, tt.want, cfg.GetBool(unreliableMountEnabledKey))
		})
	}
}

func TestUnreliableMountDisabledFingerprintWarning(t *testing.T) {
	tests := []struct {
		name     string
		env      map[string]string
		wantWarn bool
	}{
		{
			name:     "disabled fingerprint strategy warns",
			env:      map[string]string{"DD_LOGS_CONFIG_FINGERPRINT_CONFIG_FINGERPRINT_STRATEGY": "disabled"},
			wantWarn: true,
		},
		{
			name: "explicit unreliable mount with a disabled fingerprint strategy warns",
			env: map[string]string{
				"DD_LOGS_CONFIG_UNRELIABLE_MOUNT_ENABLED":                "true",
				"DD_LOGS_CONFIG_FINGERPRINT_CONFIG_FINGERPRINT_STRATEGY": "disabled",
			},
			wantWarn: true,
		},
		{
			name: "unreliable mount off does not warn",
			env: map[string]string{
				"DD_LOGS_CONFIG_UNRELIABLE_MOUNT_ENABLED":                "false",
				"DD_LOGS_CONFIG_FINGERPRINT_CONFIG_FINGERPRINT_STRATEGY": "disabled",
			},
			wantWarn: false,
		},
		{name: "unset fingerprint strategy does not warn", wantWarn: false},
		{
			name:     "line_checksum fingerprint strategy does not warn",
			env:      map[string]string{"DD_LOGS_CONFIG_FINGERPRINT_CONFIG_FINGERPRINT_STRATEGY": "line_checksum"},
			wantWarn: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for key, value := range tt.env {
				t.Setenv(key, value)
			}
			configmock.New(t)

			var logs bytes.Buffer
			logger, err := pkglog.LoggerFromWriterWithMinLevelAndLvlMsgFormat(&logs, pkglog.WarnLvl)
			require.NoError(t, err)
			pkglog.SetupLogger(logger, "warn")
			t.Cleanup(func() { pkglog.SetupLogger(pkglog.Default(), "off") })

			applyCloudServiceOverrides(&cloudservice.AppService{})

			assert.Equal(t, tt.wantWarn, strings.Contains(logs.String(), fingerprintStrategyKey), "logs: %s", logs.String())
		})
	}
}

func TestFxApp(t *testing.T) {
	fxutil.TestOneShot(t, main)
}

func TestFlushLogsAgentSuccess(t *testing.T) {
	mockLogsAgent := agentmock.NewMockServerlessLogsAgent()
	flushLogsAgent(100*time.Millisecond, mockLogsAgent)
	assert.Equal(t, true, mockLogsAgent.DidFlush())
}

func TestFlushLogsAgentTimeout(t *testing.T) {
	mockLogsAgent := agentmock.NewMockServerlessLogsAgent()
	mockLogsAgent.SetFlushDelay(time.Hour)

	flushLogsAgent(100*time.Millisecond, mockLogsAgent)
	assert.Equal(t, false, mockLogsAgent.DidFlush())
}

func TestFlushLogsAgentNil(t *testing.T) {
	assert.NotPanics(t, func() {
		flushLogsAgent(100*time.Millisecond, nil)
	})
}

// TestSetupWithoutAPIKey verifies that when DD_API_KEY is not set, the metric
// agent is left as a bare struct (Demux nil) and reporting metrics through it
// is a safe no-op. sendMetricSample (in pkg/serverless/metrics/metric.go) takes
// the early-return path when Demux is nil, preventing noisy panics when
// serverless-init is used without configuration.
func TestSetupWithoutAPIKey(t *testing.T) {
	metricAgent := &metrics.ServerlessMetricAgent{}
	assert.NotPanics(t, func() {
		metricAgent.AddEnhancedMetric("enhanced.metric", 1.0, pkgmetrics.MetricSourceServerless, 0)
		metricAgent.AddLegacyEnhancedMetric("legacy.metric", 1.0, pkgmetrics.MetricSourceServerless)
	})
}

// TestLogTagsBaseComputedFromTagConfigTags verifies that the logTagsBase variable
// computed in setup() — as serverlessTag.MapToArray(tagConfig.Tags) — contains all
// tags configured via DD_TAGS. This documents the contract: BaseTags passed to
// LifecycleContext must be the full startup tag slice so the lifecycle server can
// append microvm_id to it without losing any base tags.
func TestLogTagsBaseComputedFromTagConfigTags(t *testing.T) {
	configmock.New(t)
	modeConf = mode.DetectMode()
	t.Setenv("DD_TAGS", "env:prod region:us-east-1")

	cloudService := &cloudservice.LocalService{}
	tagConfig := configureTags(cloudService)
	logTagsBase := serverlessTag.MapToArray(tagConfig.Tags)

	assert.Contains(t, logTagsBase, "env:prod",
		"logTagsBase must include all DD_TAGS entries (used as BaseTags on the lifecycle server)")
	assert.Contains(t, logTagsBase, "region:us-east-1")
	assert.NotEmpty(t, logTagsBase)
}

// TestBaseTraceTagsComputedFromTagConfigTags verifies that traceTags —
// passed as BaseTraceTags to LifecycleContext — contains all tags from DD_TAGS
// so that the lifecycle server can extend the map with lambda_microvm_id at /run
// without losing any startup tags.
func TestBaseTraceTagsComputedFromTagConfigTags(t *testing.T) {
	configmock.New(t)
	modeConf = mode.DetectMode()
	t.Setenv("DD_TAGS", "env:prod region:us-east-1")

	cloudService := &cloudservice.LocalService{}
	tagConfig := configureTags(cloudService)
	baseTraceTags := serverlessInitTag.MakeTraceAgentTags(tagConfig.Tags)

	assert.Equal(t, "prod", baseTraceTags["env"],
		"BaseTraceTags must include all DD_TAGS entries (used as BaseTraceTags on the lifecycle server)")
	assert.Equal(t, "us-east-1", baseTraceTags["region"])
	assert.NotEmpty(t, baseTraceTags)
}

// TestSetupOtlpAgentNoPanic ensures setupOtlpAgent does not panic when OTLP is enabled.
func TestSetupOtlpAgentNoPanic(t *testing.T) {
	t.Setenv("DD_OTLP_CONFIG_LOGS_ENABLED", "true")
	t.Setenv("DD_OTLP_CONFIG_RECEIVER_PROTOCOLS_GRPC_ENDPOINT", "0.0.0.0:4317")

	configmock.New(t)
	_ = pkgconfigsetup.LoadDatadog(pkgconfigsetup.Datadog(), secretsmock.New(t), delegatedauthmock.New(t), &schemanoopimpl.SchemaNoop{}, false)
	fakeTagger := taggerfxmock.SetupFakeTagger(t)
	bundle := metricstest.New(t, fakeTagger)
	metricAgent := metrics.New(bundle.Demux, metrics.Tags{})

	assert.NotPanics(t, func() { setupOtlpAgent(metricAgent, fakeTagger) })

	// Timeout to allow the goroutine in ServerlessOTLPAgent.Start() to run.
	// If it panics the process crashes. Without this the test can pass flakily when the goroutine hasn't run yet.
	const panicWindow = 500 * time.Millisecond
	<-time.After(panicWindow)
}

// TestRun_LocalService_InitMode executes the user app through LocalService.Run
// in init-container mode, verifying the CloudService.Run interface routes
// correctly to RunInit(cfg, nil) — no child tracking, user app runs normally.
func TestRun_LocalService_InitMode(t *testing.T) {
	saved := os.Args
	defer func() { os.Args = saved }()
	os.Args = []string{"datadog-init", "sh", "-c", "exit 0"}

	svc := &cloudservice.LocalService{}
	err := svc.Run(mode.Conf{SidecarMode: false}, &serverlessInitLog.Config{})
	assert.NoError(t, err)
}

// TestRun_LocalService_SidecarMode verifies that the defaultRun sidecar path
// calls RunSidecar (not RunInit). RunSidecar registers a real signal.Notify
// for SIGINT/SIGTERM and blocks until one arrives, in both production and
// tests, so we send ourselves a real SIGTERM to let it return instead of
// leaking a goroutine that intercepts SIGTERM for the rest of the test
// binary's life — which would otherwise swallow a genuine SIGTERM (e.g. CI
// cancellation) instead of letting the process terminate.
func TestRun_LocalService_SidecarMode(t *testing.T) {
	saved := os.Args
	defer func() { os.Args = saved }()
	os.Args = []string{"datadog-init"} // sidecar mode: no cmd args

	// Register our own listener first so the default terminate-on-SIGTERM
	// disposition is already overridden before we signal ourselves below,
	// regardless of whether RunSidecar's own signal.Notify has run yet.
	guard := make(chan os.Signal, 1)
	signal.Notify(guard, syscall.SIGTERM)
	defer signal.Stop(guard)

	svc := &cloudservice.LocalService{}
	done := make(chan error, 1)
	assert.NotPanics(t, func() {
		go func() { done <- svc.Run(mode.Conf{SidecarMode: true}, &serverlessInitLog.Config{}) }()
	})

	// Give RunSidecar's own signal.Notify time to register before we signal.
	time.Sleep(50 * time.Millisecond)
	assert.NoError(t, syscall.Kill(syscall.Getpid(), syscall.SIGTERM))

	select {
	case err := <-done:
		assert.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("RunSidecar did not return after SIGTERM")
	}
	<-guard // drain our own copy so it doesn't leak into later tests
}

// TestLoadEarlyConfigAppliesEnvProxy is a regression test for the metrics
// forwarder ignoring DD_PROXY_HTTP / DD_PROXY_HTTPS: the forwarder's HTTP
// transport is built by Fx (before setup() runs) and only gets a proxy function
// if the proxy settings are already in the config at that point. With an
// environment-only configuration (no datadog.yaml) the proxy settings must
// therefore be loaded by the early config load in main().
func TestLoadEarlyConfigAppliesEnvProxy(t *testing.T) {
	configmock.New(t)
	t.Setenv("DD_PROXY_HTTP", "http://proxy.example:8080")
	t.Setenv("DD_PROXY_HTTPS", "http://proxy.example:8443")
	t.Setenv("DD_PROXY_NO_PROXY", "no-proxy.example")

	loadEarlyConfig()

	cfg := pkgconfigsetup.Datadog()
	proxies := cfg.GetProxies()
	require.NotNil(t, proxies, "proxy settings must be in the config right after the early config load")
	assert.Equal(t, "http://proxy.example:8080", proxies.HTTP)
	assert.Equal(t, "http://proxy.example:8443", proxies.HTTPS)
	assert.Contains(t, proxies.NoProxy, "no-proxy.example")

	// A transport built now (as the Fx-constructed forwarder does) must use the proxy.
	transport := httputils.CreateHTTPTransport(cfg)
	require.NotNil(t, transport.Proxy, "transport built after the early config load must have a proxy function")

	metricsReq, err := http.NewRequest(http.MethodPost, "https://app.agent.datadoghq.com/api/intake/metrics/v3/series", nil)
	require.NoError(t, err)
	proxyURL, err := transport.Proxy(metricsReq)
	require.NoError(t, err)
	require.NotNil(t, proxyURL)
	assert.Equal(t, "http://proxy.example:8443", proxyURL.String())

	noProxyReq, err := http.NewRequest(http.MethodPost, "https://no-proxy.example/", nil)
	require.NoError(t, err)
	proxyURL, err = transport.Proxy(noProxyReq)
	require.NoError(t, err)
	assert.Nil(t, proxyURL, "hosts in DD_PROXY_NO_PROXY must bypass the proxy")
}

// TestApplyAPIKey runs main()'s startup key wiring (loadEarlyConfig, then
// apikey.Apply) against a fake Secrets Manager reached through the SDK's own
// endpoint variable, then reloads the config as the Fx config component does.
func TestApplyAPIKey(t *testing.T) {
	const arn = "arn:aws:secretsmanager:us-east-2:123456789012:secret:dd-api-key-AbCdEf"
	for name, tc := range map[string]struct {
		secretARN string
		ddAPIKey  string
		secretOK  bool
		wantKey   string
		onMicroVM bool
	}{
		"secret wins over DD_API_KEY":     {arn, "from-dd-api-key", true, "from-secret", true},
		"secret alone":                    {arn, "", true, "from-secret", true},
		"failed fetch keeps DD_API_KEY":   {arn, "from-dd-api-key", false, "from-dd-api-key", true},
		"failed fetch without DD_API_KEY": {arn, "", false, "", true},
		"DD_API_KEY alone":                {"", "from-dd-api-key", false, "from-dd-api-key", true},
		"no key":                          {"", "", false, "", true},
		"secret ignored outside MicroVM":  {arn, "from-dd-api-key", true, "from-dd-api-key", false},
	} {
		t.Run(name, func(t *testing.T) {
			var requests atomic.Int32
			sm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				_, _ = io.ReadAll(r.Body)
				w.Header().Set("Content-Type", "application/x-amz-json-1.1")
				if !tc.secretOK {
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(`{"__type":"AccessDeniedException"}`))
					return
				}
				_, _ = w.Write([]byte(`{"SecretString":"{\"dd_api_key\":\"from-secret\"}"}`))
			}))
			t.Cleanup(sm.Close)

			// Static credentials and the fake endpoint, with the developer's
			// AWS files and the instance metadata service kept out.
			dir := t.TempDir()
			t.Setenv("AWS_CONFIG_FILE", filepath.Join(dir, "config"))
			t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(dir, "credentials"))
			t.Setenv("AWS_PROFILE", "")
			t.Setenv("AWS_SESSION_TOKEN", "")
			t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
			t.Setenv("AWS_ACCESS_KEY_ID", "AKIDEXAMPLE")
			t.Setenv("AWS_SECRET_ACCESS_KEY", "secret")
			t.Setenv("AWS_ENDPOINT_URL_SECRETS_MANAGER", sm.URL)
			t.Setenv("DD_API_KEY_SECRET_ARN", tc.secretARN)
			t.Setenv("DD_API_KEY", tc.ddAPIKey)
			// CI runners set HTTP_PROXY, and the Agent transport would send the
			// request for the local fake Secrets Manager through it. DD_PROXY_*
			// take precedence over HTTP(S)_PROXY, so empty values mean no proxy.
			t.Setenv("DD_PROXY_HTTP", "")
			t.Setenv("DD_PROXY_HTTPS", "")
			cfg := configmock.New(t)

			loadEarlyConfig()
			apikey.Apply(context.Background(), pkgconfigsetup.Datadog(), tc.onMicroVM)

			if !tc.onMicroVM {
				assert.Zero(t, requests.Load(), "Secrets Manager must not be called outside a MicroVM")
			}
			assert.Equal(t, tc.wantKey, cfg.GetString("api_key"))

			// The Fx config component loads the config again; the key must survive it.
			_ = pkgconfigsetup.LoadDatadog(cfg, &secretnooptypes.SecretNoop{}, &delegatedauthnooptypes.DelegatedAuthNoop{}, &schemanoopimpl.SchemaNoop{}, false)
			assert.Equal(t, tc.wantKey, cfg.GetString("api_key"), "after the Fx config reload")
		})
	}
}
