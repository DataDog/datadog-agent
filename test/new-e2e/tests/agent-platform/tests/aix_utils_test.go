// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package agentplatform

import (
	"bytes"
	"embed"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"text/template"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/agentparams"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/components"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/environments"
	sshclient "github.com/DataDog/datadog-agent/test/e2e-framework/testing/utils/e2e/client"
)

//go:embed fixtures/aix/*
var aixFixtures embed.FS

// aixFixture renders the fixtures/aix/<name> template with data.
func aixFixture(t *testing.T, name string, data any) string {
	t.Helper()

	tmpl, err := template.ParseFS(aixFixtures, "fixtures/aix/"+name)
	require.NoError(t, err, "parsing fixture %s", name)
	var buf bytes.Buffer
	require.NoError(t, tmpl.Execute(&buf, data), "rendering fixture %s", name)
	return buf.String()
}

// writeTestFile writes content at path on the host, creating the parent
// directory, and registers a cleanup removing the file, so a test's files
// never leak into the next one.
func writeTestFile(t *testing.T, env *environments.Host, path, content string) {
	t.Helper()

	_, err := env.RemoteHost.Execute("mkdir -p " + filepath.Dir(path))
	require.NoError(t, err, "creating %s", filepath.Dir(path))
	_, err = env.RemoteHost.WriteFile(path, []byte(content))
	require.NoError(t, err, "writing %s", filepath.Base(path))
	t.Cleanup(func() { _, _ = env.RemoteHost.Execute("rm -f " + path) })
}

func writeTestFixture(t *testing.T, env *environments.Host, name, path string, data any) {
	t.Helper()

	writeTestFile(t, env, path, aixFixture(t, name, data))
}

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

	t.Log("installing the agent through the install script")
	if replace && aixAgentInstalled(t, env) {
		t.Log("an agent is installed, uninstalling it first")
		uninstallAIXAgent(t, env)
	}

	// DD_INSTALL_ONLY leaves the agent stopped: configureAndStartAIXAgent
	// starts it with the fakeintake configuration.
	envVars := sshclient.EnvVar{
		"DD_API_KEY":      "00000000000000000000000000000000",
		"DD_INSTALL_ONLY": "1",
	}
	for name, value := range map[string]string{
		"DD_REPO_URL":           pkg.repoURL,
		"DD_AGENT_DIST_CHANNEL": pkg.channel,
		"DD_AGENT_VERSION":      pkg.version,
		"DD_AGENT_BUILD":        pkg.build,
	} {
		if value != "" {
			envVars[name] = value
		}
	}
	// the pipeline runs inside ksh -c: the DD_* variables the framework
	// prefixes to the command apply to the pipeline itself, not the piped
	// script
	_, err := env.RemoteHost.Execute(
		"ksh -c 'curl -fsSL https://install.datadoghq.com/scripts/install_aix.sh | ksh'",
		sshclient.WithEnvVariables(envVars))
	require.NoError(t, err, "installing the agent through the install script")
	t.Log("agent installed")

	configureAndStartAIXAgent(t, env, extraYaml)

	env.Agent = &components.RemoteHostAgent{}
	env.Agent.HostAgentOutput.Host = env.RemoteHost.HostOutput
	require.NoError(t, env.Agent.InitFromHost(env.RemoteHost))
}

// configureAndStartAIXAgent rewrites datadog.yaml (api key, the fakeintake
// endpoints, extra yaml) and starts all the agent services.
func configureAndStartAIXAgent(t *testing.T, env *environments.Host, extraYaml string) {
	t.Helper()

	// stop the running agent before updating its configuration so it never
	// picks up a half-written config
	stopAIXAgentServices(t, env)

	t.Log("configuring the agent")
	fi := env.FakeIntake
	config := "api_key: 00000000000000000000000000000000\n" +
		agentparams.IntakeHostnameConfig(fi.Scheme, fi.Host, int(fi.Port)) + extraYaml
	_, err := env.RemoteHost.WriteFile("/etc/datadog-agent/datadog.yaml", []byte(config))
	require.NoError(t, err, "writing datadog.yaml")

	t.Log("starting the agent services")
	_, err = env.RemoteHost.Execute("startsrc -g datadog-agent")
	require.NoError(t, err, "starting the agent services")
	waitForAIXAgentReady(t, env)
	t.Log("agent is ready")
}

// aixAgentInstalled reports whether the datadog-agent fileset is installed.
func aixAgentInstalled(t *testing.T, env *environments.Host) bool {
	t.Helper()

	out, err := env.RemoteHost.Execute("lslpp -c -l datadog-agent 2>/dev/null | grep -c datadog-agent || true")
	require.NoError(t, err, "checking the installed fileset")
	return strings.TrimSpace(out) != "0"
}

func uninstallAIXAgent(t *testing.T, env *environments.Host) {
	t.Helper()

	require.True(t, aixAgentInstalled(t, env), "the agent should be installed before uninstalling")
	_, err := env.RemoteHost.Execute("stopsrc -g datadog-agent")
	require.NoError(t, err, "stopping the agent services")
	_, err = env.RemoteHost.Execute("installp -u datadog-agent")
	require.NoError(t, err, "uninstalling the agent")
	_, err = env.RemoteHost.Execute("rm -rf /opt/datadog-agent /etc/datadog-agent")
	require.NoError(t, err, "removing the agent directories")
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

// waitForAIXAgentReady waits for the health and status commands to succeed.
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

// installedAIXVRMF returns the installed fileset's VRMF (e.g. "7.86.0.3").
func installedAIXVRMF(t *testing.T, env *environments.Host) string {
	t.Helper()

	out, err := env.RemoteHost.Execute("lslpp -c -l datadog-agent 2>/dev/null | grep -v '^#' | head -1")
	require.NoError(t, err)
	fields := strings.Split(strings.TrimSpace(out), ":")
	require.GreaterOrEqual(t, len(fields), 3, "unexpected lslpp output: %q", out)
	return fields[2]
}
