// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package installer

import (
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/e2e"
	winawshost "github.com/DataDog/datadog-agent/test/e2e-framework/testing/provisioners/aws/host/windows"
	"github.com/DataDog/datadog-agent/test/new-e2e/tests/fleet/framework/packages"
	"github.com/DataDog/datadog-agent/test/new-e2e/tests/installer/windows/consts"

	"testing"
)

type testDotnetLibraryInstallSuiteWithoutIIS struct {
	BaseSuite
}

// TestDotnetInstalls tests the usage of the Datadog installer to install the apm-library-dotnet-package package.
func TestDotnetLibraryInstallsWithoutIIS(t *testing.T) {
	e2e.Run(t, &testDotnetLibraryInstallSuiteWithoutIIS{},
		e2e.WithProvisioner(winawshost.ProvisionerNoAgentNoFakeIntake()))
}

// TestInstallDotnetLibraryPackageWithoutIIS tests installing the Datadog APM Library for .NET using the Datadog installer without IIS installed.
func (s *testDotnetLibraryInstallSuiteWithoutIIS) TestInstallDotnetLibraryPackageWithoutIIS() {
	s.Require().NoError(s.Installer().Install())
	defer s.Installer().Purge()

	_, current := dotnetLibraryVersions(s.T())
	_, err := s.Installer().InstallPackage(packages.Package{Image: dotnetLibraryImage, Version: current.PackageVersion(), Registry: dotnetLibraryRegistry(current)})
	s.Require().NoError(err, "Installing the dotnet library package without IIS should not fail")
}

func (s *testDotnetLibraryInstallSuiteWithoutIIS) TestMSIInstallDotnetLibraryFailsWithoutIIS() {
	_, version := dotnetLibraryVersions(s.T())
	s.Require().NoError(s.Installer().Install(
		WithMSIArg("DD_APM_INSTRUMENTATION_ENABLED=iis"),
		WithMSIArg("DD_INSTALLER_REGISTRY_URL="+dotnetLibraryRegistry(version)),
		WithMSIArg("DD_APM_INSTRUMENTATION_LIBRARIES=dotnet:"+version.Version()),
		WithMSILogFile("install-rollback.log"),
	))
	defer s.Installer().Purge()

	s.Require().Host(s.Env().RemoteHost).
		DirExists(consts.GetStableDirFor("datadog-apm-library-dotnet"),
			"the package directory should exist")
}
