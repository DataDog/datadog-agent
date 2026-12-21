// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package apm

// The ADP helpers in this file run the APM suites with the Agent Data Plane (ADP) in front of the trace-agent: ADP
// takes over the trace receiver on 8126, serves the trace intake endpoints itself
// (data_plane.experimental.apm.native_trace_intake), and forwards every other endpoint to the trace-agent, which the
// Agent moves to 127.0.0.1:8127. They surface the differences between ADP's native trace handling and the
// trace-agent. The variants are selected with `--run ADP` (see the new-e2e-apm-adp job).

import (
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/dockeragentparams"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/components"
)

// adpTraceAgentPort is the port the trace-agent moves to so that ADP can listen on apm_config.receiver_port.
// It must match data_plane.experimental.apm.proxy_destination, whose default is http://127.0.0.1:8127.
const adpTraceAgentPort = 8127

// adpBinary is the path of the ADP binary in both the Linux package and the Agent image.
const adpBinary = "/opt/datadog-agent/embedded/bin/agent-data-plane"

// adpVMConfig is the datadog.yaml fragment that enables ADP and its native trace intake.
var adpVMConfig = fmt.Sprintf(`
data_plane.enabled: true
data_plane.experimental.apm.enabled: true
data_plane.experimental.apm.native_trace_intake: true
data_plane.experimental.apm.proxy_destination: http://127.0.0.1:%[1]d
data_plane.experimental.apm.trace_agent_receiver_port: %[1]d
`, adpTraceAgentPort)

// adpDockerAgentOptions is the equivalent of adpVMConfig for the containerized Agent.
var adpDockerAgentOptions = []func(*dockeragentparams.Params) error{
	dockeragentparams.WithAgentServiceEnvVariable("DD_DATA_PLANE_ENABLED", pulumi.String("true")),
	dockeragentparams.WithAgentServiceEnvVariable("DD_DATA_PLANE_EXPERIMENTAL_APM_ENABLED", pulumi.String("true")),
	dockeragentparams.WithAgentServiceEnvVariable("DD_DATA_PLANE_EXPERIMENTAL_APM_NATIVE_TRACE_INTAKE", pulumi.String("true")),
	dockeragentparams.WithAgentServiceEnvVariable("DD_DATA_PLANE_EXPERIMENTAL_APM_PROXY_DESTINATION",
		pulumi.String(fmt.Sprintf("http://127.0.0.1:%d", adpTraceAgentPort))),
	dockeragentparams.WithAgentServiceEnvVariable("DD_DATA_PLANE_EXPERIMENTAL_APM_TRACE_AGENT_RECEIVER_PORT",
		pulumi.String(fmt.Sprint(adpTraceAgentPort))),
}

func adpSuffix(adp bool) string {
	if adp {
		return "-adp"
	}
	return ""
}

// adpExec runs a command on the host, or inside the Agent container when container is not empty.
func adpExec(host *components.RemoteHost, container, cmd string) (string, error) {
	if container != "" {
		cmd = fmt.Sprintf("sudo docker exec %q %s", container, cmd)
	} else {
		cmd = "sudo " + cmd
	}
	return host.Execute(cmd)
}

