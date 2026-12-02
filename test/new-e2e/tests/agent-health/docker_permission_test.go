// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package agenthealth

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/DataDog/agent-payload/v5/healthplatform"

	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/e2e"
)

type dockerPermissionSuite struct {
	e2e.BaseSuite[dockerPermissionEnv]
}

func TestDockerPermissionSuite(t *testing.T) {
	t.Parallel()
	e2e.Run(t, &dockerPermissionSuite{},
		e2e.WithPulumiProvisioner(dockerPermissionEnvProvisioner(), nil),
	)
}

func dockerSocketExtra(extra *structpb.Struct) bool {
	fields := extra.GetFields()
	return fields["integration"].GetStringValue() == "docker" && fields["os"].GetStringValue() == "linux" &&
		fields["socket_paths"].GetStringValue() == "/var/run/docker.sock"
}

func (suite *dockerPermissionSuite) permissionIssue() issueExpectation {
	return issueExpectation{
		idPrefix: "docker-socket-permissions", matchesScope: matchesIssueDigest, resourceType: "host", resourceID: suite.Env().Agent.Client.Hostname(),
		name: "Docker Socket Permission", issueType: "docker_socket_permission", category: "permissions",
		severity: healthplatform.IssueSeverity_ISSUE_SEVERITY_HIGH, source: "agent", location: "logs-agent",
		tags: []string{"docker", "docker-socket"}, matchesExtra: dockerSocketExtra,
	}
}

func (suite *dockerPermissionSuite) TestDockerHealthCheckTransientFailure() {
	t := suite.T()
	host := suite.Env().RemoteHost
	fakeIntake := suite.Env().Fakeintake.Client()
	want := suite.permissionIssue()

	injectedAt := time.Now()
	host.MustExecute("sudo chmod 660 /var/run/docker.sock")
	host.MustExecute("sudo -u dd-agent test ! -w /var/run/docker.sock")
	require.NoError(t, suite.Env().Agent.Client.Restart())
	want.waitFor(t, fakeIntake.GetAgentHealth, injectedAt, healthplatform.IssueState_ISSUE_STATE_ACTIVE)

	host.MustExecute("sudo systemctl kill --kill-who=main --signal=SIGKILL datadog-agent.service")
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		assert.True(ct, suite.Env().Agent.Client.IsReady())
	}, defaultIssueTimeout, defaultIssuePollInterval, "agent did not restart after SIGKILL")
	// Require a post-readiness report while checking continuity from the captured pre-crash ACTIVE.
	want.waitFor(t, fakeIntake.GetAgentHealth, time.Now(), healthplatform.IssueState_ISSUE_STATE_ACTIVE)
}

func (suite *dockerPermissionSuite) TestDockerPermissionIssueLifecycle() {
	t := suite.T()
	host := suite.Env().RemoteHost
	agent := suite.Env().Agent
	fakeIntake := suite.Env().Fakeintake.Client()
	want := suite.permissionIssue()

	containers, err := suite.Env().Docker.Client.ListContainers()
	require.NoError(t, err)
	require.True(t, slices.ContainsFunc(containers, func(name string) bool { return strings.Contains(name, "spam") }), "busybox spam containers should be running")
	t.Cleanup(func() {
		host.MustExecute("sudo chmod 660 /var/run/docker.sock")
		require.NoError(t, agent.Client.Restart())
	})

	injectedAt := time.Now()
	host.MustExecute("sudo chmod 660 /var/run/docker.sock")
	host.MustExecute("sudo -u dd-agent test ! -w /var/run/docker.sock")
	require.NoError(t, suite.Env().Agent.Client.Restart())
	want.waitFor(t, fakeIntake.GetAgentHealth, injectedAt, healthplatform.IssueState_ISSUE_STATE_ACTIVE)

	fixedAt := time.Now()
	host.MustExecute("sudo chmod 666 /var/run/docker.sock")
	require.Equal(t, "666", strings.TrimSpace(host.MustExecute("stat -c '%a' /var/run/docker.sock")))
	require.NoError(t, agent.Client.Restart())
	want.waitFor(t, fakeIntake.GetAgentHealth, fixedAt, healthplatform.IssueState_ISSUE_STATE_RESOLVED)
}

func (suite *dockerPermissionSuite) TestDockerSocketUnavailableLifecycle() {
	t := suite.T()
	host := suite.Env().RemoteHost
	agent := suite.Env().Agent
	fakeIntake := suite.Env().Fakeintake.Client()
	want := issueExpectation{
		idPrefix: "docker-socket-unavailable", matchesScope: matchesIssueDigest, resourceType: "host", resourceID: agent.Client.Hostname(),
		name: "Docker Socket Unavailable", issueType: "docker_socket_unavailable", category: "availability",
		severity: healthplatform.IssueSeverity_ISSUE_SEVERITY_MEDIUM, source: "agent", location: "logs-agent",
		tags: []string{"docker-socket", "unavailable"}, matchesExtra: dockerSocketExtra,
	}

	restoreSocket := func() {
		host.MustExecute("sudo rm -f /var/run/docker.sock")
		host.MustExecute("sudo systemctl restart docker.socket docker.service")
		host.MustExecute("sudo chmod 666 /var/run/docker.sock")
		host.MustExecute(`sudo sh -c 'docker ps -aq --filter "name=spam" --filter "status=exited" | xargs -r docker start'`)
	}
	restored := false
	t.Cleanup(func() {
		if !restored {
			restoreSocket()
			require.NoError(t, agent.Client.Restart())
		}
	})

	injectedAt := time.Now()
	host.MustExecute("sudo systemctl stop docker.socket docker.service")
	host.MustExecute("sudo rm -f /var/run/docker.sock")
	host.MustExecute(`sudo python3 -c "import socket; s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM); s.bind('/var/run/docker.sock'); s.listen(1)"`)
	host.MustExecute("sudo chmod 666 /var/run/docker.sock")
	require.NoError(t, agent.Client.Restart())
	want.waitFor(t, fakeIntake.GetAgentHealth, injectedAt, healthplatform.IssueState_ISSUE_STATE_ACTIVE)

	fixedAt := time.Now()
	restoreSocket()
	require.Equal(t, "666", strings.TrimSpace(host.MustExecute("stat -c '%a' /var/run/docker.sock")))
	require.NoError(t, agent.Client.Restart())
	restored = true
	want.waitFor(t, fakeIntake.GetAgentHealth, fixedAt, healthplatform.IssueState_ISSUE_STATE_RESOLVED)
}
