// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package agentplatform

import (
	"bytes"
	"embed"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"text/template"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	agentmodel "github.com/DataDog/agent-payload/v5/process"

	e2eos "github.com/DataDog/datadog-agent/test/e2e-framework/components/os"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/e2e"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/environments"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/provisioners/local/host/byohost"
	"github.com/DataDog/datadog-agent/test/fakeintake/aggregator"
	"github.com/DataDog/datadog-agent/test/fakeintake/client"
)

//go:embed fixtures/aix/*
var aixFixtures embed.FS

// The AIX suites run on the pre-existing host named by LOCAL_VM (see byohost):
// the fakeintake runs on the host running the test, bridged over SSH, and the
// suites install the agent themselves through the official install script.

func aixProvisioner(t *testing.T) e2e.SuiteOption {
	t.Helper()

	provisioner, ok := byohost.LocalVMProvisioner(t,
		byohost.WithDescriptor(e2eos.AixDefault),
		byohost.WithLocalBridgedFakeintake(),
	)
	if !ok {
		t.Skip("LOCAL_VM is not set")
	}
	return e2e.WithProvisioner(provisioner)
}

// aixFixture renders the fixtures/aix/<name> template with data.
func aixFixture(t *testing.T, name string, data any) string {
	t.Helper()

	tmpl, err := template.ParseFS(aixFixtures, "fixtures/aix/"+name)
	require.NoError(t, err, "parsing fixture %s", name)
	var buf bytes.Buffer
	require.NoError(t, tmpl.Execute(&buf, data), "rendering fixture %s", name)
	return buf.String()
}

// writeAIXFile writes content at path on the host and registers a cleanup
// removing the file, so a test's files never leak into the next one.
func writeAIXFile(t *testing.T, env *environments.Host, path, content string) {
	t.Helper()

	_, err := env.RemoteHost.WriteFile(path, []byte(content))
	require.NoError(t, err, "writing %s", path)
	t.Cleanup(func() { _, _ = env.RemoteHost.Execute("rm -f " + path) })
}

func writeAIXFixture(t *testing.T, env *environments.Host, name, path string, data any) {
	t.Helper()

	writeAIXFile(t, env, path, aixFixture(t, name, data))
}

// TestAixInstallSuite installs the package under test through the install
// script.
func TestAixInstallSuite(t *testing.T) {
	// no t.Parallel(): the suites install an agent on a shared host
	e2e.Run(t, &aixInstallSuite{}, aixProvisioner(t))
}

type aixInstallSuite struct {
	e2e.BaseSuite[environments.Host]
}

func (s *aixInstallSuite) SetupSuite() {
	s.BaseSuite.SetupSuite()
	s.T().Log("AIX install suite: installing the package under test")
	installAIXAgent(s.T(), s.Env(), aixTestPackage(s.T()), true, "")
}

func (s *aixInstallSuite) TestAgentRuns() {
	require.True(s.T(), s.Env().Agent.Client.IsReady(), "agent should be running")
}

// TestAixUpgradeSuite installs the base package (the latest stable by
// default), then applies the package under test over it.
func TestAixUpgradeSuite(t *testing.T) {
	e2e.Run(t, &aixUpgradeSuite{}, aixProvisioner(t))
}

type aixUpgradeSuite struct {
	e2e.BaseSuite[environments.Host]
}

func (s *aixUpgradeSuite) SetupSuite() {
	s.BaseSuite.SetupSuite()
	s.T().Log("AIX upgrade suite: installing the base package")
	installAIXAgent(s.T(), s.Env(), aixBasePackage(), true, "")
}

func (s *aixUpgradeSuite) TestUpgrade() {
	// the version display hides the installp build number: compare the
	// installed VRMF instead
	baseVRMF := installedAIXVRMF(s.T(), s.Env())
	require.NotEmpty(s.T(), baseVRMF, "base agent should be running")

	s.T().Logf("upgrading from %s to the package under test", baseVRMF)
	installAIXAgent(s.T(), s.Env(), aixTestPackage(s.T()), false, "")

	s.EventuallyWithT(func(c *assert.CollectT) {
		require.NotEqual(c, baseVRMF, installedAIXVRMF(s.T(), s.Env()), "agent should run the upgraded version")
	}, 2*time.Minute, 10*time.Second, "agent should be upgraded")
	require.True(s.T(), s.Env().Agent.Client.IsReady(), "upgraded agent should be running")
}

