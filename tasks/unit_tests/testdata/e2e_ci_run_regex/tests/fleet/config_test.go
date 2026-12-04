// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package fleet

import "testing"

type configSuite struct {
	suite.FleetSuite
}

func newConfigSuite() e2e.Suite[environments.Host] {
	return &configSuite{}
}

func TestFleetConfig(t *testing.T) {
	suite.Run(t, newConfigSuite, suite.Platforms())
}

func (s *configSuite) TestConfig() {
	s.Agent.MustInstall()
}

func (s *configSuite) TestConfigFailureCrash() {
	s.Agent.MustInstall()
}

func (s *configSuite) TestConfigSkipped() {
	// The skip below is the first statement.
	s.T().Skip("skipped during a migration")
	s.Agent.MustInstall()
}

func (s *configSuite) TestConfigConditionalSkip() {
	if s.Env() == nil {
		s.T().Skip("no environment")
	}
}

func TestBackendUnit(t *testing.T) {
	t.Log("unit test with no subtest")
}
