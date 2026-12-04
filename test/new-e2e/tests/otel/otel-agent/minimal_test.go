// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package otelagent contains e2e otel agent tests
package otelagent

import (
	_ "embed"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/kubernetesagentparams"

	"github.com/DataDog/datadog-agent/comp/core/tagger/types"
	scenkindvm "github.com/DataDog/datadog-agent/test/e2e-framework/scenarios/aws/kindvm"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/e2e"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/environments"
	provkindvm "github.com/DataDog/datadog-agent/test/e2e-framework/testing/provisioners/aws/kubernetes/kindvm"
	"github.com/DataDog/datadog-agent/test/new-e2e/tests/otel/utils"
)

type minimalTestSuite struct {
	e2e.BaseSuite[environments.Kubernetes]
}

//go:embed config/minimal.yml
var minimalConfig string

//go:embed testdata/minimal-provided-config.yml
var minimalProvidedConfig string

//go:embed testdata/minimal-full-config.yml
var minimalFullConfig string

//go:embed testdata/minimal-full-config-datadogextension.yml
var minimalFullConfigDatadogExtension string

//go:embed testdata/sources.json
var sources string

func TestOTelAgentMinimal(t *testing.T) {
	values := `
datadog:
  otelCollector:
    useStandaloneImage: false
  logs:
    containerCollectAll: false
    containerCollectUsingFiles: false
agents:
  containers:
    otelAgent:
      env:
` + helmEnv(minimalFlareEnvironment.Kept) + helmEnv(minimalFlareEnvironment.Dropped)
	t.Parallel()
	e2e.Run(t, &minimalTestSuite{},
		e2e.WithProvisioner(provkindvm.Provisioner(
			provkindvm.WithRunOptions(
				// TODO: Mirror Kubernetes component and workload images internally.
				scenkindvm.WithInternetAccess(),
				scenkindvm.WithAgentOptions(
					kubernetesagentparams.WithHelmValues(values),
					kubernetesagentparams.WithOTelAgent(),
					kubernetesagentparams.WithOTelConfig(minimalConfig),
				),
			),
		)),
	)
}

// minimalFlareEnvironment are environment variables of the otel-agent container that the OTel part of the core Agent
// flare must keep or leave out. Only the filter of the environment keeps the values of Dropped out of the flare: the
// scrubber leaves them in environment.json, and only masks the *PASSWORD one in the indented otel-response.json.
var minimalFlareEnvironment = utils.FlareEnvironmentCheck{
	Kept: map[string]string{
		// Bound to a setting of the Datadog configuration
		"DD_APM_FEATURES": "disable_operation_and_resource_name_logic_v2",
		// Not bound to a setting, but kept by name
		"GOTRACEBACK": "all",
	},
	Dropped: map[string]string{
		// Unknown names, which could hold anything
		"E2E_FLARE_SESSION_COOKIE": "e2e-cookie-4b9d2f7a",
		"E2E_FLARE_DB_PASSWORD":    "e2e-password-8c1e6a3d",
		"E2E_FLARE_UNKNOWN":        "e2e-unknown-7a3c1d9b",
		// Credential by its name
		"E2E_FLARE_ACCESS_KEY": "e2e-access-key-2f5b9c0e",
	},
}

// helmEnv renders vars as the env list of a container in Helm values, sorted so that the values don't change
// between runs.
func helmEnv(vars map[string]string) string {
	var b strings.Builder
	for _, name := range slices.Sorted(maps.Keys(vars)) {
		fmt.Fprintf(&b, "        - name: %s\n          value: '%s'\n", name, vars[name])
	}
	return b.String()
}

var minimalParams = utils.IAParams{
	InfraAttributes: true,
	EKS:             false,
	Cardinality:     types.LowCardinality,
}

func (s *minimalTestSuite) SetupSuite() {
	s.BaseSuite.SetupSuite()
	// SetupSuite needs to defer CleanupOnSetupFailure() if what comes after BaseSuite.SetupSuite() can fail.
	defer s.CleanupOnSetupFailure()

	utils.TestCalendarApp(s, false, utils.CalendarService)
}

func (s *minimalTestSuite) TestOTLPTraces() {
	utils.TestTraces(s, minimalParams)
}

