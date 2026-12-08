// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package datasecurity

import (
	"testing"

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

var postgresRCEngine = rcEngine{name: "postgres", scenarioDir: "scenarios"}

type postgresRCSuite struct {
	e2e.BaseSuite[postgresScanEnv]
}

func TestPostgresRCFixtures(t *testing.T) {
	assertRCFixtures(t, postgresRCEngine)
}

func TestDataSecurityPostgresScanRC(t *testing.T) {
	t.Parallel()
	e2e.Run(t, &postgresRCSuite{}, e2e.WithPulumiProvisioner(
		postgresScanProvisioner(agentparams.WithIntegration("postgres.d", rcPostgresYAML)), nil))
}

// SetupSuite drops RC configs left by a previous run (reused stack).
func (s *postgresRCSuite) SetupSuite() {
	s.BaseSuite.SetupSuite()
	clearRCConfigs(s.T(), s.Env().FakeIntake)
}

// TestRCScenarios runs the scenarios in fixtures/rc/scenarios.
func (s *postgresRCSuite) TestRCScenarios() {
	runRCScenarios(s, postgresRCEngine)
}

func (s *postgresRCSuite) scanTargets() (*components.RemoteHostAgent, *components.FakeIntake) {
	return s.Env().Agent, s.Env().FakeIntake
}
