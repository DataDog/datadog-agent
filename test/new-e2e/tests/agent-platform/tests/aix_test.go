// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package agentplatform

import (
	"encoding/binary"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	metricspb "github.com/DataDog/agent-payload/v5/gogen"
	agentmodel "github.com/DataDog/agent-payload/v5/process"

	e2eos "github.com/DataDog/datadog-agent/test/e2e-framework/components/os"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/e2e"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/environments"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/provisioners/local/host/byohost"
	"github.com/DataDog/datadog-agent/test/fakeintake/aggregator"
	"github.com/DataDog/datadog-agent/test/fakeintake/client"
)

// The AIX suites run on the pre-existing host named by LOCAL_VM (see byohost):
// the fakeintake runs on the host running the test, bridged over SSH, and the
// suites install the agent themselves through the official install script.

const (
	aixConfDDir  = "/etc/datadog-agent/conf.d"
	aixChecksDir = "/etc/datadog-agent/checks.d"

	aixCustomAixCheckFile = aixChecksDir + "/custom_aix.py"
	aixCustomAixConfFile  = aixConfDDir + "/custom_aix.d/conf.yaml"
	aixCustomJmxConfFile  = aixConfDDir + "/custom_jmx.d/conf.yaml"
	aixCustomLogsConfFile = aixConfDDir + "/custom_logs.d/conf.yaml"
	aixHTTPCheckConfFile  = aixConfDDir + "/http_check.d/conf.yaml"

	aixLogPath    = "/var/log/aix-e2e.log"
	aixLogService = "aix-e2e"
	aixLogLine    = "aix e2e log line"

	aixJMXPort     = 9010
	aixJMXDir      = "/tmp/e2e-jmx"
	aixJMXJavaFile = aixJMXDir + "/Sleep.java"

	aixTraceAgentPort = 8126
	aixTraceService   = "aix-e2e-trace"

	// dogstatsd stream socket: the default dogstatsd_socket is a datagram
	// socket, which cannot be dialed over ssh (connect() on a SOCK_DGRAM
	// socket fails with EPROTOTYPE), so the stream socket is enabled in the
	// functional configuration
	aixDogstatsdStreamSocket = "/var/run/datadog/dsd-stream.socket"

	aixAgentBinaryFile = "/opt/datadog-agent/bin/agent/agent"
)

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
// script, checks it runs, then uninstalls it.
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