// TestAixUninstallSuite installs the package under test and uninstalls it.
func TestAixUninstallSuite(t *testing.T) {
	e2e.Run(t, &aixUninstallSuite{}, aixProvisioner(t))
}

type aixUninstallSuite struct {
	e2e.BaseSuite[environments.Host]
}

func (s *aixUninstallSuite) SetupSuite() {
	s.BaseSuite.SetupSuite()
	s.T().Log("AIX uninstall suite: installing the package under test")
	installAIXAgent(s.T(), s.Env(), aixTestPackage(s.T()), true, "")
}

func (s *aixUninstallSuite) TestUninstall() {
	require.True(s.T(), s.Env().Agent.Client.IsReady(), "agent should run before the uninstall")

	s.T().Log("uninstalling the agent")
	uninstallAIXAgent(s.T(), s.Env())
	s.T().Log("agent uninstalled")

	require.False(s.T(), aixAgentInstalled(s.T(), s.Env()), "the fileset should be removed")
	exists, err := s.Env().RemoteHost.FileExists("/opt/datadog-agent/bin/agent/agent")
	require.NoError(s.T(), err)
	assert.False(s.T(), exists, "the agent binary should be removed")
}

// TestAixFunctionalSuite exercises the running agent: metrics, a custom
// dogstatsd metric, logs, traces, processes, flare, JMX, and packaged python
// checks.
func TestAixFunctionalSuite(t *testing.T) {
	e2e.Run(t, &aixFunctionalSuite{}, aixProvisioner(t))
}

type aixFunctionalSuite struct {
	e2e.BaseSuite[environments.Host]
}

const (
	aixLogPath      = "/var/log/aix-e2e.log"
	aixLogService   = "aix-e2e"
	aixLogLine1     = "aix e2e log line 1"
	aixLogLine2     = "aix e2e log line 2"
	aixJMXPort      = 9010
	aixJMXDir       = "/tmp/e2e-jmx"
	aixTracePath    = "/tmp/aix-e2e-trace.json"
	aixTraceService = "aix-e2e-trace"
)

func (s *aixFunctionalSuite) SetupSuite() {
	s.BaseSuite.SetupSuite()

	s.T().Log("AIX functional suite: installing the package under test")
	installAIXAgent(s.T(), s.Env(), aixTestPackage(s.T()), true, "")
	s.T().Log("writing the functional configuration")

	host := s.Env().RemoteHost
	_, err := host.Execute("mkdir -p /etc/datadog-agent/conf.d/custom_jmx.d /etc/datadog-agent/conf.d/custom_aix.d /etc/datadog-agent/conf.d/custom_logs.d " + aixJMXDir)
	require.NoError(s.T(), err, "creating the configuration directories")

	// http_check: a packaged python check against the fakeintake
	writeAIXFixture(s.T(), s.Env(), "http_check.yaml.tmpl", "/etc/datadog-agent/conf.d/http_check.d/conf.yaml",
		map[string]any{"URL": s.Env().FakeIntake.URL})

	// a custom python check emitting a metric
	writeAIXFixture(s.T(), s.Env(), "custom_aix.py", "/etc/datadog-agent/checks.d/custom_aix.py", nil)
	writeAIXFixture(s.T(), s.Env(), "custom_aix.yaml", "/etc/datadog-agent/conf.d/custom_aix.d/conf.yaml", nil)

	// a JMX endpoint: a java process with JMX remote enabled, collected by
	// jmxfetch. The check yaml alone drives jmxfetch (is_jmx), no python
	// check is involved.
	writeAIXFixture(s.T(), s.Env(), "Sleep.java", aixJMXDir+"/Sleep.java", nil)
	writeAIXFixture(s.T(), s.Env(), "custom_jmx.yaml.tmpl", "/etc/datadog-agent/conf.d/custom_jmx.d/conf.yaml",
		map[string]any{"Port": aixJMXPort})
	s.T().Cleanup(func() {
		_, _ = host.Execute("kill $(ps -ef | awk '/[S]leep/ {print $2}') 2>/dev/null; rm -rf " + aixJMXDir)
	})

	// the log file source lives in conf.d: datadog.yaml has no logs section
	writeAIXFixture(s.T(), s.Env(), "custom_logs.yaml.tmpl", "/etc/datadog-agent/conf.d/custom_logs.d/conf.yaml",
		map[string]any{"Path": aixLogPath, "Service": aixLogService})

	configureAIXAgent(s.T(), s.Env(), aixFixture(s.T(), "datadog_functional.yaml", nil))

	// the tailer attaches at the file's end when the agent starts: log lines
	// are only shipped from here on
	appendAIXLog(s.T(), s.Env(), aixLogLine1)
}

