// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package containers

import (
	_ "embed"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/apps"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/dockeragentparams"
	scendocker "github.com/DataDog/datadog-agent/test/e2e-framework/scenarios/aws/ec2docker"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/e2e"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/environments"
	awsdocker "github.com/DataDog/datadog-agent/test/e2e-framework/testing/provisioners/aws/docker"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/utils/e2e/client/agentclient"
	"github.com/DataDog/datadog-agent/test/fakeintake/aggregator"
	fakeintake "github.com/DataDog/datadog-agent/test/fakeintake/client"
)

//go:embed fixtures/readonly-rootfs-compose.yaml
var readOnlyRootfsCompose string

//go:embed fixtures/erofs-trace.sh
var erofsTraceScript []byte

const (
	readOnlyRootfsAgentContainer   = "datadog-agent"
	readOnlyRootfsTracegenService  = "tracegen-readonly-rootfs"
	readOnlyRootfsExpectedConfFile = "/opt/datadog-agent/etc/datadog.yaml"
	readOnlyRootfsLogsDir          = "/opt/datadog-agent/logs"
	readOnlyFilesystemError        = "read-only file system"
	erofsTraceScriptPath           = "/tmp/dd-e2e-erofs-trace.sh"
)

// ReadOnlyRootfsSuite runs the node Agent container with a read-only root
// filesystem and DD_COMMON_ROOT="" (CONTP-2201): the image must seed
// /opt/datadog-agent/etc from the shipped /etc/datadog-agent and run every
// process against /opt/datadog-agent/{etc,logs,run}, with logs, APM and
// DogStatsD enabled. See fixtures/readonly-rootfs-compose.yaml for the mounts.
//
// CI runs it in its own job, new-e2e-containers-readonly-rootfs, so the
// catch-all entry of new-e2e-containers skips it.
type ReadOnlyRootfsSuite struct {
	e2e.BaseSuite[environments.DockerHost]
}

func TestReadOnlyRootfsSuite(t *testing.T) {
	t.Parallel()

	compose := strings.NewReplacer(
		"{APPS_VERSION}", apps.Version,
		"{TRACEGEN_SERVICE}", readOnlyRootfsTracegenService,
	).Replace(readOnlyRootfsCompose)

	e2e.Run(t, &ReadOnlyRootfsSuite{}, e2e.WithProvisioner(awsdocker.Provisioner(
		awsdocker.WithRunOptions(
			// redis (container logs) and DogStatsD senders over UDP and over the
			// /var/run/datadog/dsd.socket UDS.
			scendocker.WithTestingWorkload(),
			scendocker.WithAgentOptions(
				dockeragentparams.WithLogs(),
				dockeragentparams.WithAgentServiceEnvVariable("DD_LOGS_CONFIG_CONTAINER_COLLECT_ALL", pulumi.String("true")),
				// Set but empty: remap the default paths under /opt/datadog-agent.
				dockeragentparams.WithAgentServiceEnvVariable("DD_COMMON_ROOT", pulumi.String("")),
				dockeragentparams.WithAgentServiceEnvVariable("DD_APM_ENABLED", pulumi.String("true")),
				dockeragentparams.WithAgentServiceEnvVariable("DD_APM_RECEIVER_SOCKET", pulumi.String("/var/run/datadog/apm.socket")),
				dockeragentparams.WithAgentServiceEnvVariable("DD_DOGSTATSD_SOCKET", pulumi.String("/var/run/datadog/dsd.socket")),
				dockeragentparams.WithExtraComposeManifest("readonly-rootfs", pulumi.String(compose)),
			),
		),
	)))
}

// SetupSuite starts recording failed write attempts (EROFS) on the VM, then
// restarts the Agent container so its whole startup is recorded too.
func (s *ReadOnlyRootfsSuite) SetupSuite() {
	s.BaseSuite.SetupSuite()
	_, err := s.Env().RemoteHost.WriteFile(erofsTraceScriptPath, erofsTraceScript)
	s.Require().NoError(err)
	s.Env().RemoteHost.MustExecute("sudo sh " + erofsTraceScriptPath + " start")
	s.Env().RemoteHost.MustExecute("docker restart " + readOnlyRootfsAgentContainer)
}

