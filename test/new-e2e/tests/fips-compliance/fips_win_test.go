// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2024-present Datadog, Inc.

package fipscompliance

import (
	"fmt"
	"path/filepath"
	"time"

	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/agentparams"
	"github.com/DataDog/datadog-agent/test/e2e-framework/scenarios/aws/ec2/windows"

	"github.com/DataDog/datadog-agent/test/e2e-framework/components/windows/fipsmode"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/e2e"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/environments"
	awsHostWindows "github.com/DataDog/datadog-agent/test/e2e-framework/testing/provisioners/aws/host/windows"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/utils/e2e/client"
	fakeintakeclient "github.com/DataDog/datadog-agent/test/fakeintake/client"
	windowsCommon "github.com/DataDog/datadog-agent/test/new-e2e/tests/windows/common"
	windowsAgent "github.com/DataDog/datadog-agent/test/new-e2e/tests/windows/common/agent"

	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type windowsVMSuite struct {
	e2e.BaseSuite[environments.WindowsHost]

	installPath string
}

// TestWindowsVM tests that the FIPS Agent can report metrics to the fakeintake
func TestWindowsVM(t *testing.T) {
	suiteParams := []e2e.SuiteOption{e2e.WithProvisioner(awsHostWindows.Provisioner(
		awsHostWindows.WithRunOptions(
			windows.WithFIPSModeOptions(fipsmode.WithFIPSModeEnabled()),
			windows.WithAgentOptions(
				// Use FIPS Agent package
				agentparams.WithFlavor(agentparams.FIPSFlavor),
				// Install custom check that reports the FIPS mode of Python
				// TODO ADXT-881: Need forward slashes to workaround test-infra bug
				agentparams.WithFile(
					`C:/ProgramData/Datadog/checks.d/e2e_fips_test.py`,
					fipsTestCheck,
					false,
				),
				agentparams.WithFile(
					`C:/ProgramData/Datadog/conf.d/e2e_fips_test.yaml`,
					`
init_config:
instances: [{}]
`,
					false,
				),
			),
		),
	))}

	e2e.Run(t, &windowsVMSuite{}, suiteParams...)
}

func (s *windowsVMSuite) SetupSuite() {
	s.BaseSuite.SetupSuite()
	// SetupSuite needs to defer s.CleanupOnSetupFailure() if what comes after BaseSuite.SetupSuite() can fail.
	defer s.CleanupOnSetupFailure()

	host := s.Env().RemoteHost
	var err error

	s.installPath, err = windowsAgent.GetInstallPathFromRegistry(host)
	s.Require().NoError(err)
}

// TestVersionCommands tests that the version command for each of the Agent binaries
// works when FIPS mode is enabled.
func (s *windowsVMSuite) TestVersionCommands() {
	host := s.Env().RemoteHost

	windowsCommon.EnableFIPSMode(host)
	s.Run("System FIPS Enabled", func() {
		s.testAgentBinaries(func(executable string) {
			var err error
			_, err = s.execAgentCommand(executable, "version")
			s.Assert().NoError(err)
		})
	})
}

// TestAgentStatusOutput tests that the Agent status command reports the correct FIPS mode status
func (s *windowsVMSuite) TestAgentStatusOutput() {
	host := s.Env().RemoteHost

	s.Run("status command", func() {
		// The FIPS 140-3 module is embedded in the binaries and enabled by
		// default, whatever the system FIPS policy the old CNG backend followed.
		status, err := s.execAgentCommand("agent.exe", "status")
		require.NoError(s.T(), err)
		assert.Contains(s.T(), status, "FIPS Mode: enabled")
	})

	s.Run("status command with fips140 disabled", func() {
		t := s.T()
		// GODEBUG=fips140=off is the runtime opt-out, evaluated at process init.
		// The status command reads the mode from the running agent over IPC, so
		// the variable must be set on the service and the service restarted.
		svcKey := `HKLM:\SYSTEM\CurrentControlSet\Services\datadogagent`
		err := windowsCommon.SetServiceEnvironment(host, "datadogagent", map[string]string{"GODEBUG": "fips140=off"})
		require.NoError(t, err)
		t.Cleanup(func() {
			// Restore the default service environment and FIPS-enabled state for
			// the later tests; suite.Run has restored the parent T by cleanup time.
			_ = windowsCommon.DeleteRegistryValue(host, svcKey, "Environment")
			_ = windowsCommon.StopService(host, "datadogagent")
			_ = windowsCommon.StartService(host, "datadogagent")
		})

		err = windowsCommon.StopService(host, "datadogagent")
		require.NoError(t, err)
		err = windowsCommon.StartService(host, "datadogagent")
		require.NoError(t, err)
		status, err := s.execAgentCommand("agent.exe", "status")
		require.NoError(t, err)
		assert.Contains(t, status, "FIPS Mode: disabled")
	})
}

// TestReportsFIPSStatusMetrics tests that the custom check from our fixtures
// is able to report metrics while in FIPS mode. These metric values are based
// on the status of Python's FIPS mode.
func (s *windowsVMSuite) TestReportsFIPSStatusMetrics() {
	host := s.Env().RemoteHost
	// Restart the Agent and reset the aggregator to ensure the metrics are fresh
	// with FIPS mode enabled.
	err := windowsCommon.StopService(host, "datadogagent")
	require.NoError(s.T(), err)
	err = s.Env().FakeIntake.Client().FlushServerAndResetAggregators()
	require.NoError(s.T(), err)
	err = windowsCommon.EnableFIPSMode(host)
	require.NoError(s.T(), err)
	err = windowsCommon.StartService(host, "datadogagent")
	require.NoError(s.T(), err)

	s.EventuallyWithT(func(c *assert.CollectT) {
		metrics, err := s.Env().FakeIntake.Client().FilterMetrics("e2e.fips_mode", fakeintakeclient.WithMetricValueHigherThan(0))
		assert.NoError(c, err)
		assert.Greater(c, len(metrics), 0, "no 'e2e.fips_mode' with value higher than 0 yet")

		metrics, err = s.Env().FakeIntake.Client().FilterMetrics("e2e.fips_dll_loaded", fakeintakeclient.WithMetricValueHigherThan(0))
		assert.NoError(c, err)
		assert.Greater(c, len(metrics), 0, "no 'e2e.fips_dll_loaded' with value higher than 0 yet")

		metrics, err = s.Env().FakeIntake.Client().FilterMetrics("e2e.fips_cryptography", fakeintakeclient.WithMetricValueHigherThan(0))
		assert.NoError(c, err)
		assert.Greater(c, len(metrics), 0, "no 'e2e.fips_cryptography' with value higher than 0 yet")

		metrics, err = s.Env().FakeIntake.Client().FilterMetrics("e2e.fips_ssl", fakeintakeclient.WithMetricValueHigherThan(0))
		assert.NoError(c, err)
		assert.Greater(c, len(metrics), 0, "no 'e2e.fips_ssl' with value higher than 0 yet")
	}, 5*time.Minute, 10*time.Second)
}

// testAgentBinaries runs a subtest for each of the Agent binaries in the install path
func (s *windowsVMSuite) testAgentBinaries(subtest func(executable string)) {
	executables := []string{"agent.exe", "agent/system-probe.exe", "agent/trace-agent.exe",
		"agent/process-agent.exe", "agent/security-agent.exe"}
	for _, executable := range executables {
		s.Run(executable, func() {
			subtest(executable)
		})
	}
}

func (s *windowsVMSuite) execAgentCommand(executable, command string, options ...client.ExecuteOption) (string, error) {
	host := s.Env().RemoteHost
	s.Require().NotEmpty(s.installPath)

	agentPath := filepath.Join(s.installPath, "bin", executable)
	cmd := fmt.Sprintf(`& "%s" %s`, agentPath, command)
	return host.Execute(cmd, options...)
}
