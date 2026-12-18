// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package apm

import (
	"fmt"
	"testing"
	"time"

	scendocker "github.com/DataDog/datadog-agent/test/e2e-framework/scenarios/aws/ec2docker"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/e2e"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/environments"
	awsdocker "github.com/DataDog/datadog-agent/test/e2e-framework/testing/provisioners/aws/docker"

	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	"github.com/stretchr/testify/assert"

	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/apps"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/dockeragentparams"
)

type DockerFakeintakeSuite struct {
	e2e.BaseSuite[environments.DockerHost]
	transport transport
	adp       bool
}

// SetupSuite is called once before all tests in the suite.
// This function is called by [testify Suite].
func (s *DockerFakeintakeSuite) SetupSuite() {
	s.BaseSuite.SetupSuite()
	defer s.CleanupOnSetupFailure() // cleanup if setup fails

	// Pre-pull Docker image once for all tests to avoid network timeout issues during test execution
	s.Env().RemoteHost.MustExecute("docker pull ghcr.io/datadog/apps-tracegen:" + apps.Version)

	if s.adp {
		assertADPOwnsTraceReceiver(s.T(), s.Env().RemoteHost, s.Env().Agent.ContainerName)
		assertADPNativeTraceIntake(s.T(), s.Env().RemoteHost, s.Env().Agent.ContainerName)
	}
}

func dockerSuiteOpts(tr transport, adp bool, opts ...awsdocker.ProvisionerOption) []e2e.SuiteOption {
	options := []e2e.SuiteOption{
		e2e.WithProvisioner(awsdocker.Provisioner(opts...)),
		e2e.WithStackName(fmt.Sprintf("apm-docker-suite-%s%s", tr, adpSuffix(adp))),
	}
	return options
}

var dockerUDSAgentOptions = []func(*dockeragentparams.Params) error{
	// Enable the UDS receiver in the trace-agent
	dockeragentparams.WithAgentServiceEnvVariable(
		"DD_APM_RECEIVER_SOCKET",
		pulumi.String("/var/run/datadog/apm.socket")),
	// Optional: UDS is more reliable for statsd metrics
	// Set DD_DOGSTATSD_SOCKET to enable the UDS statsd listener in the core-agent
	dockeragentparams.WithAgentServiceEnvVariable(
		"DD_DOGSTATSD_SOCKET",
		pulumi.String("/var/run/datadog/dsd.socket")),
	// Set STATSD_URL to instruct the statsd client in the trace-agent to send metrics through UDS
	dockeragentparams.WithAgentServiceEnvVariable(
		"STATSD_URL",
		pulumi.String("unix:///var/run/datadog/dsd.socket")),
}

func dockerAgentOptions(tr transport, adp bool) []func(*dockeragentparams.Params) error {
	var opts []func(*dockeragentparams.Params) error
	if tr == uds {
		opts = append(opts, dockerUDSAgentOptions...)
	}
	if adp {
		opts = append(opts, adpDockerAgentOptions...)
	}
	return opts
}

// TestDockerFakeintakeSuiteUDS runs basic Trace Agent tests over the UDS transport
func TestDockerFakeintakeSuiteUDS(t *testing.T) {
	runDockerSuite(t, uds, false)
}

// TestDockerFakeintakeSuiteTCP runs basic Trace Agent tests over the TCP transport
func TestDockerFakeintakeSuiteTCP(t *testing.T) {
	runDockerSuite(t, tcp, false)
}

// TestDockerFakeintakeSuiteTCPADP runs the same tests over TCP with ADP's native trace intake in front of the
// trace-agent
func TestDockerFakeintakeSuiteTCPADP(t *testing.T) {
	runDockerSuite(t, tcp, true)
}

func runDockerSuite(t *testing.T, tr transport, adp bool) {
	options := dockerSuiteOpts(tr, adp, awsdocker.WithRunOptions(
		scendocker.WithAgentOptions(dockerAgentOptions(tr, adp)...),
	))
	e2e.Run(t, &DockerFakeintakeSuite{transport: tr, adp: adp}, options...)
}