func (s *ReadOnlyRootfsSuite) TearDownSuite() {
	_, _ = s.Env().RemoteHost.Execute("sudo sh " + erofsTraceScriptPath + " stop")
	s.BaseSuite.TearDownSuite()
}

// TestContainerIsReadOnly guards the setup itself: without it, every other
// test would pass trivially on a writable root filesystem.
func (s *ReadOnlyRootfsSuite) TestContainerIsReadOnly() {
	out := s.Env().RemoteHost.MustExecute("docker inspect --format '{{.HostConfig.ReadonlyRootfs}}' " + readOnlyRootfsAgentContainer)
	s.Require().Equal("true", strings.TrimSpace(out), "the agent container must run with a read-only root filesystem")

	_, err := s.Env().Docker.Client.ExecuteCommandWithErr(readOnlyRootfsAgentContainer, "touch", "/etc/datadog-agent/.e2e-write-probe")
	s.Require().Error(err, "writing under /etc/datadog-agent must fail on a read-only root filesystem")
	s.Contains(strings.ToLower(err.Error()), readOnlyFilesystemError)
}

func (s *ReadOnlyRootfsSuite) TestAgentStatus() {
	var statusOut *agentclient.Status
	s.EventuallyWithT(func(c *assert.CollectT) {
		var err error
		statusOut, err = s.Env().Agent.Client.StatusWithError(agentclient.WithArgs([]string{"--json"}))
		require.NoError(c, err, "agent status failed")
	}, 2*time.Minute, 10*time.Second)

	var status struct {
		ConfFile string `json:"conf_file"`
	}
	s.Require().NoError(json.Unmarshal([]byte(statusOut.Content), &status), "agent status --json output is not JSON")
	s.Equal(readOnlyRootfsExpectedConfFile, status.ConfFile, "the agent should load the config seeded under DD_COMMON_ROOT")
}

func (s *ReadOnlyRootfsSuite) TestLogFileUnderCommonRoot() {
	s.EventuallyWithT(func(c *assert.CollectT) {
		_, err := s.Env().Docker.Client.ExecuteCommandWithErr(readOnlyRootfsAgentContainer, "test", "-s", readOnlyRootfsLogsDir+"/agent.log")
		assert.NoError(c, err, "%s/agent.log is missing or empty", readOnlyRootfsLogsDir)
	}, 2*time.Minute, 10*time.Second)
}

func (s *ReadOnlyRootfsSuite) TestMetrics() {
	s.EventuallyWithT(func(c *assert.CollectT) {
		running, err := s.Env().FakeIntake.Client().FilterMetrics("datadog.agent.running")
		require.NoError(c, err)
		assert.NotEmpty(c, running, "no datadog.agent.running metric received yet")

		// Sent over the UDS on the /var/run/datadog volume.
		uds, err := s.Env().FakeIntake.Client().FilterMetrics("custom.metric",
			fakeintake.WithTags[*aggregator.MetricSeries]([]string{"container_name:metric-sender-uds"}))
		require.NoError(c, err)
		assert.NotEmpty(c, uds, "no custom.metric from metric-sender-uds (DogStatsD over UDS) received yet")
	}, 5*time.Minute, 10*time.Second)
}

func (s *ReadOnlyRootfsSuite) TestLogs() {
	s.EventuallyWithT(func(c *assert.CollectT) {
		logs, err := s.Env().FakeIntake.Client().FilterLogs("redis")
		require.NoError(c, err)
		assert.NotEmpty(c, logs, "no redis container logs received yet")
	}, 5*time.Minute, 10*time.Second)
}

