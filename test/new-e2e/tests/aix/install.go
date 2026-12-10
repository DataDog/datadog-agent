// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package aix

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/components"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/environments"
)

// installAgent installs the .bff named by pkg (URL, local or remote path) on the
// host, configures it for the fakeintake, starts it and waits for it to be
// ready. upgrade keeps an installed agent and applies the package over it, an
// in-place upgrade, instead of uninstalling first.
func installAgent(t *testing.T, env *environments.Host, ddURL, pkg string, upgrade bool) {
	t.Helper()

	host := env.RemoteHost
	run := func(cmd string) string {
		out, err := host.Execute(cmd)
		require.NoError(t, err, cmd)
		return out
	}

	if !upgrade {
		// best-effort cleanup: every run starts from a clean host
		_, _ = host.Execute("stopsrc -s datadog-agent")
		_, _ = host.Execute("installp -u datadog-agent")
		_, _ = host.Execute("rm -rf /opt/datadog-agent /etc/datadog-agent")
	}

	remote := pkg
	switch {
	case pkg == "":
		t.Fatal("no package given")
	case strings.HasPrefix(pkg, "http://"), strings.HasPrefix(pkg, "https://"):
		run("curl -fSL --connect-timeout 30 -o /opt/dd-e2e/agent.bff '" + pkg + "'")
		remote = "/opt/dd-e2e/agent.bff"
	}

	// postinst starts the agent with a stale config: stop it, configure, start
	run("installp -acXgd " + remote + " datadog-agent")
	_, _ = host.Execute("stopsrc -s datadog-agent")
	_, err := host.WriteFile("/etc/datadog-agent/datadog.yaml", []byte("api_key: 00000000000000000000000000000000\ndd_url: "+ddURL+"\n"))
	require.NoError(t, err)
	run("startsrc -s datadog-agent")

	waitForAgentReady(t, host)

	env.Agent = &components.RemoteHostAgent{}
	env.Agent.HostAgentOutput.Host = host.HostOutput
	require.NoError(t, env.Agent.InitFromHost(host))
}

func uninstallAgent(t *testing.T, env *environments.Host) {
	t.Helper()

	_, _ = env.RemoteHost.Execute("stopsrc -s datadog-agent")
	_, err := env.RemoteHost.Execute("installp -u datadog-agent")
	require.NoError(t, err, "installp -u")
	_, _ = env.RemoteHost.Execute("rm -rf /opt/datadog-agent /etc/datadog-agent")
}

// waitForAgentReady waits for health and a fast status: the status CLI blocks
// ~75s while the agent starts up.
func waitForAgentReady(t *testing.T, host *components.RemoteHost) {
	t.Helper()

	require.Eventually(t, func() bool {
		out, _ := host.Execute("datadog-agent health 2>&1")
		return strings.Contains(out, "Agent health: PASS")
	}, 2*time.Minute, 2*time.Second, "agent should become healthy")
	require.Eventually(t, func() bool {
		out, _ := host.Execute("datadog-agent status > /dev/null 2>&1; echo $?")
		return strings.TrimSpace(out) == "0"
	}, 2*time.Minute, 2*time.Second, "agent status should be ready")
}
