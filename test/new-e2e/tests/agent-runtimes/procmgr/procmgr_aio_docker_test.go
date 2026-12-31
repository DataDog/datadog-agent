// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package procmgr

import (
	"fmt"
	"path"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/e2e"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/environments"
	awsdocker "github.com/DataDog/datadog-agent/test/e2e-framework/testing/provisioners/aws/docker"
	"github.com/DataDog/datadog-agent/test/new-e2e/tests/agent-metric-pipelines/common"
)

const (
	aioAgentContainer = "datadog-agent"
	// Pin the CLI to the expected default socket path so a fallback cannot mask a wrong bind path.
	// Most helpers pass the socket explicitly, because docker exec does not see the entrypoint's
	// socket export.
	aioSocket = "/var/run/datadog-procmgrd/dd-procmgrd.sock"
	// Above the 90s default stop_timeout, so a SIGKILL means a hung shutdown.
	aioStopTimeoutSec = "120"
	// Any non-empty value passes 01-check-apikey.sh.
	aioThrowawayAPIKey = "0123456789abcdef0123456789abcdef"
	// A bare docker run has no hostname source, so the core agent needs DD_HOSTNAME.
	aioBareHostname = "aio-bare-container"

	// Prepended to PATH in TestCoreAgentInheritsCustomPATH.
	aioPathSentinel = "/opt/procmgr-e2e-path-sentinel"

	aioContInitMarker90 = "cont-init-marker-90-bash-sh"
	aioContInitMarker91 = "cont-init-marker-91-no-suffix"
	aioContInitMarker92 = "cont-init-marker-92-symlink-target"
	aioContInitMarker93 = "cont-init-marker-93-equals-in-name"

	// A name the image does not ship, so the entrypoint treats the directory as custom.
	aioCustomService        = "custom-keepalive"
	aioCustomServiceCwd     = "custom-service-cwd="
	aioCustomServiceStaged  = "/services/" + aioCustomService
	aioCustomServiceZero    = "custom-service-zero="
	aioCustomServiceRun     = "/services/" + aioCustomService + "/run"
	aioCustomServiceSibling = "custom-service-sibling=keepalive-sibling"
)

// aioContInitSetupScript creates the injected cont-init files in one remote
// shell. 92-linked is a symlink to the read-only mount path. The entrypoint
// copies every file before it runs any of them, so the link has to exist first.
const aioContInitSetupScript = `bash -s <<'EOS'
set -euo pipefail
dir=$(mktemp -d)
cat > "$dir/90-custom.sh" <<'EOF'
#!/bin/bash
echo ` + aioContInitMarker90 + `
EOF
chmod 0644 "$dir/90-custom.sh"
cat > "$dir/91-custom" <<'EOF'
#!/bin/sh
echo ` + aioContInitMarker91 + `
EOF
chmod 0644 "$dir/91-custom"
cat > "$dir/92-target" <<'EOF'
#!/bin/sh
echo ` + aioContInitMarker92 + `
EOF
chmod 0644 "$dir/92-target"
ln -s /mnt/ro/92-target "$dir/92-linked"
cat > "$dir/93-a=b" <<'EOF'
#!/bin/sh
echo ` + aioContInitMarker93 + `
EOF
chmod 0644 "$dir/93-a=b"
printf '%s\n' "$dir"
EOS
`

const aioCustomServiceSetupScript = `bash -s <<'EOS'
set -euo pipefail
dir=$(mktemp -d)
cat > "$dir/run" <<'EOF'
#!/bin/sh
echo "custom-service-cwd=$(pwd)"
echo "custom-service-zero=$0"
echo "custom-service-sibling=$(cat "$(dirname "$0")/sibling.txt")"
exec /bin/sleep 3600
EOF
echo keepalive-sibling > "$dir/sibling.txt"
# mktemp creates the directory 0700, which the entrypoint skips. Other users must be able to
# search it and read its files.
chmod 0755 "$dir"
chmod 0644 "$dir/sibling.txt"
chmod 0755 "$dir/run"
printf '%s\n' "$dir"
EOS
`

type procmgrAIODockerSuite struct {
	e2e.BaseSuite[environments.DockerHost]
}

// TestProcmgrAIODockerSuite runs the image without ENTRYPOINT, so _default starts dd-procmgrd.
func TestProcmgrAIODockerSuite(t *testing.T) {
	t.Parallel()
	e2e.Run(t, &procmgrAIODockerSuite{}, e2e.WithProvisioner(awsdocker.Provisioner()))
}

// BeforeTest starts the suite container again when an earlier test stopped it.
func (s *procmgrAIODockerSuite) BeforeTest(suiteName, testName string) {
	s.BaseSuite.BeforeTest(suiteName, testName)
	if s.containerStatus(s.T()) == "running" {
		return
	}
	s.Env().RemoteHost.MustExecute("docker start " + aioAgentContainer)
	s.waitForAgentRunning(s.T(), 3*time.Minute)
}

func (s *procmgrAIODockerSuite) TestSupervisorRunsTheAgent() {
	s.waitForAgentRunning(s.T(), 3*time.Minute)

	pid := strings.TrimSpace(s.Env().RemoteHost.MustExecute(
		"docker inspect -f '{{.State.Pid}}' " + aioAgentContainer))
	comm := strings.TrimSpace(s.Env().RemoteHost.MustExecute("cat /proc/" + pid + "/comm"))
	s.Equal("dd-procmgrd", comm, "the container's main process should be dd-procmgrd")

	logs := s.Env().RemoteHost.MustExecute("docker logs " + aioAgentContainer + " 2>&1")
	s.Contains(logs, "===== STARTING dd-procmgrd =====")

	s.EventuallyWithT(func(c *assert.CollectT) {
		metrics, err := s.Env().FakeIntake.Client().FilterMetrics("datadog.agent.running")
		require.NoError(c, err)
		assert.NotEmpty(c, metrics, "the supervised Agent has not reported yet")
	}, 3*time.Minute, 10*time.Second)

	s.requireAgentSupervisorTelemetry(s.T(), aioAgentContainer, "procmgr")
}

func (s *procmgrAIODockerSuite) TestDockerStopShutsDownGracefully() {
	s.waitForAgentRunning(s.T(), 3*time.Minute)
	s.cleanupStartAgentContainer(s.T())

	s.Env().RemoteHost.MustExecute("docker stop -t " + aioStopTimeoutSec + " " + aioAgentContainer)

	exitCode := strings.TrimSpace(s.Env().RemoteHost.MustExecute(
		"docker inspect -f '{{.State.ExitCode}}' " + aioAgentContainer))
	s.Equal("0", exitCode, "SIGTERM should stop dd-procmgrd cleanly, 137 means Docker had to SIGKILL it")

	logs := s.Env().RemoteHost.MustExecute("docker logs --tail 200 " + aioAgentContainer + " 2>&1")
	s.Contains(logs, "dd-procmgrd stopped (exit code 0)")
}

// exit_with_supervisor: dd-procmgrd stops the other children before exiting 137,
// so the container can outlive the signal.
func (s *procmgrAIODockerSuite) TestCoreAgentDeathEndsTheContainer() {
	s.waitForAgentRunning(s.T(), 3*time.Minute)
	agentPID := fieldValue(s.describeProcess(s.T(), "datadog-agent"), "PID")
	requireHostPID(s.T(), agentPID)
	// The graceful stop of a running sibling is what proves the supervisor shut it down.
	require.EventuallyWithT(s.T(), func(c *assert.CollectT) {
		assertField(c, s.describeProcess(c, "datadog-agent-trace"), "State", "Running")
	}, time.Minute, 2*time.Second)
	s.cleanupStartAgentContainer(s.T())

	// Suite host clock, same machine as dockerd. time.Now() here would be the Go process.
	since := strings.TrimSpace(s.Env().RemoteHost.MustExecute(`date -u '+%Y-%m-%dT%H:%M:%S.%NZ'`))
	// describe's PID is a host PID because the provisioner sets pid: host.
	s.Env().RemoteHost.MustExecute("sudo kill -9 " + agentPID)

	require.EventuallyWithT(s.T(), func(c *assert.CollectT) {
		assert.Equal(c, "exited", s.containerStatus(c))
	}, 2*time.Minute, 2*time.Second, "container should exit after the core agent is killed")

	exitCode := strings.TrimSpace(s.Env().RemoteHost.MustExecute(
		"docker inspect -f '{{.State.ExitCode}}' " + aioAgentContainer))
	s.Equal("137", exitCode)

	logs := s.Env().RemoteHost.MustExecute(
		"docker logs --since " + shSingleQuote(since) + " " + aioAgentContainer + " 2>&1")
	s.Contains(logs, "[datadog-agent] critical process ended, shutting down with exit code 137")
	s.Contains(logs, "[datadog-agent-trace] sending graceful stop (stop requested)")
	s.Contains(logs, "dd-procmgrd stopped (exit code 137)")
	s.NotContains(logs, "force-killing")
	s.NotContains(logs, "still running after force-kill, giving up")
}

// datadog-agent-trace is already Running: apm_config.enabled defaults to true.
func (s *procmgrAIODockerSuite) TestTraceCrashRestarts() {
	s.waitForAgentRunning(s.T(), 3*time.Minute)

	var pid string
	require.EventuallyWithT(s.T(), func(c *assert.CollectT) {
		out := s.describeProcess(c, "datadog-agent-trace")
		assertField(c, out, "State", "Running")
		pid = fieldValue(out, "PID")
		requireHostPID(c, pid)
	}, time.Minute, 2*time.Second)

	s.Env().RemoteHost.MustExecute("sudo kill -9 " + pid)

	require.EventuallyWithT(s.T(), func(c *assert.CollectT) {
		out := s.describeProcess(c, "datadog-agent-trace")
		assertField(c, out, "State", "Running")
		newPID := fieldValue(out, "PID")
		requireHostPID(c, newPID)
		assert.NotEqual(c, pid, newPID, "trace agent should come back with a different PID")
	}, time.Minute, 2*time.Second)

	s.Equal("running", s.containerStatus(s.T()))
	assertField(s.T(), s.describeProcess(s.T(), "datadog-agent"), "State", "Running")
}

