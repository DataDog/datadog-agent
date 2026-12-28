// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package fipstest
package fipstest

import (
	"fmt"
	"path"
	"regexp"

	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/e2e"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/environments"
	awsHostWindows "github.com/DataDog/datadog-agent/test/e2e-framework/testing/provisioners/aws/host/windows"
	"github.com/DataDog/datadog-agent/test/new-e2e/tests/windows"
	windowsCommon "github.com/DataDog/datadog-agent/test/new-e2e/tests/windows/common"
	windowsAgent "github.com/DataDog/datadog-agent/test/new-e2e/tests/windows/common/agent"

	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fipsAgentSuite struct {
	windows.BaseAgentInstallerSuite[environments.WindowsHost]

	installPath string
	configRoot  string
}

func TestFIPSAgent(t *testing.T) {
	opts := []e2e.SuiteOption{e2e.WithProvisioner(awsHostWindows.ProvisionerNoAgentNoFakeIntake())}
	s := &fipsAgentSuite{}
	e2e.Run(t, s, opts...)
}

func TestFIPSAgentAltDir(t *testing.T) {
	opts := []e2e.SuiteOption{e2e.WithProvisioner(awsHostWindows.ProvisionerNoAgentNoFakeIntake())}
	s := &fipsAgentSuite{
		installPath: "C:\\altdir",
		configRoot:  "C:\\altconfroot",
	}
	e2e.Run(t, s, opts...)
}

func (s *fipsAgentSuite) SetupSuite() {
	// Default to using FIPS Agent package
	var err error
	s.AgentPackage, err = windowsAgent.GetPackageFromEnv(windowsAgent.WithFlavor("fips"))
	s.Require().NoError(err)

	s.BaseAgentInstallerSuite.SetupSuite()
	// SetupSuite needs to defer CleanupOnSetupFailure() if what comes after BaseSuite.SetupSuite() can fail.
	defer s.CleanupOnSetupFailure()

	host := s.Env().RemoteHost

	// Enable FIPS mode before installing the Agent to make sure that works
	err = windowsCommon.EnableFIPSMode(host)
	require.NoError(s.T(), err)

	// Install Agent (With FIPS mode enabled)
	opts := []windowsAgent.InstallAgentOption{
		windowsAgent.WithPackage(s.AgentPackage),
	}
	if s.installPath != "" {
		opts = append(opts, windowsAgent.WithProjectLocation(s.installPath))
	}
	if s.configRoot != "" {
		opts = append(opts, windowsAgent.WithApplicationDataDirectory(s.configRoot))
	}
	_, err = s.InstallAgent(host, opts...)
	require.NoError(s.T(), err)

	s.installPath, err = windowsAgent.GetInstallPathFromRegistry(host)
	require.NoError(s.T(), err)
	s.configRoot, err = windowsAgent.GetConfigRootFromRegistry(host)
	require.NoError(s.T(), err)
}

func (s *fipsAgentSuite) TestFIPSProviderPresent() {
	host := s.Env().RemoteHost
	exists, _ := host.FileExists(path.Join(s.installPath, "embedded3/lib/ossl-modules/fips.dll"))
	require.True(s.T(), exists, "Agent install path should contain the FIPS provider but doesn't")
}

// TestFIPSInstall tests that the MSI created a valid fipsmodule.cnf
func (s *fipsAgentSuite) TestFIPSInstall() {
	host := s.Env().RemoteHost
	openssl := path.Join(s.installPath, "embedded3/bin/openssl.exe")
	fipsModule := path.Join(s.installPath, "embedded3/lib/ossl-modules/fips.dll")
	fipsConf := path.Join(s.installPath, "embedded3/ssl/fipsmodule.cnf")
	cmd := fmt.Sprintf(`& "%s" fipsinstall -module "%s" -in "%s" -verify`, openssl, fipsModule, fipsConf)
	_, err := host.Execute(cmd)
	require.NoError(s.T(), err, "MSI should create valid fipsmodule.cnf")
}

// TestOpenSSLPaths tests that the MSI sets the OpenSSL paths in the registry
func (s *fipsAgentSuite) TestOpenSSLPaths() {
	host := s.Env().RemoteHost

	// assert openssl winctx registry keys exist
	// https://github.com/openssl/openssl/blob/master/NOTES-WINDOWS.md#installation-directories
	expectedOpenSSLPaths := map[string]string{
		"OPENSSLDIR": s.installPath + "embedded3\\ssl",
		"ENGINESDIR": s.installPath + "embedded3\\lib\\engines-3",
		"MODULESDIR": s.installPath + "embedded3\\lib\\ossl-modules",
	}
	// TODO: How to configure the version of OpenSSL?
	opensslVersion := "3.5"
	keyPath := fmt.Sprintf(`HKLM:\SOFTWARE\Wow6432Node\OpenSSL-%s-datadog-fips-agent`, opensslVersion)
	exists, err := windowsCommon.RegistryKeyExists(host, keyPath)
	require.NoError(s.T(), err)
	if assert.True(s.T(), exists, "%s should exist", keyPath) {
		for name, expected := range expectedOpenSSLPaths {
			// check value matches
			value, err := windowsCommon.GetRegistryValue(host, keyPath, name)
			if assert.NoError(s.T(), err, "Failed to get %s", name) {
				assert.Equal(s.T(), expected, value, "Unexpected value for %s", name)
			}
			// ensure value exists as a directory
			fileInfo, err := host.Lstat(value)
			if assert.NoError(s.T(), err, "Path %s for %s does not exist", value, name) {
				assert.True(s.T(), fileInfo.IsDir(), "Path %s for %s is not a directory", value, name)
			}
		}
	}

	// assert that openssl uses the paths from the registry, which it only reads when built with
	// OSSL_WINCTX=datadog-fips-agent (the AltDir suite installs outside the compiled-in paths).
	// The "compiler:" line isn't checked: whether it echoes the -D flags depends on how OpenSSL is
	// built (a native Bazel build doesn't). TestOpenSSLUsesFIPSProvider checks that the FIPS provider
	// is actually in effect.
	// Example output:
	// 	OpenSSL 3.3.2 3 Sep 2024 (Library: OpenSSL 3.3.2 3 Sep 2024)
	//  <snipped>
	//  OPENSSLDIR: "C:\Program Files\Datadog\Datadog Agent\embedded3\ssl"
	//  ENGINESDIR: "C:\Program Files\Datadog\Datadog Agent\embedded3\lib\engines-3"
	//  MODULESDIR: "C:\Program Files\Datadog\Datadog Agent\embedded3\lib\ossl-modules"
	openssl := path.Join(s.installPath, `embedded3\bin\openssl.exe`)
	cmd := fmt.Sprintf(`& "%s" version -a`, openssl)
	out, err := host.Execute(cmd)
	require.NoError(s.T(), err)
	for name, expected := range expectedOpenSSLPaths {
		assert.Contains(s.T(), out, fmt.Sprintf(`%s: "%s"`, name, expected), "Expected %s to be %s", name, expected)
	}
}

// TestOpenSSLUsesFIPSProvider tests that the shipped OpenSSL runs with the FIPS provider in effect:
// openssl.cnf is found through OPENSSLDIR, it activates the FIPS provider loaded from MODULESDIR
// (in the AltDir suite, both only through the registry), the provider passes its self-tests, and
// a non-approved algorithm is unavailable because only the FIPS and base providers are active.
func (s *fipsAgentSuite) TestOpenSSLUsesFIPSProvider() {
	host := s.Env().RemoteHost
	openssl := path.Join(s.installPath, `embedded3\bin\openssl.exe`)

	// Example output:
	//  Providers:
	//    base
	//      name: OpenSSL Base Provider
	//      version: 3.5.x
	//      status: active
	//    fips
	//      name: OpenSSL FIPS Provider
	//      version: 3.x.x
	//      status: active
	out, err := host.Execute(fmt.Sprintf(`& "%s" list -providers`, openssl))
	require.NoError(s.T(), err)
	assert.Regexp(s.T(), regexp.MustCompile(`(?m)^\s*fips\s*\r?\n\s*name: OpenSSL FIPS Provider\s*\r?\n\s*version: .*\r?\n\s*status: active`), out,
		"Expected the FIPS provider to be active in openssl list -providers output")

	// An approved digest works; MD5 fails because neither active provider (FIPS, base) implements it
	_, err = host.Execute(fmt.Sprintf(`& "%s" dgst -sha256 "%s"`, openssl, openssl))
	assert.NoError(s.T(), err, "SHA-256 should be available with the FIPS provider")
	_, err = host.Execute(fmt.Sprintf(`& "%s" dgst -md5 "%s"`, openssl, openssl))
	assert.Error(s.T(), err, "MD5 should be unavailable when only the FIPS and base providers are active")
}
