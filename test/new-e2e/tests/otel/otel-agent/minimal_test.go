// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package otelagent contains e2e otel agent tests
package otelagent

import (
	_ "embed"
	"fmt"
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

// Environment variables of the otel-agent container that TestOTelFlareEnvironment looks for in the core Agent flare
const (
	// DD_APM_FEATURES is bound to a setting of the Datadog configuration: the flare keeps it
	flareKeptEnvValue = "disable_operation_and_resource_name_logic_v2"
	// E2E_FLARE_SESSION_COOKIE has a name the flare doesn't know, and a value no scrubber recognizes: only the filter of
	// the environment keeps it out of the flare
	flareDroppedEnvValue = "e2e-cookie-4b9d2f7a"
)

func TestOTelAgentMinimal(t *testing.T) {
	values := fmt.Sprintf(`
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
        - name: DD_APM_FEATURES
          value: '%s'
        - name: E2E_FLARE_SESSION_COOKIE
          value: '%s'
`, flareKeptEnvValue, flareDroppedEnvValue)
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
	utils.TestOTelFlareEnvironment(s, utils.FlareEnvironmentCheck{
		Kept:    map[string]string{"DD_APM_FEATURES": flareKeptEnvValue},
		Dropped: map[string]string{"E2E_FLARE_SESSION_COOKIE": flareDroppedEnvValue},
	})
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