// Stock image. Skipped is not Failed: the catalog skip reasons have to match.
func (s *procmgrAIODockerSuite) TestDisabledAuxStaysSkipped() {
	s.waitForAgentRunning(s.T(), 3*time.Minute)

	otel := s.describeProcess(s.T(), "datadog-agent-otel")
	assertField(s.T(), otel, "State", "Skipped")
	assertField(s.T(), otel, "Skip Reasons", "path_missing")

	s.Equal("running", s.containerStatus(s.T()))
	assertField(s.T(), s.describeProcess(s.T(), "datadog-agent"), "State", "Running")
}

// Stock image: the entrypoint marks ADP as supervised, so ADP serves DogStatsD without any setting.
func (s *procmgrAIODockerSuite) TestDataPlaneServesDogStatsDByDefault() {
	s.waitForAgentRunning(s.T(), 3*time.Minute)

	require.EventuallyWithT(s.T(), func(c *assert.CollectT) {
		assertField(c, s.describeProcess(c, "datadog-agent-data-plane"), "State", "Running")
	}, 2*time.Minute, 2*time.Second)
	common.AssertADPRunningDocker(s.T(), s.Env().RemoteHost, aioAgentContainer)
}

// When ADP does not start, the core Agent has to keep DogStatsD, or nothing serves UDP 8125.
func (s *procmgrAIODockerSuite) TestCoreAgentKeepsDogStatsDWithoutDataPlane() {
	image := s.agentImage(s.T())
	for _, tc := range []struct {
		name       string
		args       string
		skipReason string
	}{
		{"disabled", "-e DD_DATA_PLANE_ENABLED=false", "config_gate"},
		// The entrypoint must clear the marker the caller sets, because the down file holds ADP.
		// Without the marker the config gate closes too, so both reasons apply.
		{"down", "-e DOCKER_DD_DATA_PLANE_SUPERVISED=true -v /dev/null:/etc/services.d/data-plane/down:ro", "auto_start_false, config_gate"},
	} {
		s.Run(tc.name, func() {
			t := s.T()
			name := "aio-no-data-plane-" + tc.name
			s.removeContainerNowAndOnCleanup(t, name)
			t.Cleanup(func() {
				if t.Failed() {
					logs, err := s.Env().RemoteHost.Execute("docker logs --tail 200 " + shSingleQuote(name) + " 2>&1")
					t.Logf("container %s logs (err=%v):\n%s", name, err, logs)
				}
			})
			s.Env().RemoteHost.MustExecute(fmt.Sprintf(
				"docker run -d --name %s -e DD_API_KEY=%s -e DD_HOSTNAME=%s %s %s",
				shSingleQuote(name),
				shSingleQuote(aioThrowawayAPIKey),
				shSingleQuote(aioBareHostname),
				tc.args,
				shSingleQuote(image),
			))

			require.EventuallyWithT(t, func(c *assert.CollectT) {
				stdout, stderr, err := s.Env().Docker.Client.ExecuteCommandStdoutStdErr(
					name,
					"env", "DD_PM_SOCKET_PATH="+aioSocket, linuxCLIBin, "describe", "datadog-agent-data-plane",
				)
				require.NoError(c, err, stderr)
				assertField(c, stdout, "State", "Skipped")
				assertField(c, stdout, "Skip Reasons", tc.skipReason)

				sockets := s.Env().RemoteHost.MustExecuteOn(c,
					"docker exec "+shSingleQuote(name)+" ss -lnup 'sport = :8125'")
				assert.Contains(c, sockets, `(("agent",`, "the core Agent should own UDP 8125")
			}, 3*time.Minute, 2*time.Second)
		})
	}
}

// The image HEALTHCHECK interval is 30s, so a restart stays starting for at
// least one interval.
func (s *procmgrAIODockerSuite) TestHealthcheckReportsHealthy() {
	s.waitForAgentRunning(s.T(), 3*time.Minute)
	require.EventuallyWithT(s.T(), func(c *assert.CollectT) {
		_, stderr, err := s.Env().Docker.Client.ExecuteCommandStdoutStdErr(aioAgentContainer, "/probe.sh")
		require.NoError(c, err, stderr)
		status := strings.TrimSpace(s.Env().RemoteHost.MustExecuteOn(c,
			"docker inspect -f '{{.State.Health.Status}}' "+aioAgentContainer))
		assert.Equal(c, "healthy", status)
	}, 2*time.Minute, 5*time.Second)
}

// The entrypoint exports DD_PM_CONFIG_DIR and children must not inherit it.
// DD_PM_SOCKET_PATH is kept.
func (s *procmgrAIODockerSuite) TestCoreAgentInheritsDDEnv() {
	s.waitForAgentRunning(s.T(), 3*time.Minute)
	pid := fieldValue(s.describeProcess(s.T(), "datadog-agent"), "PID")
	requireHostPID(s.T(), pid)

	environ, stderr, err := s.Env().Docker.Client.ExecuteCommandStdoutStdErr(
		aioAgentContainer, "cat", "/proc/"+pid+"/environ")
	s.Require().NoError(err, stderr)
	s.True(environHas(environ, "DD_DD_URL"))
	s.Equal(aioSocket, environValue(environ, "DD_PM_SOCKET_PATH"))
	s.False(environHas(environ, "DD_PM_CONFIG_DIR"))

	// No shipped YAML pins PATH for the core Agent, so it must see the container PATH.
	containerPath, stderr, err := s.Env().Docker.Client.ExecuteCommandStdoutStdErr(
		aioAgentContainer, "printenv", "PATH")
	s.Require().NoError(err, stderr)
	s.NotEmpty(strings.TrimSpace(containerPath))
	s.Equal(strings.TrimSpace(containerPath), environValue(environ, "PATH"))
}

// The stock image PATH is too close to the PATH the catalog used to pin to tell the two
// apart, so this runs a container whose PATH has a sentinel entry in front and checks that
// the core Agent sees exactly that PATH.
func (s *procmgrAIODockerSuite) TestCoreAgentInheritsCustomPATH() {
	s.waitForAgentRunning(s.T(), 3*time.Minute)
	imagePath, stderr, err := s.Env().Docker.Client.ExecuteCommandStdoutStdErr(
		aioAgentContainer, "printenv", "PATH")
	s.Require().NoError(err, stderr)
	customPath := aioPathSentinel + ":" + strings.TrimSpace(imagePath)

	image := s.agentImage(s.T())
	name := fmt.Sprintf("aio-custom-path-%d", time.Now().UnixNano())
	t := s.T()
	// DD_HOSTNAME is required so agent run does not exit immediately when neither
	// /var/run/docker.sock nor EC2 IMDS is reachable from the bridge container.
	s.Env().RemoteHost.MustExecute(fmt.Sprintf(
		"docker create --name %s -e DD_API_KEY=%s -e DD_HOSTNAME=aio-custom-path-e2e -e PATH=%s %s",
		shSingleQuote(name),
		shSingleQuote(aioThrowawayAPIKey),
		shSingleQuote(customPath),
		shSingleQuote(image),
	))
	t.Cleanup(func() {
		if t.Failed() {
			if logs, err := s.Env().RemoteHost.Execute("docker logs --tail 200 " + shSingleQuote(name) + " 2>&1"); err == nil {
				t.Logf("logs for %s:\n%s", name, logs)
			}
		}
		s.Env().RemoteHost.MustExecuteOn(t, "docker rm -fv "+shSingleQuote(name))
	})
	s.Env().RemoteHost.MustExecute("docker start " + shSingleQuote(name))

	var pid string
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		stdout, stderr, err := s.Env().Docker.Client.ExecuteCommandStdoutStdErr(
			name,
			"env", "DD_PM_SOCKET_PATH="+aioSocket, linuxCLIBin, "describe", "datadog-agent",
		)
		require.NoError(c, err, stderr)
		assertField(c, stdout, "State", "Running")
		pid = fieldValue(stdout, "PID")
	}, 3*time.Minute, 2*time.Second, "datadog-agent should be Running under dd-procmgrd")
	requireHostPID(t, pid)

	environ, stderr, err := s.Env().Docker.Client.ExecuteCommandStdoutStdErr(
		name, "cat", "/proc/"+pid+"/environ")
	s.Require().NoError(err, stderr)
	s.Equal(customPath, environValue(environ, "PATH"))
}