func appendAIXLog(t *testing.T, env *environments.Host, line string) {
	t.Helper()

	_, err := env.RemoteHost.Execute("echo '" + line + "' >> " + aixLogPath)
	require.NoError(t, err, "appending a log line")
}

func (s *aixFunctionalSuite) TestMetrics() {
	s.T().Log("validating core and agent metrics")
	metrics := []string{
		"system.cpu.user",
		"system.mem.total",
		"system.disk.total",
		"system.net.bytes_sent",
		"datadog.agent.running",
	}
	s.EventuallyWithT(func(c *assert.CollectT) {
		for _, name := range metrics {
			m, err := s.Env().FakeIntake.Client().FilterMetrics(name, client.WithMetricValueHigherThan(0))
			require.NoError(c, err, "filtering %s", name)
			require.NotEmpty(c, m, "no %s metric received", name)
		}
	}, 2*time.Minute, 15*time.Second, "core and agent metrics should arrive in fakeintake")
}

func (s *aixFunctionalSuite) TestCustomDogstatsdMetric() {
	s.T().Log("sending a dogstatsd metric and validating it in fakeintake")
	_, err := s.Env().RemoteHost.Execute(`/opt/freeware/bin/python3.12 -c "import socket; socket.socket(socket.AF_INET, socket.SOCK_DGRAM).sendto(b'aix.custom.metric:123|g', ('127.0.0.1', 8125))"`)
	require.NoError(s.T(), err, "sending the dogstatsd metric")

	s.EventuallyWithT(func(c *assert.CollectT) {
		m, err := s.Env().FakeIntake.Client().FilterMetrics("aix.custom.metric", client.WithMetricValueHigherThan(0))
		require.NoError(c, err, "filtering the custom metric")
		require.NotEmpty(c, m, "no aix.custom.metric received")
	}, 1*time.Minute, 10*time.Second, "custom dogstatsd metric should arrive in fakeintake")
}

func (s *aixFunctionalSuite) TestLogs() {
	s.T().Log("appending a second log line and validating both lines in fakeintake")
	appendAIXLog(s.T(), s.Env(), aixLogLine2)

	s.EventuallyWithT(func(c *assert.CollectT) {
		for _, line := range []string{aixLogLine1, aixLogLine2} {
			logs, err := s.Env().FakeIntake.Client().FilterLogs(aixLogService, client.WithMessageContaining(line))
			require.NoError(c, err, "filtering %s", line)
			require.NotEmpty(c, logs, "no %q log received", line)
		}
	}, 2*time.Minute, 10*time.Second, "both log lines should arrive in fakeintake")
}

func (s *aixFunctionalSuite) TestTraces() {
	s.T().Log("posting a trace to the trace agent intake and validating it in fakeintake")
	writeAIXFixture(s.T(), s.Env(), "trace.json.tmpl", aixTracePath, map[string]any{"Service": aixTraceService})
	_, err := s.Env().RemoteHost.Execute(fmt.Sprintf(
		"curl -s -X POST -H 'Content-Type: application/json' -H 'X-Datadog-Trace-Count: 1' --data-binary @%s http://127.0.0.1:8126/v0.4/traces",
		aixTracePath))
	require.NoError(s.T(), err, "posting the trace")

	s.EventuallyWithT(func(c *assert.CollectT) {
		traces, err := s.Env().FakeIntake.Client().GetTraces()
		require.NoError(c, err, "fetching trace payloads")
		found := slices.ContainsFunc(traces, func(payload *aggregator.TracePayload) bool {
			return client.IdxPayloadHasService(payload, aixTraceService)
		})
		require.True(c, found, "no %s trace received", aixTraceService)
	}, 2*time.Minute, 10*time.Second, "the posted trace should arrive in fakeintake")
}

// TestProcesses validates the live process monitoring: the process payload the
// agent ships for the whole host, asserting the agent's own processes are in
// it.
func (s *aixFunctionalSuite) TestProcesses() {
	s.T().Log("validating live process payloads in fakeintake")
	s.EventuallyWithT(func(c *assert.CollectT) {
		procs, err := s.Env().FakeIntake.Client().GetProcesses()
		require.NoError(c, err, "fetching process payloads")
		found := slices.ContainsFunc(procs, func(payload *aggregator.ProcessPayload) bool {
			return slices.ContainsFunc(payload.Processes, func(proc *agentmodel.Process) bool {
				return proc.Command != nil && slices.ContainsFunc(proc.Command.Args, func(arg string) bool {
					return strings.Contains(arg, "datadog-agent")
				})
			})
		})
		require.True(c, found, "no datadog-agent process found in %d payloads", len(procs))
	}, 3*time.Minute, 15*time.Second, "process payloads should contain the agent processes")
}

