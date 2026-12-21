// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package apm

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/agentparams"
	"github.com/DataDog/datadog-agent/test/e2e-framework/scenarios/aws/ec2"

	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/apps"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/e2e"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/environments"
	awshost "github.com/DataDog/datadog-agent/test/e2e-framework/testing/provisioners/aws/host"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/utils/e2e/client/agentclient"
	"github.com/DataDog/datadog-agent/test/new-e2e/tests/agent-configuration/secretsutils"
)

type VMFakeintakeSuite struct {
	e2e.BaseSuite[environments.Host]
	transport    transport
	adp          bool
	extraLogging bool
}

// NewVMFakeintakeSuite returns a new VMFakeintakeSuite
func NewVMFakeintakeSuite(tr transport, adp bool) *VMFakeintakeSuite {
	extraLogging := false
	if v, found := os.LookupEnv("EXTRA_LOGGING"); found {
		extraLogging, _ = strconv.ParseBool(v)
	}
	return &VMFakeintakeSuite{
		transport:    tr,
		adp:          adp,
		extraLogging: extraLogging,
	}
}

// SetupSuite is called once before all tests in the suite.
// This function is called by [testify Suite].
func (s *VMFakeintakeSuite) SetupSuite() {
	s.BaseSuite.SetupSuite()
	defer s.CleanupOnSetupFailure() // cleanup if setup fails

	// Pre-pull Docker image once for all tests to avoid network timeout issues during test execution
	s.Env().RemoteHost.MustExecute("docker pull ghcr.io/datadog/apps-tracegen:" + apps.Version)

	if s.adp {
		assertADPOwnsTraceReceiver(s.T(), s.Env().RemoteHost, "")
		assertADPNativeTraceIntake(s.T(), s.Env().RemoteHost, "")
	}
}

func vmProvisionerOpts(opts ...awshost.ProvisionerOption) []awshost.ProvisionerOption {
	setupScript := `#!/bin/bash
# /var/run/datadog directory is necessary for UDS socket creation
sudo mkdir -p /var/run/datadog
sudo groupadd -r dd-agent
sudo useradd -r -M -g dd-agent dd-agent
sudo chown dd-agent:dd-agent /var/run/datadog

# Agent must be in the docker group to be able to open and read
# container info from the docker socket.
sudo groupadd -f -r docker
sudo usermod -a -G docker dd-agent
`
	opts = append(opts,
		awshost.WithRunOptions(
			ec2.WithDocker(),
			// Create the /var/run/datadog directory and ensure
			// permissions are correct so the agent can create
			// unix sockets for the UDS transport and communicate with the docker socket.
			ec2.WithEC2InstanceOptions(ec2.WithUserData(setupScript), ec2.WithInternetAccess()),
		),
	)
	return opts
}

func vmSuiteOpts(tr transport, adp bool, opts ...awshost.ProvisionerOption) []e2e.SuiteOption {
	opts = vmProvisionerOpts(opts...)
	options := []e2e.SuiteOption{
		e2e.WithProvisioner(awshost.Provisioner(opts...)),
		e2e.WithStackName(fmt.Sprintf("apm-vm-suite-%s%s", tr, adpSuffix(adp))),
	}
	return options
}

func vmAgentConfig(tr transport, adp bool, extra string) string {
	var cfg string
	switch tr {
	case uds:
		cfg = `
apm_config.enabled: true
apm_config.receiver_socket: /var/run/datadog/apm.socket
`
	case tcp:
		cfg = `
apm_config.enabled: true
`
	}
	if adp {
		cfg += adpVMConfig
	}
	return cfg + extra
}

// TestVMFakeintakeSuiteUDS runs basic Trace Agent tests over the UDS transport
func TestVMFakeintakeSuiteUDS(t *testing.T) {
	runVMSuite(t, uds, false)
}

// TestVMFakeintakeSuiteTCP runs basic Trace Agent tests over the TCP transport
func TestVMFakeintakeSuiteTCP(t *testing.T) {
	runVMSuite(t, tcp, false)
}

// TestVMFakeintakeSuiteTCPADP runs the same tests over TCP with ADP's native trace intake in front of the trace-agent
func TestVMFakeintakeSuiteTCPADP(t *testing.T) {
	runVMSuite(t, tcp, true)
}

func runVMSuite(t *testing.T, tr transport, adp bool) {
	options := vmSuiteOpts(tr, adp,
		awshost.WithRunOptions(ec2.WithAgentOptions(agentparams.WithAgentConfig(vmAgentConfig(tr, adp, "")))))
	e2e.Run(t, NewVMFakeintakeSuite(tr, adp), options...)
}

