// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package agenthealth

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/agent-payload/v5/healthplatform"

	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/agentparams"
	"github.com/DataDog/datadog-agent/test/e2e-framework/scenarios/aws/ec2"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/e2e"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/environments"
	awshost "github.com/DataDog/datadog-agent/test/e2e-framework/testing/provisioners/aws/host"
)

const validCheckRunners = "check_runners: 4\n"

type invalidConfigSuite struct {
	e2e.BaseSuite[environments.Host]
}

func withCheckRunners(setting string) awshost.ProvisionerOption {
	const healthConfig = `health_platform:
  enabled: true
  invalidconfig_check:
    enabled: true
  forwarder:
    interval: 5s
`
	return awshost.WithRunOptions(ec2.WithAgentOptions(agentparams.WithAgentConfig(healthConfig + setting)))
}

func TestInvalidConfigSuite(t *testing.T) {
	t.Parallel()
	e2e.Run(t, &invalidConfigSuite{}, e2e.WithProvisioner(awshost.Provisioner(withCheckRunners(validCheckRunners))))
}

func (suite *invalidConfigSuite) TestCheckRunnersIssueLifecycle() {
	t := suite.T()
	intake := suite.Env().FakeIntake.Client()
	want := invalidConfigIssue(suite.Env().Agent.Client.Hostname())

	cleanAt := time.Now()
	require.NoError(t, suite.Env().Agent.Client.Restart())
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		assert.True(ct, suite.Env().Agent.Client.IsReady())
	}, defaultIssueTimeout, defaultIssuePollInterval, "agent did not restart with valid check_runners")

	// A healthy Agent sends no empty health report; use a host metric to witness intake after two forwarder ticks.
	controlAfter := time.Now().Add(10 * time.Second)
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		metrics, err := intake.FilterMetrics("system.uptime")
		require.NoError(ct, err)
		for _, metric := range metrics {
			if metric.GetCollectedTime().After(controlAfter) {
				return
			}
		}
		assert.Fail(ct, "no fresh system.uptime metric from the clean Agent")
	}, defaultIssueTimeout, defaultIssuePollInterval)
	require.NoError(t, want.checkAbsent(intake.GetAgentHealth, cleanAt))

	restored := false
	defer func() {
		if !restored {
			suite.UpdateEnv(awshost.Provisioner(withCheckRunners(validCheckRunners)))
		}
	}()

	injectedAt := time.Now()
	suite.UpdateEnv(awshost.Provisioner(withCheckRunners(invalidAgentConfig)))
	want.waitFor(t, suite.Env().FakeIntake.Client().GetAgentHealth, injectedAt, healthplatform.IssueState_ISSUE_STATE_ACTIVE)

	fixedAt := time.Now()
	suite.UpdateEnv(awshost.Provisioner(withCheckRunners(validCheckRunners)))
	restored = true
	want.waitFor(t, suite.Env().FakeIntake.Client().GetAgentHealth, fixedAt, healthplatform.IssueState_ISSUE_STATE_RESOLVED)
}
