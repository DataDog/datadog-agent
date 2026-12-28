// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package installer contains tests for the datadog installer
package installer

import (
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"

	e2eos "github.com/DataDog/datadog-agent/test/e2e-framework/components/os"
	"github.com/DataDog/datadog-agent/test/e2e-framework/scenarios/aws/ec2"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/e2e"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/environments"
	awshost "github.com/DataDog/datadog-agent/test/e2e-framework/testing/provisioners/aws/host"
	"github.com/DataDog/datadog-agent/test/new-e2e/tests/fleet/framework/install"
	"github.com/DataDog/datadog-agent/test/new-e2e/tests/installer/host"
)

type packageTests func(os e2eos.Descriptor, arch e2eos.Architecture, method InstallMethodOption) packageSuite

type packageTestsWithSkippedFlavors struct {
	t              packageTests
	skippedFlavors []e2eos.Descriptor
	// onlyFlavors, when non-empty, restricts the suite to these descriptors and
	// skips every other one. Unlike skippedFlavors it also matches the
	// architecture, so a suite that is only meaningful on one arch does not
	// provision a VM for the other. Prefer it over listing every flavor to skip:
	// a suite pinned to a couple of representative hosts should not silently
	// spread to new flavors added to the matrix.
	onlyFlavors                []e2eos.Descriptor
	skippedInstallationMethods []InstallMethodOption
}

var (
	amd64Flavors = []e2eos.Descriptor{
		e2eos.Ubuntu2404,
		e2eos.AmazonLinux2,
		e2eos.Debian12,
		e2eos.RedHat9,
		e2eos.RedHat9SELinuxNPM,
		e2eos.CentOS7,
		e2eos.Suse15,
	}
	arm64Flavors = []e2eos.Descriptor{
		e2eos.Ubuntu2404,
		e2eos.AmazonLinux2,
		e2eos.Suse15,
	}
	// apmInjectMultilibFlavors are the hosts the multilib launcher suite runs on:
	// one per glibc $LIB convention. Debian/Ubuntu resolve $LIB to the multiarch
	// lib/<triplet> pair, RHEL and friends to lib64 (64-bit) and lib (32-bit), so
	// a launcher layout that works on Ubuntu can still be unreachable on RHEL.
	// amd64 only — $LIB has a single expansion on arm64 and there is no 32-bit
	// injector for it. RedHat9 is deliberately absent from testApmInjectAgent's
	// matrix (the rest of that suite needs Docker, which RHEL 9 does not ship),
	// hence a dedicated suite rather than un-skipping the flavor there.
	apmInjectMultilibFlavors = []e2eos.Descriptor{
		withArch(e2eos.Ubuntu2404, e2eos.AMD64Arch),
		withArch(e2eos.RedHat9, e2eos.AMD64Arch),
	}
	// ansibleUnsupportedFlavors only ship Python 2, which Ansible no longer supports.
	ansibleUnsupportedFlavors = []e2eos.Descriptor{
		e2eos.AmazonLinux2,
		e2eos.CentOS7,
	}
	packagesTestsWithSkippedFlavors = []packageTestsWithSkippedFlavors{
		{t: testAgent},
		{t: testDDOT, skippedInstallationMethods: []InstallMethodOption{InstallMethodAnsible}},
		{t: testApmInjectAgent, skippedFlavors: []e2eos.Descriptor{e2eos.CentOS7, e2eos.RedHat9, e2eos.AmazonLinux2}},
		{t: testApmInjectMultilib, onlyFlavors: apmInjectMultilibFlavors, skippedInstallationMethods: []InstallMethodOption{InstallMethodAnsible}},
		{t: testUpgradeScenario},
	}
)

// withArch returns a copy of d pinned to arch.
func withArch(d e2eos.Descriptor, arch e2eos.Architecture) e2eos.Descriptor {
	d.Architecture = arch
	return d
}

func shouldSkipFlavor(flavors []e2eos.Descriptor, flavor e2eos.Descriptor) bool {
	for _, f := range flavors {
		if f.Flavor == flavor.Flavor && f.Version == flavor.Version {
			return true
		}
	}
	return false
}