func (s *DockerFakeintakeSuite) TestTraceAgentMetrics() {
	err := s.Env().FakeIntake.Client().FlushServerAndResetAggregators()
	s.Require().NoError(err)
	s.EventuallyWithTf(func(c *assert.CollectT) {
		testTraceAgentMetrics(s.T(), c, s.Env().FakeIntake, !s.Env().Agent.FIPSEnabled)
	}, 2*time.Minute, 10*time.Second, "Failed finding datadog.trace_agent.* metrics")
}

func (s *DockerFakeintakeSuite) TestTraceAgentMetricTags() {
	service := fmt.Sprintf("tracegen-metric-tags-%s", s.transport)
	shutdown := runTracegenDocker(s.Env().RemoteHost, service, tracegenCfg{transport: s.transport})
	defer shutdown()
	err := s.Env().FakeIntake.Client().FlushServerAndResetAggregators()
	s.Require().NoError(err)
	s.EventuallyWithTf(func(c *assert.CollectT) {
		testTraceAgentMetricTags(s.T(), c, service, s.Env().FakeIntake)
	}, 3*time.Minute, 10*time.Second, "Failed finding datadog.trace_agent.* metrics with tags")
}

func (s *DockerFakeintakeSuite) TestTracesHaveContainerTag() {
	err := s.Env().FakeIntake.Client().FlushServerAndResetAggregators()
	s.Require().NoError(err)

	service := fmt.Sprintf("tracegen-container-tag-%s", s.transport)
	defer waitTracegenShutdown(&s.Suite, s.Env().FakeIntake)
	defer runTracegenDocker(s.Env().RemoteHost, service, tracegenCfg{transport: s.transport})()
	s.EventuallyWithTf(func(c *assert.CollectT) {
		testTracesHaveContainerTag(s.T(), c, service, s.Env().FakeIntake)
	}, 2*time.Minute, 10*time.Second, "Failed finding traces with container tags")
}

func (s *DockerFakeintakeSuite) TestAutoVersionTraces() {
	err := s.Env().FakeIntake.Client().FlushServerAndResetAggregators()
	s.Require().NoError(err)

	service := fmt.Sprintf("tracegen-auto-version-traces-%s", s.transport)
	defer waitTracegenShutdown(&s.Suite, s.Env().FakeIntake)
	defer runTracegenDocker(s.Env().RemoteHost, service, tracegenCfg{transport: s.transport})()
	s.EventuallyWithTf(func(c *assert.CollectT) {
		testAutoVersionTraces(s.T(), c, service, s.Env().FakeIntake)
	}, 2*time.Minute, 10*time.Second, "Failed finding version tags")
}

func (s *DockerFakeintakeSuite) TestAutoVersionStats() {
	err := s.Env().FakeIntake.Client().FlushServerAndResetAggregators()
	s.Require().NoError(err)

	service := fmt.Sprintf("tracegen-auto-version-stats-%s", s.transport)
	defer waitTracegenShutdown(&s.Suite, s.Env().FakeIntake)
	defer runTracegenDocker(s.Env().RemoteHost, service, tracegenCfg{transport: s.transport})()
	s.EventuallyWithTf(func(c *assert.CollectT) {
		testAutoVersionStats(s.T(), c, service, s.Env().FakeIntake)
	}, 2*time.Minute, 10*time.Second, "Failed finding version tags")
}

func (s *DockerFakeintakeSuite) TestIsTraceRootTag() {
	err := s.Env().FakeIntake.Client().FlushServerAndResetAggregators()
	s.Require().NoError(err)

	service := fmt.Sprintf("tracegen-auto-is-trace-root-tag-%s", s.transport)
	defer waitTracegenShutdown(&s.Suite, s.Env().FakeIntake)
	defer runTracegenDocker(s.Env().RemoteHost, service, tracegenCfg{transport: s.transport})()
	s.EventuallyWithTf(func(c *assert.CollectT) {
		testIsTraceRootTag(s.T(), c, service, s.Env().FakeIntake)
	}, 2*time.Minute, 10*time.Second, "Failed finding is_trace_root tag")
}