// The :ro mount fails the entrypoint if cp stops following the symlink and
// chmod hits the target.
func (s *procmgrAIODockerSuite) TestCustomContInitRunsNonShAndSymlink() {
	dir := strings.TrimSpace(s.Env().RemoteHost.MustExecute(aioContInitSetupScript))
	s.Require().NotEmpty(dir)
	image := s.agentImage(s.T())
	name := "aio-cont-init-" + path.Base(dir)

	t := s.T()
	t.Cleanup(func() {
		s.Env().RemoteHost.MustExecuteOn(t, "rm -rf "+shSingleQuote(dir))
	})

	s.Env().RemoteHost.MustExecute(fmt.Sprintf(
		"docker create --name %s -e DD_API_KEY=%s -v %s:/etc/cont-init.d/90-custom.sh:ro -v %s:/etc/cont-init.d/91-custom:ro -v %s:/mnt/ro/92-target:ro -v %s:/etc/cont-init.d/93-a=b:ro %s",
		shSingleQuote(name),
		shSingleQuote(aioThrowawayAPIKey),
		shSingleQuote(dir+"/90-custom.sh"),
		shSingleQuote(dir+"/91-custom"),
		shSingleQuote(dir+"/92-target"),
		shSingleQuote(dir+"/93-a=b"),
		shSingleQuote(image),
	))
	t.Cleanup(func() {
		s.Env().RemoteHost.MustExecuteOn(t, "docker rm -fv "+shSingleQuote(name))
	})

	s.Env().RemoteHost.MustExecute(fmt.Sprintf(
		"tar -C %s -cf - 92-linked | docker cp - %s:/etc/cont-init.d",
		shSingleQuote(dir), shSingleQuote(name)))
	// Check the copied entry while the container is only created. A started container
	// can exit early, which would make docker exec fail for an unrelated reason.
	s.Env().RemoteHost.MustExecute(fmt.Sprintf(
		"docker cp %s:/etc/cont-init.d/92-linked - | tar -tvf - | grep -q -- '92-linked -> /mnt/ro/92-target'",
		shSingleQuote(name)))
	s.Env().RemoteHost.MustExecute("docker start " + shSingleQuote(name))

	require.EventuallyWithT(s.T(), func(c *assert.CollectT) {
		logs := s.Env().RemoteHost.MustExecuteOn(c, "docker logs "+shSingleQuote(name)+" 2>&1")
		assertLogLinesInOrder(c, logs,
			"===== RUNNING /etc/cont-init.d/90-custom.sh =====",
			aioContInitMarker90,
			"===== RUNNING /etc/cont-init.d/91-custom =====",
			aioContInitMarker91,
			"===== RUNNING /etc/cont-init.d/92-linked =====",
			aioContInitMarker92,
			// A "=" in the file name must not turn the path into an env assignment.
			"===== RUNNING /etc/cont-init.d/93-a=b =====",
			aioContInitMarker93,
			"===== STARTING dd-procmgrd =====",
		)
	}, 2*time.Minute, 2*time.Second)
}

// The with-contenv shebang needs S6_KEEP_ENV=1, or the hook fails before dd-procmgrd starts.
func (s *procmgrAIODockerSuite) TestContInitWithContenvHookRunsWhenS6KeepEnvIsZero() {
	image := s.agentImage(s.T())
	name := "aio-cont-init-with-contenv"
	dir := strings.TrimSpace(s.Env().RemoteHost.MustExecute(`bash -s <<'EOS'
set -euo pipefail
dir=$(mktemp -d)
cat > "$dir/90-with-contenv" <<'EOF'
#!/usr/bin/with-contenv sh
printf '%s' "$AIO_CONTENV_VALUE" > /fork-marker/value
EOF
chmod 0755 "$dir/90-with-contenv"
printf '%s\n' "$dir"
EOS
`))
	s.Require().NotEmpty(dir)

	t := s.T()
	t.Cleanup(func() {
		s.Env().RemoteHost.MustExecuteOn(t, "rm -rf "+shSingleQuote(dir))
	})
	s.removeContainerNowAndOnCleanup(t, name)
	s.Env().RemoteHost.MustExecute(fmt.Sprintf(
		"docker run -d --name %s -e DD_API_KEY=%s -e DD_HOSTNAME=%s -e S6_KEEP_ENV=0 -e AIO_CONTENV_VALUE=from-container -v %s:/etc/cont-init.d/90-with-contenv:ro -v %s:/fork-marker %s",
		shSingleQuote(name),
		shSingleQuote(aioThrowawayAPIKey),
		shSingleQuote(aioBareHostname),
		shSingleQuote(dir+"/90-with-contenv"),
		shSingleQuote(dir),
		shSingleQuote(image),
	))

	require.EventuallyWithT(t, func(c *assert.CollectT) {
		logs := s.Env().RemoteHost.MustExecuteOn(c, "docker logs "+shSingleQuote(name)+" 2>&1")
		assertLogLinesInOrder(c, logs,
			"===== RUNNING /etc/cont-init.d/90-with-contenv =====",
			"===== STARTING dd-procmgrd =====",
		)
	}, 2*time.Minute, 2*time.Second)

	value := s.Env().RemoteHost.MustExecute("cat " + shSingleQuote(dir+"/value"))
	s.Equal("from-container", strings.TrimSpace(value))
}

// The script writes script.ready before it sleeps, so the stop waits for it. Exit 143 means the
// TERM handler ran. Exit 137 means Docker's grace period expired.
func (s *procmgrAIODockerSuite) TestDockerStopDuringContInit() {
	image := s.agentImage(s.T())
	name := "aio-stop-during-cont-init"
	dir := strings.TrimSpace(s.Env().RemoteHost.MustExecute(`bash -s <<'EOS'
set -euo pipefail
dir=$(mktemp -d)
cat > "$dir/90-block" <<'EOF'
#!/bin/sh
grep '^SigIgn' /proc/self/status > /fork-marker/sigign
echo ready > /fork-marker/script.ready
exec /bin/sleep 300
EOF
chmod 0755 "$dir/90-block"
printf '%s\n' "$dir"
EOS
`))
	s.Require().NotEmpty(dir)

	t := s.T()
	t.Cleanup(func() {
		s.Env().RemoteHost.MustExecuteOn(t, "rm -rf "+shSingleQuote(dir))
	})
	s.removeContainerNowAndOnCleanup(t, name)
	s.Env().RemoteHost.MustExecute(fmt.Sprintf(
		"docker run -d --name %s -e DD_API_KEY=%s -e DD_HOSTNAME=%s -v %s:/etc/cont-init.d/90-block:ro -v %s:/fork-marker %s",
		shSingleQuote(name),
		shSingleQuote(aioThrowawayAPIKey),
		shSingleQuote(aioBareHostname),
		shSingleQuote(dir+"/90-block"),
		shSingleQuote(dir),
		shSingleQuote(image),
	))

	require.EventuallyWithT(t, func(c *assert.CollectT) {
		logs := s.Env().RemoteHost.MustExecuteOn(c, "docker logs "+shSingleQuote(name)+" 2>&1")
		assert.Contains(c, logs, "===== RUNNING /etc/cont-init.d/90-block =====")
		ready := s.Env().RemoteHost.MustExecuteOn(c, "test -f "+shSingleQuote(dir+"/script.ready")+" && echo yes || echo no")
		assert.Equal(c, "yes", strings.TrimSpace(ready))
	}, 2*time.Minute, 2*time.Second)

	// Scripts must start with the default SIGINT and SIGQUIT dispositions, not the ones bash
	// gives background jobs. Signals 2 (SIGINT) and 3 (SIGQUIT) are bits 1 and 2 (0x6) of SigIgn.
	sigIgn := strings.Fields(strings.TrimSpace(s.Env().RemoteHost.MustExecute("cat " + shSingleQuote(dir+"/sigign"))))
	s.Require().Len(sigIgn, 2, "expected 'SigIgn: <hex>' in /proc/self/status, got %v", sigIgn)
	s.Require().Equal("SigIgn:", sigIgn[0])
	mask, err := strconv.ParseUint(sigIgn[1], 16, 64)
	s.Require().NoError(err, "parse SigIgn hex mask %q", sigIgn[1])
	s.Equal(uint64(0), mask&0x6, "a cont-init script must not inherit ignored SIGINT or SIGQUIT (SigIgn=%s)", sigIgn[1])

	s.Env().RemoteHost.MustExecute("docker stop -t 20 " + shSingleQuote(name))
	exitCode := strings.TrimSpace(s.Env().RemoteHost.MustExecute(
		"docker inspect -f '{{.State.ExitCode}}' " + shSingleQuote(name)))
	logs := s.Env().RemoteHost.MustExecute("docker logs " + shSingleQuote(name) + " 2>&1")
	s.Equal("143", exitCode, "docker stop during cont-init should exit 143, not 137\n%s", logs)
}

// The entrypoint signals the script's process group, so a forked child gets TERM too.
func (s *procmgrAIODockerSuite) TestDockerStopDuringContInitKillsForkedChild() {
	image := s.agentImage(s.T())
	name := "aio-stop-during-cont-init-fork"
	dir := strings.TrimSpace(s.Env().RemoteHost.MustExecute(`bash -s <<'EOS'
set -euo pipefail
dir=$(mktemp -d)
cat > "$dir/90-block" <<'EOF'
#!/bin/sh
trap 'wait "$child"; exit 0' TERM
/bin/sh -c 'trap "echo term > /fork-marker/child.term; exit 0" TERM; echo ready > /fork-marker/child.ready; while :; do sleep 1; done' &
child=$!
wait "$child"
EOF
chmod 0755 "$dir/90-block"
printf '%s\n' "$dir"
EOS
`))
	s.Require().NotEmpty(dir)

	t := s.T()
	t.Cleanup(func() {
		s.Env().RemoteHost.MustExecuteOn(t, "rm -rf "+shSingleQuote(dir))
	})
	s.removeContainerNowAndOnCleanup(t, name)
	s.Env().RemoteHost.MustExecute(fmt.Sprintf(
		"docker run -d --name %s -e DD_API_KEY=%s -e DD_HOSTNAME=%s -v %s:/etc/cont-init.d/90-block:ro -v %s:/fork-marker %s",
		shSingleQuote(name),
		shSingleQuote(aioThrowawayAPIKey),
		shSingleQuote(aioBareHostname),
		shSingleQuote(dir+"/90-block"),
		shSingleQuote(dir),
		shSingleQuote(image),
	))

	require.EventuallyWithT(t, func(c *assert.CollectT) {
		logs := s.Env().RemoteHost.MustExecuteOn(c, "docker logs "+shSingleQuote(name)+" 2>&1")
		assert.Contains(c, logs, "===== RUNNING /etc/cont-init.d/90-block =====")
		ready := s.Env().RemoteHost.MustExecuteOn(c, "test -f "+shSingleQuote(dir+"/child.ready")+" && echo yes || echo no")
		assert.Equal(c, "yes", strings.TrimSpace(ready))
	}, 2*time.Minute, 2*time.Second)

	s.Env().RemoteHost.MustExecute("docker stop -t 20 " + shSingleQuote(name))
	exitCode := strings.TrimSpace(s.Env().RemoteHost.MustExecute(
		"docker inspect -f '{{.State.ExitCode}}' " + shSingleQuote(name)))
	logs := s.Env().RemoteHost.MustExecute("docker logs " + shSingleQuote(name) + " 2>&1")
	s.Equal("143", exitCode, "docker stop during a forked cont-init should exit 143\n%s", logs)
	term := s.Env().RemoteHost.MustExecute("cat " + shSingleQuote(dir+"/child.term") + " 2>/dev/null || echo missing")
	s.Equal("term", strings.TrimSpace(term), "the forked child should receive SIGTERM from the cont-init process group")
}

