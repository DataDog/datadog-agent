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

// The scan task carries no connection: the provider resolves it from the mysql integration
// whose host matches the task's database_host_name. Plaintext only.
const rcMysqlYAML = `
init_config:
instances:
  - host: 127.0.0.1
    port: 3306
    username: root
    password: mysql_root_pw
`

var mysqlRCEngine = rcEngine{name: "mysql", scenarioDir: "mysql/scenarios"}

type mysqlRCSuite struct {
	e2e.BaseSuite[mysqlScanEnv]
}

func TestMysqlRCFixtures(t *testing.T) {
	assertRCFixtures(t, mysqlRCEngine)
}

func TestDataSecurityMysqlScanRC(t *testing.T) {
	t.Parallel()
	e2e.Run(t, &mysqlRCSuite{}, e2e.WithPulumiProvisioner(
		mysqlScanProvisioner(agentparams.WithIntegration("mysql.d", rcMysqlYAML)), nil))
}

// SetupSuite skips before BaseSuite.SetupSuite, so a disabled suite provisions nothing. It then
// drops RC configs left by a previous run (reused stack).
func (s *mysqlRCSuite) SetupSuite() {
	if !mysqlEngineEnabled {
		s.T().Skip("engine-mysql disabled")
	}
	s.BaseSuite.SetupSuite()
	clearRCConfigs(s.T(), s.Env().FakeIntake)
}

// TestRCScenarios runs the scenarios in fixtures/rc/mysql/scenarios.
func (s *mysqlRCSuite) TestRCScenarios() {
	runRCScenarios(s, mysqlRCEngine)
}

func (s *mysqlRCSuite) scanTargets() (*components.RemoteHostAgent, *components.FakeIntake) {
	return s.Env().Agent, s.Env().FakeIntake
}
