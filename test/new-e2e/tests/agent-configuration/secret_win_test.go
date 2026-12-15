// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package agentconfiguration

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"path"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/agentparams"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/os"
	"github.com/DataDog/datadog-agent/test/e2e-framework/scenarios/aws/ec2"

	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/e2e"
	awshost "github.com/DataDog/datadog-agent/test/e2e-framework/testing/provisioners/aws/host"
	"github.com/DataDog/datadog-agent/test/new-e2e/tests/agent-configuration/secretsutils"
	windowsagent "github.com/DataDog/datadog-agent/test/new-e2e/tests/windows/common/agent"
)

//go:embed secret/fixtures/privileged-secret-backend.ps1
var privilegedSecretBackendScript string

//go:embed secret/fixtures/privileged-secret-command.ps1
var privilegedSecretCommandScript []byte

type secretWindowsRuntimeSuite struct {
	baseRuntimeSecretSuite
}

func TestSecretWindowsRuntimeSuite(t *testing.T) {
	t.Parallel()
	e2e.Run(t, &secretWindowsRuntimeSuite{}, e2e.WithProvisioner(awshost.Provisioner(
		awshost.WithRunOptions(ec2.WithEC2InstanceOptions(ec2.WithOS(os.WindowsServerDefault), ec2.WithInternetAccess())),
	)))
}

func (v *secretWindowsRuntimeSuite) testSecretRuntimeHostname(wrapperDirectory string) {
	config := `secret_backend_command: ` + wrapperDirectory + `\wrapper.bat
secret_backend_arguments:
  - '` + wrapperDirectory + `'
hostname: ENC[hostname]`

	agentParams := []func(*agentparams.Params) error{
		agentparams.WithAgentConfig(config),
	}
	if strings.Contains(wrapperDirectory, "ProgramData") {
		agentParams = append(agentParams, secretsutils.WithWindowsSetupScriptNoPerms(wrapperDirectory+"/wrapper.bat")...)
	} else {
		agentParams = append(agentParams, secretsutils.WithWindowsSetupScript(wrapperDirectory+"/wrapper.bat", false)...)
	}

	secretClient := secretsutils.NewClient(v.T(), v.Env().RemoteHost, wrapperDirectory)
	secretClient.SetSecret("hostname", "e2e.test")

	v.UpdateEnv(
		awshost.Provisioner(
			awshost.WithRunOptions(
				ec2.WithEC2InstanceOptions(ec2.WithOS(os.WindowsServerDefault), ec2.WithInternetAccess()),
				ec2.WithAgentOptions(agentParams...),
			),
		),
	)

	assert.EventuallyWithT(v.T(), func(t *assert.CollectT) {
		checks, err := v.Env().FakeIntake.Client().GetCheckRun("datadog.agent.up")
		require.NoError(t, err)
		if assert.NotEmpty(t, checks) {
			assert.Equal(t, "e2e.test", checks[len(checks)-1].HostName)
		}
	}, 30*time.Second, 2*time.Second)
}

func (v *secretWindowsRuntimeSuite) TestSecretRuntimeHostname() {
	v.testSecretRuntimeHostname(`C:/TestFolder`)
}

func (v *secretWindowsRuntimeSuite) TestSecretRuntimeHostnameProgramData() {
	v.testSecretRuntimeHostname(`C:/ProgramData/DataDog/Test`)
}

// Keep the installed service and its token real: any SYSTEM caller of the
// secrets component must launch a backend accessible only to the service user.
func (v *secretWindowsRuntimeSuite) TestPrivilegedProcessResolvesSecrets() {
	t := v.T()
	host := v.Env().RemoteHost
	configRoot, err := windowsagent.GetConfigRootFromRegistry(host)
	require.NoError(t, err)
	installRoot, err := windowsagent.GetInstallPathFromRegistry(host)
	require.NoError(t, err)
	directory := path.Join(strings.ReplaceAll(configRoot, `\`, "/"), "privileged-secret-e2e")
	runner := path.Join(directory, "run-as-system.ps1")
	agentPath := path.Join(strings.ReplaceAll(installRoot, `\`, "/"), "bin/agent.exe")
	quote := func(value string) string { return "'" + strings.ReplaceAll(value, "'", "''") + "'" }
	setup := "& {\n" + privilegedSecretBackendScript + "\n} -Directory " + quote(directory)
	cleanup := "if (Test-Path -LiteralPath " + quote(runner) + ") { & " + quote(runner) +
		" -Directory " + quote(directory) + " -Cleanup }; " + setup + " -Cleanup"
	cleanupFixture := func(c *assert.CollectT) {
		_, err := host.Execute(cleanup)
		require.NoError(c, err)
	}
	t.Cleanup(func() {
		assert.EventuallyWithT(t, cleanupFixture, time.Minute, 2*time.Second,
			"remove privileged secret fixture after its processes exit")
	})
	require.EventuallyWithT(t, cleanupFixture, time.Minute, 2*time.Second)
	serviceSID, err := host.Execute(setup)
	require.NoError(t, err)
	serviceSID = strings.TrimSpace(serviceSID)
	require.NotEqual(t, "S-1-5-18", serviceSID, "the backend must run as a distinct service user")

	config := "api_key: aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\nhostname: ENC[privileged_hostname]\nsecret_backend_command: " +
		quote(path.Join(directory, "secret-backend.exe")) + "\n"
	_, err = host.WriteFile(path.Join(directory, "datadog.yaml"), []byte(config))
	require.NoError(t, err)
	_, err = host.WriteFile(runner, privilegedSecretCommandScript)
	require.NoError(t, err)
	_, err = host.Execute("& " + quote(runner) + " -Directory " + quote(directory) + " -AgentPath " + quote(agentPath) +
		" -ConfigPath " + quote(path.Join(strings.ReplaceAll(configRoot, `\`, "/"), "datadog.yaml")))
	require.NoError(t, err)

	var result struct {
		CallerSID string `json:"caller_sid"`
		AgentPID  int    `json:"agent_pid"`
		ExitCode  int    `json:"exit_code"`
		Error     string `json:"error"`
	}
	v.EventuallyWithT(func(c *assert.CollectT) {
		data, err := host.ReadFile(path.Join(directory, "result.json"))
		require.NoError(c, err)
		require.NoError(c, json.Unmarshal(data, &result))
	}, 90*time.Second, 2*time.Second)
	require.Empty(t, result.Error)
	stdout, err := host.ReadFile(path.Join(directory, "stdout.txt"))
	require.NoError(t, err)
	stderr, err := host.ReadFile(path.Join(directory, "stderr.txt"))
	require.NoError(t, err)
	require.Equal(t, "S-1-5-18", result.CallerSID)
	require.Positive(t, result.AgentPID)
	require.Zero(t, result.ExitCode, "Agent stdout: %s\nstderr: %s", stdout, stderr)
	var configs []json.RawMessage
	require.NoError(t, json.Unmarshal(stdout, &configs), "configcheck must finish after loading its own ENC[] configuration")
	calls, err := host.ReadFile(path.Join(directory, "calls.log"))
	require.NoError(t, err)
	require.Contains(t, string(calls), fmt.Sprintf("user=%s parent=%d:agent.exe", serviceSID, result.AgentPID))
	require.Contains(t, string(calls), `"privileged_hostname"`, "a backend version query must not satisfy the test")
}