// The entrypoint keeps the 5 second SIGKILL watchdog until the group is empty. Exit 137 means
// Docker's own timeout won.
func (s *procmgrAIODockerSuite) TestDockerStopDuringContInitKillsTermIgnoringChild() {
	image := s.agentImage(s.T())
	name := "aio-stop-during-cont-init-ignore"
	dir := strings.TrimSpace(s.Env().RemoteHost.MustExecute(`bash -s <<'EOS'
set -euo pipefail
dir=$(mktemp -d)
cat > "$dir/90-block" <<'EOF'
#!/bin/sh
trap 'exit 0' TERM
/bin/sh -c 'trap "" TERM; echo ready > /fork-marker/child.ready; while :; do sleep 1; done' &
while :; do sleep 1; done
EOF
chmod 0755 "$dir/90-block"
printf '%s\n' "$dir"
EOS
`))
	s.Require().NotEmpty(dir)

	t := s.T()
	t.Cleanup(func() {
		s.Env().RemoteHost.MustExecuteOn(t, "rm -rf "+shSingleQuote(dir))
	})
	s.removeContainerNowAndOnCleanup(t, name)
	s.Env().RemoteHost.MustExecute(fmt.Sprintf(
		"docker run -d --name %s -e DD_API_KEY=%s -e DD_HOSTNAME=%s -v %s:/etc/cont-init.d/90-block:ro -v %s:/fork-marker %s",
		shSingleQuote(name),
		shSingleQuote(aioThrowawayAPIKey),
		shSingleQuote(aioBareHostname),
		shSingleQuote(dir+"/90-block"),
		shSingleQuote(dir),
		shSingleQuote(image),
	))

	require.EventuallyWithT(t, func(c *assert.CollectT) {
		logs := s.Env().RemoteHost.MustExecuteOn(c, "docker logs "+shSingleQuote(name)+" 2>&1")
		assert.Contains(c, logs, "===== RUNNING /etc/cont-init.d/90-block =====")
		ready := s.Env().RemoteHost.MustExecuteOn(c, "test -f "+shSingleQuote(dir+"/child.ready")+" && echo yes || echo no")
		assert.Equal(c, "yes", strings.TrimSpace(ready))
	}, 2*time.Minute, 2*time.Second)

	// Use Docker's default 10-second stop timeout and measure on the remote host so SSH latency
	// cannot satisfy the lower bound. Exit 143 proves the entrypoint's TERM handling finished
	// before Docker's 10-second timeout.
	elapsedStr := strings.TrimSpace(s.Env().RemoteHost.MustExecute(
		`bash -c 'SECONDS=0; docker stop "$1" >/dev/null && echo "$SECONDS"' _ ` + shSingleQuote(name)))
	elapsed, err := strconv.Atoi(elapsedStr)
	s.Require().NoError(err, "parse remote stop duration %q", elapsedStr)
	exitCode := strings.TrimSpace(s.Env().RemoteHost.MustExecute(
		"docker inspect -f '{{.State.ExitCode}}' " + shSingleQuote(name)))
	logs := s.Env().RemoteHost.MustExecute("docker logs " + shSingleQuote(name) + " 2>&1")
	s.Equal("143", exitCode, "docker stop during a TERM-ignoring cont-init child should exit 143\n%s", logs)
	s.GreaterOrEqual(elapsed, 4, "the watchdog should stay until it SIGKILLs the child")
}

// Containers can share one /var/run/datadog-procmgr-staging volume. Each launch stages cont-init into its own
// directory, so a second container neither removes the copies a first one still runs from nor
// leaves any behind itself. A noexec /tmp makes the entrypoint stage on the volume.
func (s *procmgrAIODockerSuite) TestSharedVolumeLaunchesStageContInitIndependently() {
	image := s.agentImage(s.T())
	dir := strings.TrimSpace(s.Env().RemoteHost.MustExecute(`bash -s <<'EOS'
set -euo pipefail
dir=$(mktemp -d)
cat > "$dir/90-block" <<'EOF'
#!/bin/sh
echo ready > /fork-marker/script.ready
exec /bin/sleep 300
EOF
chmod 0755 "$dir/90-block"
printf '%s\n' "$dir"
EOS
`))
	s.Require().NotEmpty(dir)
	suffix := path.Base(dir)
	volume := "aio-shared-s6-" + suffix
	first := "aio-shared-first-" + suffix
	second := "aio-shared-second-" + suffix

	t := s.T()
	t.Cleanup(func() {
		s.Env().RemoteHost.MustExecuteOn(t, "rm -rf "+shSingleQuote(dir))
	})
	// Registered before the containers, so it runs after their removal.
	t.Cleanup(func() {
		s.Env().RemoteHost.MustExecuteOn(t, "docker volume rm -f "+shSingleQuote(volume)+" >/dev/null 2>&1 || true")
	})
	s.removeContainerNowAndOnCleanup(t, first)
	s.removeContainerNowAndOnCleanup(t, second)

	s.Env().RemoteHost.MustExecute(fmt.Sprintf(
		"docker run -d --name %s --tmpfs /tmp:rw,noexec -e DD_API_KEY=%s -e DD_HOSTNAME=%s -v %s:/var/run/datadog-procmgr-staging -v %s:/etc/cont-init.d/90-block:ro -v %s:/fork-marker %s",
		shSingleQuote(first),
		shSingleQuote(aioThrowawayAPIKey),
		shSingleQuote(aioBareHostname),
		shSingleQuote(volume),
		shSingleQuote(dir+"/90-block"),
		shSingleQuote(dir),
		shSingleQuote(image),
	))
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		ready := s.Env().RemoteHost.MustExecuteOn(c, "test -f "+shSingleQuote(dir+"/script.ready")+" && echo yes || echo no")
		assert.Equal(c, "yes", strings.TrimSpace(ready))
	}, 2*time.Minute, 2*time.Second)
	stagedDirs := func(c require.TestingT, container string) []string {
		out := s.Env().RemoteHost.MustExecuteOn(c, fmt.Sprintf(
			"docker exec %s sh -c 'for d in /var/run/datadog-procmgr-staging/procmgr-cont-init.d.*; do [ -e \"$d\" ] && echo \"$d\"; done; true'",
			shSingleQuote(container)))
		return strings.Fields(out)
	}
	firstDirs := stagedDirs(t, first)
	s.Require().Len(firstDirs, 1, "the first container stages one directory while its script runs")

	s.Env().RemoteHost.MustExecute(fmt.Sprintf(
		"docker run -d --name %s --tmpfs /tmp:rw,noexec -e DD_API_KEY=%s -e DD_HOSTNAME=%s -v %s:/var/run/datadog-procmgr-staging %s",
		shSingleQuote(second),
		shSingleQuote(aioThrowawayAPIKey),
		shSingleQuote(aioBareHostname),
		shSingleQuote(volume),
		shSingleQuote(image),
	))
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		logs := s.Env().RemoteHost.MustExecuteOn(c, "docker logs "+shSingleQuote(second)+" 2>&1")
		assert.Contains(c, logs, "===== STARTING dd-procmgrd =====")
	}, 2*time.Minute, 2*time.Second)
	// Both containers see the one volume, so only the first one's directory may be left in it.
	s.Equal(firstDirs, stagedDirs(t, second), "the second container removes its own directory and no other")
	s.Equal(firstDirs, stagedDirs(t, first), "starting the second container must leave the first one's directory alone")
	s.Env().RemoteHost.MustExecute(fmt.Sprintf(
		"docker exec %s test -x %s", shSingleQuote(first), shSingleQuote(firstDirs[0]+"/90-block")))

	s.Env().RemoteHost.MustExecute("docker stop -t 60 " + shSingleQuote(second))
	s.Env().RemoteHost.MustExecute("docker stop -t 20 " + shSingleQuote(first))
	left := strings.TrimSpace(s.Env().RemoteHost.MustExecute(fmt.Sprintf(
		"docker run --rm --entrypoint /bin/sh -v %s:/var/run/datadog-procmgr-staging %s -c 'ls -A /var/run/datadog-procmgr-staging | grep ^procmgr- || true'",
		shSingleQuote(volume), shSingleQuote(image))))
	s.Empty(left, "a graceful stop leaves no staging directory on the volume")
}

