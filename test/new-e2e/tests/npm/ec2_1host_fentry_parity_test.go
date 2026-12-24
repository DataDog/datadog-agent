// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package npm

import (
	"encoding/json"
	"fmt"
	"strings"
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
// exactly the same totals for every workload connection.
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
		),
	)))
}

// TestEC2FentryParityUbuntu2204Suite runs on kernel 6.8, Ubuntu 22.04's last HWE kernel
func TestEC2FentryParityUbuntu2204Suite(t *testing.T) {
	t.Parallel()
	e2e.Run(t, &fentryParityUbuntu2204Suite{}, fentryParityProvisioner(e2eos.Ubuntu2204))
}

// TestEC2FentryParityUbuntu2404Suite runs on Ubuntu 24.04's rolling AWS kernel (6.14 or later)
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

	// both agents must be reporting before the workload runs
	s.EventuallyWithT(func(c *assert.CollectT) {
		names, err := s.Env().FakeIntake.Client().GetConnectionsNames()
		if !assert.NoError(c, err) {
			return
		}
		for _, h := range []string{parityKprobeHostname, parityFentryHostname} {
			assert.True(c, hasHostname(names, h), "no connections payload from %s yet (have %v)", h, names)
		}
	}, 5*time.Minute, 10*time.Second, "both agents should report connections")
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
		require.NotContains(s.T(), kv, "\n", "env var %s can't go in an env file", k)
		env.WriteString(kv + "\n")
	}
	for k, v := range override {
		env.WriteString(k + "=" + v + "\n")
	}
	envFile := parityWorkDir + "/fentry-agent.env"
	_, err := host.WriteFile(envFile, []byte(env.String()))
	require.NoError(s.T(), err)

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
	out, _ := s.Env().RemoteHost.Execute(fmt.Sprintf(
		"docker exec %[1]s cat /var/log/datadog/system-probe.log 2>/dev/null; docker logs %[1]s 2>&1 | grep -i 'SYS-PROBE'", container))
	return out
}

// waitForTracer waits until the container's system-probe has loaded the named
// connection tracer, and fails early if it loaded another one
func (s *fentryParitySuite) waitForTracer(container, tracer string) {
	want := tracer + " tracer loaded successfully"
	others := []string{"kprobe tracer loaded successfully", "fentry tracer loaded successfully", "sk tracer loaded successfully", "fentry tracer failed to load"}
	var wrong string
	s.EventuallyWithT(func(c *assert.CollectT) {
		log := s.systemProbeLog(container)
		for _, o := range others {
			if o != want && strings.Contains(log, o) {
				// stop polling; reported below
				wrong = o
				return
			}
		}
		assert.Contains(c, log, want, "%s system-probe hasn't loaded the %s tracer yet", container, tracer)
	}, 5*time.Minute, 10*time.Second, "%s should run the %s tracer", container, tracer)
	require.Empty(s.T(), wrong, "%s system-probe logged %q, want %q", container, wrong, want)
	s.T().Logf("%s: %s", container, want)
}

func (s *fentryParitySuite) BeforeTest(suiteName, testName string) {
	s.BaseSuite.BeforeTest(suiteName, testName)
	if !s.IsDevMode() {
		s.Env().FakeIntake.Client().FlushServerAndResetAggregators()
	}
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
	s.T().Logf("workload (pid %d): %d TCP exchanges, %d refused, %d reset, %d UDP exchanges, DNS %d/%d answered, %d TLS connections %s",
		summary.Pid, len(summary.TCP), summary.TCPRefused, summary.TCPReset, len(summary.UDP),
		summary.DNS.Responses, summary.DNS.Queries, summary.TLS.Connections, summary.TLS.Error)
	require.Equal(s.T(), 0, len(summary.TLS.Error), "the workload's TLS part failed: %s", summary.TLS.Error)

	var agreeingSince time.Time
	s.EventuallyWithT(func(c *assert.CollectT) {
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
		if len(problems) > 0 {
			agreeingSince = time.Time{}
			assert.Fail(c, "kprobe and fentry don't agree yet", "%d connections (kprobe) / %d (fentry):\n%s",
				len(kprobe), len(fentry), strings.Join(problems, "\n"))
			return
		}
		if agreeingSince.IsZero() {
			agreeingSince = time.Now()
			s.T().Logf("kprobe and fentry agree on all %d workload connections; checking that they keep agreeing", len(kprobe))
		}
		assert.GreaterOrEqual(c, time.Since(agreeingSince), paritySettleTime, "waiting for any late payload")
	}, 5*time.Minute, 15*time.Second, "kprobe and fentry should report identical totals for the workload")
}

func prefixed(prefix string, lines []string) []string {
	out := make([]string, len(lines))
	for i, l := range lines {
		out[i] = prefix + l
	}
	return out
}