func (s *minimalTestSuite) TestOTLPMetrics() {
	utils.TestMetrics(s, minimalParams)
}

func (s *minimalTestSuite) TestOTLPLogs() {
	utils.TestLogs(s, minimalParams)
}

func (s *minimalTestSuite) TestHosts() {
	utils.TestHosts(s)
}

func (s *minimalTestSuite) TestPrometheusMetrics() {
	utils.TestPrometheusMetrics(s)
}

func (s *minimalTestSuite) TestOTelAgentInstalled() {
	utils.TestOTelAgentInstalled(s)
}

func (s *minimalTestSuite) TestOTelFlareExtensionResponse() {
	utils.TestOTelFlareExtensionResponse(s, minimalProvidedConfig, minimalFullConfig, sources)
}

func (s *minimalTestSuite) TestOTelFlareEnvironment() {
	utils.TestOTelFlareEnvironment(s, minimalFlareEnvironment)
}

func (s *minimalTestSuite) TestOTelFlareFiles() {
	utils.TestOTelFlareFiles(s)
}

func (s *minimalTestSuite) TestDatadogExtensionPayload() {
	utils.TestDatadogExtensionPayload(s, minimalFullConfigDatadogExtension)
}

func (s *minimalTestSuite) TestCoreAgentStatus() {
	utils.TestCoreAgentStatusCmd(s)
}

func (s *minimalTestSuite) TestOTelAgentStatus() {
	utils.TestOTelAgentStatusCmd(s)
}

func (s *minimalTestSuite) TestOTelAgentFlare() {
	utils.TestOTelAgentFlareCmd(s)
}

// TestNoDDOTCollectorRunningMetric verifies that otel.ddot_collector.metrics.running is
// NOT emitted in connected mode (otel-agent running alongside the core Agent, not
// standalone): the core/cluster Agent already reports its own running state, so this
// billing metric is only emitted when otel-agent runs standalone (DD_OTEL_STANDALONE=true).
// See dogtelStandaloneTestSuite.TestDDOTCollectorRunningMetric for the standalone case.
func (s *minimalTestSuite) TestNoDDOTCollectorRunningMetric() {
	// Wait for proof that the metrics pipeline has flushed data at least once,
	// so the absence check below can't pass vacuously because no export has
	// happened yet.
	require.EventuallyWithT(s.T(), func(c *assert.CollectT) {
		otelcolMetrics, err := s.Env().FakeIntake.Client().FilterMetrics("otelcol_process_uptime")
		assert.NoError(c, err)
		assert.NotEmpty(c, otelcolMetrics, "expected otelcol_process_uptime to confirm the metrics pipeline is flowing")
	}, 2*time.Minute, 10*time.Second)

	metrics, err := s.Env().FakeIntake.Client().FilterMetrics("otel.ddot_collector.metrics.running")
	require.NoError(s.T(), err)
	assert.Empty(s.T(), metrics, "otel.ddot_collector.metrics.running should not be emitted in connected mode")
}

func (s *minimalTestSuite) TestCoreAgentConfigCmd() {
	const expectedCfg = `service:
    extensions:
        - pprof/dd-autoconfigured
        - zpages/dd-autoconfigured
        - health_check/dd-autoconfigured
        - ddflare/dd-autoconfigured
        - datadog/dd-autoconfigured
    pipelines:
        logs:
            exporters:
                - datadog
            processors:
                - infraattributes/dd-autoconfigured
            receivers:
                - otlp
        metrics:
            exporters:
                - datadog
            processors:
                - infraattributes/dd-autoconfigured
                - cumulative_to_delta/dd-autoconfigured
            receivers:
                - otlp
                - datadog/connector
        metrics/dd-autoconfigured/datadog:
            exporters:
                - datadog
            processors:
                - filter/drop-prometheus-internal-metrics/dd-autoconfigured
                - cumulative_to_delta/dd-autoconfigured
            receivers:
                - prometheus/dd-autoconfigured
        traces:
            exporters:
                - datadog/connector
            processors:
                - infraattributes/dd-autoconfigured
            receivers:
                - otlp
        traces/send:
            exporters:
                - datadog
            processors:
                - infraattributes/dd-autoconfigured
            receivers:
                - otlp`
	utils.TestCoreAgentConfigCmd(s, expectedCfg)
}