func (s *VMFakeintakeSuite) TestTraceAgentMetrics() {
	// Wait for agent to be live
	s.T().Log("Waiting for Trace Agent to be live.")
	s.Require().NoError(waitRemotePort(s, 8126))

	err := s.Env().FakeIntake.Client().FlushServerAndResetAggregators()
	s.Require().NoError(err)
	s.EventuallyWithTf(func(c *assert.CollectT) {
		s.logStatus()
		testTraceAgentMetrics(s.T(), c, s.Env().FakeIntake, !s.Env().Agent.FIPSEnabled)
		s.logJournal(false)
	}, 3*time.Minute, 10*time.Second, "Failed finding datadog.trace_agent.* metrics")
}

func (s *VMFakeintakeSuite) TestTraceAgentMetricTags() {
	// Wait for agent to be live
	s.T().Log("Waiting for Trace Agent to be live.")
	s.Require().NoError(waitRemotePort(s, 8126))

	service := fmt.Sprintf("tracegen-metric-tags-%s", s.transport)
	shutdown := runTracegenDocker(s.Env().RemoteHost, service, tracegenCfg{transport: s.transport})
	defer shutdown()

	err := s.Env().FakeIntake.Client().FlushServerAndResetAggregators()
	s.Require().NoError(err)
	s.EventuallyWithTf(func(c *assert.CollectT) {
		s.logStatus()
		testTraceAgentMetricTags(s.T(), c, service, s.Env().FakeIntake)
		s.logJournal(false)
	}, 3*time.Minute, 10*time.Second, "Failed finding datadog.trace_agent.* metrics with tags")
}

func (s *VMFakeintakeSuite) TestTracesHaveContainerTag() {
	err := s.Env().FakeIntake.Client().FlushServerAndResetAggregators()
	s.Require().NoError(err)

	service := fmt.Sprintf("tracegen-container-tag-%s", s.transport)

	// Wait for agent to be live
	s.T().Log("Waiting for Trace Agent to be live.")
	s.Require().NoError(waitRemotePort(s, 8126))

	// Run Trace Generator
	s.T().Log("Starting Trace Generator.")
	defer waitTracegenShutdown(&s.Suite, s.Env().FakeIntake)
	shutdown := runTracegenDocker(s.Env().RemoteHost, service, tracegenCfg{transport: s.transport})
	defer shutdown()

	s.EventuallyWithTf(func(c *assert.CollectT) {
		s.logStatus()
		testTracesHaveContainerTag(s.T(), c, service, s.Env().FakeIntake)
		s.logJournal(false)
	}, 3*time.Minute, 10*time.Second, "Failed finding traces with container tags")
}
func (s *VMFakeintakeSuite) TestStatsForService() {
	// Test both normal stats computes by agent, and client stats from tracer
	s.testStatsForService(false)
	s.testStatsForService(true)
}

func (s *VMFakeintakeSuite) testStatsForService(enableClientSideStats bool) {
	err := s.Env().FakeIntake.Client().FlushServerAndResetAggregators()
	s.Require().NoError(err)

	service := fmt.Sprintf("tracegen-stats-%t-%s", enableClientSideStats, s.transport)
	// gcp.pubsub.topic.name identifies the called resource: the stats payload must carry it as a peer tag.
	addSpanTags := "peer.hostname:foo,gcp.pubsub.topic.name:projects/e2e/topics/orders,span.kind:producer"
	expectPeerTags := []string{"peer.hostname:foo", "gcp.pubsub.topic.name:projects/e2e/topics/orders"}

	// Wait for agent to be live
	s.T().Log("Waiting for Trace Agent to be live.")
	s.Require().NoError(waitRemotePort(s, 8126))

	// Run Trace Generator
	s.T().Log("Starting Trace Generator.")
	defer waitTracegenShutdown(&s.Suite, s.Env().FakeIntake)
	shutdown := runTracegenDocker(s.Env().RemoteHost, service, tracegenCfg{
		transport:             s.transport,
		addSpanTags:           addSpanTags,
		enableClientSideStats: enableClientSideStats,
	})
	defer shutdown()

	s.EventuallyWithTf(func(c *assert.CollectT) {
		s.logStatus()
		testStatsForService(s.T(), c, service, s.Env().FakeIntake, expectPeerTags...)
		s.logJournal(false)
	}, 2*time.Minute, 10*time.Second, "Failed finding stats")

	s.EventuallyWithTf(func(c *assert.CollectT) {
		s.logStatus()
		testStatsHaveContainerTags(s.T(), c, service, s.Env().FakeIntake)
		s.logJournal(false)
	}, 2*time.Minute, 10*time.Second, "Failed finding container ID on stats")
}