// shouldRunFlavor reports whether flavor passes an onlyFlavors restriction. An
// empty list means "no restriction". Comparison is on the whole descriptor, so
// the architecture set by the caller is part of the match.
func shouldRunFlavor(onlyFlavors []e2eos.Descriptor, flavor e2eos.Descriptor) bool {
	if len(onlyFlavors) == 0 {
		return true
	}
	for _, f := range onlyFlavors {
		if f == flavor {
			return true
		}
	}
	return false
}

func shouldSkipInstallMethod(methods []InstallMethodOption, method InstallMethodOption) bool {
	for _, m := range methods {
		if m == method {
			return true
		}
	}
	return false
}

func TestPackages(t *testing.T) {
	if _, ok := os.LookupEnv("E2E_PIPELINE_ID"); !ok {
		t.Log("E2E_PIPELINE_ID env var is not set, this test requires this variable to be set to work")
		t.FailNow()
	}

	method := GetInstallMethodFromEnv(t)
	var flavors []e2eos.Descriptor
	for _, flavor := range amd64Flavors {
		flavor.Architecture = e2eos.AMD64Arch
		flavors = append(flavors, flavor)
	}
	for _, flavor := range arm64Flavors {
		flavor.Architecture = e2eos.ARM64Arch
		flavors = append(flavors, flavor)
	}
	for _, f := range flavors {
		for _, test := range packagesTestsWithSkippedFlavors {
			flavor := f // capture range variable for parallel tests closure
			if shouldSkipFlavor(test.skippedFlavors, flavor) {
				continue
			}
			if !shouldRunFlavor(test.onlyFlavors, flavor) {
				continue
			}
			if shouldSkipInstallMethod(test.skippedInstallationMethods, method) {
				continue
			}
			// The SELinux NPM image does not include Ansible.
			if flavor == e2eos.RedHat9SELinuxNPM && method == InstallMethodAnsible {
				continue
			}
			// TODO: remove once ansible+suse is fully supported
			if flavor.Flavor == e2eos.Suse && method == InstallMethodAnsible {
				continue
			}
			if method == InstallMethodAnsible && shouldSkipFlavor(ansibleUnsupportedFlavors, flavor) {
				continue
			}

			suite := test.t(flavor, flavor.Architecture, method)
			t.Run(suite.Name(), func(t *testing.T) {
				t.Parallel()
				opts := []awshost.ProvisionerOption{
					awshost.WithRunOptions(
						ec2.WithEC2InstanceOptions(ec2.WithOSArch(flavor, flavor.Architecture), ec2.WithInternetAccess()),
						ec2.WithoutAgent(),
					),
				}
				opts = append(opts, suite.ProvisionerOptions()...)
				e2e.Run(t, suite,
					e2e.WithProvisioner(awshost.Provisioner(opts...)),
					e2e.WithStackName(suite.Name()),
				)
			})
		}
	}
}

type packageSuite interface {
	e2e.Suite[environments.Host]

	Name() string
	ProvisionerOptions() []awshost.ProvisionerOption
}

type packageBaseSuite struct {
	e2e.BaseSuite[environments.Host]
	host *host.Host

	opts                 []awshost.ProvisionerOption
	pkg                  string
	arch                 e2eos.Architecture
	os                   e2eos.Descriptor
	installMethod        InstallMethodOption
	pipelineAgentVersion string
}

func newPackageSuite(pkg string, os e2eos.Descriptor, arch e2eos.Architecture, method InstallMethodOption, opts ...awshost.ProvisionerOption) packageBaseSuite {
	return packageBaseSuite{
		os:            os,
		arch:          arch,
		pkg:           pkg,
		opts:          opts,
		installMethod: method,
	}
}

func (s *packageBaseSuite) Name() string {
	return regexp.MustCompile("[^a-zA-Z0-9]+").ReplaceAllString(fmt.Sprintf("%s/%s/%s", s.pkg, s.os, s.installMethod), "_")
}

func (s *packageBaseSuite) ProvisionerOptions() []awshost.ProvisionerOption {
	return s.opts
}

