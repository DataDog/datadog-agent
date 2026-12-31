// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package privateactionrunner

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/dockeragentparams"
	scendocker "github.com/DataDog/datadog-agent/test/e2e-framework/scenarios/aws/ec2docker"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/e2e"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/environments"
	awsdocker "github.com/DataDog/datadog-agent/test/e2e-framework/testing/provisioners/aws/docker"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/runner"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/runner/parameters"
)

const (
	parSplitAgentContainer = "datadog-agent"
	parSplitS6Container    = "datadog-agent-s6"
)

type dockerPARSplitSuite struct {
	e2e.BaseSuite[environments.DockerHost]

	signingKey testSigningKey
}

func TestDockerPARSplitSuite(t *testing.T) {
	t.Parallel()
	urn, privateKey := GenerateTestRunnerIdentity(t)
	suite := &dockerPARSplitSuite{
		signingKey: generateTestSigningKey(t, "docker-runner-key"),
	}

	e2e.Run(t, suite, e2e.WithProvisioner(awsdocker.Provisioner(
		awsdocker.WithRunOptions(scendocker.WithAgentOptions(
			dockeragentparams.WithAgentServiceEnvVariable("DD_PRIVATE_ACTION_RUNNER_ENABLED", pulumi.String("true")),
			dockeragentparams.WithAgentServiceEnvVariable("DD_PRIVATE_ACTION_RUNNER_SPLIT_ENABLED", pulumi.String("true")),
			dockeragentparams.WithAgentServiceEnvVariable("DD_PM_SOCKET_PATH", pulumi.String("/opt/datadog-agent/run/dd-procmgrd.sock")),
			dockeragentparams.WithAgentServiceEnvVariable("DD_PRIVATE_ACTION_RUNNER_SELF_ENROLL", pulumi.String("false")),
			dockeragentparams.WithAgentServiceEnvVariable("DD_HOSTNAME", pulumi.String("par-split-docker-e2e")),
			dockeragentparams.WithAgentServiceEnvVariable("DD_PRIVATE_ACTION_RUNNER_URN", pulumi.String(urn)),
			dockeragentparams.WithAgentServiceEnvVariable("DD_PRIVATE_ACTION_RUNNER_PRIVATE_KEY", pulumi.String(privateKey)),
			dockeragentparams.WithAgentServiceEnvVariable("DD_PRIVATE_ACTION_RUNNER_ACTIONS_ALLOWLIST", pulumi.String(runCommandAction)),
			dockeragentparams.WithAgentServiceEnvVariable("DD_PRIVATE_ACTION_RUNNER_RESTRICTED_SHELL_ALLOWED_COMMANDS", pulumi.String(`["rshell:echo"]`)),
			dockeragentparams.WithAgentServiceEnvVariable("DD_INTERNAL_PAR_USE_DD_URL_FOR_OPMS", pulumi.String("true")),
		)),
	)))
}

// BeforeTest removes any leftover fallback container and ensures the provisioned Agent
// is running, so retries or interrupted runs on the same host start from a clean state.
func (s *dockerPARSplitSuite) BeforeTest(suiteName, testName string) {
	s.BaseSuite.BeforeTest(suiteName, testName)
	s.Env().RemoteHost.MustExecute("docker rm -fv " + parSplitS6Container + " >/dev/null 2>&1 || true")
	s.Env().RemoteHost.MustExecute("docker start " + parSplitAgentContainer)
}

func (s *dockerPARSplitSuite) TestAllInOneTopologyExecutesTask() {
	s.runSplitTask(parSplitAgentContainer, "dd-procmgrd")
}

