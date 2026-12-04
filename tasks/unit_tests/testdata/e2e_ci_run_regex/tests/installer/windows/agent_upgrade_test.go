// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build windows

package windows

import "testing"

type testAgentUpgradeSuite struct {
	baseSuite
}

type testAgentKeepRightsSuite struct {
	testAgentUpgradeSuite
	keepRights bool `json:"keep_rights"`
}

func newAgentUpgradeSuite() *testAgentUpgradeSuite {
	return &testAgentUpgradeSuite{}
}

func TestAgentUpgrades(t *testing.T) {
	e2e.Run(
		t,
		newAgentUpgradeSuite(),
		e2e.WithProvisioner(winawshost.ProvisionerNoAgentNoFakeIntake()),
	)
}

func TestAgentKeepRights(t *testing.T) {
	s := &testAgentKeepRightsSuite{}
	e2e.Run(t, s,
		e2e.WithProvisioner(winawshost.ProvisionerNoAgentNoFakeIntake()),
	)
}

func TestAgentUnresolvedSuite(t *testing.T) {
	e2e.Run(t, makeSuite(t), e2e.WithProvisioner(winawshost.ProvisionerNoAgentNoFakeIntake()))
}

func (s *testAgentUpgradeSuite) TestUpgradeMSI() {
	s.Installer().Install()
}

func (s *testAgentUpgradeSuite) TestDowngradeWithMissingInstallSource() {
	s.T().Skip("install source custom action was removed")
}

func (s *testAgentKeepRightsSuite) TestKeepRightsSurvivesFleetUpgrade() {
	s.Installer().Install()
}
