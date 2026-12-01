// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package checkrunner

import (
	"encoding/json"
	"fmt"
	"maps"
	"path"
	"slices"
	"testing"
	"time"

	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	"github.com/stretchr/testify/assert"

	"github.com/DataDog/datadog-agent/test/e2e-framework/common/utils"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/dockeragentparams"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/remote"
	"github.com/DataDog/datadog-agent/test/e2e-framework/resources/aws"
	scendocker "github.com/DataDog/datadog-agent/test/e2e-framework/scenarios/aws/ec2docker"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/e2e"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/environments"
	awsdocker "github.com/DataDog/datadog-agent/test/e2e-framework/testing/provisioners/aws/docker"
	"github.com/DataDog/datadog-agent/test/fakeintake/aggregator"
	"github.com/DataDog/datadog-agent/test/fakeintake/client"
)

const (
	// httpCheckInstanceName is the http_check instance name. The check reports it as the
	// "instance:<name>" tag, which makes the metrics easy to tell apart from anything else.
	httpCheckInstanceName = "acr_e2e"
	// httpCheckCustomTag is a custom tag set on the instance, to verify that instance
	// configuration (not only the check name) makes it to ACR.
	httpCheckCustomTag = "acr_e2e:http_check"

	// httpCheckConfigDir is where the http_check config is written on the VM before the Agent
	// container starts, to be bind-mounted into its conf.d.
	httpCheckConfigDir = "/tmp/acr-e2e-http-check"
)

// targetComposeManifest is a plain nginx container for http_check to probe. Its compose
// service name resolves from the Agent container, which runs in the same compose project.
// DD_REGISTRY points at the ECR pull-through cache for Docker Hub when the runner has one.
const targetComposeManifest = `
services:
  http-target:
    image: ${DD_REGISTRY:-docker.io}/library/nginx:1.30.2@sha256:540858b3a92eed95cbcae475698c12f619b4a6afa122485f439e4d7227cbeb38
`

// httpCheckConfig is a file-based check configuration. The bundled ACR build did not run
// checks scheduled through autodiscovery container labels, so the check is configured in
// confd_path, which ACR loads itself.
const httpCheckConfig = `init_config:
instances:
  - name: ` + httpCheckInstanceName + `
    url: http://http-target:80
    min_collection_interval: 10
    tags:
      - ` + httpCheckCustomTag + `
`

func createHTTPCheckConfig(_ *aws.Environment, host *remote.Host) (pulumi.Resource, error) {
	fileManager := host.OS.FileManager()
	createDir, err := fileManager.CreateDirectory(httpCheckConfigDir, false)
	if err != nil {
		return nil, err
	}
	return fileManager.CopyInlineFile(
		pulumi.String(httpCheckConfig),
		path.Join(httpCheckConfigDir, "conf.yaml"),
		utils.PulumiDependsOn(createDir),
	)
}

// collectorStatus is the part of `agent status collector --json` the test reads.
type collectorStatus struct {
	RunnerStats struct {
		Checks map[string]json.RawMessage `json:"Checks"`
	} `json:"runnerStats"`
}

type checkRunnerDockerSuite struct {
	e2e.BaseSuite[environments.DockerHost]
}