func (s *DockerFakeintakeSuite) TestStatsForService() {
	// Test both normal stats computed by agent, and client stats from tracer
	s.testStatsForService(false)
	s.testStatsForService(true)
}

func (s *DockerFakeintakeSuite) testStatsForService(enableClientSideStats bool) {
	err := s.Env().FakeIntake.Client().FlushServerAndResetAggregators()
	s.Require().NoError(err)

	service := fmt.Sprintf("tracegen-stats-%t-%s", enableClientSideStats, s.transport)
	// gcp.pubsub.topic.name identifies the called resource: the stats payload must carry it as a peer tag.
	addSpanTags := "peer.hostname:foo,gcp.pubsub.topic.name:projects/e2e/topics/orders,span.kind:client"
	expectPeerTags := []string{"peer.hostname:foo", "gcp.pubsub.topic.name:projects/e2e/topics/orders"}
	defer waitTracegenShutdown(&s.Suite, s.Env().FakeIntake)
	defer runTracegenDocker(s.Env().RemoteHost, service, tracegenCfg{
		transport:             s.transport,
		addSpanTags:           addSpanTags,
		enableClientSideStats: enableClientSideStats,
	})()

	s.EventuallyWithTf(func(c *assert.CollectT) {
		testStatsForService(s.T(), c, service, s.Env().FakeIntake, expectPeerTags...)
	}, 2*time.Minute, 10*time.Second, "Failed finding stats")

	s.EventuallyWithTf(func(c *assert.CollectT) {
		testStatsHaveContainerTags(s.T(), c, service, s.Env().FakeIntake)
	}, 2*time.Minute, 10*time.Second, "Failed finding container ID on stats")
}

func (s *DockerFakeintakeSuite) TestBasicTrace() {
	err := s.Env().FakeIntake.Client().FlushServerAndResetAggregators()
	s.Require().NoError(err)

	service := fmt.Sprintf("tracegen-basic-trace-%s", s.transport)

	// Run Trace Generator
	s.T().Log("Starting Trace Generator.")
	defer waitTracegenShutdown(&s.Suite, s.Env().FakeIntake)
	shutdown := runTracegenDocker(s.Env().RemoteHost, service, tracegenCfg{transport: s.transport})
	defer shutdown()

	s.T().Log("Waiting for traces.")
	s.EventuallyWithTf(func(c *assert.CollectT) {
		testBasicTraces(c, service, s.Env().FakeIntake, s.Env().Agent.Client)
	}, 2*time.Minute, 10*time.Second, "Failed to find traces with basic properties")
}

func (s *DockerFakeintakeSuite) TestTPS() {
	agentTPS := 2.

	s.UpdateEnv(awsdocker.Provisioner(awsdocker.WithRunOptions(
		scendocker.WithAgentOptions(append(dockerAgentOptions(s.transport, s.adp),
			dockeragentparams.WithAgentServiceEnvVariable(
				"DD_APM_TARGET_TPS",
				pulumi.Float64(agentTPS)),
		)...),
	)))

	err := s.Env().FakeIntake.Client().FlushServerAndResetAggregators()
	s.Require().NoError(err)

	service := fmt.Sprintf("tracegen-tps-trace-%s", s.transport)

	// Run Trace Generator
	s.T().Log("Starting Trace Generator.")
	defer waitTracegenShutdown(&s.Suite, s.Env().FakeIntake)
	shutdown := runTracegenDocker(s.Env().RemoteHost, service, tracegenCfg{transport: s.transport})
	defer shutdown()

	s.T().Log("Waiting for traces.")
	s.EventuallyWithTf(func(c *assert.CollectT) {
		testTPS(c, s.Env().FakeIntake, service, agentTPS)
	}, 2*time.Minute, 10*time.Second, "Failed to test TargetTPS")
}