func (s *VMFakeintakeSuite) TestAutoVersionTraces() {
	err := s.Env().FakeIntake.Client().FlushServerAndResetAggregators()
	s.Require().NoError(err)

	service := fmt.Sprintf("tracegen-traces-%s", s.transport)

	// Wait for agent to be live
	s.T().Log("Waiting for Trace Agent to be live.")
	s.Require().NoError(waitRemotePort(s, 8126))

	// Run Trace Generator
	s.T().Log("Starting Trace Generator.")
	defer waitTracegenShutdown(&s.Suite, s.Env().FakeIntake)
	shutdown := runTracegenDocker(s.Env().RemoteHost, service, tracegenCfg{transport: s.transport})
	defer shutdown()

	s.EventuallyWithTf(func(c *assert.CollectT) {
		s.logStatus()
		testAutoVersionTraces(s.T(), c, service, s.Env().FakeIntake)
		s.logJournal(false)
	}, 3*time.Minute, 10*time.Second, "Failed finding traces")
}

func (s *VMFakeintakeSuite) TestAutoVersionStats() {
	err := s.Env().FakeIntake.Client().FlushServerAndResetAggregators()
	s.Require().NoError(err)

	service := fmt.Sprintf("tracegen-stats-%s", s.transport)

	// Wait for agent to be live
	s.T().Log("Waiting for Trace Agent to be live.")
	s.Require().NoError(waitRemotePort(s, 8126))

	// Run Trace Generator
	s.T().Log("Starting Trace Generator.")
	defer waitTracegenShutdown(&s.Suite, s.Env().FakeIntake)
	shutdown := runTracegenDocker(s.Env().RemoteHost, service, tracegenCfg{transport: s.transport})
	defer shutdown()

	s.EventuallyWithTf(func(c *assert.CollectT) {
		s.logStatus()
		testAutoVersionStats(s.T(), c, service, s.Env().FakeIntake)
		s.logJournal(false)
	}, 3*time.Minute, 10*time.Second, "Failed finding stats")
}

func (s *VMFakeintakeSuite) TestIsTraceRootTag() {
	err := s.Env().FakeIntake.Client().FlushServerAndResetAggregators()
	s.Require().NoError(err)

	service := fmt.Sprintf("tracegen-stats-%s", s.transport)

	// Wait for agent to be live
	s.T().Log("Waiting for Trace Agent to be live.")
	s.Require().NoError(waitRemotePort(s, 8126))

	// Run Trace Generator
	s.T().Log("Starting Trace Generator.")
	defer waitTracegenShutdown(&s.Suite, s.Env().FakeIntake)
	shutdown := runTracegenDocker(s.Env().RemoteHost, service, tracegenCfg{transport: s.transport})
	defer shutdown()

	s.EventuallyWithTf(func(c *assert.CollectT) {
		s.logStatus()
		testIsTraceRootTag(s.T(), c, service, s.Env().FakeIntake)
		s.logJournal(false)
	}, 3*time.Minute, 10*time.Second, "Failed finding stats")
}

func (s *VMFakeintakeSuite) TestBasicTrace() {
	err := s.Env().FakeIntake.Client().FlushServerAndResetAggregators()
	s.Require().NoError(err)

	service := fmt.Sprintf("tracegen-basic-trace-%s", s.transport)

	// Wait for agent to be live
	s.T().Log("Waiting for Trace Agent to be live.")
	s.Require().NoError(waitRemotePort(s, 8126))

	// Run Trace Generator
	s.T().Log("Starting Trace Generator.")
	defer waitTracegenShutdown(&s.Suite, s.Env().FakeIntake)
	shutdown := runTracegenDocker(s.Env().RemoteHost, service, tracegenCfg{transport: s.transport})
	defer shutdown()

	s.T().Log("Waiting for traces.")
	s.EventuallyWithTf(func(c *assert.CollectT) {
		s.logStatus()
		testBasicTraces(c, service, s.Env().FakeIntake, s.Env().Agent.Client)
		s.logJournal(false)
	}, 3*time.Minute, 10*time.Second, "Failed to find traces with basic properties")
}

