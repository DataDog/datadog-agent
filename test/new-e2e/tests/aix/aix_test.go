// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package aix provides e2e tests for the Agent on a pre-existing AIX host
// (LOCAL_VM/LOCAL_USER/LOCAL_PORT, see byohost). The suites install the agent
// themselves and drive the host directly; the environment comes from a
// StaticStackProvisioner.
package aix

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	e2eos "github.com/DataDog/datadog-agent/test/e2e-framework/components/os"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/e2e"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/environments"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/provisioners/local/host/byohost"
)

// stablePackage is the latest published stable package, the default upgrade base.
const stablePackage = "https://dd-agent-aix.s3.amazonaws.com/stable/datadog-agent-7-latest.aix.ppc64.bff"

// aixProvisioner returns the suite options for the LOCAL_VM AIX host, skipping
// the test when the host is not configured.
func aixProvisioner(t *testing.T) e2e.SuiteOption {
	t.Helper()

	provisioner, ok := byohost.LocalVMProvisioner(t,
		byohost.WithDescriptor(e2eos.AixDefault),
		byohost.WithLocalBridgedFakeintake(),
	)
	if !ok {
		t.Skip("LOCAL_VM is not set")
	}
	return e2e.WithProvisioner(provisioner)
}

func agentPackage(t *testing.T) string {
	t.Helper()

	pkg := os.Getenv("AIX_AGENT_PACKAGE")
	require.NotEmpty(t, pkg, "AIX_AGENT_PACKAGE is not set")
	return pkg
}

// TestAixSuite installs the package under test and exercises the agent.
func TestAixSuite(t *testing.T) {
	// no t.Parallel(): the suites install an agent on a shared host
	e2e.Run(t, &aixSuite{}, aixProvisioner(t))
}

type aixSuite struct {
	e2e.BaseSuite[environments.Host]
}

func (s *aixSuite) SetupSuite() {
	s.BaseSuite.SetupSuite()
	installAgent(s.T(), s.Env(), s.Env().FakeIntake.URL, agentPackage(s.T()), false)
}

func (s *aixSuite) TestAgentStatus() {
	status, err := s.Env().Agent.Client.StatusWithError()
	require.NoError(s.T(), err)

	assert.Contains(s.T(), status.Content, "Running", "agent should be running")
	assert.Contains(s.T(), s.Env().Agent.Client.Version(), "7.", "agent version should be reported")
}

func (s *aixSuite) TestCoreChecksRun() {
	status, err := s.Env().Agent.Client.StatusWithError()
	require.NoError(s.T(), err)

	// the AIX package ships default configs for the core checks
	for _, checkName := range []string{"cpu", "memory", "disk"} {
		assert.Contains(s.T(), status.Content, checkName, "check %s should be scheduled", checkName)
	}
}

func (s *aixSuite) TestMetricsInFakeintake() {
	s.EventuallyWithT(func(c *assert.CollectT) {
		metrics, err := s.Env().FakeIntake.Client().FilterMetrics("system.cpu.user")
		if err != nil {
			c.Errorf("filtering metrics: %v", err)
			return
		}
		if !assert.GreaterOrEqual(c, len(metrics), 1, "no system.cpu.user metric received") {
			names, _ := s.Env().FakeIntake.Client().GetMetricNames()
			c.Errorf("metrics received so far: %v", names)
		}
	}, 2*time.Minute, 15*time.Second, "system.cpu.user metrics should arrive in fakeintake")
}

func (s *aixSuite) TestHostname() {
	// the agent resolves its hostname from the host; the provisioner does not set one
	assert.NotEmpty(s.T(), s.Env().Agent.Client.Hostname(), "agent should resolve a hostname")
}

// TestConfigChange updates the agent configuration directly: write datadog.yaml,
// restart the agent, assert the change took effect.
func (s *aixSuite) TestConfigChange() {
	const hostnameOverride = "aix-config-change-test"

	configFolder, err := s.Env().RemoteHost.GetAgentConfigFolder()
	require.NoError(s.T(), err)
	_, err = s.Env().RemoteHost.WriteFile(configFolder+"/datadog.yaml", []byte(
		"api_key: 00000000000000000000000000000000\ndd_url: "+s.Env().FakeIntake.URL+"\nhostname: "+hostnameOverride+"\n"))
	require.NoError(s.T(), err)

	require.NoError(s.T(), s.Env().Agent.Client.Restart())

	s.EventuallyWithT(func(c *assert.CollectT) {
		assert.Equal(c, hostnameOverride, s.Env().Agent.Client.Hostname())
	}, 1*time.Minute, 5*time.Second, "hostname change should be applied after restart")
}

// TestAixUpgradeSuite installs AIX_BASE_PACKAGE (the latest stable by default),
// then upgrades to AIX_AGENT_PACKAGE in place.
func TestAixUpgradeSuite(t *testing.T) {
	e2e.Run(t, &aixUpgradeSuite{}, aixProvisioner(t))
}

type aixUpgradeSuite struct {
	e2e.BaseSuite[environments.Host]
}

func (s *aixUpgradeSuite) SetupSuite() {
	s.BaseSuite.SetupSuite()

	base := os.Getenv("AIX_BASE_PACKAGE")
	if base == "" {
		base = stablePackage
	}
	installAgent(s.T(), s.Env(), s.Env().FakeIntake.URL, base, false)
}

func (s *aixUpgradeSuite) TestUpgrade() {
	require.NotEmpty(s.T(), s.Env().Agent.Client.Version(), "base agent should be running")

	baseVersion := s.Env().Agent.Client.Version()
	installAgent(s.T(), s.Env(), s.Env().FakeIntake.URL, agentPackage(s.T()), true)

	s.EventuallyWithT(func(c *assert.CollectT) {
		assert.NotEqual(c, baseVersion, s.Env().Agent.Client.Version(), "agent should be upgraded")
	}, 2*time.Minute, 10*time.Second, "agent should run the upgraded version")

	s.EventuallyWithT(func(c *assert.CollectT) {
		metrics, err := s.Env().FakeIntake.Client().FilterMetrics("system.cpu.user")
		if err != nil {
			c.Errorf("filtering metrics: %v", err)
			return
		}
		assert.GreaterOrEqual(c, len(metrics), 1, "no metrics after the upgrade")
	}, 2*time.Minute, 15*time.Second, "metrics should flow after the upgrade")
}

// TestAixUninstallSuite installs the package under test and uninstalls it.
func TestAixUninstallSuite(t *testing.T) {
	e2e.Run(t, &aixUninstallSuite{}, aixProvisioner(t))
}

type aixUninstallSuite struct {
	e2e.BaseSuite[environments.Host]
}

func (s *aixUninstallSuite) SetupSuite() {
	s.BaseSuite.SetupSuite()
	installAgent(s.T(), s.Env(), s.Env().FakeIntake.URL, agentPackage(s.T()), false)
}

func (s *aixUninstallSuite) TestUninstall() {
	require.True(s.T(), s.Env().Agent.Client.IsReady(), "agent should run before the uninstall")

	uninstallAgent(s.T(), s.Env())

	// the package and its files are gone
	out, err := s.Env().RemoteHost.Execute("lslpp -l datadog-agent 2>&1; echo rc=$?")
	require.NoError(s.T(), err)
	assert.True(s.T(), strings.Contains(out, "rc=1"), "datadog-agent should not be installed: %s", out)
	exists, err := s.Env().RemoteHost.FileExists("/opt/datadog-agent/bin/agent/agent")
	require.NoError(s.T(), err)
	assert.False(s.T(), exists, "the agent binary should be removed")
}