func (s *ReadOnlyRootfsSuite) TestTraces() {
	s.EventuallyWithT(func(c *assert.CollectT) {
		traces, err := s.Env().FakeIntake.Client().GetTraces()
		require.NoError(c, err)
		assert.True(c, tracesHaveService(traces, readOnlyRootfsTracegenService),
			"no trace from service %s (APM over UDS) received yet", readOnlyRootfsTracegenService)
	}, 5*time.Minute, 10*time.Second)
}

// TestNoReadOnlyFilesystemErrors fails when any process in the container hit
// EROFS, i.e. still writes outside the writable mounts.
func (s *ReadOnlyRootfsSuite) TestNoReadOnlyFilesystemErrors() {
	// Positive signal first: once logs, traces and DogStatsD metrics flowed,
	// every component has started and written what it writes at startup.
	s.EventuallyWithT(func(c *assert.CollectT) {
		client := s.Env().FakeIntake.Client()
		logs, err := client.FilterLogs("redis")
		require.NoError(c, err)
		assert.NotEmpty(c, logs, "no redis container logs received yet")
		metrics, err := client.FilterMetrics("custom.metric")
		require.NoError(c, err)
		assert.NotEmpty(c, metrics, "no custom.metric received yet")
		traces, err := client.GetTraces()
		require.NoError(c, err)
		assert.True(c, tracesHaveService(traces, readOnlyRootfsTracegenService), "no tracegen trace received yet")
	}, 5*time.Minute, 10*time.Second)

	// Everything the container printed: entrypoint, s6 init scripts and all
	// agent processes (S6_LOGGING=0 sends their logs to stdout).
	containerLogs := s.Env().RemoteHost.MustExecute("docker logs " + readOnlyRootfsAgentContainer + " 2>&1")
	if err := os.WriteFile(filepath.Join(s.SessionOutputDir(), "datadog-agent-container.log"), []byte(containerLogs), 0o644); err != nil {
		s.T().Logf("could not save the agent container logs: %v", err)
	}
	s.Empty(linesContaining(containerLogs, readOnlyFilesystemError),
		"the agent container logged read-only filesystem errors")

	// Log files under DD_COMMON_ROOT, in case a line never reached stdout.
	fileLogs, err := s.Env().Docker.Client.ExecuteCommandWithErr(readOnlyRootfsAgentContainer,
		"sh", "-c", "grep -rih '"+readOnlyFilesystemError+"' "+readOnlyRootfsLogsDir+" || true")
	s.Require().NoError(err)
	s.Empty(strings.TrimSpace(fileLogs), "the agent log files under %s contain read-only filesystem errors", readOnlyRootfsLogsDir)

	// Every write the kernel refused since the Agent restarted, including errors
	// the Agent swallowed or never logged. Lines read <comm>-<pid> ... sys_<call> -> 0x...e2.
	attempts := strings.TrimSpace(s.Env().RemoteHost.MustExecute("sudo sh " + erofsTraceScriptPath + " dump"))
	if err := os.WriteFile(filepath.Join(s.SessionOutputDir(), "erofs-write-attempts.txt"), []byte(attempts), 0o644); err != nil {
		s.T().Logf("could not save the EROFS trace: %v", err)
	}
	s.Empty(attempts, "processes attempted to write outside the writable mounts (EROFS)")
}

func linesContaining(text, substr string) []string {
	var lines []string
	for line := range strings.SplitSeq(text, "\n") {
		if strings.Contains(strings.ToLower(line), substr) {
			lines = append(lines, line)
		}
	}
	return lines
}

// tracesHaveService reports whether any payload has a span from service,
// whichever trace payload encoding the agent used.
func tracesHaveService(traces []*aggregator.TracePayload, service string) bool {
	for _, payload := range traces {
		if fakeintake.IdxPayloadHasService(payload, service) {
			return true
		}
		for _, tracerPayload := range payload.TracerPayloads {
			for _, chunk := range tracerPayload.Chunks {
				for _, span := range chunk.Spans {
					if span.Service == service {
						return true
					}
				}
			}
		}
	}
	return false
}
