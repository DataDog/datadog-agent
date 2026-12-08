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

// mysqlEngineEnabled gates every test of the suite in SetupSuite. Flip it together
// with engine-mysql in the datasecurity check's _FEATURES.
const mysqlEngineEnabled = true

// mysqlScanEnv is a host Agent plus a Dockerized MySQL server on the same VM.
type mysqlScanEnv struct {
	RemoteHost *components.RemoteHost
	Agent      *components.RemoteHostAgent
	FakeIntake *components.FakeIntake
	Docker     *components.RemoteHostDocker
}

type mysqlScanSuite struct {
	e2e.BaseSuite[mysqlScanEnv]
}

func TestMysqlScanFixtures(t *testing.T) {
	assertScanFixtures(t, mysqlEngine)
}

func TestDataSecurityMysqlScan(t *testing.T) {
	t.Parallel()
	e2e.Run(t, &mysqlScanSuite{}, e2e.WithPulumiProvisioner(
		mysqlScanProvisioner(agentparams.WithIntegration("datasecurity.d", mysqlEngine.checkConfig())), nil))
}

// SetupSuite skips before BaseSuite.SetupSuite, so a disabled suite provisions nothing.
func (s *mysqlScanSuite) SetupSuite() {
	if !mysqlEngineEnabled {
		s.T().Skip("engine-mysql disabled")
	}
	s.BaseSuite.SetupSuite()
}

// TestPackagedCheckLoadsAndEmitsSDSResult expects the payloads in fixtures/mysql/scenarios.
func (s *mysqlScanSuite) TestPackagedCheckLoadsAndEmitsSDSResult() {
	runScanScenarios(s, mysqlEngine)
}

func (s *mysqlScanSuite) scanTargets() (*components.RemoteHostAgent, *components.FakeIntake) {
	return s.Env().Agent, s.Env().FakeIntake
}