func (s *packageBaseSuite) SetupSuite() {
	s.BaseSuite.SetupSuite()
	// SetupSuite needs to defer s.CleanupOnSetupFailure() if what comes after BaseSuite.SetupSuite() can fail.
	defer s.CleanupOnSetupFailure()

	s.pipelineAgentVersion = PipelineAgentVersion(s.T())
	s.setupFakeIntake()
	s.host = host.New(s.T, s.Env().RemoteHost, s.os, s.arch)
	s.host.ConfigureAptMirrors()
	s.host.ConfigureYumMirrors()
	s.disableUnattendedUpgrades()
}

func (s *packageBaseSuite) disableUnattendedUpgrades() {
	if _, err := s.Env().RemoteHost.Execute("which apt"); err == nil {
		// Try to disable unattended-upgrades to avoid interfering with the tests, it can fail if it is not installed, we ignore errors
		s.Env().RemoteHost.Execute("sudo apt remove -y unattended-upgrades") //nolint:errcheck
	}
}

func (s *packageBaseSuite) installScriptEnv(params []string) map[string]string {
	env := InstallScriptEnv(s.arch)
	for _, param := range params {
		key, value, _ := strings.Cut(param, "=")
		env[key] = value
	}
	return env
}

func (s *packageBaseSuite) RunInstallScriptWithError(params ...string) error {
	return install.Script(s.T(), s.Env().RemoteHost, install.ScriptURL, s.installScriptEnv(params))
}

func (s *packageBaseSuite) RunInstallScript(params ...string) {
	switch s.installMethod {
	case InstallMethodInstallScript:
		err := s.RunInstallScriptWithError(params...)
		require.NoErrorf(s.T(), err, "installer not properly installed. logs: \n%s\n%s", s.Env().RemoteHost.MustExecute("cat /tmp/datadog-installer-stdout.log || true"), s.Env().RemoteHost.MustExecute("cat /tmp/datadog-installer-stderr.log || true"))
	case InstallMethodAnsible:
		err := install.Ansible(s.Env().RemoteHost, "https://"+InstallerScriptBaseURL()+"/scripts/install-ssi.sh", s.installScriptEnv(params))
		require.NoError(s.T(), err)
	default:
		s.Require().FailNow("unsupported install method")
	}
}

func envForceInstall(pkg string) string {
	return "DD_INSTALLER_DEFAULT_PKG_INSTALL_" + strings.ToUpper(strings.ReplaceAll(pkg, "-", "_")) + "=true"
}

func envForceVersion(pkg, version string) string {
	return "DD_INSTALLER_DEFAULT_PKG_VERSION_" + strings.ToUpper(strings.ReplaceAll(pkg, "-", "_")) + "=" + version
}

// setupFakeIntake sets up the fake intake for the agent and trace agent.
// This is done with SystemD environment files overrides to avoid having to touch the agent configuration files
// and potentially interfere with the tests.
func (s *packageBaseSuite) setupFakeIntake() {
	if s.os.Family() == e2eos.WindowsFamily {
		return
	}
	var env []string
	if s.Env().FakeIntake != nil {
		env = append(env, []string{
			"DD_SKIP_SSL_VALIDATION=true",
			"DD_URL=" + s.Env().FakeIntake.URL,
			"DD_APM_DD_URL=" + s.Env().FakeIntake.URL,
		}...)
	}
	for _, e := range env {
		s.Env().RemoteHost.MustExecute(fmt.Sprintf(`echo "%s" | sudo tee -a /etc/environment`, e))
	}

	if _, err := s.Env().RemoteHost.Execute("which systemctl"); err != nil {
		// If systemctl isn't on the system we rely on /etc/environment being read
		return
	}

	s.Env().RemoteHost.MustExecute("sudo mkdir -p /etc/systemd/system/datadog-agent.service.d")
	s.Env().RemoteHost.MustExecute("sudo mkdir -p /etc/systemd/system/datadog-agent-trace.service.d")
	s.Env().RemoteHost.MustExecute(`printf "[Service]\nEnvironmentFile=-/etc/environment\n" | sudo tee /etc/systemd/system/datadog-agent-trace.service.d/fake-intake.conf`)
	s.Env().RemoteHost.MustExecute(`printf "[Service]\nEnvironmentFile=-/etc/environment\n" | sudo tee /etc/systemd/system/datadog-agent.service.d/fake-intake.conf`)
	s.Env().RemoteHost.MustExecute("sudo systemctl daemon-reload")
}