func (s *DockerFakeintakeSuite) TestProbabilitySampler() {
	s.UpdateEnv(awsdocker.Provisioner(awsdocker.WithRunOptions(
		scendocker.WithAgentOptions(append(dockerAgentOptions(s.transport, s.adp),
			dockeragentparams.WithAgentServiceEnvVariable(
				"DD_APM_PROBABILISTIC_SAMPLER_ENABLED",
				pulumi.Bool(true)),
			dockeragentparams.WithAgentServiceEnvVariable(
				"DD_APM_PROBABILISTIC_SAMPLER_SAMPLING_PERCENTAGE",
				pulumi.Int(50)),
			dockeragentparams.WithAgentServiceEnvVariable(
				"DD_APM_PROBABILISTIC_SAMPLER_SAMPLING_PERCENTAGE",
				pulumi.Int(22)),
		)...),
	)))

	err := s.Env().FakeIntake.Client().FlushServerAndResetAggregators()
	s.Require().NoError(err)

	service := fmt.Sprintf("tracegen-probability-sampler-%s", s.transport)

	// Run Trace Generator
	s.T().Log("Starting Trace Generator.")
	defer waitTracegenShutdown(&s.Suite, s.Env().FakeIntake)
	shutdown := runTracegenDocker(s.Env().RemoteHost, service, tracegenCfg{transport: s.transport})
	defer shutdown()

	s.T().Log("Waiting for traces.")
	s.EventuallyWithTf(func(c *assert.CollectT) {
		tracesSampledByProbabilitySampler(s.T(), c, service, s.Env().FakeIntake)
	}, 2*time.Minute, 10*time.Second, "Failed to find traces sampled by the probability sampler")
}

func (s *DockerFakeintakeSuite) TestAPMModeDefault() {
	err := s.Env().FakeIntake.Client().FlushServerAndResetAggregators()
	s.Require().NoError(err)

	service := fmt.Sprintf("tracegen-apm-mode-default-%s", s.transport)

	// Run Trace Generator
	s.T().Log("Starting Trace Generator.")
	defer waitTracegenShutdown(&s.Suite, s.Env().FakeIntake)
	shutdown := runTracegenDocker(s.Env().RemoteHost, service, tracegenCfg{transport: s.transport})
	defer shutdown()

	s.T().Log("Waiting for traces.")
	s.EventuallyWithTf(func(c *assert.CollectT) {
		testAPMMode(c, s.Env().FakeIntake, service, "")
	}, 2*time.Minute, 10*time.Second, "Failed to find traces with _dd.apm_mode=default")
}

func (s *DockerFakeintakeSuite) TestAPMModeEdge() {
	s.UpdateEnv(awsdocker.Provisioner(awsdocker.WithRunOptions(
		scendocker.WithAgentOptions(append(dockerAgentOptions(s.transport, s.adp),
			dockeragentparams.WithAgentServiceEnvVariable(
				"DD_APM_MODE",
				pulumi.String("edge")),
		)...),
	)))

	err := s.Env().FakeIntake.Client().FlushServerAndResetAggregators()
	s.Require().NoError(err)

	service := fmt.Sprintf("tracegen-apm-mode-edge-%s", s.transport)

	// Run Trace Generator
	s.T().Log("Starting Trace Generator.")
	defer waitTracegenShutdown(&s.Suite, s.Env().FakeIntake)
	shutdown := runTracegenDocker(s.Env().RemoteHost, service, tracegenCfg{transport: s.transport})
	defer shutdown()

	s.T().Log("Waiting for traces.")
	s.EventuallyWithTf(func(c *assert.CollectT) {
		testAPMMode(c, s.Env().FakeIntake, service, "edge")
	}, 2*time.Minute, 10*time.Second, "Failed to find traces with _dd.apm_mode=edge")
}