// A failing cont-init script ends the container with its own status, and the staging directory on
// the shared volume is removed on the way out. A noexec /tmp makes the entrypoint stage on the volume.
func (s *procmgrAIODockerSuite) TestFailingContInitExitsWithItsStatusAndCleansUp() {
	image := s.agentImage(s.T())
	name := "aio-failing-cont-init"
	dir := strings.TrimSpace(s.Env().RemoteHost.MustExecute(`bash -s <<'EOS'
set -euo pipefail
dir=$(mktemp -d)
cat > "$dir/90-fail" <<'EOF'
#!/bin/sh
exit 42
EOF
chmod 0755 "$dir/90-fail"
printf '%s\n' "$dir"
EOS
`))
	s.Require().NotEmpty(dir)

	t := s.T()
	volume := "aio-failing-s6-" + path.Base(dir)
	t.Cleanup(func() {
		s.Env().RemoteHost.MustExecuteOn(t, "rm -rf "+shSingleQuote(dir))
	})
	// Registered before the container, so it runs after the container's removal.
	t.Cleanup(func() {
		s.Env().RemoteHost.MustExecuteOn(t, "docker volume rm -f "+shSingleQuote(volume)+" >/dev/null 2>&1 || true")
	})
	s.removeContainerNowAndOnCleanup(t, name)
	s.Env().RemoteHost.MustExecute(fmt.Sprintf(
		"docker run -d --name %s --tmpfs /tmp:rw,noexec -e DD_API_KEY=%s -e DD_HOSTNAME=%s -v %s:/var/run/datadog-procmgr-staging -v %s:/etc/cont-init.d/90-fail:ro %s",
		shSingleQuote(name),
		shSingleQuote(aioThrowawayAPIKey),
		shSingleQuote(aioBareHostname),
		shSingleQuote(volume),
		shSingleQuote(dir+"/90-fail"),
		shSingleQuote(image),
	))

	require.EventuallyWithT(t, func(c *assert.CollectT) {
		status := s.Env().RemoteHost.MustExecuteOn(c, "docker inspect -f '{{.State.Status}}' "+shSingleQuote(name))
		assert.Equal(c, "exited", strings.TrimSpace(status))
	}, 2*time.Minute, 2*time.Second)

	exitCode := strings.TrimSpace(s.Env().RemoteHost.MustExecute(
		"docker inspect -f '{{.State.ExitCode}}' " + shSingleQuote(name)))
	logs := s.Env().RemoteHost.MustExecute("docker logs " + shSingleQuote(name) + " 2>&1")
	s.Equal("42", exitCode, "a failing cont-init script should end the container with its own status\n%s", logs)
	s.NotContains(logs, "===== STARTING dd-procmgrd =====")

	left := strings.TrimSpace(s.Env().RemoteHost.MustExecute(fmt.Sprintf(
		"docker run --rm --entrypoint /bin/sh -v %s:/var/run/datadog-procmgr-staging %s -c 'ls -A /var/run/datadog-procmgr-staging | grep ^procmgr- || true'",
		shSingleQuote(volume), shSingleQuote(image))))
	s.Empty(left, "a failed cont-init script must remove its staging directory from the volume")
}

// docker kill -s INT reaches PID 1 without the stop grace period, so the entrypoint must still stop
// the script's process group, exit 143 and remove its staging directory from the shared volume.
func (s *procmgrAIODockerSuite) TestSigintDuringContInitExits143AndCleansUp() {
	image := s.agentImage(s.T())
	name := "aio-sigint-during-cont-init"
	dir := strings.TrimSpace(s.Env().RemoteHost.MustExecute(`bash -s <<'EOS'
set -euo pipefail
dir=$(mktemp -d)
cat > "$dir/90-block" <<'EOF'
#!/bin/sh
echo ready > /fork-marker/script.ready
exec /bin/sleep 300
EOF
chmod 0755 "$dir/90-block"
printf '%s\n' "$dir"
EOS
`))
	s.Require().NotEmpty(dir)

	t := s.T()
	volume := "aio-sigint-s6-" + path.Base(dir)
	t.Cleanup(func() {
		s.Env().RemoteHost.MustExecuteOn(t, "rm -rf "+shSingleQuote(dir))
	})
	// Registered before the container, so it runs after the container's removal.
	t.Cleanup(func() {
		s.Env().RemoteHost.MustExecuteOn(t, "docker volume rm -f "+shSingleQuote(volume)+" >/dev/null 2>&1 || true")
	})
	s.removeContainerNowAndOnCleanup(t, name)
	s.Env().RemoteHost.MustExecute(fmt.Sprintf(
		"docker run -d --name %s --tmpfs /tmp:rw,noexec -e DD_API_KEY=%s -e DD_HOSTNAME=%s -v %s:/var/run/datadog-procmgr-staging -v %s:/etc/cont-init.d/90-block:ro -v %s:/fork-marker %s",
		shSingleQuote(name),
		shSingleQuote(aioThrowawayAPIKey),
		shSingleQuote(aioBareHostname),
		shSingleQuote(volume),
		shSingleQuote(dir+"/90-block"),
		shSingleQuote(dir),
		shSingleQuote(image),
	))

	require.EventuallyWithT(t, func(c *assert.CollectT) {
		ready := s.Env().RemoteHost.MustExecuteOn(c, "test -f "+shSingleQuote(dir+"/script.ready")+" && echo yes || echo no")
		assert.Equal(c, "yes", strings.TrimSpace(ready))
	}, 2*time.Minute, 2*time.Second)

	s.Env().RemoteHost.MustExecute("docker kill -s INT " + shSingleQuote(name))
	// timeout: if SIGINT is ignored, the container keeps running and docker wait would block forever.
	exitCode := strings.TrimSpace(s.Env().RemoteHost.MustExecute(
		"timeout 60 docker wait " + shSingleQuote(name)))
	logs := s.Env().RemoteHost.MustExecute("docker logs " + shSingleQuote(name) + " 2>&1")
	s.Equal("143", exitCode, "SIGINT during cont-init should exit 143, like SIGTERM\n%s", logs)

	left := strings.TrimSpace(s.Env().RemoteHost.MustExecute(fmt.Sprintf(
		"docker run --rm --entrypoint /bin/sh -v %s:/var/run/datadog-procmgr-staging %s -c 'ls -A /var/run/datadog-procmgr-staging | grep ^procmgr- || true'",
		shSingleQuote(volume), shSingleQuote(image))))
	s.Empty(left, "SIGINT during cont-init must remove the staging directory from the volume")
}

// timeout 30: reaching dd-procmgrd would hang docker run.
func (s *procmgrAIODockerSuite) TestContInitFailsFastWithoutAPIKey() {
	image := s.agentImage(s.T())
	_, err := s.Env().RemoteHost.Execute(
		"timeout 30 docker run --rm " + shSingleQuote(image))
	s.Require().Error(err)
	s.NotContains(err.Error(), "status 124", "timeout means the entrypoint did not abort")
	s.Contains(err.Error(), "You must set either a DD_API_KEY or DD_DELEGATED_AUTH_ORG_UUID environment")
	s.NotContains(err.Error(), "===== STARTING dd-procmgrd =====")
}

// A down file in a shipped service directory holds its catalog process at start. Only an
// explicit dd-procmgr start runs it.
func (s *procmgrAIODockerSuite) TestShippedDownMarkerKeepsProcessStopped() {
	dir := strings.TrimSpace(s.Env().RemoteHost.MustExecute(`bash -s <<'EOS'
set -euo pipefail
dir=$(mktemp -d)
touch "$dir/down"
printf '%s\n' "$dir"
EOS
`))
	s.Require().NotEmpty(dir)
	t := s.T()
	t.Cleanup(func() {
		s.Env().RemoteHost.MustExecuteOn(t, "rm -rf "+shSingleQuote(dir))
	})
	image := s.agentImage(t)
	name := "aio-shipped-down-" + path.Base(dir)
	const process = "datadog-agent-trace"

	s.removeContainerNowAndOnCleanup(t, name)
	t.Cleanup(func() {
		if t.Failed() {
			logs, err := s.Env().RemoteHost.Execute("docker logs --tail 200 " + shSingleQuote(name) + " 2>&1")
			t.Logf("container %s logs (err=%v):\n%s", name, err, logs)
		}
	})
	s.Env().RemoteHost.MustExecute(fmt.Sprintf(
		"docker run -d --name %s -e DD_API_KEY=%s -e DD_HOSTNAME=%s -v %s:/etc/services.d/trace:ro %s",
		shSingleQuote(name),
		shSingleQuote(aioThrowawayAPIKey),
		shSingleQuote(aioBareHostname),
		shSingleQuote(dir),
		shSingleQuote(image),
	))

	run := func(c require.TestingT, args ...string) string {
		stdout, stderr, err := s.Env().Docker.Client.ExecuteCommandStdoutStdErr(
			name,
			append([]string{"env", "DD_PM_SOCKET_PATH=" + aioSocket, linuxCLIBin}, args...)...,
		)
		require.NoError(c, err, stderr)
		return stdout
	}

	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assertField(c, run(c, "describe", "datadog-agent"), "State", "Running")
	}, 3*time.Minute, 2*time.Second)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		logs := s.Env().RemoteHost.MustExecuteOn(c, "docker logs "+shSingleQuote(name)+" 2>&1")
		assertLogLinesInOrder(c, logs,
			"===== /etc/services.d/trace/down: "+process+".yaml starts stopped =====",
			"===== STARTING dd-procmgrd =====",
		)
	}, time.Minute, 2*time.Second)
	// Held processes are Skipped, not Stopped: the start pass declines them.
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		held := run(c, "describe", process)
		assertField(c, held, "State", "Skipped")
		assertField(c, held, "Skip Reasons", "auto_start_false")
	}, 30*time.Second, time.Second)

	// trace-agent would start within this window if the down marker were ignored.
	// Call docker exec directly: require calls FailNow, which must not run off the test goroutine.
	require.Never(t, func() bool {
		stdout, stderr, err := s.Env().Docker.Client.ExecuteCommandStdoutStdErr(
			name,
			"env", "DD_PM_SOCKET_PATH="+aioSocket, linuxCLIBin, "describe", process,
		)
		if err != nil || fieldValue(stdout, "State") != "Skipped" {
			t.Logf("unexpected describe result for %s (err=%v, stderr=%q):\n%s", process, err, stderr, stdout)
			return true
		}
		return false
	}, 10*time.Second, time.Second, "the down marker should keep "+process+" held")

	run(t, "start", process)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assertField(c, run(c, "describe", process), "State", "Running")
	}, 2*time.Minute, 2*time.Second)
}

