// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package agenthealth

import (
	_ "embed"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/DataDog/agent-payload/v5/healthplatform"

	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/agentparams"
	"github.com/DataDog/datadog-agent/test/e2e-framework/scenarios/aws/ec2"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/e2e"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/environments"
	awshost "github.com/DataDog/datadog-agent/test/e2e-framework/testing/provisioners/aws/host"
)

//go:embed fixtures/dogstatsd_client_telemetry.py
var dogstatsdClientTelemetryScript string

const (
	dogstatsdClientDropsIssueIDPrefix = "dogstatsd-go-uds-client-payload-drops:uds"
	dogstatsdSocketPath               = "/var/run/datadog/dsd.socket"
	dogstatsdClientTelemetryPath      = "/tmp/dogstatsd_client_telemetry.py"
	dogstatsdClientTelemetryPIDPath   = "/tmp/dogstatsd_client_telemetry.pid"
	dogstatsdClientTelemetryLogPath   = "/tmp/dogstatsd_client_telemetry.log"
	dogstatsdClientUnhealthyMode      = "unhealthy"
	dogstatsdClientHealthyMode        = "healthy"
	dogstatsdClientDropsAgentConfig   = `
health_platform:
  enabled: true
  forwarder:
    interval: 5s
dogstatsd_socket: /var/run/datadog/dsd.socket
dogstatsd_client_drop_detection:
  enabled: true
  unhealthy_confirmation_window: 1s
  recovery_confirmation_window: 1s
`
)

type dogstatsdClientDropsSuite struct {
	e2e.BaseSuite[environments.Host]
}

func TestDogStatsDClientDropsSuite(t *testing.T) {
	t.Parallel()
	e2e.Run(t, &dogstatsdClientDropsSuite{},
		e2e.WithProvisioner(awshost.Provisioner(
			awshost.WithRunOptions(
				ec2.WithAgentOptions(
					agentparams.WithAgentConfig(dogstatsdClientDropsAgentConfig),
					agentparams.WithFile(dogstatsdClientTelemetryPath, dogstatsdClientTelemetryScript, false),
				),
			),
		)),
	)
}

func (suite *dogstatsdClientDropsSuite) TestDogStatsDClientDropsIssueLifecycle() {
	t := suite.T()
	fakeIntake := suite.Env().FakeIntake.Client()
	hostname := suite.Env().Agent.Client.Hostname()
	want := issueExpectation{
		idPrefix: dogstatsdClientDropsIssueIDPrefix, resourceType: "host", resourceID: hostname,
		name: "DogStatsD Go UDS Client Payload Drops", issueType: "dogstatsd_go_uds_client_payload_drops", category: "dogstatsd",
		severity: healthplatform.IssueSeverity_ISSUE_SEVERITY_HIGH, location: "dogstatsd", source: "dogstatsd",
		tags: []string{"client:go", "client_transport:uds"},
		matchesScope: func(scope string) bool {
			uuid, ok := strings.CutPrefix(scope, "uuid:")
			return (ok && uuid != "") || scope == "hostname:"+hostname
		},
		matchesExtra: func(extra *structpb.Struct) bool {
			fields := extra.GetFields()
			return fields["client_library"].GetStringValue() == "go" && fields["client_transport"].GetStringValue() == "uds" &&
				fields["agent_hostname"].GetStringValue() == hostname && fields["bytes_dropped_writer"].GetNumberValue() > 0
		},
	}
	t.Cleanup(suite.stopDogStatsDClient)

	injectedAt := time.Now()
	suite.startDogStatsDClient(dogstatsdClientUnhealthyMode)
	want.waitFor(t, fakeIntake.GetAgentHealth, injectedAt, healthplatform.IssueState_ISSUE_STATE_ACTIVE)

	fixedAt := time.Now()
	suite.stopDogStatsDClient()
	suite.startDogStatsDClient(dogstatsdClientHealthyMode)
	want.waitFor(t, fakeIntake.GetAgentHealth, fixedAt, healthplatform.IssueState_ISSUE_STATE_RESOLVED)
}

func (suite *dogstatsdClientDropsSuite) startDogStatsDClient(mode string) {
	host := suite.Env().RemoteHost
	require.EventuallyWithT(suite.T(), func(ct *assert.CollectT) {
		host.MustExecuteOn(ct, "test -S "+dogstatsdSocketPath)
	}, time.Minute, 5*time.Second, "DogStatsD socket was not ready")

	command := fmt.Sprintf(
		"nohup env DOGSTATSD_SOCKET=%s TELEMETRY_MODE=%s /opt/datadog-agent/embedded/bin/python %s >%s 2>&1 </dev/null & echo -n $! > %s",
		dogstatsdSocketPath,
		mode,
		dogstatsdClientTelemetryPath,
		dogstatsdClientTelemetryLogPath,
		dogstatsdClientTelemetryPIDPath,
	)
	host.MustExecute(command)
	require.EventuallyWithT(suite.T(), func(ct *assert.CollectT) {
		host.MustExecuteOn(ct, "kill -0 $(cat "+dogstatsdClientTelemetryPIDPath+")")
	}, time.Minute, time.Second, "DogStatsD client workload did not start")
}

func (suite *dogstatsdClientDropsSuite) stopDogStatsDClient() {
	_, err := suite.Env().RemoteHost.Execute(
		"if test -f " + dogstatsdClientTelemetryPIDPath + "; then " +
			"kill $(cat " + dogstatsdClientTelemetryPIDPath + ") 2>/dev/null || true; " +
			"rm -f " + dogstatsdClientTelemetryPIDPath + "; " +
			"fi",
	)
	require.NoError(suite.T(), err)
}