// assertADPOwnsTraceReceiver fails the test unless agent-data-plane listens on TCP 8126 and the trace-agent (or its
// socket-activation loader) on adpTraceAgentPort. Without it, an Agent that ignores the ADP settings silently runs the trace-agent alone and the
// ADP variants report a false green.
//
// ss shows the process as "agent-data-plan": /proc/<pid>/comm is capped at 15 characters.
func assertADPOwnsTraceReceiver(t *testing.T, host *components.RemoteHost, container string) {
	t.Helper()
	ok := assert.EventuallyWithT(t, func(c *assert.CollectT) {
		out, err := adpExec(host, container, "ss -lntp 'sport = :8126'")
		if !assert.NoError(c, err, "failed listing TCP/8126 listeners") {
			return
		}
		assert.Contains(c, out, "agent-data-plan", "TCP/8126 should be bound by agent-data-plane; got: %s", out)

		out, err = adpExec(host, container, fmt.Sprintf("ss -lntp 'sport = :%d'", adpTraceAgentPort))
		if !assert.NoError(c, err, "failed listing TCP/%d listeners", adpTraceAgentPort) {
			return
		}
		// The trace-agent is socket-activated: trace-loader holds its receiver until the first connection, then
		// execs the trace-agent with the listener.
		assert.Regexp(c, `"(trace-loader|trace-agent)"`, out,
			"TCP/%d should be bound by the relocated trace-agent or its loader; got: %s", adpTraceAgentPort, out)
	}, 3*time.Minute, 5*time.Second, "timed out waiting for agent-data-plane to own the trace receiver")
	if !ok {
		require.FailNow(t, "agent-data-plane does not own the trace receiver", adpDiagnostics(host, container))
	}
}

// wakeRelocatedTraceAgent makes sure the trace-agent process runs behind ADP. The trace-agent is socket-activated:
// trace-loader holds its receiver and only execs the trace-agent on the first connection. With ADP serving the trace
// intake itself, nothing may have connected yet, so tests that act on the trace-agent process connect first.
func wakeRelocatedTraceAgent(t *testing.T, host *components.RemoteHost) {
	t.Helper()
	_, _ = host.Execute(fmt.Sprintf("curl -s -m 5 -o /dev/null http://127.0.0.1:%d/info", adpTraceAgentPort))
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		_, err := host.Execute("test -s /opt/datadog-agent/run/trace-agent.pid")
		assert.NoError(c, err, "trace-agent.pid not written yet")
	}, 1*time.Minute, 2*time.Second, "the trace-agent did not start behind ADP")
}

// nativeTraceIntakeOn matches the setting in the flat or nested JSON output of `agent-data-plane config --json`.
var nativeTraceIntakeOn = regexp.MustCompile(`"(data_plane\.experimental\.apm\.)?native_trace_intake"\s*:\s*true`)

// assertADPNativeTraceIntake fails the test unless the running ADP reports native trace intake as enabled. It reads
// the configuration ADP actually received, so it also proves that the core Agent passes the
// data_plane.experimental.apm.* settings through.
func assertADPNativeTraceIntake(t *testing.T, host *components.RemoteHost, container string) {
	t.Helper()
	var out string
	ok := assert.EventuallyWithT(t, func(c *assert.CollectT) {
		var err error
		out, err = adpExec(host, container, adpBinary+" -c /etc/datadog-agent/datadog.yaml config --json")
		if !assert.NoError(c, err, "agent-data-plane config failed: %s", out) {
			return
		}
		assert.Regexp(c, nativeTraceIntakeOn, out, "native_trace_intake should be true in ADP's configuration")
	}, 2*time.Minute, 10*time.Second, "timed out reading ADP's configuration")
	if !ok {
		require.FailNow(t, "ADP native trace intake is not enabled",
			"agent-data-plane config --json:\n%s\n%s", truncate(out, 20000), adpDiagnostics(host, container))
	}
}

func adpDiagnostics(host *components.RemoteHost, container string) string {
	var logs string
	if container != "" {
		logs, _ = host.Execute(fmt.Sprintf("sudo docker logs --tail 300 %q 2>&1 | grep -i -E 'data.plane|adp|trace' | tail -100", container))
	} else {
		logs, _ = host.Execute("sudo journalctl -u datadog-agent-data-plane -u agent-data-plane --no-pager -n 200")
	}
	listeners, _ := adpExec(host, container, "ss -lntp")
	return fmt.Sprintf("TCP listeners:\n%s\nagent-data-plane logs:\n%s", listeners, logs)
}

func truncate(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) > n {
		return s[:n] + "..."
	}
	return s
}