func (s *procmgrAIODockerSuite) TestCustomServiceStarts() {
	dir := strings.TrimSpace(s.Env().RemoteHost.MustExecute(aioCustomServiceSetupScript))
	s.Require().NotEmpty(dir)
	image := s.agentImage(s.T())
	name := "aio-custom-" + path.Base(dir)

	t := s.T()
	t.Cleanup(func() {
		s.Env().RemoteHost.MustExecuteOn(t, "rm -rf "+shSingleQuote(dir))
	})

	s.removeContainerNowAndOnCleanup(t, name)
	t.Cleanup(func() {
		if t.Failed() {
			logs, err := s.Env().RemoteHost.Execute("docker logs --tail 200 " + shSingleQuote(name) + " 2>&1")
			t.Logf("container %s logs (err=%v):\n%s", name, err, logs)
		}
	})
	s.Env().RemoteHost.MustExecute(fmt.Sprintf(
		"docker run -d --name %s -e DD_API_KEY=%s -e DD_HOSTNAME=%s -v %s:/etc/services.d/%s:ro %s",
		shSingleQuote(name),
		shSingleQuote(aioThrowawayAPIKey),
		shSingleQuote(aioBareHostname),
		shSingleQuote(dir),
		aioCustomService,
		shSingleQuote(image),
	))

	require.EventuallyWithT(t, func(c *assert.CollectT) {
		logs := s.Env().RemoteHost.MustExecuteOn(c, "docker logs "+shSingleQuote(name)+" 2>&1")
		assertLogLinesInOrder(c, logs,
			"===== ADDING custom service /etc/services.d/"+aioCustomService+" =====",
			"===== STARTING dd-procmgrd =====",
			aioCustomServiceCwd,
			aioCustomServiceStaged,
			aioCustomServiceZero,
			aioCustomServiceRun,
			aioCustomServiceSibling,
		)
		assert.Equal(c, 1, strings.Count(logs, "===== ADDING custom service "), "only the custom service should be added")
	}, 2*time.Minute, 2*time.Second)

	require.EventuallyWithT(t, func(c *assert.CollectT) {
		for _, process := range []string{"datadog-agent", aioCustomService} {
			stdout, stderr, err := s.Env().Docker.Client.ExecuteCommandStdoutStdErr(
				name,
				"env", "DD_PM_SOCKET_PATH="+aioSocket, linuxCLIBin, "describe", process,
			)
			require.NoError(c, err, stderr)
			assertField(c, stdout, "State", "Running")
		}
	}, time.Minute, 2*time.Second)
}

// The generated service sets S6_KEEP_ENV=1, or its with-contenv run script fails and restarts.
func (s *procmgrAIODockerSuite) TestCustomServiceWithContenvRunsWhenS6KeepEnvIsZero() {
	const service = "custom-with-contenv"
	dir := strings.TrimSpace(s.Env().RemoteHost.MustExecute(`bash -s <<'EOS'
set -euo pipefail
dir=$(mktemp -d)
mkdir -m 0755 "$dir/service"
mkdir "$dir/marker"
cat > "$dir/service/run" <<'EOF'
#!/usr/bin/with-contenv sh
printf '%s' "$AIO_CONTENV_VALUE" > /marker/value.tmp
mv /marker/value.tmp /marker/value
exec /bin/sleep 3600
EOF
chmod 0755 "$dir/service/run"
printf '%s\n' "$dir"
EOS
`))
	s.Require().NotEmpty(dir)
	image := s.agentImage(s.T())
	name := "aio-svc-contenv-" + path.Base(dir)

	t := s.T()
	t.Cleanup(func() {
		s.Env().RemoteHost.MustExecuteOn(t, "rm -rf "+shSingleQuote(dir))
	})

	s.removeContainerNowAndOnCleanup(t, name)
	t.Cleanup(func() {
		if t.Failed() {
			logs, err := s.Env().RemoteHost.Execute("docker logs --tail 200 " + shSingleQuote(name) + " 2>&1")
			t.Logf("container %s logs (err=%v):\n%s", name, err, logs)
		}
	})
	s.Env().RemoteHost.MustExecute(fmt.Sprintf(
		"docker run -d --name %s -e DD_API_KEY=%s -e DD_HOSTNAME=%s -e S6_KEEP_ENV=0 -e AIO_CONTENV_VALUE=from-container -v %s:/etc/services.d/%s:ro -v %s:/marker %s",
		shSingleQuote(name),
		shSingleQuote(aioThrowawayAPIKey),
		shSingleQuote(aioBareHostname),
		shSingleQuote(dir+"/service"),
		service,
		shSingleQuote(dir+"/marker"),
		shSingleQuote(image),
	))

	describe := func(c require.TestingT) string {
		stdout, stderr, err := s.Env().Docker.Client.ExecuteCommandStdoutStdErr(
			name,
			"env", "DD_PM_SOCKET_PATH="+aioSocket, linuxCLIBin, "describe", service,
		)
		require.NoError(c, err, stderr)
		return stdout
	}

	var pid string
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		logs := s.Env().RemoteHost.MustExecuteOn(c, "docker logs "+shSingleQuote(name)+" 2>&1")
		assertLogLinesInOrder(c, logs,
			"===== ADDING custom service /etc/services.d/"+service+" =====",
			"===== STARTING dd-procmgrd =====",
		)
		value := s.Env().RemoteHost.MustExecuteOn(c, "cat "+shSingleQuote(dir+"/marker/value")+" 2>/dev/null || true")
		assert.Equal(c, "from-container", strings.TrimSpace(value))
		out := describe(c)
		assertField(c, out, "State", "Running")
		assertField(c, out, "Restarts", "0")
		pid = fieldValue(out, "PID")
		assert.NotEmpty(c, pid)
	}, 2*time.Minute, 2*time.Second)

	// A failing script would restart within this window.
	require.Never(t, func() bool {
		stdout, stderr, err := s.Env().Docker.Client.ExecuteCommandStdoutStdErr(
			name,
			"env", "DD_PM_SOCKET_PATH="+aioSocket, linuxCLIBin, "describe", service,
		)
		if err != nil || fieldValue(stdout, "Restarts") != "0" || fieldValue(stdout, "PID") != pid {
			t.Logf("describe %s changed or failed (err=%v, stderr=%q):\n%s", service, err, stderr, stdout)
			return true
		}
		return false
	}, 5*time.Second, 500*time.Millisecond, "the with-contenv service must not restart")
}

