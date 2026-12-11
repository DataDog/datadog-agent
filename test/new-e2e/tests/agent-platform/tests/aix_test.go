// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package agentplatform

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	e2eos "github.com/DataDog/datadog-agent/test/e2e-framework/components/os"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/e2e"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/environments"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/provisioners/local/host/byohost"
	"github.com/DataDog/datadog-agent/test/fakeintake/client"
)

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
	aixLogPath    = "/var/log/aix-e2e.log"
	aixLogService = "aix-e2e"
	aixJMXPort    = 9010
)

func (s *aixFunctionalSuite) SetupSuite() {
	s.BaseSuite.SetupSuite()

	s.T().Log("AIX functional suite: installing the package under test")
	installAIXAgent(s.T(), s.Env(), aixTestPackage(s.T()), true, "")
	s.T().Log("writing the functional configuration")

	host := s.Env().RemoteHost
	_, err := host.Execute("mkdir -p /etc/datadog-agent/conf.d/custom_jmx.d /etc/datadog-agent/conf.d/custom_aix.d /etc/datadog-agent/conf.d/custom_logs.d /tmp/e2e-jmx")
	require.NoError(s.T(), err, "creating the configuration directories")
	write := func(path, content string) {
		_, err := host.WriteFile(path, []byte(content))
		require.NoError(s.T(), err, "writing %s", path)
	}

	// http_check: a packaged python check against the fakeintake
	write("/etc/datadog-agent/conf.d/http_check.d/conf.yaml", `
init_config:
instances:
  - name: fakeintake
    url: `+s.Env().FakeIntake.URL+`/fakeintake/payloads?endpoint=/api/v2/series
`)

	// a custom python check emitting a metric
	write("/etc/datadog-agent/checks.d/custom_aix.py", `
from datadog_checks.base import AgentCheck

class CustomAixCheck(AgentCheck):
    def check(self, instance):
        self.gauge('custom.aix.check', 42)
`)
	write("/etc/datadog-agent/conf.d/custom_aix.d/conf.yaml", `
init_config: {}
instances:
  - {}
`)

	// a JMX endpoint: a java process with JMX remote enabled, collected by jmxfetch
	write("/tmp/e2e-jmx/Sleep.java", `
public class Sleep {
    public static void main(String[] args) throws Exception {
        Thread.sleep(Long.MAX_VALUE);
    }
}
`)
	_, err = host.Execute("javac /tmp/e2e-jmx/Sleep.java")
	require.NoError(s.T(), err, "compiling the JMX target")
	// -Xmx64m: the CI LPAR is small and nearly full; the JVM default heap
	// (half of the RAM) would be killed under memory pressure
	_, err = host.Execute("nohup java -Xmx64m -Dcom.sun.management.jmxremote.port=" + strconv.Itoa(aixJMXPort) +
		" -Dcom.sun.management.jmxremote.ssl=false -Dcom.sun.management.jmxremote.authenticate=false" +
		" -cp /tmp/e2e-jmx Sleep > /dev/null 2>&1 &")
	require.NoError(s.T(), err, "starting the JMX target")
	s.T().Cleanup(func() {
		_, _ = host.Execute("kill $(ps -ef | awk '/[S]leep/ {print $2}') 2>/dev/null; rm -rf /tmp/e2e-jmx")
	})
	// the JMX collection itself runs in jmxfetch: the python check is a stub
	write("/etc/datadog-agent/checks.d/custom_jmx.py", `
from datadog_checks.base import AgentCheck

class CustomJmxCheck(AgentCheck):
    def check(self, instance):
        pass
`)
	write("/etc/datadog-agent/conf.d/custom_jmx.d/conf.yaml", `
init_config:
  is_jmx: true
  collect_default_metrics: true
instances:
  - host: 127.0.0.1
    port: `+strconv.Itoa(aixJMXPort)+`
`)

	write(aixLogPath, "aix e2e log line\n")

	// the log file source lives in conf.d: datadog.yaml has no logs section.
	// The tailer starts at the file's end: TestLogs ships lines appended after.
	write("/etc/datadog-agent/conf.d/custom_logs.d/conf.yaml", `
logs:
  - type: file
    path: `+aixLogPath+`
    service: `+aixLogService+`
    source: `+aixLogService+`
`)
	configureAIXAgent(s.T(), s.Env(), "")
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
	for _, name := range metrics {
		s.EventuallyWithT(func(c *assert.CollectT) {
			m, err := s.Env().FakeIntake.Client().FilterMetrics(name, client.WithMetricValueHigherThan(0))
			if err != nil {
				c.Errorf("filtering %s: %v", name, err)
				return
			}
			require.NotEmpty(c, m, "no %s metric received", name)
		}, 2*time.Minute, 15*time.Second, "%s metrics should arrive in fakeintake", name)
	}
}

