// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package agentplatform

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/components"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/environments"
)

// aixPackage identifies a .bff the install script can install. Empty fields
// fall back to the script's defaults: the latest stable of the public bucket.
type aixPackage struct {
	repoURL string
	channel string
	version string
	build   string
}

// aixTestPackage is the package under test, from the AIX_TEST_* environment
// variables: the staging bucket's dev channel by default, where the CI job
// uploads the pipeline's .bff.
func aixTestPackage(t *testing.T) aixPackage {
	t.Helper()

	pkg := aixPackage{
		repoURL: envDefault("AIX_TEST_REPO_URL", "https://dd-agent-aixtesting.s3.amazonaws.com"),
		channel: envDefault("AIX_TEST_CHANNEL", "dev"),
		version: os.Getenv("AIX_TEST_VERSION"),
		build:   envDefault("AIX_TEST_BUILD", "1"),
	}
	require.NotEmpty(t, pkg.version, "AIX_TEST_VERSION is not set")
	return pkg
}

// aixBasePackage is the upgrade base, from the AIX_TEST_BASE_* environment
// variables: the script defaults (the latest stable) when unset.
func aixBasePackage() aixPackage {
	return aixPackage{
		repoURL: os.Getenv("AIX_TEST_BASE_REPO_URL"),
		channel: os.Getenv("AIX_TEST_BASE_CHANNEL"),
		version: os.Getenv("AIX_TEST_BASE_VERSION"),
		build:   os.Getenv("AIX_TEST_BASE_BUILD"),
	}
}

func envDefault(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

// installAIXAgent installs pkg through the official install script
// (cmd/agent/aix/install_aix.sh) and configures the agent for the
// environment's fakeintake. replace uninstalls an installed agent first;
// without it the package applies over the installed one, an in-place upgrade.
func installAIXAgent(t *testing.T, env *environments.Host, pkg aixPackage, replace bool, extraYaml string) {
	t.Helper()

	if replace && aixAgentInstalled(t, env) {
		uninstallAIXAgent(t, env)
	}

	// DD_INSTALL_ONLY leaves the agent stopped: configureAIXAgent starts it
	// with the fakeintake configuration.
	exportVars := []string{"DD_API_KEY=00000000000000000000000000000000", "DD_INSTALL_ONLY=1"}
	for _, e := range []struct{ name, value string }{
		{"DD_REPO_URL", pkg.repoURL},
		{"DD_AGENT_DIST_CHANNEL", pkg.channel},
		{"DD_AGENT_VERSION", pkg.version},
		{"DD_AGENT_BUILD", pkg.build},
	} {
		if e.value != "" {
			exportVars = append(exportVars, e.name+"="+e.value)
		}
	}
	exports := strings.Join(exportVars, " ")
	_, err := env.RemoteHost.Execute(fmt.Sprintf(
		"curl -fsSL https://install.datadoghq.com/scripts/install_aix.sh -o /tmp/e2e-install-aix.sh && %s ksh /tmp/e2e-install-aix.sh", exports))
	require.NoError(t, err, "installing the agent through the install script")

	configureAIXAgent(t, env, extraYaml)

	env.Agent = &components.RemoteHostAgent{}
	env.Agent.HostAgentOutput.Host = env.RemoteHost.HostOutput
	require.NoError(t, env.Agent.InitFromHost(env.RemoteHost))
}

// configureAIXAgent rewrites datadog.yaml (api key, fakeintake URL, extra yaml)
// and restarts all the agent services.
func configureAIXAgent(t *testing.T, env *environments.Host, extraYaml string) {
	t.Helper()

	config := "api_key: 00000000000000000000000000000000\ndd_url: " + env.FakeIntake.URL + "\n" + extraYaml
	_, err := env.RemoteHost.WriteFile("/etc/datadog-agent/datadog.yaml", []byte(config))
	require.NoError(t, err, "writing datadog.yaml")

	stopAIXAgentServices(t, env)
	_, err = env.RemoteHost.Execute("startsrc -g datadog-agent")
	require.NoError(t, err, "starting the agent services")
	waitForAIXAgentReady(t, env)
}

// aixAgentInstalled reports whether the datadog-agent fileset is installed.
func aixAgentInstalled(t *testing.T, env *environments.Host) bool {
	t.Helper()

	out, err := env.RemoteHost.Execute("lslpp -c -l datadog-agent 2>/dev/null | grep -c datadog-agent || true")
	require.NoError(t, err, "checking the installed fileset")
	return strings.TrimSpace(out) != "0"
}

// stopAIXAgentServices stops all the agent services and waits for them to be
// down: stopsrc is asynchronous, and a startsrc right after would race the
// pending stop.
func stopAIXAgentServices(t *testing.T, env *environments.Host) {
	t.Helper()

	// best-effort: the services may already be stopped
	_, _ = env.RemoteHost.Execute("stopsrc -g datadog-agent")
	require.Eventually(t, func() bool {
		out, _ := env.RemoteHost.Execute(`lssrc -g datadog-agent | awk '$NF=="active"||$NF=="stopping"{c++} END{print c+0}'`)
		return strings.TrimSpace(out) == "0"
	}, 1*time.Minute, 2*time.Second, "agent services should stop")
}

func uninstallAIXAgent(t *testing.T, env *environments.Host) {
	t.Helper()

	require.True(t, aixAgentInstalled(t, env), "the agent should be installed before uninstalling")
	stopAIXAgentServices(t, env)
	_, err := env.RemoteHost.Execute("installp -u datadog-agent")
	require.NoError(t, err, "uninstalling the agent")
	_, err = env.RemoteHost.Execute("rm -rf /opt/datadog-agent /etc/datadog-agent")
	require.NoError(t, err, "removing the agent directories")
}

// waitForAIXAgentReady waits for health and status: the status CLI blocks ~75s
// while the agent starts up.
func waitForAIXAgentReady(t *testing.T, env *environments.Host) {
	t.Helper()

	require.Eventually(t, func() bool {
		_, err := env.RemoteHost.Execute("datadog-agent health")
		return err == nil
	}, 2*time.Minute, 2*time.Second, "agent should become healthy")
	require.Eventually(t, func() bool {
		_, err := env.RemoteHost.Execute("datadog-agent status")
		return err == nil
	}, 2*time.Minute, 2*time.Second, "agent status should be ready")
}