// TestUninstall runs after TestAgentRuns (suite methods run in definition
// order).
func (s *aixInstallSuite) TestUninstall() {
	require.True(s.T(), s.Env().Agent.Client.IsReady(), "agent should run before the uninstall")

	s.T().Log("uninstalling the agent")
	uninstallAIXAgent(s.T(), s.Env())
	s.T().Log("agent uninstalled")

	require.False(s.T(), aixAgentInstalled(s.T(), s.Env()), "the fileset should be removed")
	exists, err := s.Env().RemoteHost.FileExists(aixAgentBinaryFile)
	require.NoError(s.T(), err)
	assert.False(s.T(), exists, "the agent binary should be removed")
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

// TestAixFunctionalSuite exercises the running agent: metrics, a custom
// dogstatsd metric, logs, traces, processes, flare, JMX, and packaged python
// checks.
func TestAixFunctionalSuite(t *testing.T) {
	e2e.Run(t, &aixFunctionalSuite{}, aixProvisioner(t))
}

type aixFunctionalSuite struct {
	e2e.BaseSuite[environments.Host]
}

func (s *aixFunctionalSuite) SetupSuite() {
	s.BaseSuite.SetupSuite()

	s.T().Log("AIX functional suite: installing the package under test")
	installAIXAgent(s.T(), s.Env(), aixTestPackage(s.T()), true, "")
	s.T().Log("writing the functional configuration")

	// http_check: a packaged python check against the fakeintake
	writeTestFixture(s.T(), s.Env(), "http_check.yaml.tmpl", aixHTTPCheckConfFile,
		map[string]any{"URL": s.Env().FakeIntake.URL})

	// a custom python check emitting a metric
	writeTestFixture(s.T(), s.Env(), "custom_aix.py", aixCustomAixCheckFile, nil)
	writeTestFixture(s.T(), s.Env(), "custom_aix.yaml", aixCustomAixConfFile, nil)

	// a JMX endpoint: a java process with JMX remote enabled, collected by
	// jmxfetch. The check yaml alone drives jmxfetch (is_jmx), no python
	// check is involved.
	writeTestFixture(s.T(), s.Env(), "Sleep.java", aixJMXJavaFile, nil)
	writeTestFixture(s.T(), s.Env(), "custom_jmx.yaml.tmpl", aixCustomJmxConfFile,
		map[string]any{"Port": aixJMXPort})

	// the log file source lives in conf.d: datadog.yaml has no logs section
	writeTestFixture(s.T(), s.Env(), "custom_logs.yaml.tmpl", aixCustomLogsConfFile,
		map[string]any{"Path": aixLogPath, "Service": aixLogService})

	configureAndStartAIXAgent(s.T(), s.Env(), aixFixture(s.T(), "datadog_functional.yaml", nil))

	// the earlier suites and the agent startup already sent payloads: start
	// with a clean fakeintake so each test only sees its own
	require.NoError(s.T(), s.Env().FakeIntake.Client().FlushServerAndResetAggregators(), "clearing the fakeintake payloads")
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
	s.T().Log("sending a dogstatsd metric over the dogstatsd stream socket and validating it in fakeintake")
	// the stream socket frames each packet with its 4-byte little-endian
	// length (see the uds listener), unlike the datagram socket or the
	// newline-framed TCP one
	payload := []byte("aix.custom.metric:123|g")
	frame := make([]byte, 4+len(payload))
	binary.LittleEndian.PutUint32(frame, uint32(len(payload)))
	copy(frame[4:], payload)

	conn, err := s.Env().RemoteHost.DialUnix(s.T().Context(), aixDogstatsdStreamSocket)
	require.NoError(s.T(), err, "dialing the dogstatsd socket")
	_, err = conn.Write(frame)
	require.NoError(s.T(), err, "sending the metric")
	require.NoError(s.T(), conn.Close(), "closing the dogstatsd socket")

	s.EventuallyWithT(func(c *assert.CollectT) {
		m, err := s.Env().FakeIntake.Client().FilterMetrics("aix.custom.metric", client.WithMetricValueHigherThan(0))
		require.NoError(c, err, "filtering the custom metric")
		require.NotEmpty(c, m, "no aix.custom.metric received")
		// the gauge is submitted once, with value 123
		found := slices.ContainsFunc(m, func(series *aggregator.MetricSeries) bool {
			return slices.ContainsFunc(series.Points, func(point *metricspb.MetricPayload_MetricPoint) bool {
				return point.Value == 123
			})
		})
		require.True(c, found, "no aix.custom.metric point with value 123")
	}, 1*time.Minute, 10*time.Second, "custom dogstatsd metric should arrive in fakeintake")
}

func (s *aixFunctionalSuite) TestLogs() {
	s.T().Log("appending a log line and validating it in fakeintake")
	// the tailer starts at the file's end: the line must be appended once
	// the agent runs
	_, err := s.Env().RemoteHost.Execute("echo '" + aixLogLine + "' >> " + aixLogPath)
	require.NoError(s.T(), err, "appending the log line")

	s.EventuallyWithT(func(c *assert.CollectT) {
		logs, err := s.Env().FakeIntake.Client().FilterLogs(aixLogService, client.WithMessageContaining(aixLogLine))
		require.NoError(c, err, "filtering the logs")
		require.NotEmpty(c, logs, "no %q log received", aixLogLine)
	}, 2*time.Minute, 10*time.Second, "the log line should arrive in fakeintake")
}

func (s *aixFunctionalSuite) TestTraces() {
	s.T().Log("posting a trace to the trace agent intake and validating it in fakeintake")
	// the client dials the trace agent through the ssh connection: no curl
	// command nor payload file on the host
	httpClient := s.Env().RemoteHost.NewHTTPClient()
	req, err := http.NewRequest(http.MethodPost, fmt.Sprintf("http://127.0.0.1:%d/v0.4/traces", aixTraceAgentPort),
		strings.NewReader(aixFixture(s.T(), "trace.json.tmpl", map[string]any{"Service": aixTraceService})))
	require.NoError(s.T(), err, "building the trace request")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Datadog-Trace-Count", "1")
	resp, err := httpClient.Do(req)
	require.NoError(s.T(), err, "posting the trace")
	defer resp.Body.Close()
	require.Equal(s.T(), http.StatusOK, resp.StatusCode, "the trace intake should accept the trace")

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
		require.NotEmpty(c, m, "no custom.aix.check received")
		// the check gauges the metric at 42
		found := slices.ContainsFunc(m, func(series *aggregator.MetricSeries) bool {
			return slices.ContainsFunc(series.Points, func(point *metricspb.MetricPayload_MetricPoint) bool {
				return point.Value == 42
			})
		})
		require.True(c, found, "no custom.aix.check point with value 42")
	}, 2*time.Minute, 15*time.Second, "custom python check metric should arrive in fakeintake")
}

