// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package agent

import (
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"

	e2eos "github.com/DataDog/datadog-agent/test/e2e-framework/components/os"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/runner"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/runner/parameters"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/utils/e2e/client"
	"github.com/DataDog/datadog-agent/test/new-e2e/tests/windows/common/pipeline"
)

const (
	linuxInstallScriptURL     = "https://s3.amazonaws.com/dd-agent/scripts/install_script_agent7.sh"
	windowsInstallerLatestURL = "https://s3.amazonaws.com/dd-agent/datadog-installer-x86_64.exe"
)

var transientInstallScriptErrorMarkers = []string{
	"Hash Sum mismatch",
	"Connection reset by peer",
	"Failed to download one or more APT GPG keys",
	"Could not resolve host",
	"Temporary failure resolving",
	"curl: (6)",
	"curl: (7)",
	"curl: (28)",
	"curl: (35)",
	"curl: (56)",
}

var installScriptRetryDelays = []time.Duration{10 * time.Second, 30 * time.Second}

// InstallOption is an optional function parameter type for InstallParams options
type InstallOption func(*installParams)

type installParams struct {
	remoteUpdates        bool
	stablePackages       bool
	stablePackageVersion *string
	stagingPackages      string
	pipelineID           string
	otelCollectorEnabled bool
}

var defaultInstallParams = &installParams{
	remoteUpdates:  false,
	stablePackages: false,
	pipelineID:     os.Getenv("E2E_PIPELINE_ID"),
}

// WithRemoteUpdates enables remote updates.
func WithRemoteUpdates() InstallOption {
	return func(p *installParams) {
		p.remoteUpdates = true
	}
}

// WithStablePackages uses the stable packages.
func WithStablePackages() InstallOption {
	return func(p *installParams) {
		p.stablePackages = true
	}
}

// WithStablePackageVersion installs an exact released Agent package version,
// including its package revision, and uses the matching Windows installer.
// The optional v prefix is accepted. It cannot be combined with staging packages.
func WithStablePackageVersion(version string) InstallOption {
	return func(p *installParams) {
		p.stablePackages = true
		p.stablePackageVersion = &version
	}
}

// WithStagingPackages uses the staging packages.
func WithStagingPackages(version string) InstallOption {
	return func(p *installParams) {
		p.stagingPackages = version
	}
}

// WithPipelineID overrides the pipeline ID of the agent to install.
func WithPipelineID(pipelineID string) InstallOption {
	return func(p *installParams) {
		p.pipelineID = pipelineID
	}
}

// WithOTelCollectorEnabled sets DD_OTELCOLLECTOR_ENABLED=true during installation,
// causing the DDOT extension to be installed automatically in the postinstall hook.
func WithOTelCollectorEnabled() InstallOption {
	return func(p *installParams) {
		p.otelCollectorEnabled = true
	}
}

// Install installs the agent.
func (a *Agent) Install(options ...InstallOption) error {
	params, err := resolveInstallParams(options...)
	if err != nil {
		return err
	}

	switch a.host.RemoteHost.OSFamily {
	case e2eos.LinuxFamily:
		return a.installLinuxInstallScript(params)
	case e2eos.WindowsFamily:
		return a.installWindowsInstallExe(params)
	default:
		return fmt.Errorf("unsupported OS family: %v", a.host.RemoteHost.OSFamily)
	}
}