// Containers can share one /var/run/datadog-procmgr-staging volume. Each launch stages into its own directories, so a
// second container does not interfere with the first one's catalog or running services. On the
// image's root-owned sticky volume, dd-procmgrd removes each container's staged directories on stop.
func (s *procmgrAIODockerSuite) TestSharedVolumeLaunchesStageIndependently() {
	dir := strings.TrimSpace(s.Env().RemoteHost.MustExecute(aioCustomServiceSetupScript))
	s.Require().NotEmpty(dir)
	image := s.agentImage(s.T())
	suffix := path.Base(dir)
	volume := "aio-shared-s6-" + suffix
	first := "aio-shared-first-" + suffix
	second := "aio-shared-second-" + suffix

	t := s.T()
	t.Cleanup(func() {
		s.Env().RemoteHost.MustExecuteOn(t, "rm -rf "+shSingleQuote(dir))
	})
	// Registered before the containers, so it runs after their removal.
	t.Cleanup(func() {
		s.Env().RemoteHost.MustExecuteOn(t, "docker volume rm -f "+shSingleQuote(volume)+" >/dev/null 2>&1 || true")
	})
	s.removeContainerNowAndOnCleanup(t, first)
	s.removeContainerNowAndOnCleanup(t, second)
	for _, container := range []string{first, second} {
		t.Cleanup(func() {
			if t.Failed() {
				logs, err := s.Env().RemoteHost.Execute("docker logs --tail 200 " + shSingleQuote(container) + " 2>&1")
				t.Logf("container %s logs (err=%v):\n%s", container, err, logs)
			}
		})
	}

	run := func(name string) {
		s.Env().RemoteHost.MustExecute(fmt.Sprintf(
			"docker run -d --name %s --tmpfs /tmp:rw,noexec -e DD_API_KEY=%s -e DD_HOSTNAME=%s -v %s:/var/run/datadog-procmgr-staging -v %s:/etc/services.d/%s:ro %s",
			shSingleQuote(name),
			shSingleQuote(aioThrowawayAPIKey),
			shSingleQuote(aioBareHostname),
			shSingleQuote(volume),
			shSingleQuote(dir),
			aioCustomService,
			shSingleQuote(image),
		))
	}
	stagedDirs := func(c require.TestingT, container, prefix string) []string {
		out := s.Env().RemoteHost.MustExecuteOn(c, fmt.Sprintf(
			"docker exec %s sh -c 'for d in /var/run/datadog-procmgr-staging/%s.*; do [ -e \"$d\" ] && echo \"$d\"; done; true'",
			shSingleQuote(container), prefix))
		return strings.Fields(out)
	}
	waitForServices := func(container string) {
		require.EventuallyWithT(t, func(c *assert.CollectT) {
			for _, process := range []string{"datadog-agent", aioCustomService} {
				stdout, stderr, err := s.Env().Docker.Client.ExecuteCommandStdoutStdErr(
					container,
					"env", "DD_PM_SOCKET_PATH="+aioSocket, linuxCLIBin, "describe", process,
				)
				require.NoError(c, err, stderr)
				assertField(c, stdout, "State", "Running")
			}
		}, 2*time.Minute, 2*time.Second)
	}

	run(first)
	waitForServices(first)
	firstCatalog := stagedDirs(t, first, "procmgr-processes.d")
	s.Require().Len(firstCatalog, 1, "the first container stages one catalog directory")
	s.Empty(stagedDirs(t, first, "procmgr-cont-init.d"), "cont-init copies are removed before dd-procmgrd runs")

	run(second)
	waitForServices(second)
	bothCatalogs := stagedDirs(t, second, "procmgr-processes.d")
	s.Require().Len(bothCatalogs, 2, "each launch has its own catalog directory")
	s.Contains(bothCatalogs, firstCatalog[0], "the second launch must keep the first one's catalog")
	s.Empty(stagedDirs(t, second, "procmgr-cont-init.d"), "cont-init copies are removed before dd-procmgrd runs")

	// The shared directory is root-owned and sticky, so dd-procmgrd removes only the stopping
	// container's catalog on graceful stop. The first one's catalog and running services stay.
	s.Env().RemoteHost.MustExecute("docker stop -t " + aioStopTimeoutSec + " " + shSingleQuote(second))
	s.Equal(firstCatalog, stagedDirs(t, first, "procmgr-processes.d"),
		"stopping the second container must remove its own catalog and leave the first one's")
	waitForServices(first)

	s.Env().RemoteHost.MustExecute("docker stop -t " + aioStopTimeoutSec + " " + shSingleQuote(first))
	left := strings.Fields(s.Env().RemoteHost.MustExecute(fmt.Sprintf(
		"docker run --rm --entrypoint /bin/sh -v %s:/var/run/datadog-procmgr-staging %s -c 'for d in /var/run/datadog-procmgr-staging/procmgr-*; do [ -e \"$d\" ] && echo \"$d\"; done; true'",
		shSingleQuote(volume), shSingleQuote(image))))
	s.Empty(left, "after both containers stop, no catalog directory is left on the volume")
}

// The image declares VOLUME for the staging directory, so a --read-only run with no mount there gets
// an anonymous read-write volume. /tmp is read-only, so cont-init staging must fall back to that
// volume, and the staging directory must be removed from it once the scripts have run.
func (s *procmgrAIODockerSuite) TestReadOnlyWithoutStagingMountStagesOnImageVolume() {
	dir := strings.TrimSpace(s.Env().RemoteHost.MustExecute(`bash -s <<'EOS'
set -euo pipefail
dir=$(mktemp -d)
cat > "$dir/90-ok" <<'EOF'
#!/bin/sh
echo aio-readonly-cont-init-marker
EOF
chmod 0755 "$dir/90-ok"
# The shipped 59-defaults.sh and 60-network-check.sh write under /etc/datadog-agent, which is not a
# volume, so under --read-only they fail unless the config exists and /host/proc is a directory.
touch "$dir/datadog.yaml"
mkdir "$dir/host-proc"
printf '%s\n' "$dir"
EOS
`))
	s.Require().NotEmpty(dir)

	image := s.agentImage(s.T())
	name := "aio-readonly-fallback"

	t := s.T()
	t.Cleanup(func() {
		s.Env().RemoteHost.MustExecuteOn(t, "rm -rf "+shSingleQuote(dir))
	})
	// docker rm -fv also removes the anonymous volume created by the image VOLUME.
	s.removeContainerNowAndOnCleanup(t, name)

	// Run a fresh container that never executes procmgr-all-in-one, so the sticky bit below comes
	// only from the image directory. --rm also removes the anonymous volume it creates.
	statOut := strings.TrimSpace(s.Env().RemoteHost.MustExecute(fmt.Sprintf(
		"docker run --rm --read-only --entrypoint /bin/sh %s -c 'stat -c \"%%U:%%G %%a\" /var/run/datadog-procmgr-staging'",
		shSingleQuote(image))))
	statFields := strings.Fields(statOut)
	s.Require().Len(statFields, 2, "unexpected stat output: %q", statOut)
	s.Equal("root:root", statFields[0], "the image VOLUME must be owned by root:root")
	parsedMode, err := strconv.ParseUint(statFields[1], 8, 32)
	s.Require().NoError(err, "parse octal mode %q", statFields[1])
	s.Equal(uint64(0o1777), parsedMode&0o1777, "the image VOLUME must be sticky and world-writable (got %s)", statFields[1])

	s.Env().RemoteHost.MustExecute(fmt.Sprintf(
		"docker run -d --name %s --read-only -e DD_API_KEY=%s -e DD_HOSTNAME=%s -v %s:/etc/datadog-agent/datadog.yaml:ro -v %s:/host/proc:ro -v %s:/etc/cont-init.d/90-ok:ro %s",
		shSingleQuote(name),
		shSingleQuote(aioThrowawayAPIKey),
		shSingleQuote(aioBareHostname),
		shSingleQuote(dir+"/datadog.yaml"),
		shSingleQuote(dir+"/host-proc"),
		shSingleQuote(dir+"/90-ok"),
		shSingleQuote(image),
	))

	readOnly := strings.TrimSpace(s.Env().RemoteHost.MustExecute(
		"docker inspect -f '{{.HostConfig.ReadonlyRootfs}}' " + shSingleQuote(name)))
	s.Equal("true", readOnly, "the container must run with a read-only root filesystem")

	// Only the image's VOLUME declaration can provide this mount, since the run supplies none.
	mount := strings.TrimSpace(s.Env().RemoteHost.MustExecute(
		`docker inspect -f '{{range .Mounts}}{{if eq .Destination "/var/run/datadog-procmgr-staging"}}{{.Type}} {{.RW}} {{.Name}}{{end}}{{end}}' ` + shSingleQuote(name)))
	fields := strings.Fields(mount)
	s.Require().Len(fields, 3, "the image VOLUME should be mounted at the staging path\n%s", mount)
	s.Equal("volume", fields[0])
	s.Equal("true", fields[1], "the anonymous volume must be writable under --read-only")
	volume := fields[2]

	require.EventuallyWithT(s.T(), func(c *assert.CollectT) {
		logs := s.Env().RemoteHost.MustExecuteOn(c, "docker logs "+shSingleQuote(name)+" 2>&1")
		assertLogLinesInOrder(c, logs,
			"===== STAGING cont-init in /var/run/datadog-procmgr-staging/procmgr-cont-init.d.",
			"===== RUNNING /etc/cont-init.d/90-ok =====",
			"aio-readonly-cont-init-marker",
			"===== STARTING dd-procmgrd =====",
		)
	}, 2*time.Minute, 2*time.Second)

	left := strings.TrimSpace(s.Env().RemoteHost.MustExecute(fmt.Sprintf(
		"docker run --rm --entrypoint /bin/sh -v %s:/var/run/datadog-procmgr-staging %s -c 'ls -A /var/run/datadog-procmgr-staging | grep ^procmgr- || true'",
		shSingleQuote(volume), shSingleQuote(image))))
	s.Empty(left, "cont-init staging must be removed from the image volume once the scripts have run")
}

// UID 100 is dd-agent. Group 0 is root, which owns the group-writable runtime directories.
func (s *procmgrAIODockerSuite) TestNonRootUserRunsProcmgr() {
	image := s.agentImage(s.T())
	name := "aio-nonroot"

	t := s.T()
	s.removeContainerNowAndOnCleanup(t, name)
	t.Cleanup(func() {
		if t.Failed() {
			logs, err := s.Env().RemoteHost.Execute("docker logs --tail 200 " + shSingleQuote(name) + " 2>&1")
			t.Logf("logs for %s (err=%v):\n%s", name, err, logs)
		}
	})
	s.Env().RemoteHost.MustExecute(fmt.Sprintf(
		"docker run -d --name %s --user 100:0 -e DD_API_KEY=%s -e DD_HOSTNAME=%s %s",
		shSingleQuote(name),
		shSingleQuote(aioThrowawayAPIKey),
		shSingleQuote(aioBareHostname),
		shSingleQuote(image),
	))

	require.EventuallyWithT(t, func(c *assert.CollectT) {
		pid := strings.TrimSpace(s.Env().RemoteHost.MustExecuteOn(c,
			"docker inspect -f '{{.State.Pid}}' "+shSingleQuote(name)))
		requireHostPID(c, pid)
		comm := strings.TrimSpace(s.Env().RemoteHost.MustExecuteOn(c, "cat /proc/"+pid+"/comm"))
		require.Equal(c, "dd-procmgrd", comm, "a non-root container should run dd-procmgrd")
		stdout, stderr, err := s.Env().Docker.Client.ExecuteCommandStdoutStdErr(
			name,
			"env", "DD_PM_SOCKET_PATH="+aioSocket, linuxCLIBin, "describe", "datadog-agent",
		)
		require.NoError(c, err, stderr)
		assertField(c, stdout, "State", "Running")
	}, 3*time.Minute, 2*time.Second)
}