func (s *aixFunctionalSuite) TestJmxfetch() {
	s.T().Log("starting the JMX target and validating jmxfetch collects it")
	s.EventuallyWithT(func(c *assert.CollectT) {
		// the target can die mid-test (the LPAR runs under memory
		// pressure): ensureJMXTargetUp starts it back and the loop keeps
		// waiting for the metric
		s.ensureJMXTargetUp()
		m, err := s.Env().FakeIntake.Client().FilterMetrics("jvm.heap_memory", client.WithMetricValueHigherThan(0))
		require.NoError(c, err, "filtering the jvm metric")
		require.NotEmpty(c, m, "no jvm.heap_memory metric received")
	}, 3*time.Minute, 15*time.Second, "jmxfetch metrics should arrive in fakeintake")
}

// ensureJMXTargetUp makes sure the JMX target java process is listening: it
// compiles and runs it when it is down.
func (s *aixFunctionalSuite) ensureJMXTargetUp() {
	if s.jmxTargetListens() {
		return
	}
	_, err := s.Env().RemoteHost.Execute("javac -d " + aixJMXDir + " " + aixJMXJavaFile)
	require.NoError(s.T(), err, "compiling the JMX target")
	// -Xmx64m: the CI LPAR is small and nearly full; the JVM default heap
	// (half of the RAM) would be killed under memory pressure
	_, err = s.Env().RemoteHost.Execute("nohup java -Xmx64m -Dcom.sun.management.jmxremote.port=" + strconv.Itoa(aixJMXPort) +
		" -Dcom.sun.management.jmxremote.ssl=false -Dcom.sun.management.jmxremote.authenticate=false" +
		" -cp " + aixJMXDir + " Sleep > /dev/null 2>&1 &")
	require.NoError(s.T(), err, "starting the JMX target")
	s.T().Cleanup(func() {
		_, _ = s.Env().RemoteHost.Execute("kill $(ps -ef | awk '/[S]leep/ {print $2}') 2>/dev/null; rm -rf " + aixJMXDir)
	})
	require.Eventually(s.T(), s.jmxTargetListens, 30*time.Second, 2*time.Second, "JMX target should listen")
}

// jmxTargetListens reports whether the JMX target is listening: grep exits
// non-zero when netstat has no matching line.
func (s *aixFunctionalSuite) jmxTargetListens() bool {
	_, err := s.Env().RemoteHost.Execute("netstat -an | grep '" + strconv.Itoa(aixJMXPort) + " .*LISTEN'")
	return err == nil
}
