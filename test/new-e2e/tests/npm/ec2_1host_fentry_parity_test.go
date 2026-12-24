// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package npm

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/dockeragentparams"
	e2eos "github.com/DataDog/datadog-agent/test/e2e-framework/components/os"
	"github.com/DataDog/datadog-agent/test/e2e-framework/scenarios/aws/ec2"
	"github.com/DataDog/datadog-agent/test/e2e-framework/scenarios/aws/ec2docker"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/e2e"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/environments"
	awsdocker "github.com/DataDog/datadog-agent/test/e2e-framework/testing/provisioners/aws/docker"
)

// The kprobe vs fentry parity suite runs two agents on one VM, both containers
// of the same image with their own system-probe and pid:host, like the twin
// agents of a parity cluster: the framework's agent container on the kprobe
// connection tracer, and a copy of it on fentry with a different hostname. Both
// report to the one fakeintake, where the hostname tells them apart. A scripted
// workload then makes TCP, UDP (including a dual-stack server), DNS, TLS,
// refused and reset connections, and the test checks that both agents report
// exactly the same totals for every workload connection, and that those totals
// match what the workload itself did. Both agents' totals are written to the
// suite's output directory, pass or fail.
const (
	parityKprobeHostname  = "parity-kprobe"
	parityFentryHostname  = "parity-fentry"
	parityFentryContainer = "parity-fentry"
	parityWorkDir         = "/tmp/fentry-parity"

	// how long the sides must keep agreeing before the test passes: longer than
	// one 30s connections check interval, so a late payload from either agent
	// would show up first
	paritySettleTime = 45 * time.Second
)

type fentryParitySuite struct {
	e2e.BaseSuite[environments.DockerHost]
}

// each entry point needs its own suite type, which names its stack

type fentryParityUbuntu2204Suite struct{ fentryParitySuite }

type fentryParityUbuntu2404Suite struct{ fentryParitySuite }

func fentryParityProvisioner(osDesc e2eos.Descriptor) e2e.SuiteOption {
	return e2e.WithProvisioner(awsdocker.Provisioner(awsdocker.WithRunOptions(
		ec2docker.WithEC2VMOptions(ec2.WithOS(osDesc)),
		ec2docker.WithAgentOptions(
			dockeragentparams.WithAgentServiceEnvVariable("DD_SYSTEM_PROBE_NETWORK_ENABLED", pulumi.StringPtr("true")),
			dockeragentparams.WithAgentServiceEnvVariable("DD_NETWORK_CONFIG_ENABLE_FENTRY", pulumi.StringPtr("false")),
			dockeragentparams.WithAgentServiceEnvVariable("DD_HOSTNAME", pulumi.StringPtr(parityKprobeHostname)),
			// the workload's DNS queries go to systemd-resolved on 127.0.0.53,
			// which system-probe otherwise leaves out of DNS stats
			dockeragentparams.WithAgentServiceEnvVariable("DD_COLLECT_LOCAL_DNS", pulumi.StringPtr("true")),
		),
	)))
}

// The kernels are those of the pinned e2e AMIs in platforms.json, which the
// suite logs; with the AMIs of 2026-12-16 they are 6.8.0-1073-aws (22.04) and
// 7.0.0-1021-aws (24.04)

// TestEC2FentryParityUbuntu2204Suite runs on Ubuntu 22.04's 6.8 AWS kernel
func TestEC2FentryParityUbuntu2204Suite(t *testing.T) {
	t.Parallel()
	e2e.Run(t, &fentryParityUbuntu2204Suite{}, fentryParityProvisioner(e2eos.Ubuntu2204))
}

// TestEC2FentryParityUbuntu2404Suite runs on Ubuntu 24.04's rolling AWS kernel, 7.0 as of the pinned AMI
func TestEC2FentryParityUbuntu2404Suite(t *testing.T) {
	t.Parallel()
	e2e.Run(t, &fentryParityUbuntu2404Suite{}, fentryParityProvisioner(e2eos.Ubuntu2404))
}