// TestCheckRunnerDockerSuite runs the container Agent with the Agent Check Runner (ACR) and the
// Agent Data Plane (ADP) enabled, and verifies that an http_check configured in conf.d is
// executed by ACR and its metrics reach the intake through ADP.
func TestCheckRunnerDockerSuite(t *testing.T) {
	t.Parallel()

	agentOptions := []dockeragentparams.Option{
		// ACR: runs the checks out of process. It is s6-supervised in the container image and
		// registers with the Core Agent as a remote agent.
		dockeragentparams.WithAgentServiceEnvVariable("DD_CHECK_RUNNER_ENABLED", pulumi.String("true")),
		// ADP: ACR sends its check payloads to ADP over IPC, ADP forwards them to the intake.
		dockeragentparams.WithAgentServiceEnvVariable("DD_DATA_PLANE_ENABLED", pulumi.String("true")),
		dockeragentparams.WithAgentServiceEnvVariable("DD_DATA_PLANE_CHECKS_ENABLED", pulumi.String("true")),
		// Without this the Core Agent runs http_check too, and the test cannot tell which
		// process produced the metrics.
		dockeragentparams.WithAgentServiceEnvVariable("DD_SKIP_EXECUTION", pulumi.String("http_check")),
		// ACR runs only the checks in its allowlist: an empty one runs nothing. The Core Agent
		// does not declare this setting, so ACR reads it from its own environment, and ACR builds
		// before its env overlay only read the double-underscore (nested key) form.
		dockeragentparams.WithAgentServiceEnvVariable("DD_CHECK_RUNNER__ENABLED_CHECKS", pulumi.String("http_check")),
		// ACR only tries the adapters declared here when a check names none. http_check has both
		// a native Rust implementation and a Python one, and either is fine here: the test covers
		// the path from ACR to the intake, not a specific adapter. The Core Agent parses this JSON
		// and streams it to ACR.
		dockeragentparams.WithAgentServiceEnvVariable("DD_CHECK_RUNNER_ADAPTERS", pulumi.String(`{"rust":{},"python":{}}`)),
		dockeragentparams.WithExtraComposeManifest("http-target", pulumi.String(targetComposeManifest)),
		dockeragentparams.WithExtraVolumes(
			httpCheckConfigDir + "/conf.yaml:/etc/datadog-agent/conf.d/http_check.d/conf.yaml:ro",
		),
	}

	e2e.Run(t, &checkRunnerDockerSuite{}, e2e.WithProvisioner(
		awsdocker.Provisioner(
			awsdocker.WithRunOptions(
				scendocker.WithPreAgentInstallHook(createHTTPCheckConfig),
				scendocker.WithAgentOptions(agentOptions...),
			),
		),
	))
}

// TestACRRunning checks that ACR is up and listening, so that a missing ACR fails with a clear
// reason rather than only as missing metrics.
func (s *checkRunnerDockerSuite) TestACRRunning() {
	container := s.Env().Agent.ContainerName

	ok := s.EventuallyWithT(func(c *assert.CollectT) {
		// ACR's unprivileged API listens on check_runner.api_listen_address (tcp://0.0.0.0:5200).
		// ss reports the comm name, which the kernel truncates to 15 characters.
		out, err := s.Env().Docker.Client.ExecuteCommandWithErr(container, "ss", "-lntp", "sport = :5200")
		if !assert.NoError(c, err) {
			return
		}
		assert.Contains(c, out, "agent-check-ru", "TCP/5200 should be bound by agent-check-runner, got: %s", out)
	}, 2*time.Minute, 5*time.Second, "agent-check-runner did not bind TCP/5200")

	if !ok {
		s.dumpDiagnostics()
	}
}