func (s *aixFunctionalSuite) TestCustomDogstatsdMetric() {
	s.T().Log("sending a dogstatsd metric and validating it in fakeintake")
	_, err := s.Env().RemoteHost.Execute(`/opt/freeware/bin/python3.12 -c "import socket; socket.socket(socket.AF_INET, socket.SOCK_DGRAM).sendto(b'aix.custom.metric:123|g', ('127.0.0.1', 8125))"`)
	require.NoError(s.T(), err, "sending the dogstatsd metric")

	s.EventuallyWithT(func(c *assert.CollectT) {
		m, err := s.Env().FakeIntake.Client().FilterMetrics("aix.custom.metric", client.WithMetricValueHigherThan(0))
		if err != nil {
			c.Errorf("filtering the custom metric: %v", err)
			return
		}
		require.NotEmpty(c, m, "no aix.custom.metric received")
	}, 1*time.Minute, 10*time.Second, "custom dogstatsd metric should arrive in fakeintake")
}

func (s *aixFunctionalSuite) TestLogs() {
	s.T().Log("writing a log line and validating it in fakeintake")
	_, err := s.Env().RemoteHost.Execute("echo 'aix e2e log line 2' >> " + aixLogPath)
	require.NoError(s.T(), err, "writing a log line")

	s.EventuallyWithT(func(c *assert.CollectT) {
		logs, err := s.Env().FakeIntake.Client().FilterLogs(aixLogService, client.WithMessageContaining("aix e2e log line"))
		if err != nil {
			c.Errorf("filtering logs: %v", err)
			return
		}
		require.NotEmpty(c, logs, "no logs received")
	}, 2*time.Minute, 10*time.Second, "logs should arrive in fakeintake")
}

func (s *aixFunctionalSuite) TestTraces() {
	s.T().Log("validating the trace agent ships its internal metrics")
	// the trace agent's internal metrics flow through the metrics pipeline
	s.EventuallyWithT(func(c *assert.CollectT) {
		m, err := s.Env().FakeIntake.Client().FilterMetrics("datadog.trace_agent.cpu_percent", client.WithMetricValueHigherThan(0))
		if err != nil {
			c.Errorf("filtering the trace agent metric: %v", err)
			return
		}
		require.NotEmpty(c, m, "no trace agent metric received")
	}, 3*time.Minute, 15*time.Second, "trace agent metrics should arrive in fakeintake")
}

// TestProcesses validates the live process monitoring: the process payload the
// agent ships for the whole host, asserting the agent's own processes are in
// it.
func (s *aixFunctionalSuite) TestProcesses() {
	s.T().Log("validating live process payloads in fakeintake")
	s.EventuallyWithT(func(c *assert.CollectT) {
		procs, err := s.Env().FakeIntake.Client().GetProcesses()
		if err != nil {
			c.Errorf("fetching process payloads: %v", err)
			return
		}
		for _, payload := range procs {
			for _, proc := range payload.Processes {
				if proc.Command != nil && strings.Contains(strings.Join(proc.Command.Args, " "), "datadog-agent") {
					return
				}
			}
		}
		c.Errorf("no datadog-agent process found in %d payloads", len(procs))
	}, 3*time.Minute, 15*time.Second, "process payloads should contain the agent processes")
}

