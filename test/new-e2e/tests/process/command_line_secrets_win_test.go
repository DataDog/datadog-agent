// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package process

import (
	"crypto/rand"
	_ "embed"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/agentparams"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/os"
	"github.com/DataDog/datadog-agent/test/e2e-framework/scenarios/aws/ec2"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/e2e"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/environments"
	awshost "github.com/DataDog/datadog-agent/test/e2e-framework/testing/provisioners/aws/host"
)

//go:embed fixtures/stop_process_tree.ps1
var stopProcessTreeScript string

// Keep this regression independent of the Defender, Chocolatey, and DiskSpd
// setup used by windowsTestSuite: it needs only the Agent and fakeintake.
type windowsCommandLineSecretsSuite struct {
	e2e.BaseSuite[environments.Host]
}

func TestWindowsCommandLineSecrets(t *testing.T) {
	t.Parallel()
	e2e.Run(t, &windowsCommandLineSecretsSuite{},
		e2e.WithProvisioner(awshost.Provisioner(
			awshost.WithRunOptions(
				ec2.WithEC2InstanceOptions(ec2.WithOS(os.WindowsServerDefault)),
				ec2.WithAgentOptions(agentparams.WithAgentConfig(processCheckConfigStr)),
			),
		)),
	)
}

func (s *windowsCommandLineSecretsSuite) TestCommandLineSecretsNotLogged() {
	t := s.T()
	require.NoError(t, s.Env().FakeIntake.Client().FlushServerAndResetAggregators())

	// Retries reuse the host and its logs, so isolate this attempt from earlier markers.
	fakeSecret := "e2edummytoken" + rand.Text()
	const scriptPath = `C:\TestFolder\cmdline-secrets-sleeper.cmd`
	host := s.Env().RemoteHost
	host.MustExecute(`New-Item -ItemType Directory -Force -Path C:\TestFolder | Out-Null`)
	t.Cleanup(func() {
		_, err := host.Execute(fmt.Sprintf(`Remove-Item -Force -ErrorAction SilentlyContinue '%s'`, scriptPath))
		assert.NoError(t, err)
	})
	host.MustExecute(fmt.Sprintf(`Set-Content -Path '%s' -Value '@ping -n 900 127.0.0.1 > nul'`, scriptPath))

	// CIM preserves the nested cmd.exe quotes and starts a process that outlives
	// the SSH command. Keep it alive across multiple process-check runs.
	cmdline := `cmd.exe /c ""` + scriptPath + `" --auth PAT --token ` + fakeSecret + `"`
	out := host.MustExecute(fmt.Sprintf(`Invoke-CimMethod -ClassName Win32_Process -MethodName Create -Arguments @{CommandLine='%s'} | Select-Object ReturnValue, ProcessId | ConvertTo-Json -Compress`, cmdline))
	var created struct {
		ReturnValue uint32
		ProcessID   int32
	}
	require.NoError(t, json.Unmarshal([]byte(out), &created))
	require.Zero(t, created.ReturnValue, "Win32_Process.Create failed")
	require.Positive(t, created.ProcessID)
	pid := created.ProcessID
	t.Cleanup(func() {
		_, err := host.Execute(fmt.Sprintf(`& { %s } -RootProcessId %d`, stopProcessTreeScript, pid))
		assert.NoError(t, err)
	})
	observed := host.MustExecute(fmt.Sprintf(`(Get-CimInstance Win32_Process -Filter 'ProcessId=%d').CommandLine`, pid))
	t.Logf("Test process command line: %s", strings.TrimSpace(observed))
	require.Equal(t, cmdline, strings.TrimSpace(observed))

	// A warning for this PID proves the installed Agent reached the failure
	// path; an empty log directory alone would not prove the fix.
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		warnings := host.MustExecuteOn(c, fmt.Sprintf(`Select-String -Path 'C:\ProgramData\Datadog\logs\process-agent.log' -SimpleMatch -Pattern 'pid:%d ' | Select-Object -ExpandProperty Line`, pid))
		assert.Contains(c, warnings, "unexpected quotes")
		assert.Contains(c, warnings, "exe:cmd.exe")
	}, 3*time.Minute, 10*time.Second)

	// Confirm process collection still forwards the same truncated arguments.
	// Wait for a payload before checking for the absence of the sentinel.
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		payloads, err := s.Env().FakeIntake.Client().GetProcesses()
		require.NoError(c, err)
		assertProcessPIDCollected(c, payloads, pid)
		for _, payload := range payloads {
			for _, proc := range payload.Processes {
				require.NotNil(c, proc)
				require.NotNil(c, proc.Command)
				for _, arg := range proc.Command.Args {
					assert.NotContains(c, arg, fakeSecret, "sentinel found in process payload for PID %d", proc.Pid)
				}
				if proc.Pid == pid {
					require.Len(c, proc.Command.Args, 2)
					assert.Equal(c, []string{"/c"}, proc.Command.Args[1:])
				}
			}
		}
	}, 3*time.Minute, 10*time.Second)

	count := host.MustExecute(fmt.Sprintf(`@(Get-ChildItem 'C:\ProgramData\Datadog\logs' -Recurse -File -ErrorAction Stop | Select-String -SimpleMatch -Pattern '%s' -ErrorAction Stop).Count`, fakeSecret))
	assert.Equal(t, "0", strings.TrimSpace(count), "sentinel found in Agent logs")
}