func (s *VMFakeintakeSuite) TestProcessTagsHeaderTrace() {
	err := s.Env().FakeIntake.Client().FlushServerAndResetAggregators()
	s.Require().NoError(err)

	// Wait for agent to be live
	s.T().Log("Waiting for Trace Agent to be live.")
	s.Require().NoError(waitRemotePort(s, 8126))

	traceWithProcessTagsWithHeader(s.Env().RemoteHost, "binary:generator-1", "test-service")

	s.T().Log("Waiting for traces.")
	s.EventuallyWithTf(func(c *assert.CollectT) {
		s.logStatus()
		testProcessTraces(c, s.Env().FakeIntake, "binary:generator-1")
		s.logJournal(false)
	}, 3*time.Minute, 10*time.Second, "Failed to find traces with process tags")

	s.EventuallyWithTf(func(c *assert.CollectT) {
		s.logStatus()
		testStatsHaveProcessTags(c, s.Env().FakeIntake, "binary:generator-1")
		s.logJournal(false)
	}, 3*time.Minute, 10*time.Second, "Failed to find traces with process tags")
}

func (s *VMFakeintakeSuite) TestProcessTagsTrace() {
	err := s.Env().FakeIntake.Client().FlushServerAndResetAggregators()
	s.Require().NoError(err)

	// Wait for agent to be live
	s.T().Log("Waiting for Trace Agent to be live.")
	s.Require().NoError(waitRemotePort(s, 8126))

	traceWithProcessTags(s.Env().RemoteHost, "binary:generator-2", "test-service")

	s.T().Log("Waiting for traces.")
	s.EventuallyWithTf(func(c *assert.CollectT) {
		s.logStatus()
		testProcessTraces(c, s.Env().FakeIntake, "binary:generator-2")
		s.logJournal(false)
	}, 3*time.Minute, 10*time.Second, "Failed to find traces with process tags")

	s.EventuallyWithTf(func(c *assert.CollectT) {
		s.logStatus()
		testStatsHaveProcessTags(c, s.Env().FakeIntake, "binary:generator-2")
		s.logJournal(false)
	}, 3*time.Minute, 10*time.Second, "Failed to find traces with process tags")
}

// TestSQLDBStatement checks that the trace-agent obfuscates SQL query tags
// without adding sql.query, and that the db.statement the intake derives from
// the spans is still the obfuscated query.
func (s *VMFakeintakeSuite) TestSQLDBStatement() {
	err := s.Env().FakeIntake.Client().FlushServerAndResetAggregators()
	s.Require().NoError(err)

	service := fmt.Sprintf("sql-db-statement-%s", s.transport)

	// Wait for agent to be live
	s.T().Log("Waiting for Trace Agent to be live.")
	s.Require().NoError(waitRemotePort(s, 8126))

	sendSQLTraces(s.T(), s.Env().RemoteHost, service)

	s.T().Log("Waiting for traces.")
	s.EventuallyWithTf(func(c *assert.CollectT) {
		s.logStatus()
		testSQLDBStatement(c, s.Env().FakeIntake, service)
		s.logJournal(false)
	}, 2*time.Minute, 10*time.Second, "Failed to find obfuscated SQL spans")
}