func (s *aixFunctionalSuite) TestFlare() {
	s.T().Log("sending a flare and validating it in fakeintake")
	_, err := s.Env().RemoteHost.Execute("datadog-agent flare --email e2e-tests@datadog-agent --send --keep-archive")
	require.NoError(s.T(), err, "running flare")

	s.EventuallyWithT(func(c *assert.CollectT) {
		flare, err := s.Env().FakeIntake.Client().GetLatestFlare()
		if err != nil {
			c.Errorf("fetching the flare: %v", err)
			return
		}
		require.NotEmpty(c, flare, "no flare received")
	}, 2*time.Minute, 10*time.Second, "flare should arrive in fakeintake")
}

func (s *aixFunctionalSuite) TestHttpCheck() {
	s.T().Log("validating the http_check service checks")
	s.EventuallyWithT(func(c *assert.CollectT) {
		checks, err := s.Env().FakeIntake.Client().FilterCheckRuns("http.can_connect")
		if err != nil {
			c.Errorf("filtering http_check runs: %v", err)
			return
		}
		require.NotEmpty(c, checks, "no http_check runs received")
	}, 2*time.Minute, 15*time.Second, "http_check runs should arrive in fakeintake")
}

func (s *aixFunctionalSuite) TestCustomPythonCheck() {
	s.T().Log("validating the custom python check metric")
	s.EventuallyWithT(func(c *assert.CollectT) {
		m, err := s.Env().FakeIntake.Client().FilterMetrics("custom.aix.check", client.WithMetricValueHigherThan(0))
		if err != nil {
			c.Errorf("filtering the custom check metric: %v", err)
			return
		}
		require.NotEmpty(c, m, "no custom.aix.check metric received")
	}, 2*time.Minute, 15*time.Second, "custom python check metric should arrive in fakeintake")
}

func (s *aixFunctionalSuite) TestJmxfetch() {
	s.T().Log("validating jmxfetch collects the JMX target")
	s.ensureJMXTargetUp()

	s.EventuallyWithT(func(c *assert.CollectT) {
		m, err := s.Env().FakeIntake.Client().FilterMetrics("jvm.heap_memory", client.WithMetricValueHigherThan(0))
		if err != nil {
			c.Errorf("filtering the jvm metric: %v", err)
			return
		}
		require.NotEmpty(c, m, "no jvm.heap_memory.used metric received")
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
// can exit mid-suite, and jmxfetch reports connection refused until it is back.
func (s *aixFunctionalSuite) ensureJMXTargetUp() {
	out, _ := s.Env().RemoteHost.Execute("netstat -an | grep -c '" + strconv.Itoa(aixJMXPort) + " .*LISTEN' || true")
	if strings.TrimSpace(out) != "0" {
		return
	}
	_, err := s.Env().RemoteHost.Execute("javac -d /tmp/e2e-jmx /tmp/e2e-jmx/Sleep.java")
	require.NoError(s.T(), err, "recompiling the JMX target")
	_, err = s.Env().RemoteHost.Execute("nohup java -Xmx64m -Dcom.sun.management.jmxremote.port=" + strconv.Itoa(aixJMXPort) +
		" -Dcom.sun.management.jmxremote.ssl=false -Dcom.sun.management.jmxremote.authenticate=false" +
		" -cp /tmp/e2e-jmx Sleep > /dev/null 2>&1 &")
	require.NoError(s.T(), err, "restarting the JMX target")
	require.Eventually(s.T(), func() bool {
		out, _ := s.Env().RemoteHost.Execute("netstat -an | grep -c '" + strconv.Itoa(aixJMXPort) + " .*LISTEN' || true")
		return strings.TrimSpace(out) != "0"
	}, 30*time.Second, 2*time.Second, "JMX target should listen")
}