// Keeps the s6 path covered while ENTRYPOINT=s6-all-in-one is supported.
func (s *dockerPARSplitSuite) TestS6AllInOneTopologyExecutesTask() {
	t := s.T()
	// Preserve the counters of the Agent that TestAllInOneTopologyExecutesTask exercised before
	// stopping it, since the restart resets them.
	coverageEnabled, _ := runner.GetProfile().ParamStore().GetBoolWithDefault(parameters.CoveragePipeline, false)
	coverageDir, _ := runner.GetProfile().ParamStore().GetWithDefault(parameters.CoverageOutDir, "")
	if coverageEnabled && coverageDir != "" {
		assert.NoError(t, s.SaveCoverage(coverageDir), "save coverage before stopping the Agent")
	}
	// Register restoration before stopping so a mid-stop SSH failure still restarts the Agent.
	// Use defer rather than t.Cleanup so a restart readiness failure happens before
	// BaseSuite.AfterTest checks t.Failed() for diagnostics and skip-delete-on-failure.
	defer func() {
		s.Env().RemoteHost.MustExecuteOn(t, "docker start "+parSplitAgentContainer)
		// docker start returns before the Agent serves its API, which coverage collection
		// calls during suite teardown. Polling agent status directly keeps its stderr in the
		// failure message.
		require.EventuallyWithT(t, func(c *assert.CollectT) {
			_, stderr, err := s.Env().Docker.Client.ExecuteCommandStdoutStdErr(parSplitAgentContainer, "agent", "status")
			require.NoError(c, err, stderr)
		}, 2*time.Minute, 2*time.Second, "Agent in %s should be ready after restart", parSplitAgentContainer)
	}()
	// Both containers share one runner URN, so only one may poll fakeintake.
	s.Env().RemoteHost.MustExecute("docker stop " + parSplitAgentContainer)

	defer func() {
		if t.Failed() {
			logs, err := s.Env().RemoteHost.Execute("docker logs --tail 200 " + parSplitS6Container + " 2>&1")
			if err != nil {
				t.Logf("failed to collect logs for %s: %v\n%s", parSplitS6Container, err, logs)
			} else {
				t.Logf("%s logs:\n%s", parSplitS6Container, logs)
			}
		}
		s.Env().RemoteHost.MustExecuteOn(t, "docker rm -fv "+parSplitS6Container+" >/dev/null 2>&1 || true")
	}()
	// The env file keeps the suite's API key and runner key out of the command line. A container
	// left by an interrupted earlier run is removed first, so the fixed name does not collide.
	s.Env().RemoteHost.MustExecute(fmt.Sprintf(`bash -s <<'EOS'
set -euo pipefail
env_file=$(mktemp)
trap 'rm -f "$env_file"' EXIT
docker inspect -f '{{range .Config.Env}}{{println .}}{{end}}' %[1]s >"$env_file"
image=$(docker inspect -f '{{.Config.Image}}' %[1]s)
docker rm -fv %[2]s >/dev/null 2>&1 || true
docker run -d --name %[2]s --env-file "$env_file" -e ENTRYPOINT=s6-all-in-one "$image"
EOS
`, parSplitAgentContainer, parSplitS6Container))

	s.runSplitTask(parSplitS6Container, "s6-svscan")
}

func (s *dockerPARSplitSuite) runSplitTask(container, mainComm string) {
	client := s.Env().FakeIntake.Client()
	s.Require().NoError(client.FlushPAR())
	s.waitForContainerProcessState(container, parControlProcess, "Running", 2*time.Minute)
	// pid: host makes a PID 1 check meaningless. .State.Pid is the host PID.
	pid := strings.TrimSpace(s.Env().RemoteHost.MustExecute(
		"docker inspect -f '{{.State.Pid}}' " + container))
	comm := strings.TrimSpace(s.Env().RemoteHost.MustExecute("cat /proc/" + pid + "/comm"))
	s.Equal(mainComm, comm, "unexpected main process in %s", container)
	_, stderr, err := s.Env().Docker.Client.ExecuteCommandStdoutStdErr(container, "/par-probe.sh")
	s.Require().NoError(err, stderr)

	s.Require().EventuallyWithT(func(c *assert.CollectT) {
		count, err := client.GetPARDequeueCount()
		require.NoError(c, err)
		require.Greater(c, count, 0, "par-control should poll fakeintake")
	}, 2*time.Minute, 2*time.Second)

	s.Require().NoError(client.RCAddConfig("", runnerKeysRCProduct, s.signingKey.id, s.signingKey.id, s.signingKey.config))
	setPARTaskSigningKey(s.T(), client, s.signingKey)
	taskID := uuid.New().String()
	s.Require().NoError(client.EnqueuePARTask(taskID, runCommandAction, map[string]interface{}{
		"command":         "echo par-split-docker-e2e",
		"allowedCommands": []string{"rshell:echo"},
	}))
	s.waitForContainerProcessState(container, parExecutorProcess, "Running", 2*time.Minute)
	// Publish updates until the cold executor's RC subscription receives the key.
	s.Require().EventuallyWithT(func(c *assert.CollectT) {
		require.NoError(c, client.RCAddConfig("", runnerKeysRCProduct, s.signingKey.id, s.signingKey.id, s.signingKey.config))
		result, err := client.GetPARTaskResult(taskID, 2*time.Second)
		require.NoError(c, err)
		require.True(c, result.Success, "split PAR action failed: %+v", result)
		require.Equal(c, 0, rshellExitCode(s.T(), result), "unexpected rshell result: %+v", result)
		require.Contains(c, result.Outputs["stdout"], "par-split-docker-e2e")
	}, 2*time.Minute, 2*time.Second)
}

func (s *dockerPARSplitSuite) waitForContainerProcessState(container, process, state string, timeout time.Duration) {
	s.T().Helper()
	s.Require().EventuallyWithT(func(c *assert.CollectT) {
		stdout, stderr, err := s.Env().Docker.Client.ExecuteCommandStdoutStdErr(
			container,
			procmgrCLI, "describe", process,
		)
		require.NoError(c, err, stderr)
		require.Contains(c, strings.ReplaceAll(stdout, " ", ""), "State:"+state)
	}, timeout, 2*time.Second, "%s in %s should become %s", process, container, state)
}