// TestHTTPCheckMetrics verifies the end to end path: conf.d -> ACR runs http_check -> ADP ->
// fakeintake, and that the Core Agent did not run http_check itself.
func (s *checkRunnerDockerSuite) TestHTTPCheckMetrics() {
	wantTags := []string{
		"instance:" + httpCheckInstanceName,
		httpCheckCustomTag,
	}

	ok := s.EventuallyWithT(func(c *assert.CollectT) {
		metrics, err := s.Env().FakeIntake.Client().FilterMetrics(
			"network.http.can_connect",
			client.WithTags[*aggregator.MetricSeries](wantTags),
			// can_connect is 0 or 1, and the fakeintake value bounds are exclusive.
			client.WithMetricValueHigherThan(0),
		)
		if !assert.NoError(c, err) {
			return
		}
		if !assert.NotEmpty(c, metrics, "no network.http.can_connect=1 with tags %v yet", wantTags) {
			return
		}

		responseTimes, err := s.Env().FakeIntake.Client().FilterMetrics(
			"network.http.response_time",
			client.WithTags[*aggregator.MetricSeries](wantTags),
		)
		if !assert.NoError(c, err) {
			return
		}
		assert.NotEmpty(c, responseTimes, "no network.http.response_time with tags %v yet", wantTags)
	}, 5*time.Minute, 10*time.Second, "http_check metrics from ACR never reached the fakeintake")

	if ok {
		ok = s.assertCoreAgentSkipsHTTPCheck()
	} else {
		names, err := s.Env().FakeIntake.Client().GetMetricNames()
		if err != nil {
			s.T().Logf("cannot get metric names from fakeintake: %v", err)
		} else {
			s.T().Logf("metric names received by fakeintake: %v", names)
		}
		series, err := s.Env().FakeIntake.Client().FilterMetrics("network.http.can_connect")
		if err != nil {
			s.T().Logf("cannot get network.http.can_connect from fakeintake: %v", err)
		}
		for _, serie := range series {
			s.T().Logf("network.http.can_connect tags=%v points=%v", serie.Tags, serie.Points)
		}
	}

	if !ok {
		s.dumpDiagnostics()
	}
}

// assertCoreAgentSkipsHTTPCheck checks that http_check is not in the Core Agent's collector
// status. It runs once the metrics have arrived: by then, a Core Agent running http_check every
// 10 seconds would already list it.
func (s *checkRunnerDockerSuite) assertCoreAgentSkipsHTTPCheck() bool {
	var status collectorStatus
	ok := s.EventuallyWithT(func(c *assert.CollectT) {
		stdout, stderr, err := s.Env().Docker.Client.ExecuteCommandStdoutStdErr(s.Env().Agent.ContainerName, "agent", "status", "collector", "--json")
		if !assert.NoError(c, err) {
			return
		}
		var got collectorStatus
		if !assert.NoError(c, json.Unmarshal([]byte(stdout), &got), "cannot parse collector status: %s (stderr: %s)", stdout, stderr) {
			return
		}
		// An empty list would also mean the JSON layout changed, not that http_check is skipped.
		if !assert.NotEmpty(c, got.RunnerStats.Checks, "the Core Agent reports no checks: %s", stdout) {
			return
		}
		status = got
	}, time.Minute, 10*time.Second, "cannot read the Core Agent collector status")
	if !ok {
		return false
	}
	return s.NotContains(status.RunnerStats.Checks, "http_check",
		"the Core Agent ran http_check, so the metrics may not come from ACR; Core Agent checks: %v",
		slices.Sorted(maps.Keys(status.RunnerStats.Checks)))
}

// dumpDiagnostics logs what is needed to understand a failure without access to the (torn down) VM.
func (s *checkRunnerDockerSuite) dumpDiagnostics() {
	container := s.Env().Agent.ContainerName

	for _, cmd := range [][]string{
		{"s6-svstat", "/var/run/s6/services/check-runner/"},
		{"s6-svstat", "/var/run/s6/services/data-plane/"},
		{"ss", "-lntp"},
		{"ls", "-l", "/etc/datadog-agent/conf.d/http_check.d/"},
		{"ls", "-l", "/opt/datadog-agent/embedded/bin/agent-check-runner/adapters/"},
	} {
		out, err := s.Env().Docker.Client.ExecuteCommandWithErr(container, cmd...)
		s.T().Logf("$ %v\n%s\n(err: %v)", cmd, out, err)
	}

	for _, cmd := range []string{
		// ACR and ADP log to the container output, interleaved with every other process: the
		// last lines of the stream rarely include their startup.
		fmt.Sprintf("sudo docker logs %q 2>&1 | grep -i -E 'check.?runner|data.?plane|http_check' | tail -n 200", container),
		fmt.Sprintf("sudo docker logs --tail 300 %q 2>&1", container),
	} {
		out, err := s.Env().RemoteHost.Execute(cmd)
		s.T().Logf("$ %s\n%s\n(err: %v)", cmd, out, err)
	}
}