func (s *VMFakeintakeSuite) TestProbabilitySampler() {
	cfg := `apm_config.probabilistic_sampler.enabled: true
apm_config.probabilistic_sampler.sampling_percentage: 50
apm_config.probabilistic_sampler.hash_seed: 22
`
	opts := vmProvisionerOpts(awshost.WithRunOptions(
		ec2.WithAgentOptions(
			agentparams.WithAgentConfig(vmAgentConfig(s.transport, s.adp, cfg)),
		),
	))
	s.UpdateEnv(awshost.Provisioner(opts...))

	err := s.Env().FakeIntake.Client().FlushServerAndResetAggregators()
	s.Require().NoError(err)

	service := fmt.Sprintf("tracegen-probability-sampler-%s", s.transport)

	// Wait for agent to be live
	s.T().Log("Waiting for Trace Agent to be live.")
	s.Require().NoError(waitRemotePort(s, 8126))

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

func (s *VMFakeintakeSuite) TestAPMModeDefault() {
	err := s.Env().FakeIntake.Client().FlushServerAndResetAggregators()
	s.Require().NoError(err)

	service := fmt.Sprintf("tracegen-apm-mode-%s", s.transport)

	// Wait for agent to be live
	s.T().Log("Waiting for Trace Agent to be live.")
	s.Require().NoError(waitRemotePort(s, 8126))

	// Run Trace Generator
	s.T().Log("Starting Trace Generator.")
	defer waitTracegenShutdown(&s.Suite, s.Env().FakeIntake)
	shutdown := runTracegenDocker(s.Env().RemoteHost, service, tracegenCfg{transport: s.transport})
	defer shutdown()

	s.EventuallyWithTf(func(c *assert.CollectT) {
		s.logStatus()
		testAPMMode(c, s.Env().FakeIntake, service, "")
		s.logJournal(false)
	}, 2*time.Minute, 10*time.Second, "Failed finding traces with correct APM mode")
}

func (s *VMFakeintakeSuite) TestAPMModeEdge() {
	cfg := `apm_config.mode: edge`
	opts := vmProvisionerOpts(awshost.WithRunOptions(
		ec2.WithAgentOptions(
			agentparams.WithAgentConfig(vmAgentConfig(s.transport, s.adp, cfg)),
		),
	))
	s.UpdateEnv(awshost.Provisioner(opts...))

	err := s.Env().FakeIntake.Client().FlushServerAndResetAggregators()
	s.Require().NoError(err)

	service := fmt.Sprintf("tracegen-apm-mode-edge-%s", s.transport)

	// Wait for agent to be live
	s.T().Log("Waiting for Trace Agent to be live.")
	s.Require().NoError(waitRemotePort(s, 8126))

	// Run Trace Generator
	s.T().Log("Starting Trace Generator.")
	defer waitTracegenShutdown(&s.Suite, s.Env().FakeIntake)
	shutdown := runTracegenDocker(s.Env().RemoteHost, service, tracegenCfg{transport: s.transport})
	defer shutdown()

	s.T().Log("Waiting for traces.")
	s.EventuallyWithTf(func(c *assert.CollectT) {
		s.logStatus()
		testAPMMode(c, s.Env().FakeIntake, service, "edge")
		s.logJournal(false)
	}, 2*time.Minute, 10*time.Second, "Failed to find traces with _dd.apm_mode=edge")
}

// TODO: TestAPMMode with DD_APM_MODE env var configured

func (s *VMFakeintakeSuite) TestSIGTERM() {
	if s.adp {
		wakeRelocatedTraceAgent(s.T(), s.Env().RemoteHost)
	}
	output := s.Env().RemoteHost.MustExecute("cat /opt/datadog-agent/run/trace-agent.pid")
	pid, err := strconv.ParseInt(strings.TrimSpace(output), 10, 64)
	s.Require().NoError(err, "failed to parse trace-agent pid")

	start := time.Now()
	_, err = s.Env().RemoteHost.Execute(fmt.Sprintf("sudo kill -SIGTERM %d", pid))
	s.Require().NoError(err, "failed to send SIGTERM to trace-agent")
	s.EventuallyWithTf(func(c *assert.CollectT) {
		_, err := s.Env().RemoteHost.Execute("pgrep -x trace-agent")
		if err == nil {
			c.Errorf("trace-agent should not be running")
			return
		}

		// pgrep exits with 1 if no process is found
		var exitErr *ssh.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitStatus() == 1 {
			end := time.Now()
			s.T().Logf("trace-agent exited after %s", end.Sub(start).String())
			return
		}
		assert.NoError(c, err, "failed to check the trace-agent process state")
	}, 30*time.Second, 1*time.Second, "failed to stop trace-agent service in 30 seconds")

	// make sure the trace-agent is running after this test
	s.Env().RemoteHost.MustExecute("sudo systemctl start datadog-agent-trace.service")
}

type statusReporter struct {
	v *VMFakeintakeSuite
}

func (r *statusReporter) String() string {
	log, err := r.v.Env().RemoteHost.Execute("sudo journalctl -n1000 -xu datadog-agent-trace")
	if err != nil {
		log = fmt.Sprintf("Failed to run journalctl to get trace agent logs: %v", err)
	}
	status, err := r.v.Env().RemoteHost.Execute("sudo systemctl status datadog-agent-trace")
	if err != nil {
		status = fmt.Sprintf("Failed to run systemctl status to get trace agent status: %v", status)
	}
	return log + "\n" + status
}

func waitRemotePort(v *VMFakeintakeSuite, port uint16) error {
	var (
		c   net.Conn
		err error
	)

	v.Eventually(func() bool {
		v.T().Logf("Waiting for remote:%v", port)
		c, err = v.Env().RemoteHost.DialPort(v.T().Context(), "tcp", port)
		if err != nil {
			v.T().Logf("Failed to dial remote:%v: %s\n", port, err)
			return false
		}
		v.T().Logf("Connected to remote:%v\n", port)
		defer c.Close()
		return true
	}, 60*time.Second, 1*time.Second, "Failed to dial remote:%v: %s\n%s", port, err, &statusReporter{v})
	return err
}

func (s *VMFakeintakeSuite) logStatus() {
	if !s.extraLogging {
		return
	}
	status, err := s.Env().RemoteHost.Execute("sudo systemctl status datadog-agent-trace")
	if err != nil {
		s.T().Log("cannot log status", err)
		return
	}
	s.T().Log(status)
}

func (s *VMFakeintakeSuite) logJournal(force bool) {
	if !s.extraLogging && !force {
		return
	}
	journal, err := s.Env().RemoteHost.Execute("sudo journalctl -n1000 -xu datadog-agent-trace")
	if err != nil {
		s.T().Log("cannot log journal", err)
		return
	}
	s.T().Log(journal)
}

func (s *VMFakeintakeSuite) TestAPIKeyRefresh() {
	apiKey1 := strings.Repeat("1", 32)
	apiKey2 := strings.Repeat("2", 32)

	rootDir := "/tmp/" + s.T().Name()
	s.Env().RemoteHost.MkdirAll(rootDir)

	secretResolverPath := filepath.Join(rootDir, "secret-resolver.py")

	s.T().Log("Setting up the secret resolver and the initial api key file")

	secretClient := secretsutils.NewClient(s.T(), s.Env().RemoteHost, rootDir)
	secretClient.SetSecret("api_key", apiKey1)

	extraconfig := fmt.Sprintf(`
api_key: ENC[api_key]
log_level: debug

secret_backend_command: %s
secret_backend_arguments:
  - %s
secret_backend_remove_trailing_line_break: true
secret_backend_command_allow_group_exec_perm: true

agent_ipc:
  port: 5004
  config_refresh_interval: 5
`, secretResolverPath, rootDir)

	s.UpdateEnv(awshost.Provisioner(
		vmProvisionerOpts(
			awshost.WithRunOptions(
				ec2.WithAgentOptions(
					agentparams.WithAgentConfig(vmAgentConfig(s.transport, s.adp, extraconfig)),
					secretsutils.WithUnixSetupScript(secretResolverPath, true),
					agentparams.WithSkipAPIKeyInConfig(), // api_key is already provided in the config
				),
			),
		)...),
	)

	err := s.Env().FakeIntake.Client().FlushServerAndResetAggregators()
	s.Require().NoError(err)

	service := fmt.Sprintf("tracegen-apikey-refresh-%s", s.transport)

	// Run Trace Generator
	s.T().Log("Starting Trace Generator.")
	defer waitTracegenShutdown(&s.Suite, s.Env().FakeIntake)
	shutdown := runTracegenDocker(s.Env().RemoteHost, service, tracegenCfg{transport: s.transport})
	defer shutdown()

	s.T().Log("Waiting for traces (apiKey1)")
	s.EventuallyWithTf(func(c *assert.CollectT) {
		testBasicTraces(c, service, s.Env().FakeIntake, s.Env().Agent.Client)
	}, 2*time.Minute, 10*time.Second, "Failed to find traces with basic properties")

	// update api_key
	s.T().Log("Updating the api key")
	secretClient.SetSecret("api_key", apiKey2)

	// trigger a refresh of the core-agent secrets
	s.T().Log("Refreshing core-agent secrets")
	secretRefreshOutput := s.Env().Agent.Client.Secret(agentclient.WithArgs([]string{"refresh"}))
	// ensure the api_key was refreshed, fail directly otherwise
	require.Contains(s.T(), secretRefreshOutput, "api_key")

	// wait enough time for API Key refresh on trace-agent
	time.Sleep(15 * time.Second)

	err = s.Env().FakeIntake.Client().FlushServerAndResetAggregators()
	s.Require().NoError(err)

	s.T().Log("Waiting for traces (apiKey2)")
	s.EventuallyWithTf(func(c *assert.CollectT) {
		testBasicTraces(c, service, s.Env().FakeIntake, s.Env().Agent.Client)
	}, 2*time.Minute, 10*time.Second, "Failed to find traces with basic properties")

	s.logJournal(true)
}
