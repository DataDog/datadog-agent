// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package datasecurity

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/agentparams"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/components"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/e2e"
)

// The scan task carries no connection: the provider resolves it from the postgres integration
// whose host matches the task's database_host_name.
const rcPostgresYAML = `
init_config:
instances:
  - host: localhost
    port: 5432
    dbname: labdb
    username: postgres
    password: postgres_admin_pw
`

type postgresRCSuite struct {
	e2e.BaseSuite[scanEnv]
}

func TestDataSecurityPostgresScanRC(t *testing.T) {
	t.Parallel()
	e2e.Run(t, &postgresRCSuite{}, e2e.WithPulumiProvisioner(
		postgresScanProvisioner(agentparams.WithIntegration("postgres.d", rcPostgresYAML)), nil))
}

// SetupSuite checks the fixtures, then drops RC configs left by a previous run (reused stack).
func (s *postgresRCSuite) SetupSuite() {
	require.NoError(s.T(), postgresEngine.validate())
	s.BaseSuite.SetupSuite()
	clearRCConfigs(s.T(), s.Env().FakeIntake)
}

// TestRCScenarios runs the scenarios in fixtures/postgres/rc/scenarios.
func (s *postgresRCSuite) TestRCScenarios() {
	runRCScenarios(s, postgresEngine)
}

func (s *postgresRCSuite) scanTargets() (*components.RemoteHostAgent, *components.FakeIntake) {
	return s.Env().Agent, s.Env().FakeIntake
}