func (s *procmgrAIODockerSuite) TestExplicitProcmgrEntrypointRunsProcmgrd() {
	image := s.agentImage(s.T())
	name := "aio-explicit-procmgr-entrypoint"

	t := s.T()
	s.removeContainerNowAndOnCleanup(t, name)
	t.Cleanup(func() {
		if t.Failed() {
			logs, err := s.Env().RemoteHost.Execute("docker logs --tail 200 " + shSingleQuote(name) + " 2>&1")
			t.Logf("logs for %s (err=%v):\n%s", name, err, logs)
		}
	})
	s.Env().RemoteHost.MustExecute(fmt.Sprintf(
		"docker run -d --name %s -e ENTRYPOINT=procmgr-all-in-one -e DD_API_KEY=%s -e DD_HOSTNAME=%s %s",
		shSingleQuote(name),
		shSingleQuote(aioThrowawayAPIKey),
		shSingleQuote(aioBareHostname),
		shSingleQuote(image),
	))

	// The main process is bash until cont-init finishes and the entrypoint execs dd-procmgrd.
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		pid := strings.TrimSpace(s.Env().RemoteHost.MustExecuteOn(c,
			"docker inspect -f '{{.State.Pid}}' "+shSingleQuote(name)))
		requireHostPID(c, pid)
		comm := strings.TrimSpace(s.Env().RemoteHost.MustExecuteOn(c, "cat /proc/"+pid+"/comm"))
		require.Equal(c, "dd-procmgrd", comm, "ENTRYPOINT=procmgr-all-in-one should exec dd-procmgrd")
		// Keep this call unpinned to exercise default CLI socket discovery.
		stdout, stderr, err := s.Env().Docker.Client.ExecuteCommandStdoutStdErr(
			name,
			linuxCLIBin, "describe", "datadog-agent",
		)
		require.NoError(c, err, stderr)
		assertField(c, stdout, "State", "Running")
	}, 3*time.Minute, 2*time.Second)
}

// The rollback path: ENTRYPOINT=s6-all-in-one must keep s6 as the supervisor.
func (s *procmgrAIODockerSuite) TestRollbackEntrypointRunsS6() {
	image := s.agentImage(s.T())
	name := "aio-rollback-entrypoint"

	t := s.T()
	s.removeContainerNowAndOnCleanup(t, name)
	t.Cleanup(func() {
		if t.Failed() {
			logs, err := s.Env().RemoteHost.Execute("docker logs --tail 200 " + shSingleQuote(name) + " 2>&1")
			t.Logf("logs for %s (err=%v):\n%s", name, err, logs)
		}
	})
	s.Env().RemoteHost.MustExecute(fmt.Sprintf(
		"docker run -d --name %s -e ENTRYPOINT=s6-all-in-one -e DD_API_KEY=%s -e DD_HOSTNAME=%s %s",
		shSingleQuote(name),
		shSingleQuote(aioThrowawayAPIKey),
		shSingleQuote(aioBareHostname),
		shSingleQuote(image),
	))

	require.EventuallyWithT(t, func(c *assert.CollectT) {
		pid := strings.TrimSpace(s.Env().RemoteHost.MustExecuteOn(c,
			"docker inspect -f '{{.State.Pid}}' "+shSingleQuote(name)))
		requireHostPID(c, pid)
		comm := strings.TrimSpace(s.Env().RemoteHost.MustExecuteOn(c, "cat /proc/"+pid+"/comm"))
		require.Equal(c, "s6-svscan", comm, "ENTRYPOINT=s6-all-in-one should keep s6-svscan as the main process")
		procmgr := strings.TrimSpace(s.Env().RemoteHost.MustExecuteOn(c,
			"docker exec "+shSingleQuote(name)+" sh -c 'grep -lx dd-procmgrd /proc/[0-9]*/comm 2>/dev/null | head -n 1'"))
		assert.Empty(c, procmgr, "ENTRYPOINT=s6-all-in-one should not run dd-procmgrd")
		agent := strings.TrimSpace(s.Env().RemoteHost.MustExecuteOn(c,
			"docker exec "+shSingleQuote(name)+" sh -c 'grep -lx agent /proc/[0-9]*/comm 2>/dev/null | head -n 1'"))
		assert.NotEmpty(c, agent, "the core Agent should run under s6")
	}, 2*time.Minute, 2*time.Second)
	common.AssertADPRunningDocker(t, s.Env().RemoteHost, name)
	s.requireAgentSupervisorTelemetry(t, name, "s6")
}

// requireAgentSupervisorTelemetry checks that COAT attributes the core Agent in container to supervisor
// and to no other. The reporter refreshes every 5 minutes once its startup refreshes are done.
func (s *procmgrAIODockerSuite) requireAgentSupervisorTelemetry(t *testing.T, container, supervisor string) {
	t.Helper()
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		stdout, stderr, err := s.Env().Docker.Client.ExecuteCommandStdoutStdErr(
			container, "agent", "diagnose", "show-metadata", "agent-full-telemetry")
		require.NoError(c, err, stderr)
		assertAgentServiceRunningExclusive(c, stdout, "agent", supervisor)
		assert.True(c, telemetryGaugeIsTrue(stdout, "runtime__agent_service_management_mode", map[string]string{
			"service": "agent", "mode": supervisor,
		}), "agent_service_management_mode should be 1 for service=agent mode=%s: %s", supervisor, stdout)
		// dd-procmgrd lists the core Agent only when it supervises it. The catalog is in the image under s6 too.
		assert.Equal(c, supervisor == "procmgr", telemetryGaugeIsTrue(stdout, "runtime__agent_service_procmgr_configured", map[string]string{
			"service": "agent",
		}), "agent_service_procmgr_configured for service=agent should be %t under %s: %s", supervisor == "procmgr", supervisor, stdout)
	}, 7*time.Minute, 10*time.Second)
}

func (s *procmgrAIODockerSuite) waitForAgentRunning(t require.TestingT, timeout time.Duration) {
	if h, ok := t.(interface{ Helper() }); ok {
		h.Helper()
	}
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		stdout, stderr, err := s.Env().Docker.Client.ExecuteCommandStdoutStdErr(
			aioAgentContainer,
			"env", "DD_PM_SOCKET_PATH="+aioSocket, linuxCLIBin, "describe", "datadog-agent",
		)
		require.NoError(c, err, stderr)
		assertField(c, stdout, "State", "Running")
	}, timeout, 2*time.Second, "datadog-agent should be Running under dd-procmgrd")
}

// t is captured before Cleanup: inside Cleanup, s.T() is the parent.
func (s *procmgrAIODockerSuite) cleanupStartAgentContainer(t *testing.T) {
	t.Helper()
	t.Cleanup(func() {
		s.Env().RemoteHost.MustExecuteOn(t, "docker start "+aioAgentContainer)
		s.waitForAgentRunning(t, 3*time.Minute)
	})
}

func (s *procmgrAIODockerSuite) describeProcess(t require.TestingT, name string) string {
	if h, ok := t.(interface{ Helper() }); ok {
		h.Helper()
	}
	stdout, stderr, err := s.Env().Docker.Client.ExecuteCommandStdoutStdErr(
		aioAgentContainer,
		"env", "DD_PM_SOCKET_PATH="+aioSocket, linuxCLIBin, "describe", name,
	)
	require.NoError(t, err, stderr)
	return stdout
}

func (s *procmgrAIODockerSuite) containerStatus(t require.TestingT) string {
	if h, ok := t.(interface{ Helper() }); ok {
		h.Helper()
	}
	return strings.TrimSpace(s.Env().RemoteHost.MustExecuteOn(t,
		"docker inspect -f '{{.State.Status}}' "+aioAgentContainer))
}

func (s *procmgrAIODockerSuite) agentImage(t require.TestingT) string {
	if h, ok := t.(interface{ Helper() }); ok {
		h.Helper()
	}
	return strings.TrimSpace(s.Env().RemoteHost.MustExecuteOn(t,
		"docker inspect -f '{{.Config.Image}}' "+aioAgentContainer))
}

// removeContainerNowAndOnCleanup removes a container left by an interrupted earlier run, so a
// fixed name does not collide, and removes it again when the test ends.
func (s *procmgrAIODockerSuite) removeContainerNowAndOnCleanup(t *testing.T, name string) {
	t.Helper()
	remove := "docker rm -fv " + shSingleQuote(name) + " >/dev/null 2>&1 || true"
	s.Env().RemoteHost.MustExecuteOn(t, remove)
	t.Cleanup(func() {
		s.Env().RemoteHost.MustExecuteOn(t, remove)
	})
}

func requireHostPID(t require.TestingT, pid string) {
	if h, ok := t.(interface{ Helper() }); ok {
		h.Helper()
	}
	_, err := strconv.ParseUint(pid, 10, 64)
	require.NoError(t, err, "describe PID %q", pid)
	require.NotEqual(t, "0", pid, "describe PID")
}

func environHas(environ, name string) bool {
	prefix := name + "="
	for entry := range strings.SplitSeq(environ, "\x00") {
		if strings.HasPrefix(entry, prefix) {
			return true
		}
	}
	return false
}

func environValue(environ, name string) string {
	prefix := name + "="
	for entry := range strings.SplitSeq(environ, "\x00") {
		if value, ok := strings.CutPrefix(entry, prefix); ok {
			return value
		}
	}
	return ""
}

func assertLogLinesInOrder(t assert.TestingT, logs string, parts ...string) {
	rest := logs
	for _, part := range parts {
		idx := strings.Index(rest, part)
		if !assert.GreaterOrEqual(t, idx, 0, "logs missing %q:\n%s", part, logs) {
			return
		}
		rest = rest[idx+len(part):]
	}
}

func shSingleQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'"'"'`) + "'"
}
