// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package install

import (
	"errors"
	"fmt"
	"os"
	"strings"

	agentmacos "github.com/DataDog/datadog-agent/cmd/agent/macos"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/fakeintake"
	e2eos "github.com/DataDog/datadog-agent/test/e2e-framework/components/os"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/environments"
	"github.com/DataDog/datadog-agent/test/new-e2e/tests/fleet/framework/packages"
)

const (
	macOSInstallScriptURL = "https://install.datadoghq.com/scripts/install_mac_os.sh"
	// deploy_dmg_testing-a7_<arch> publishes the pipeline .dmg builds to this bucket.
	macOSTestingBucket = "https://dd-agent-macostesting.s3.amazonaws.com"
	// macOSLocalDMGEnvVar names a local x86_64 .dmg to install with this repository's install
	// script instead of a pipeline build: the macOS pool only has mac1.metal hosts.
	macOSLocalDMGEnvVar = "E2E_MACOS_LOCAL_DMG"

	macOSAgentConfigFile   = "/opt/datadog-agent/etc/datadog.yaml"
	macOSInstallerRCDB     = "/opt/datadog-agent/run/remote-config-installer.db"
	macOSInstallerJobLabel = "system/com.datadoghq.installer"
	macOSAgentJobLabel     = "system/com.datadoghq.agent"
)

// agentMacOS installs the .dmg with the customer install script, which leaves everything a Fleet
// configuration experiment needs on disk, then applies the configuration the options ask for.
func agentMacOS(env *environments.Host, p *params) error {
	if localDMG := os.Getenv(macOSLocalDMGEnvVar); localDMG != "" {
		if err := agentMacOSLocalDMG(env, localDMG); err != nil {
			return err
		}
		return configureMacOS(env, p)
	}
	if p.pipelineID == "" {
		return fmt.Errorf("installing the Agent on macOS needs a build to install: set E2E_PIPELINE_ID or %s", macOSLocalDMGEnvVar)
	}
	repoURL := fmt.Sprintf("%s/ci/datadog-agent/pipeline-%s-%s", macOSTestingBucket, p.pipelineID, macOSPipelineArch(env.RemoteHost.Architecture))
	// The variables prefix the bash command alone: a shell prefix cannot apply to the for loop.
	installScript := fmt.Sprintf(
		`for i in 1 2 3 4 5; do curl -fsSL %s -o /tmp/e2e-install-mac-os.sh && break || sleep $i; done && `+
			`DD_API_KEY=%s DD_SITE=%s DD_REPO_URL=%s bash /tmp/e2e-install-mac-os.sh`,
		macOSInstallScriptURL, packages.APIKey(), packages.Site, repoURL)
	if _, err := env.RemoteHost.Execute(installScript); err != nil {
		return fmt.Errorf("failed to run the pipeline install script: %w", err)
	}
	return configureMacOS(env, p)
}

// macOSPipelineArch maps the host architecture onto the testing bucket prefix, which says x64 for x86_64.
func macOSPipelineArch(arch e2eos.Architecture) string {
	if arch == e2eos.AMD64Arch {
		return "x64"
	}
	return string(arch)
}

func agentMacOSLocalDMG(env *environments.Host, localDMG string) error {
	if _, err := os.Stat(localDMG); err != nil {
		return fmt.Errorf("%s does not name a readable .dmg: %w", macOSLocalDMGEnvVar, err)
	}
	const (
		remoteDMG    = "/tmp/e2e-local-agent.dmg"
		remoteScript = "/tmp/e2e-install-mac-os.sh"
	)
	env.RemoteHost.CopyFile(localDMG, remoteDMG)
	// The script is embedded in the test binary: source tree paths are relative under bazel test and -trimpath.
	env.RemoteHost.CopyFileFromFS(agentmacos.Scripts, agentmacos.InstallScriptPath, remoteScript)
	if _, err := env.RemoteHost.Execute(fmt.Sprintf(
		`DD_API_KEY=%s DD_SITE=%s DD_DMG_PATH=%s bash %s`,
		packages.APIKey(), packages.Site, remoteDMG, remoteScript,
	)); err != nil {
		return fmt.Errorf("failed to install the local .dmg %s: %w", localDMG, err)
	}
	return nil
}

// configureMacOS appends the option-driven settings to datadog.yaml and restarts the installer
// daemon and the Agent: the macOS install script has no option for them.
func configureMacOS(env *environments.Host, p *params) error {
	var extraConfig strings.Builder
	if p.remoteUpdates {
		// Without it the installer daemon exits as soon as launchd starts it.
		extraConfig.WriteString("remote_updates: true\n")
	}
	if p.remoteConfig {
		if env.FakeIntake == nil {
			return errors.New("install.WithRemoteConfig needs a fakeintake in the environment")
		}
		rootJSON, err := fakeintake.RCRootJSON()
		if err != nil {
			return fmt.Errorf("failed to build the fakeintake Remote Config root JSON: %w", err)
		}
		fmt.Fprintf(&extraConfig, `remote_configuration.enabled: true
remote_configuration.rc_dd_url: %s
remote_configuration.no_tls: true
remote_configuration.refresh_interval: 5s
remote_configuration.config_root: '%s'
remote_configuration.director_root: '%s'
`, env.FakeIntake.URL, rootJSON, rootJSON)
	}
	if extraConfig.Len() == 0 {
		return nil
	}

	host := env.RemoteHost
	// A reinstall must replace the keys a previous call appended: YAML rejects duplicate keys.
	if _, err := host.Execute(
		`sudo sed -i '' -E '/^remote_updates:/d;/^remote_configuration\./d' ` + macOSAgentConfigFile,
	); err != nil {
		return fmt.Errorf("failed to strip a previous extra Agent configuration from %s: %w", macOSAgentConfigFile, err)
	}
	// Appending under sudo keeps datadog.yaml's ownership and mode, and the staged file keeps the
	// quoted TUF root JSON out of the shell.
	const stagedConfig = "/tmp/e2e-extra-agent-config.yaml"
	if _, err := host.WriteFile(stagedConfig, []byte(extraConfig.String())); err != nil {
		return fmt.Errorf("failed to stage the extra Agent configuration: %w", err)
	}
	if _, err := host.Execute(
		fmt.Sprintf(`sudo sh -c 'cat %s >> %s'`, stagedConfig, macOSAgentConfigFile),
	); err != nil {
		return fmt.Errorf("failed to append the extra Agent configuration to %s: %w", macOSAgentConfigFile, err)
	}
	// The daemon would otherwise resume from the Remote Config state of the previous backend.
	if _, err := host.Execute(fmt.Sprintf(
		`sudo rm -f %s && sudo launchctl kickstart -k %s`, macOSInstallerRCDB, macOSInstallerJobLabel,
	)); err != nil {
		return fmt.Errorf("failed to restart the installer daemon: %w", err)
	}
	if _, err := host.Execute(`sudo launchctl kickstart -k ` + macOSAgentJobLabel); err != nil {
		return fmt.Errorf("failed to restart the Agent: %w", err)
	}
	return nil
}
