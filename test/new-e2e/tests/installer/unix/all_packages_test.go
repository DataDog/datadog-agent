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
	"slices"
	"strings"
	"testing"

	e2eos "github.com/DataDog/datadog-agent/test/e2e-framework/components/os"
	"github.com/DataDog/datadog-agent/test/e2e-framework/scenarios/aws/ec2"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/e2e"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/environments"
	awshost "github.com/DataDog/datadog-agent/test/e2e-framework/testing/provisioners/aws/host"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/utils/e2e/client"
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
	return slices.Contains(onlyFlavors, flavor)
}

func shouldSkipInstallMethod(methods []InstallMethodOption, method InstallMethodOption) bool {
	return slices.Contains(methods, method)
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

func (s *packageBaseSuite) RunInstallScriptWithError(params ...string) error {
	_, err := s.Env().RemoteHost.Execute(strings.Join(params, " ")+" bash -c \"$(curl -L https://dd-agent.s3.amazonaws.com/scripts/install_script_agent7.sh)\"", client.WithEnvVariables(InstallScriptEnv(s.arch)))
	return err
}

func (s *packageBaseSuite) RunInstallScript(params ...string) {
	switch s.installMethod {
	case InstallMethodInstallScript:
		// bugfix for https://major.io/p/systemd-in-fedora-22-failed-to-restart-service-access-denied/
		if s.os.Flavor == e2eos.CentOS && s.os.Version == e2eos.CentOS7.Version {
			s.Env().RemoteHost.MustExecute("sudo systemctl daemon-reexec")
		}
		err := s.RunInstallScriptWithError(params...)
		require.NoErrorf(s.T(), err, "installer not properly installed. logs: \n%s\n%s", s.Env().RemoteHost.MustExecute("cat /tmp/datadog-installer-stdout.log || true"), s.Env().RemoteHost.MustExecute("cat /tmp/datadog-installer-stderr.log || true"))
	case InstallMethodAnsible:
		// Install the datadog.dd collection with the pre-baked ansible, then install the agent
		ansiblePrefix := s.ansiblePathPrefix(s.os)
		collectionVersion := os.Getenv("E2E_DATADOG_DD_COLLECTION_VERSION")
		if collectionVersion == "" {
			collectionVersion = "6.5.0"
		}
		s.installDatadogCollection(ansiblePrefix, collectionVersion)

		// Write the playbook. InstallScriptEnv sets datadog_installer_registry to the
		// pipeline OCI registry (installtesting.datad0g.com), which
		// the role passes as DD_INSTALLER_REGISTRY_URL_INSTALLER_PACKAGE to install-ssi.sh.
		// The script URL is overridden via -e (extra vars beat set_fact) so ansible fetches
		// the pipeline-specific install-ssi.sh from S3 instead of the production script.
		env := InstallScriptEnv(s.arch)
		playbookPath := s.writeAnsiblePlaybook(env, params...)
		scriptURL := "https://" + InstallerScriptBaseURL() + "/scripts/install-ssi.sh"

		// Run the playbook
		s.Env().RemoteHost.MustExecute(fmt.Sprintf("%sansible-playbook -vvv %s -e 'datadog_installer_install_ssi_script_url=%s'", ansiblePrefix, playbookPath, scriptURL))

		// touch install files for compatibility
		s.Env().RemoteHost.MustExecute("touch /tmp/datadog-installer-stdout.log")
		s.Env().RemoteHost.MustExecute("touch /tmp/datadog-installer-stderr.log")
	default:
		s.Require().FailNow("unsupported install method")
	}
}

// datadogCollectionSourceSHA256 pins the sha256 of the datadog.dd collection
// source archive, by version. The installer e2e tests download the archive from
// the E2E artifact bucket (s3://agent-e2e-s3-bucket/fleet/) instead of
// contacting Ansible Galaxy or GitHub (incidents 65288 and 65305). The bucket
// archive is uploaded from the GitHub tag by the upload-datadog-dd-collection
// workflow. When Renovate bumps collectionVersion, the deps-tidy workflow pins the
// new archive's sha256 in this map and the upload-datadog-dd-collection
// workflow publishes it on main after merge. If the versioned object is not in
// the bucket yet (e.g. a Renovate bump PR before the workflow runs on main), the
// tests fall back to the checksum-pinned GitHub source archive. A version used
// through E2E_DATADOG_DD_COLLECTION_VERSION needs its sha256 pinned by hand.
var datadogCollectionSourceSHA256 = map[string]string{
	"6.5.0": "f98262e6cab2f255888f9ba89e5c3f3bd822682c8a903220eff9c0d45dca6255",
}

// datadogCollectionSourceKey is the S3 key of the vendored datadog.dd source
// archive for version, in the E2E artifact bucket.
func datadogCollectionSourceKey(version string) string {
	return fmt.Sprintf("fleet/ansible-collections-Datadog-%s.tar.gz", version)
}

// installDatadogCollection installs version of the datadog.dd Ansible collection
// with the pre-baked ansible, from the source archive vendored in the E2E
// artifact bucket: the host checks it against the pinned sha256, builds it and
// force-installs it with --no-deps (the collection has no Ansible dependencies,
// so ansible-galaxy never contacts Galaxy). --force ensures a same-version
// collection pre-baked in /usr/share/ansible/collections does not make
// ansible-galaxy skip the install; the user path shadows the system one.
func (s *packageBaseSuite) installDatadogCollection(ansiblePrefix, version string) {
	checksum, ok := datadogCollectionSourceSHA256[version]
	if !ok {
		s.Require().FailNowf("failed to install the datadog.dd collection",
			"datadogCollectionSourceSHA256 has no sha256 for datadog.dd %s: pin the sha256 of its GitHub source archive (run `dda inv -- -e renovate.refresh-ansible-collection-hash`) and upload the archive to s3://agent-e2e-s3-bucket/%s (run the upload-datadog-dd-collection workflow from main)", version, datadogCollectionSourceKey(version))
	}

	key := datadogCollectionSourceKey(version)
	archive := "/tmp/" + key[strings.LastIndex(key, "/")+1:]
	if err := s.Env().RemoteHost.HostArtifactClient.Get(key, archive); err != nil {
		s.T().Logf(
			"downloading %s from the E2E artifact bucket failed (%v); falling back to the checksum-pinned GitHub source archive",
			key, err,
		)
		if _, githubErr := s.Env().RemoteHost.Execute(datadogCollectionFromGitHubCmd(ansiblePrefix, version, checksum)); githubErr != nil {
			s.Require().FailNowf("failed to install the datadog.dd collection",
				"downloading %s from the E2E artifact bucket failed: %v\nGitHub source archive fallback failed:\n%v", key, err, githubErr)
		}
		return
	}

	_, err := s.Env().RemoteHost.Execute(datadogCollectionFromSourceCmd(ansiblePrefix, version, archive, checksum))
	s.Require().NoErrorf(err, "building and installing the datadog.dd %s collection from %s", version, archive)
}

// datadogCollectionFromGitHubCmd is the fallback when the versioned archive is
// not in the E2E artifact bucket yet (e.g. a Renovate bump PR, where the upload
// workflow only runs on main after merge). It downloads the checksum-pinned
// GitHub source archive, checks it against checksum, then builds and installs
// the collection. Tags have no "v" prefix, "v<version>" is only a fallback, and
// tasks/renovate.py tries the same URLs in the same order. The collection has
// no Ansible dependencies, hence --no-deps, which also keeps ansible-galaxy
// from contacting Galaxy. --force installs into the user collection path even
// when a same-version collection is pre-baked in /usr/share/ansible/collections
// on the AMI; the user path shadows the system one.
func datadogCollectionFromGitHubCmd(ansiblePrefix, version, checksum string) string {
	return fmt.Sprintf(`set -e
dir=$(mktemp -d)
trap 'rm -rf "$dir"' EXIT
fetch() {
	if command -v curl >/dev/null 2>&1; then
		curl -fsSL --retry 3 -o "$2" "$1"
	else
		wget -nv --tries=3 -O "$2" "$1"
	fi
}
fetched=
for tag in %[2]s v%[2]s; do
	url="https://github.com/ansible-collections/Datadog/archive/refs/tags/$tag.tar.gz"
	echo "Downloading $url"
	if fetch "$url" "$dir/source.tar.gz"; then
		fetched=1
		break
	fi
done
if [ -z "$fetched" ]; then
	echo "could not download the datadog.dd %[2]s source from GitHub" >&2
	exit 1
fi
echo "%[3]s  $dir/source.tar.gz" | sha256sum -c -
mkdir "$dir/source"
tar -xzf "$dir/source.tar.gz" -C "$dir/source" --strip-components=1
%[1]sansible-galaxy collection build --output-path "$dir" "$dir/source"
%[1]sansible-galaxy collection install -vvv --force --no-deps "$dir/datadog-dd-%[2]s.tar.gz"
`, ansiblePrefix, version, checksum)
}

// datadogCollectionFromSourceCmd returns a shell command that checks the
// datadog.dd source archive downloaded from the E2E artifact bucket against
// checksum, then builds and installs the collection. tasks/renovate.py pins the
// sha256 of the same upstream archive that the upload-datadog-dd-collection
// workflow vendors in the bucket.
func datadogCollectionFromSourceCmd(ansiblePrefix, version, archive, checksum string) string {
	return fmt.Sprintf(`set -e
dir=$(mktemp -d)
trap 'rm -rf "$dir"' EXIT
echo "%[4]s  %[3]s" | sha256sum -c -
mkdir "$dir/source"
tar -xzf "%[3]s" -C "$dir/source" --strip-components=1
%[1]sansible-galaxy collection build --output-path "$dir" "$dir/source"
%[1]sansible-galaxy collection install -vvv --force --no-deps "$dir/datadog-dd-%[2]s.tar.gz"
`, ansiblePrefix, version, archive, checksum)
}

func envForceInstall(pkg string) string {
	return "DD_INSTALLER_DEFAULT_PKG_INSTALL_" + strings.ToUpper(strings.ReplaceAll(pkg, "-", "_")) + "=true"
}

func envForceVersion(pkg, version string) string {
	return "DD_INSTALLER_DEFAULT_PKG_VERSION_" + strings.ToUpper(strings.ReplaceAll(pkg, "-", "_")) + "=" + version
}

func (s *packageBaseSuite) Purge() {
	// Reset the systemctl failed counter, best effort as they may not be loaded
	for _, service := range []string{agentUnit, agentUnitXP, traceUnit, traceUnitXP, processUnit, processUnitXP, probeUnit, probeUnitXP, securityUnit, securityUnitXP, ddotUnit, ddotUnitXP, dataPlaneUnit, dataPlaneUnitXP, procmgrUnit, procmgrUnitXP} {
		s.Env().RemoteHost.Execute("sudo systemctl reset-failed " + service)
	}

	// Unfortunately no guarantee that the datadog-installer symlink exists
	s.Env().RemoteHost.Execute("sudo datadog-installer purge")
	s.Env().RemoteHost.Execute("sudo /opt/datadog-packages/datadog-installer/stable/bin/installer/installer purge")
	s.Env().RemoteHost.Execute("sudo /opt/datadog-packages/datadog-agent/stable/embedded/bin/installer purge")
	for _, pkg := range []string{"datadog-installer", "datadog-agent", "datadog-fips-agent", "datadog-apm-inject", "datadog-apm-library-python"} {
		s.Env().RemoteHost.Execute("sudo apt-get remove -y --purge " + pkg + " || sudo yum remove -y " + pkg + " || sudo zypper remove -y " + pkg)
	}
	s.Env().RemoteHost.Execute("sudo rm -rf /etc/datadog-agent")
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

// ansiblePathPrefix returns the directory holding the ansible console scripts
// pre-baked into the flavor's e2e AMI. AmazonLinux2 and CentOS7 are absent:
// TestPackages never runs InstallMethodAnsible on ansibleUnsupportedFlavors.
func (s *packageBaseSuite) ansiblePathPrefix(flavor e2eos.Descriptor) string {
	switch flavor.Flavor {
	case e2eos.Ubuntu, e2eos.Debian:
		// apt-installed (ami-builder provision-e2e-apt.sh), on the default PATH.
		return ""
	case e2eos.RedHat:
		// pip3.14-installed (ami-builder provision-e2e-rhel-centos.sh): RHEL 9's
		// platform python3 is 3.9, which is EOL.
		return "/usr/local/bin/"
	case e2eos.Suse:
		// python3.11-pip-installed (ami-builder provision-e2e-suse.sh).
		return "/usr/local/bin/"
	default:
		s.T().Fatalf("no ansible pre-baked into the %s e2e AMI", flavor)
		return ""
	}
}

func (s *packageBaseSuite) writeAnsiblePlaybook(env map[string]string, params ...string) string {
	playbookPath := "/tmp/datadog-agent-playbook.yml"
	playbookStringPrefix := `
- hosts: localhost
  tasks:
    - name: Import the Datadog Agent role from the Datadog collection
      become: true
      retries: 3
      import_role:
        name: datadog.dd.agent
`
	var playbookStringSuffix strings.Builder
	playbookStringSuffix.WriteString(`
  vars:
    datadog_api_key: "abcdef"
    datadog_site: "datadoghq.com"
    datadog_ssi_script_dir: "/tmp/datadog-installer"
`)

	aptDefaultKeysOverrideTemplate := `
    datadog_apt_default_keys:
      # XXX key name must be kept in sync with "datadog_apt_key_current_name" in the role
      - key: "DATADOG_APT_KEY_CURRENT"
        value: https://%s/DATADOG_APT_KEY_CURRENT.public
`

	defaultRepoEnv := map[string]string{
		// APT
		"TESTING_APT_KEY":          "/usr/share/keyrings/datadog-archive-keyring.gpg",
		"TESTING_APT_URL":          "apt.datadoghq.com",
		"TESTING_APT_REPO_VERSION": "",
		// YUM
		"TESTING_YUM_URL":          "yum.datadoghq.com",
		"TESTING_YUM_VERSION_PATH": "",
	}
	// Build a set of keys already provided in params so env defaults don't override them.
	paramKeys := make(map[string]struct{}, len(params))
	for _, p := range params {
		if key, _, found := strings.Cut(p, "="); found {
			paramKeys[key] = struct{}{}
		}
	}
	mergedParams := make([]string, len(params))
	copy(mergedParams, params)
	for k, v := range env {
		if _, overridden := paramKeys[k]; !overridden {
			mergedParams = append(mergedParams, fmt.Sprintf("%s=%s", k, v))
		}
	}

	environments := []string{}
	for _, param := range mergedParams {
		key, value := strings.Split(param, "=")[0], strings.Split(param, "=")[1]
		switch key {
		case "DD_REMOTE_UPDATES":
			playbookStringSuffix.WriteString(fmt.Sprintf("    datadog_remote_updates: %s\n", value))
		case "DD_APM_INSTRUMENTATION_ENABLED":
			playbookStringSuffix.WriteString(fmt.Sprintf("    datadog_apm_instrumentation_enabled: \"%s\"\n", value))
		case "DD_APM_INSTRUMENTATION_LIBRARIES":
			playbookStringSuffix.WriteString(fmt.Sprintf("    datadog_apm_instrumentation_libraries: [%s]\n", value))
		case "DD_INSTALLER":
			playbookStringSuffix.WriteString(fmt.Sprintf("    datadog_installer_enabled: %s\n", value))
		case "DD_INSTALLER_REGISTRY_AUTH_INSTALLER_PACKAGE":
			playbookStringSuffix.WriteString(fmt.Sprintf("    datadog_installer_auth: %s\n", value))
			environments = append(environments, fmt.Sprintf("%s: %s", key, value))
		case "DD_INSTALLER_REGISTRY_URL_INSTALLER_PACKAGE":
			playbookStringSuffix.WriteString(fmt.Sprintf("    datadog_installer_registry: %s\n", value))
			environments = append(environments, fmt.Sprintf("%s: %s", key, value))
		case "TESTING_APT_REPO_VERSION", "TESTING_APT_URL", "TESTING_APT_KEY", "TESTING_YUM_URL", "TESTING_YUM_VERSION_PATH":
			defaultRepoEnv[key] = value
			environments = append(environments, fmt.Sprintf("%s: %s", key, value))
		case "DD_INSTALLER_DEFAULT_PKG_VERSION_DATADOG_INSTALLER":
			playbookStringSuffix.WriteString(fmt.Sprintf("    datadog_installer_version: %s\n", value))
			environments = append(environments, fmt.Sprintf("%s: \"%s\"", key, value))
		case "DD_INSTALLER_DEFAULT_PKG_VERSION_DATADOG_APM_INJECT":
			playbookStringSuffix.WriteString(fmt.Sprintf("    datadog_apm_inject_version: %s\n", value))
			environments = append(environments, fmt.Sprintf("%s: \"%s\"", key, value))
		case "TESTING_KEYS_URL":
			playbookStringSuffix.WriteString(fmt.Sprintf(aptDefaultKeysOverrideTemplate, value))
			playbookStringSuffix.WriteString(fmt.Sprintf("    datadog_yum_gpgkey_current: https://%s/DATADOG_RPM_KEY_CURRENT.public\n", value))
			playbookStringSuffix.WriteString(fmt.Sprintf("    datadog_zypper_gpgkey_current: https://%s/DATADOG_RPM_KEY_CURRENT.public\n", value))
		default:
			environments = append(environments, fmt.Sprintf("%s: \"%s\"", key, value))
		}
	}
	if defaultRepoEnv["TESTING_APT_REPO_VERSION"] != "" {
		playbookStringSuffix.WriteString(fmt.Sprintf("    datadog_apt_repo: \"deb [signed-by=%s] https://%s/ %s\"\n", defaultRepoEnv["TESTING_APT_KEY"], defaultRepoEnv["TESTING_APT_URL"], defaultRepoEnv["TESTING_APT_REPO_VERSION"]))
	}
	if defaultRepoEnv["TESTING_YUM_VERSION_PATH"] != "" {
		archi := "x86_64"
		if s.arch == e2eos.ARM64Arch {
			archi = "aarch64"
		}
		playbookStringSuffix.WriteString(fmt.Sprintf("    datadog_yum_repo: \"https://%s/%s/%s/\"\n", defaultRepoEnv["TESTING_YUM_URL"], defaultRepoEnv["TESTING_YUM_VERSION_PATH"], archi))
	}
	if len(environments) > 0 {
		var envBuilder strings.Builder
		envBuilder.WriteString("      environment:\n")
		for _, env := range environments {
			fmt.Fprintf(&envBuilder, "        %s\n", env)
		}
		playbookStringPrefix += envBuilder.String()
	}

	playbookString := playbookStringPrefix + playbookStringSuffix.String()

	// Write the playbook to a file
	s.Env().RemoteHost.MustExecute(fmt.Sprintf("echo '%s' | sudo tee %s", playbookString, playbookPath))

	return playbookPath
}