func (s *fentryParitySuite) SetupSuite() {
	s.BaseSuite.SetupSuite()
	defer s.CleanupOnSetupFailure()

	host := s.Env().RemoteHost
	s.T().Logf("kernel: %s", strings.TrimSpace(host.MustExecute("uname -srv")))

	host.MustExecute("mkdir -p " + parityWorkDir)
	_, err := host.WriteFile(parityWorkDir+"/workload.py", []byte(fentryParityWorkloadScript))
	require.NoError(s.T(), err)

	s.startFentryAgent()
	s.waitForTracer(s.Env().Agent.ContainerName, "kprobe")
	s.waitForTracer(parityFentryContainer, "fentry")

	// both agents must be reporting before the workload runs. A reused stack's
	// fakeintake still holds the payloads of the previous fentry container, so
	// only payloads sent from now on count.
	require.NoError(s.T(), s.Env().FakeIntake.Client().FlushServerAndResetAggregators())
	require.True(s.T(), s.EventuallyWithT(func(c *assert.CollectT) {
		names, err := s.Env().FakeIntake.Client().GetConnectionsNames()
		if !assert.NoError(c, err) {
			return
		}
		for _, h := range []string{parityKprobeHostname, parityFentryHostname} {
			assert.True(c, hasHostname(names, h), "no connections payload from %s yet (have %v)", h, names)
		}
	}, 5*time.Minute, 10*time.Second, "both agents should report connections"))
}

func hasHostname(names []string, hostname string) bool {
	for _, n := range names {
		if n == hostname || strings.HasPrefix(n, hostname+"/") {
			return true
		}
	}
	return false
}

