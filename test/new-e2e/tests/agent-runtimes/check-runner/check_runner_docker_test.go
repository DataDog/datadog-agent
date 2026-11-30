// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package checkrunner

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/apps"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/dockeragentparams"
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
	// configuration (not only the check name) makes it from autodiscovery to ACR.
	httpCheckCustomTag = "acr_e2e:http_check"
)

// targetComposeManifest is a plain nginx container, scheduled for http_check through
// autodiscovery container labels. ACR receives the resulting check configuration from the
// Core Agent, the same way it would for any other autodiscovered check.
var targetComposeManifest = strings.ReplaceAll(`
services:
  http-target:
    image: ghcr.io/datadog/apps-nginx-server:{APPS_VERSION}
    labels:
      com.datadoghq.ad.checks: |
        {
          "http_check": {
            "init_config": {},
            "instances": [
              {
                "name": "`+httpCheckInstanceName+`",
                "url": "http://%%host%%:80",
                "min_collection_interval": 10,
                "tags": ["`+httpCheckCustomTag+`"]
              }
            ]
          }
        }
`, "{APPS_VERSION}", apps.Version)

type checkRunnerDockerSuite struct {
	e2e.BaseSuite[environments.DockerHost]
}

// TestCheckRunnerDockerSuite runs the container Agent with the Agent Check Runner (ACR) and the
// Agent Data Plane (ADP) enabled, and verifies that an autodiscovered http_check is executed
// by ACR and its metrics reach the intake through ADP.
func TestCheckRunnerDockerSuite(t *testing.T) {
	t.Parallel()

	agentOptions := []dockeragentparams.Option{
		// ACR: runs the checks out of process. It is s6-supervised in the container image and
		// registers with the Core Agent as a remote agent.
		dockeragentparams.WithAgentServiceEnvVariable("DD_CHECK_RUNNER_ENABLED", pulumi.String("true")),
		// ADP: ACR sends its check payloads to ADP over IPC, ADP forwards them to the intake.
		dockeragentparams.WithAgentServiceEnvVariable("DD_DATA_PLANE_ENABLED", pulumi.String("true")),
		dockeragentparams.WithAgentServiceEnvVariable("DD_DATA_PLANE_CHECKS_ENABLED", pulumi.String("true")),
		// Without this the Core Agent schedules http_check too, and the test cannot tell which
		// process produced the metrics. ACR still receives the check configuration.
		dockeragentparams.WithAgentServiceEnvVariable("DD_SKIP_EXECUTION", pulumi.String("http_check")),
		dockeragentparams.WithExtraComposeManifest("http-target", pulumi.String(targetComposeManifest)),
	}

	e2e.Run(t, &checkRunnerDockerSuite{}, e2e.WithProvisioner(
		awsdocker.Provisioner(
			awsdocker.WithRunOptions(
				scendocker.WithAgentOptions(agentOptions...),
			),
		),
	))
}

// TestACRRunning guards against a false green: the Core Agent skips http_check, so if ACR is not
// up the metrics test below fails, but this one says why.
func (s *checkRunnerDockerSuite) TestACRRunning() {
	container := s.Env().Agent.ContainerName

	ok := s.EventuallyWithT(func(c *assert.CollectT) {
		// ACR's unprivileged API listens on check_runner.api_listen_address (tcp://0.0.0.0:5200).
		// ss reports the comm name, which the kernel truncates to 15 characters.
		out, err := s.Env().RemoteHost.Execute(fmt.Sprintf("sudo docker exec %q ss -lntp 'sport = :5200'", container))
		if !assert.NoError(c, err) {
			return
		}
		assert.Contains(c, out, "agent-check-ru", "TCP/5200 should be bound by agent-check-runner, got: %s", out)
	}, 2*time.Minute, 5*time.Second, "agent-check-runner did not bind TCP/5200")

	if !ok {
		s.dumpDiagnostics()
	}
}

// TestHTTPCheckMetrics verifies the end to end path: autodiscovery -> Core Agent config stream
// -> ACR runs http_check -> ADP -> fakeintake.
func (s *checkRunnerDockerSuite) TestHTTPCheckMetrics() {
	wantTags := []string{
		"instance:" + httpCheckInstanceName,
		httpCheckCustomTag,
	}

	ok := s.EventuallyWithT(func(c *assert.CollectT) {
		metrics, err := s.Env().FakeIntake.Client().FilterMetrics(
			"network.http.can_connect",
			client.WithTags[*aggregator.MetricSeries](wantTags),
			client.WithMetricValueInRange(1, 1),
		)
		if !assert.NoError(c, err) {
			return
		}
		assert.NotEmpty(c, metrics, "no network.http.can_connect=1 with tags %v yet", wantTags)

		responseTimes, err := s.Env().FakeIntake.Client().FilterMetrics(
			"network.http.response_time",
			client.WithTags[*aggregator.MetricSeries](wantTags),
		)
		if !assert.NoError(c, err) {
			return
		}
		assert.NotEmpty(c, responseTimes, "no network.http.response_time with tags %v yet", wantTags)
	}, 5*time.Minute, 10*time.Second, "http_check metrics from ACR never reached the fakeintake")

	if !ok {
		names, err := s.Env().FakeIntake.Client().GetMetricNames()
		require.NoError(s.T(), err)
		s.T().Logf("metric names received by fakeintake: %v", names)
		series, err := s.Env().FakeIntake.Client().FilterMetrics("network.http.can_connect")
		require.NoError(s.T(), err)
		for _, serie := range series {
			s.T().Logf("network.http.can_connect tags=%v points=%v", serie.Tags, serie.Points)
		}
		s.dumpDiagnostics()
	}
}

// dumpDiagnostics logs what is needed to understand a failure without access to the (torn down) VM.
func (s *checkRunnerDockerSuite) dumpDiagnostics() {
	container := s.Env().Agent.ContainerName
	host := s.Env().RemoteHost

	for _, cmd := range []string{
		fmt.Sprintf("sudo docker exec %q s6-svstat /var/run/s6/services/check-runner/ /var/run/s6/services/data-plane/", container),
		fmt.Sprintf("sudo docker exec %q ss -lntp", container),
		fmt.Sprintf("sudo docker logs --tail 300 %q 2>&1", container),
	} {
		out, err := host.Execute(cmd)
		s.T().Logf("$ %s\n%s\n(err: %v)", cmd, out, err)
	}
}