func (s *aixFunctionalSuite) TestFlare() {
	s.T().Log("sending a flare and validating it in fakeintake")
	_, err := s.Env().RemoteHost.Execute("datadog-agent flare --email e2e-tests@datadog-agent --send")
	require.NoError(s.T(), err, "running flare")

	s.EventuallyWithT(func(c *assert.CollectT) {
		flare, err := s.Env().FakeIntake.Client().GetLatestFlare()
		require.NoError(c, err, "fetching the flare")
		require.NotEmpty(c, flare, "no flare received")
	}, 2*time.Minute, 10*time.Second, "flare should arrive in fakeintake")
}

func (s *aixFunctionalSuite) TestHttpCheck() {
	s.T().Log("validating the http_check service checks")
	s.EventuallyWithT(func(c *assert.CollectT) {
		checks, err := s.Env().FakeIntake.Client().FilterCheckRuns("http.can_connect")
		require.NoError(c, err, "filtering http_check runs")
		require.NotEmpty(c, checks, "no http_check runs received")
	}, 2*time.Minute, 15*time.Second, "http_check runs should arrive in fakeintake")
}

func (s *aixFunctionalSuite) TestCustomPythonCheck() {
	s.T().Log("validating the custom python check metric")
	s.EventuallyWithT(func(c *assert.CollectT) {
		m, err := s.Env().FakeIntake.Client().FilterMetrics("custom.aix.check", client.WithMetricValueHigherThan(0))
		require.NoError(c, err, "filtering the custom check metric")
		require.NotEmpty(c, m, "no custom.aix.check metric received")
	}, 2*time.Minute, 15*time.Second, "custom python check metric should arrive in fakeintake")
}

func (s *aixFunctionalSuite) TestJmxfetch() {
	s.T().Log("starting the JMX target and validating jmxfetch collects it")
	s.ensureJMXTargetUp()

	s.EventuallyWithT(func(c *assert.CollectT) {
		// the target can die mid-test (the LPAR runs under memory
		// pressure): restart it and keep waiting for the metric
		s.ensureJMXTargetUp()
		m, err := s.Env().FakeIntake.Client().FilterMetrics("jvm.heap_memory", client.WithMetricValueHigherThan(0))
		require.NoError(c, err, "filtering the jvm metric")
		require.NotEmpty(c, m, "no jvm.heap_memory metric received")
	}, 3*time.Minute, 15*time.Second, "jmxfetch metrics should arrive in fakeintake")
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

// ensureJMXTargetUp makes sure the JMX target java process is listening: it
// compiles and runs it when it is down.
func (s *aixFunctionalSuite) ensureJMXTargetUp() {
	out, _ := s.Env().RemoteHost.Execute("netstat -an | grep -c '" + strconv.Itoa(aixJMXPort) + " .*LISTEN' || true")
	if strings.TrimSpace(out) != "0" {
		return
	}
	_, err := s.Env().RemoteHost.Execute("javac -d " + aixJMXDir + " " + aixJMXDir + "/Sleep.java")
	require.NoError(s.T(), err, "compiling the JMX target")
	// -Xmx64m: the CI LPAR is small and nearly full; the JVM default heap
	// (half of the RAM) would be killed under memory pressure
	_, err = s.Env().RemoteHost.Execute("nohup java -Xmx64m -Dcom.sun.management.jmxremote.port=" + strconv.Itoa(aixJMXPort) +
		" -Dcom.sun.management.jmxremote.ssl=false -Dcom.sun.management.jmxremote.authenticate=false" +
		" -cp " + aixJMXDir + " Sleep > /dev/null 2>&1 &")
	require.NoError(s.T(), err, "starting the JMX target")
	require.Eventually(s.T(), func() bool {
		out, _ := s.Env().RemoteHost.Execute("netstat -an | grep -c '" + strconv.Itoa(aixJMXPort) + " .*LISTEN' || true")
		return strings.TrimSpace(out) != "0"
	}, 30*time.Second, 2*time.Second, "JMX target should listen")
}