// dockerContainer is the part of `docker inspect` needed to clone a container
type dockerContainer struct {
	Config struct {
		Image string
		Env   []string
	}
	HostConfig struct {
		Privileged  bool
		PidMode     string
		CapAdd      []string
		SecurityOpt []string
	}
	Mounts []struct {
		Type        string
		Source      string
		Destination string
		RW          bool
	}
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// startFentryAgent starts a copy of the framework's agent container, from the
// same image with the same configuration, switched to the fentry tracer. Copying
// the running container keeps both sides identical apart from the tracer and
// the hostname, whatever the framework configures, and needs no image pull.
func (s *fentryParitySuite) startFentryAgent() {
	host := s.Env().RemoteHost
	// SetupSuite can run again on the same VM
	host.MustExecute("docker rm -f " + parityFentryContainer + " >/dev/null 2>&1; true")

	var inspected []dockerContainer
	require.NoError(s.T(), json.Unmarshal([]byte(host.MustExecute("docker inspect "+s.Env().Agent.ContainerName)), &inspected))
	require.Len(s.T(), inspected, 1)
	src := inspected[0]

	override := map[string]string{
		"DD_HOSTNAME":                     parityFentryHostname,
		"DD_NETWORK_CONFIG_ENABLE_FENTRY": "true",
		// fail instead of silently running a second kprobe tracer
		"DD_NETWORK_CONFIG_ALLOW_KPROBE_FALLBACK": "false",
	}
	var env strings.Builder
	for _, kv := range src.Config.Env {
		k, _, _ := strings.Cut(kv, "=")
		if _, ok := override[k]; ok {
			continue
		}
		// check without printing the value, which can be a secret
		require.False(s.T(), strings.Contains(kv, "\n"), "env var %s holds a newline, so it can't go in an env file", k)
		env.WriteString(kv + "\n")
	}
	for k, v := range override {
		env.WriteString(k + "=" + v + "\n")
	}
	// the env file holds the API key: keep it private, and remove it once the
	// container has started
	envFile := parityWorkDir + "/fentry-agent.env"
	host.MustExecute("install -m 600 /dev/null " + envFile)
	_, err := host.WriteFile(envFile, []byte(env.String()))
	require.NoError(s.T(), err)
	defer func() { _, _ = host.Execute("rm -f " + envFile) }()

	args := []string{"docker", "run", "-d", "--name", parityFentryContainer, "--env-file", envFile}
	if src.HostConfig.Privileged {
		args = append(args, "--privileged")
	}
	if src.HostConfig.PidMode != "" {
		args = append(args, "--pid", src.HostConfig.PidMode)
	}
	for _, c := range src.HostConfig.CapAdd {
		args = append(args, "--cap-add", c)
	}
	for _, o := range src.HostConfig.SecurityOpt {
		args = append(args, "--security-opt", o)
	}
	for _, m := range src.Mounts {
		// /var/run/datadog holds the agents' DogStatsD and APM sockets, which
		// the two agents can't share
		if m.Type != "bind" || m.Destination == "/var/run/datadog" {
			continue
		}
		v := m.Source + ":" + m.Destination
		if !m.RW {
			v += ":ro"
		}
		args = append(args, "-v", v)
	}
	args = append(args, src.Config.Image)

	quoted := make([]string, len(args))
	for i, a := range args {
		quoted[i] = shellQuote(a)
	}
	s.T().Logf("starting the fentry agent from %s", src.Config.Image)
	host.MustExecute(strings.Join(quoted, " "))
}

// systemProbeLog returns what system-probe has logged in a container, both to
// its log file and to the container's output, whichever the image uses
func (s *fentryParitySuite) systemProbeLog(container string) string {
	// Execute returns nothing on a non-zero exit, so the command must succeed
	// even when one of the two sources has nothing
	out, _ := s.Env().RemoteHost.Execute(fmt.Sprintf(
		"docker exec %[1]s cat /var/log/datadog/system-probe.log 2>/dev/null; docker logs %[1]s 2>&1 | grep -i 'SYS-PROBE'; true", container))
	return out
}

// waitForTracer waits until the container's system-probe has loaded the named
// connection tracer, and fails early if it loaded another one. A "failed to
// load" line alone isn't final: system-probe can retry with another
// configuration and then load the tracer.
func (s *fentryParitySuite) waitForTracer(container, tracer string) {
	want := tracer + " tracer loaded successfully"
	others := []string{"kprobe tracer loaded successfully", "fentry tracer loaded successfully", "sk tracer loaded successfully"}
	var mu sync.Mutex
	var wrong, log string
	ok := s.EventuallyWithT(func(c *assert.CollectT) {
		l := s.systemProbeLog(container)
		mu.Lock()
		defer mu.Unlock()
		log = l
		if strings.Contains(l, want) {
			return
		}
		for _, o := range others {
			if o != want && strings.Contains(l, o) {
				// stop polling; reported below
				wrong = o
				return
			}
		}
		assert.Fail(c, "tracer not loaded yet", "%s system-probe hasn't loaded the %s tracer yet", container, tracer)
	}, 5*time.Minute, 10*time.Second, "%s should run the %s tracer", container, tracer)
	mu.Lock()
	defer mu.Unlock()
	require.True(s.T(), ok && wrong == "", "%s system-probe should have loaded the %s tracer (other tracer: %q); its tracer log lines:\n%s",
		container, tracer, wrong, tracerLogLines(log))
	s.T().Logf("%s: %s", container, want)
}

func tracerLogLines(log string) string {
	var lines []string
	for _, l := range strings.Split(log, "\n") {
		if strings.Contains(l, "tracer") {
			lines = append(lines, l)
		}
	}
	return strings.Join(lines, "\n")
}

func (s *fentryParitySuite) BeforeTest(suiteName, testName string) {
	s.BaseSuite.BeforeTest(suiteName, testName)
	// the comparison covers only the workload's PID, but a previous run's
	// payloads would still make the fakeintake slower to query
	s.Env().FakeIntake.Client().FlushServerAndResetAggregators()
}

func (s *fentryParitySuite) AfterTest(suiteName, testName string) {
	if s.T().Failed() {
		for _, c := range []string{s.Env().Agent.ContainerName, parityFentryContainer} {
			out, _ := s.Env().RemoteHost.Execute(fmt.Sprintf(
				"docker exec %s sh -c 'grep -E \"\\| (ERROR|WARN) \\|\" /var/log/datadog/system-probe.log | tail -n 30' 2>&1", c))
			s.T().Logf("%s system-probe errors and warnings:\n%s", c, out)
		}
	}
	s.BaseSuite.AfterTest(suiteName, testName)
}

// TestKprobeFentryParity runs the workload, then waits until both agents have
// reported all of it, and checks that their totals are identical for every
// workload connection
func (s *fentryParitySuite) TestKprobeFentryParity() {
	out := s.Env().RemoteHost.MustExecute("python3 " + parityWorkDir + "/workload.py")
	summary, err := parseParityWorkloadSummary(out)
	require.NoError(s.T(), err)
	s.writeOutput("workload.json", []byte(out))
	// what the agents reported is worth keeping even when the workload fell short
	defer s.writeParityOutput(summary.Pid)
	s.T().Logf("workload (pid %d): %d TCP exchanges, %d refused, %d reset, %d UDP exchanges, DNS %d/%d answered, %d TLS connections",
		summary.Pid, len(summary.TCP), summary.TCPRefused, len(summary.TCPReset), len(summary.UDP),
		summary.DNS.Responses, summary.DNS.Queries, len(summary.TLS.Connections))
	require.Empty(s.T(), summary.incomplete(), "the workload didn't do everything it should")

	var mu sync.Mutex
	var agreeingSince, firstAgreement time.Time
	var connections int
	ok := s.EventuallyWithT(func(c *assert.CollectT) {
		cnx, err := s.Env().FakeIntake.Client().GetConnections()
		if !assert.NoError(c, err) {
			return
		}
		payloads := allConnectionsPayloads(cnx)
		kprobe := collectParityTotals(payloads, parityKprobeHostname, summary.Pid)
		fentry := collectParityTotals(payloads, parityFentryHostname, summary.Pid)

		problems := prefixed("kprobe: ", missingFromParityTotals(summary, kprobe))
		problems = append(problems, prefixed("fentry: ", missingFromParityTotals(summary, fentry))...)
		problems = append(problems, diffParityTotals("kprobe", kprobe, "fentry", fentry)...)

		mu.Lock()
		defer mu.Unlock()
		if len(problems) > 0 {
			agreeingSince = time.Time{}
			assert.Fail(c, "kprobe and fentry don't agree yet", "%d connections (kprobe) / %d (fentry):\n%s",
				len(kprobe), len(fentry), strings.Join(problems, "\n"))
			return
		}
		if agreeingSince.IsZero() {
			agreeingSince = time.Now()
		}
		if firstAgreement.IsZero() {
			firstAgreement = agreeingSince
		}
		connections = len(kprobe)
		assert.GreaterOrEqual(c, time.Since(agreeingSince), paritySettleTime, "waiting for any late payload")
	}, 5*time.Minute, 15*time.Second, "kprobe and fentry should report identical totals for the workload")

	mu.Lock()
	defer mu.Unlock()
	require.True(s.T(), ok)
	s.T().Logf("kprobe and fentry agree on all %d workload connections, first at %s", connections, firstAgreement.Format(time.RFC3339))
}

// writeOutput writes a file to the suite's output directory, which CI keeps
func (s *fentryParitySuite) writeOutput(name string, data []byte) {
	dir := s.SessionOutputDir()
	if dir == "" {
		return
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, data, 0o644); err != nil {
		s.T().Logf("writing %s: %v", path, err)
	}
}

// writeParityOutput writes what both agents reported for the workload to the
// suite's output directory: each side's totals, the two side by side, and
// every raw connection record
func (s *fentryParitySuite) writeParityOutput(pid int32) {
	cnx, err := s.Env().FakeIntake.Client().GetConnections()
	if err != nil {
		s.T().Logf("can't write the parity output: %v", err)
		return
	}
	payloads := allConnectionsPayloads(cnx)
	kprobe := collectParityTotals(payloads, parityKprobeHostname, pid)
	fentry := collectParityTotals(payloads, parityFentryHostname, pid)
	totals, err := json.MarshalIndent(map[string]any{
		"kprobe": parityTotalsJSON(kprobe),
		"fentry": parityTotalsJSON(fentry),
		"diff":   diffParityTotals("kprobe", kprobe, "fentry", fentry),
	}, "", "  ")
	if err == nil {
		s.writeOutput("parity-totals.json", totals)
	}
	s.writeOutput("parity-side-by-side.txt", []byte(sideBySideParityTotals("kprobe", kprobe, "fentry", fentry)))
	for _, h := range []string{parityKprobeHostname, parityFentryHostname} {
		var conns []any
		for _, r := range workloadRecords(payloads, h, pid) {
			conns = append(conns, r.Conn)
		}
		if raw, err := json.MarshalIndent(conns, "", "  "); err == nil {
			s.writeOutput("records-"+h+".json", raw)
		} else {
			s.T().Logf("encoding the %s records: %v", h, err)
		}
	}
	s.T().Logf("wrote both agents' totals for the workload to %s", s.SessionOutputDir())
}

func prefixed(prefix string, lines []string) []string {
	out := make([]string, len(lines))
	for i, l := range lines {
		out[i] = prefix + l
	}
	return out
}
