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

// mysqlEngineEnabled gates every test of the suite in SetupSuite. Flip it together
// with engine-mysql in the datasecurity check's _FEATURES.
const mysqlEngineEnabled = false

type mysqlScanSuite struct {
	e2e.BaseSuite[scanEnv]
}

func TestDataSecurityMysqlScan(t *testing.T) {
	t.Parallel()
	e2e.Run(t, &mysqlScanSuite{}, e2e.WithPulumiProvisioner(
		mysqlScanProvisioner(agentparams.WithIntegration("datasecurity.d", mysqlEngine.checkConfig())), nil))
}

// SetupSuite skips before BaseSuite.SetupSuite, so a disabled suite provisions nothing. It then
// checks the fixtures before provisioning.
func (s *mysqlScanSuite) SetupSuite() {
	if !mysqlEngineEnabled {
		s.T().Skip("engine-mysql disabled")
	}
	require.NoError(s.T(), mysqlEngine.validate())
	s.BaseSuite.SetupSuite()
}

// TestPackagedCheckLoadsAndEmitsSDSResult expects the payloads in fixtures/mysql/scenarios.
func (s *mysqlScanSuite) TestPackagedCheckLoadsAndEmitsSDSResult() {
	runScanScenarios(s, mysqlEngine)
}

func (s *mysqlScanSuite) scanTargets() (*components.RemoteHostAgent, *components.FakeIntake) {
	return s.Env().Agent, s.Env().FakeIntake
}

// mysqlStateQuery reads what a scan must leave unchanged: the accounts checksum
// and row count, the labdb tables and the server's users.
const mysqlStateQuery = "CHECKSUM TABLE labdb.accounts EXTENDED; " +
	"SELECT COUNT(*) FROM labdb.accounts; " +
	"SELECT table_name FROM information_schema.tables WHERE table_schema = 'labdb' ORDER BY table_name; " +
	"SELECT user, host FROM mysql.user ORDER BY user, host"

// dbState runs mysqlStateQuery in the mysql container, so no MySQL driver is needed.
func (s *mysqlScanSuite) dbState() any {
	stdout, stderr, err := s.Env().Docker.Client.ExecuteCommandStdoutStdErr(mysqlContainer,
		"mysql", "-N", "-uroot", "-p"+mysqlRootPassword, "-e", mysqlStateQuery)
	require.NoError(s.T(), err, stderr)
	return stdout
}