var stablePackageVersionPattern = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-[1-9][0-9]*)?$`)

func resolveInstallParams(options ...InstallOption) (*installParams, error) {
	params := *defaultInstallParams
	for _, option := range options {
		option(&params)
	}
	if params.stablePackageVersion != nil {
		if params.stagingPackages != "" {
			return nil, errors.New("an exact stable package version cannot be combined with staging packages")
		}
		version := strings.TrimPrefix(*params.stablePackageVersion, "v")
		if !stablePackageVersionPattern.MatchString(version) {
			return nil, fmt.Errorf("invalid stable package version %q: expected major.minor.patch with an optional numeric package revision", *params.stablePackageVersion)
		}
		params.stablePackageVersion = &version
	}
	return &params, nil
}

// pinnedStableEnvironment pins both native packages and OCI packages. The Linux
// script resolves major + minor (including patch and revision) through the native
// package manager; the Windows installer consumes the exact OCI package version.
func (p *installParams) pinnedStableEnvironment() map[string]string {
	if p.stablePackageVersion == nil {
		return nil
	}
	version := *p.stablePackageVersion
	major, minor, _ := strings.Cut(version, ".")
	return map[string]string{
		"DD_AGENT_MAJOR_VERSION":                         major,
		"DD_AGENT_MINOR_VERSION":                         minor,
		"DD_INSTALLER_DEFAULT_PKG_VERSION_DATADOG_AGENT": version,
	}
}

func (p *installParams) stableInstallerURL() string {
	return fmt.Sprintf("https://s3.amazonaws.com/dd-agent/datadog-installer-%s-x86_64.exe", *p.stablePackageVersion)
}

// NativePackageVersion returns the installed package version, including its
// revision. Use it before a Fleet upgrade: Linux package-manager registration can
// retain the original version after the installer promotes an OCI package.
func (a *Agent) NativePackageVersion() (string, error) {
	switch a.host.RemoteHost.OSFamily {
	case e2eos.WindowsFamily:
		return a.PackageVersion()
	case e2eos.LinuxFamily:
		debian := a.isDebianFamily()
		command := `rpm -q --qf '%{VERSION}-%{RELEASE}' datadog-agent`
		if debian {
			command = `dpkg-query -W -f='${Version}' datadog-agent`
		}
		output, err := a.host.RemoteHost.Execute(command)
		if err != nil {
			return "", fmt.Errorf("querying installed Agent package: %w", err)
		}
		return normalizeNativePackageVersion(output, debian), nil
	default:
		return "", fmt.Errorf("unsupported OS family: %v", a.host.RemoteHost.OSFamily)
	}
}

func (a *Agent) isDebianFamily() bool {
	return a.host.RemoteHost.OSFlavor == e2eos.Debian || a.host.RemoteHost.OSFlavor == e2eos.Ubuntu
}

func normalizeNativePackageVersion(version string, debian bool) string {
	version = strings.TrimSpace(version)
	if debian {
		if _, withoutEpoch, found := strings.Cut(version, ":"); found {
			return withoutEpoch
		}
	}
	return version
}

// MustInstall installs the agent and panics if it fails.
func (a *Agent) MustInstall(options ...InstallOption) {
	err := a.Install(options...)
	require.NoError(a.t(), err)
}

func (a *Agent) installLinuxInstallScript(params *installParams) error {
	// bugfix for https://major.io/p/systemd-in-fedora-22-failed-to-restart-service-access-denied/
	if a.host.RemoteHost.OSFlavor == e2eos.CentOS && a.host.RemoteHost.OSVersion == e2eos.CentOS7.Version {
		_, err := a.host.RemoteHost.Execute("sudo systemctl daemon-reexec")
		if err != nil {
			return fmt.Errorf("error reexecuting systemd: %w", err)
		}
	}
	// reset failure from previous tests (try up to 3 times)
	var err error
	for i := 0; i < 3; i++ {
		_, err = a.host.RemoteHost.Execute(`sudo systemctl list-units --type=service --all --no-legend --no-pager --output=json | jq -r '.[] | .unit | select(test("^datadog-.*\\.service$"))' | xargs -r -n1 sudo systemctl reset-failed`)
		if err == nil {
			break
		}
		if i < 2 { // Don't sleep after the last attempt
			time.Sleep(time.Second)
		}
	}
	if err != nil {
		return fmt.Errorf("error resetting failed units after 3 attempts: %w", err)
	}

	env := map[string]string{
		"DD_API_KEY": apiKey(),
		"DD_SITE":    "datadoghq.com",
	}
	if params.remoteUpdates {
		env["DD_REMOTE_UPDATES"] = "true"
	}
	if params.otelCollectorEnabled {
		env["DD_OTELCOLLECTOR_ENABLED"] = "true"
	}
	if !params.stablePackages && params.stagingPackages == "" {
		env["TESTING_KEYS_URL"] = "apttesting.datad0g.com/test-keys"
		env["TESTING_APT_URL"] = fmt.Sprintf("s3.amazonaws.com/apttesting.datad0g.com/datadog-agent/pipeline-%s-a7", params.pipelineID)
		env["TESTING_APT_REPO_VERSION"] = fmt.Sprintf("stable-%s 7", a.host.RemoteHost.Architecture)
		env["TESTING_YUM_URL"] = "s3.amazonaws.com/yumtesting.datad0g.com"
		env["TESTING_YUM_VERSION_PATH"] = fmt.Sprintf("testing/pipeline-%s-a7/7", params.pipelineID)
		env["DD_APM_INSTRUMENTATION_PIPELINE_ID"] = params.pipelineID
		env["DD_INSTALLER_REGISTRY_URL_AGENT_PACKAGE"] = "installtesting.datad0g.com"
		env["DD_INSTALLER_DEFAULT_PKG_VERSION_DATADOG_AGENT"] = "pipeline-" + params.pipelineID
		env["DD_INSTALLER_REGISTRY_URL"] = "installtesting.datad0g.com"
	} else if params.stagingPackages != "" {
		env["DD_REPO_URL"] = "datad0g.com"
		env["DD_AGENT_MAJOR_VERSION"] = "7"
		env["DD_AGENT_MINOR_VERSION"] = strings.TrimPrefix(params.stagingPackages, "7.")
		env["DD_AGENT_DIST_CHANNEL"] = "beta"
	}
	for name, value := range params.pinnedStableEnvironment() {
		env[name] = value
	}
	installCommand := fmt.Sprintf(`bash -c "$(curl -L %s)"`, linuxInstallScriptURL)
	for attempt := 0; ; attempt++ {
		_, err = a.host.RemoteHost.Execute(installCommand, client.WithEnvVariables(env))
		if err == nil || attempt == len(installScriptRetryDelays) {
			return err
		}
		marker, transient := transientInstallScriptErrorMarker(err)
		if !transient {
			return err
		}
		delay := installScriptRetryDelays[attempt]
		a.t().Logf("install script attempt %d/%d failed with transient error %q, retrying in %s", attempt+1, len(installScriptRetryDelays)+1, marker, delay)
		time.Sleep(delay)
		if a.isDebianFamily() {
			if _, cleanErr := a.host.RemoteHost.Execute("sudo rm -rf /var/lib/apt/lists/* && sudo apt-get clean"); cleanErr != nil {
				a.t().Logf("clearing apt lists before retrying the install script failed: %v", cleanErr)
			}
		}
	}
}

func transientInstallScriptErrorMarker(err error) (string, bool) {
	if err == nil {
		return "", false
	}
	message := err.Error()
	for _, marker := range transientInstallScriptErrorMarkers {
		if strings.Contains(message, marker) {
			return marker, true
		}
	}
	return "", false
}

func (a *Agent) installWindowsInstallExe(params *installParams) error {
	env := map[string]string{
		"DD_API_KEY": apiKey(),
		"DD_SITE":    "datadoghq.com",
	}
	if params.remoteUpdates {
		env["DD_REMOTE_UPDATES"] = "true"
	}
	if params.otelCollectorEnabled {
		env["DD_OTELCOLLECTOR_ENABLED"] = "true"
	}
	installerURL := windowsInstallerLatestURL
	if !params.stablePackages && params.stagingPackages == "" {
		artifactURL, err := pipeline.GetPipelineArtifact(params.pipelineID, pipeline.AgentS3BucketTesting, pipeline.DefaultMajorVersion, func(artifact string) bool {
			return strings.Contains(artifact, "datadog-installer") && strings.HasSuffix(artifact, ".exe")
		})
		if err != nil {
			return err
		}
		installerURL = artifactURL
		env["DD_SITE"] = "datad0g.com"
		env["DD_INSTALLER_DEFAULT_PKG_VERSION_DATADOG_AGENT"] = "pipeline-" + params.pipelineID
		env["DD_INSTALLER_REGISTRY_URL_AGENT_PACKAGE"] = "installtesting.datad0g.com"
	} else if params.stagingPackages != "" {
		env["DD_SITE"] = "datad0g.com"
		installerURL = fmt.Sprintf("https://install.datad0g.com/builds/beta/datadog-installer-%s-1-x86_64.exe", strings.ReplaceAll(params.stagingPackages, "~", "-"))
		env["DD_INSTALLER_DEFAULT_PKG_VERSION_DATADOG_AGENT"] = strings.ReplaceAll(params.stagingPackages, "~", "-") + "-1"
		env["DD_INSTALLER_REGISTRY_URL_AGENT_PACKAGE"] = "install.datad0g.com"
	}
	for name, value := range params.pinnedStableEnvironment() {
		env[name] = value
	}
	if params.stablePackageVersion != nil {
		installerURL = params.stableInstallerURL()
	}
	// Download the installer exe and run it directly, retrying the download since e2e VMs
	// occasionally hit transient network errors right after boot.
	_, err := a.host.RemoteHost.Execute(fmt.Sprintf(`[System.Net.ServicePointManager]::SecurityProtocol = [System.Net.ServicePointManager]::SecurityProtocol -bor 3072;
	$tempFile = [System.IO.Path]::GetTempFileName() + ".exe";
	$wc = New-Object System.Net.WebClient;
	for ($i=0; $i -lt 3; $i++) {
		try {
			$wc.DownloadFile("%s", $tempFile);
			break
		} catch {
			if ($i -eq 2) { throw }
			Start-Sleep -Seconds 5
		}
	};
	& $tempFile`, installerURL), client.WithEnvVariables(env))
	return err
}

// Uninstall uninstalls the agent.
func (a *Agent) Uninstall() error {
	switch a.host.RemoteHost.OSFamily {
	case e2eos.LinuxFamily:
		return a.uninstallLinux()
	case e2eos.WindowsFamily:
		return a.uninstallWindows()
	default:
		return fmt.Errorf("unsupported OS family: %v", a.host.RemoteHost.OSFamily)
	}
}

// MustUninstall uninstalls the agent and panics if it fails.
func (a *Agent) MustUninstall() {
	err := a.Uninstall()
	require.NoError(a.t(), err)
}

func (a *Agent) uninstallLinux() error {
	_, err := a.host.RemoteHost.Execute("sudo apt-get remove -y --purge datadog-agent || sudo yum remove -y datadog-agent || sudo zypper remove -y datadog-agent")
	if err != nil {
		return err
	}
	_, err = a.host.RemoteHost.Execute("sudo rm -rf /etc/datadog-agent")
	return err
}

func (a *Agent) uninstallWindows() error {
	_, err := a.host.RemoteHost.Execute(`$productCode = (@(Get-ChildItem -Path "HKLM:SOFTWARE\Microsoft\Windows\CurrentVersion\Uninstall" -Recurse) | Where {$_.GetValue("DisplayName") -like "Datadog Agent" }).PSChildName;
start-process msiexec -Wait -ArgumentList ('/log', 'C:\uninst.log', '/q', '/x', "$productCode", 'REBOOT=ReallySuppress')`)
	if err != nil {
		return err
	}
	_, err = a.host.RemoteHost.Execute(`cmd /c rmdir /s /q "C:\ProgramData\Datadog"`)
	return err
}

func apiKey() string {
	apiKey, err := runner.GetProfile().SecretStore().Get(parameters.APIKey)
	if apiKey == "" || err != nil {
		apiKey = "deadbeefdeadbeefdeadbeefdeadbeef"
	}
	return apiKey
}
