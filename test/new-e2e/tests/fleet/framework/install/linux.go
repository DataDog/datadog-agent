// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package install installs the Agent on e2e hosts and removes it again.
package install

import (
	"fmt"
	"maps"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/cenkalti/backoff/v7"
	"github.com/stretchr/testify/require"

	e2eos "github.com/DataDog/datadog-agent/test/e2e-framework/components/os"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/components"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/utils/e2e/client"
	"github.com/DataDog/datadog-agent/test/new-e2e/tests/fleet/framework/packages"
)

// ScriptURL is the published Agent 7 install script.
const ScriptURL = "https://dd-agent.s3.amazonaws.com/scripts/install_script_agent7.sh"

var transientScriptErrorMarkers = []string{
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

// Script runs the Linux install script at scriptURL with env, retrying on transient network errors.
func Script(t *testing.T, host *components.RemoteHost, scriptURL string, env map[string]string) error {
	// https://major.io/p/systemd-in-fedora-22-failed-to-restart-service-access-denied/
	if host.OSFlavor == e2eos.CentOS && host.OSVersion == e2eos.CentOS7.Version {
		if _, err := host.Execute("sudo systemctl daemon-reexec"); err != nil {
			return fmt.Errorf("reexecuting systemd: %w", err)
		}
	}
	resetFailedUnits(t, host)
	// The env prefix only applies to the first command of a list, so the download and the run share one bash.
	command := fmt.Sprintf(`bash -c 'curl -fsSL --retry 5 -o /tmp/datadog-install-script.sh %s && bash /tmp/datadog-install-script.sh'`, scriptURL)
	_, err := backoff.Retry(t.Context(), func() (struct{}, error) {
		_, err := host.Execute(command, client.WithEnvVariables(env))
		if err == nil {
			return struct{}{}, nil
		}
		for _, marker := range transientScriptErrorMarkers {
			if strings.Contains(err.Error(), marker) {
				t.Logf("install script failed with transient error %q", marker)
				return struct{}{}, err
			}
		}
		return struct{}{}, backoff.Permanent(err)
	}, backoff.WithMaxTries(3), backoff.WithBackOff(backoff.NewConstantBackOff(30*time.Second)))
	return err
}

// Purge removes every Datadog package and the Agent configuration from a Linux host. Each step is
// best effort, but a host that cannot run commands fails the test.
func Purge(t *testing.T, host *components.RemoteHost) {
	resetFailedUnits(t, host)
	purgeStep := func(command string) {
		_, err := commandSucceeded(host.Execute(command))
		require.NoError(t, err)
	}
	// The datadog-installer symlink is not guaranteed to exist.
	for _, installer := range []string{
		"datadog-installer",
		"/opt/datadog-packages/datadog-installer/stable/bin/installer/installer",
		"/opt/datadog-packages/datadog-agent/stable/embedded/bin/installer",
	} {
		purgeStep("sudo " + installer + " purge")
	}
	for _, pkg := range []string{"datadog-installer", "datadog-agent", "datadog-fips-agent", "datadog-apm-inject", "datadog-apm-library-python"} {
		purgeStep("sudo apt-get remove -y --purge " + pkg + " || sudo yum remove -y " + pkg + " || sudo zypper remove -y " + pkg)
	}
	purgeStep("sudo rm -rf /etc/datadog-agent")
}

func uninstallLinux(t *testing.T, host *components.RemoteHost) error {
	Purge(t, host)
	var leftovers []string
	nativePackageInstalled, err := commandSucceeded(host.Execute(`dpkg-query -W -f='${Status}' datadog-agent 2>/dev/null | grep -q 'ok installed' || rpm -q datadog-agent >/dev/null 2>&1`))
	if err != nil {
		return err
	}
	if nativePackageInstalled {
		leftovers = append(leftovers, "the datadog-agent native package")
	}
	ociPackageInstalled, err := commandSucceeded(host.Execute("test -e /opt/datadog-packages/datadog-agent"))
	if err != nil {
		return err
	}
	if ociPackageInstalled {
		leftovers = append(leftovers, "/opt/datadog-packages/datadog-agent")
	}
	if len(leftovers) > 0 {
		return fmt.Errorf("the Agent is still installed after purge: %s", strings.Join(leftovers, ", "))
	}
	return nil
}

func agentLinux(t *testing.T, host *components.RemoteHost, p *params) error {
	env := p.env()
	if p.pipelinePackages() {
		maps.Copy(env, packages.PipelineEnv(p.pipelineID, host.Architecture))
		// The install script passes only the global registry to the package manager, whose postinst
		// installs the extensions requested at install time.
		env["DD_INSTALLER_REGISTRY_URL"] = packages.PipelineRegistry
	} else if p.stagingPackages != "" {
		env["DD_REPO_URL"] = "datad0g.com"
		env["DD_AGENT_MAJOR_VERSION"] = "7"
		env["DD_AGENT_MINOR_VERSION"] = strings.TrimPrefix(p.stagingPackages, "7.")
		env["DD_AGENT_DIST_CHANNEL"] = "beta"
	}
	maps.Copy(env, p.pinnedStableEnvironment())
	return Script(t, host, ScriptURL, env)
}

// resetFailedUnits relies on reset-failed expanding the glob against the loaded units, which systemd 219
// (CentOS7, AmazonLinux2) already does; its list-units has no JSON output to filter on.
func resetFailedUnits(t *testing.T, host *components.RemoteHost) {
	if output, err := host.Execute("sudo systemctl reset-failed 'datadog*'"); err != nil {
		t.Logf("resetting failed datadog units: %v\n%s", err, output)
	}
}

// Ansible installs the Agent with the datadog.dd collection's agent role, passing env to the role
// and fetching install-ssi.sh from ssiScriptURL.
func Ansible(host *components.RemoteHost, ssiScriptURL string, env map[string]string) error {
	ansiblePrefix, err := ansiblePathPrefix(host.OSFlavor)
	if err != nil {
		return err
	}
	collectionVersion := os.Getenv("E2E_DATADOG_DD_COLLECTION_VERSION")
	if collectionVersion == "" {
		collectionVersion = "6.5.0"
	}
	if _, err := host.Execute(fmt.Sprintf("for i in 1 2 3; do %sansible-galaxy collection install -vvv datadog.dd:%s && exit 0 || sleep 1; done; exit 1", ansiblePrefix, collectionVersion)); err != nil {
		return fmt.Errorf("installing the datadog.dd collection: %w", err)
	}

	const playbookPath = "/tmp/datadog-agent-playbook.yml"
	if _, err := host.Execute(fmt.Sprintf("echo '%s' | sudo tee %s", ansiblePlaybook(env, host.Architecture), playbookPath)); err != nil {
		return err
	}
	// Extra vars beat set_fact, so the role fetches the pipeline's install-ssi.sh instead of the published one.
	if _, err := host.Execute(fmt.Sprintf("%sansible-playbook -vvv %s -e 'datadog_installer_install_ssi_script_url=%s'", ansiblePrefix, playbookPath, ssiScriptURL)); err != nil {
		return err
	}
	_, err = host.Execute("touch /tmp/datadog-installer-stdout.log /tmp/datadog-installer-stderr.log")
	return err
}

// ansiblePathPrefix returns the directory holding the ansible console scripts pre-baked into the
// flavor's e2e AMI. AmazonLinux2 and CentOS7 only ship Python 2, which Ansible no longer supports.
func ansiblePathPrefix(flavor e2eos.Flavor) (string, error) {
	switch flavor {
	case e2eos.Ubuntu, e2eos.Debian:
		return "", nil
	case e2eos.RedHat, e2eos.Suse:
		return "/usr/local/bin/", nil
	default:
		return "", fmt.Errorf("no ansible pre-baked into the %s e2e AMI", flavor)
	}
}

func ansiblePlaybook(env map[string]string, arch e2eos.Architecture) string {
	playbookPrefix := `
- hosts: localhost
  tasks:
    - name: Import the Datadog Agent role from the Datadog collection
      become: true
      retries: 3
      import_role:
        name: datadog.dd.agent
`
	var vars strings.Builder
	vars.WriteString(`
  vars:
    datadog_api_key: "abcdef"
    datadog_site: "datadoghq.com"
    datadog_ssi_script_dir: "/tmp/datadog-installer"
`)
	repoEnv := map[string]string{
		"TESTING_APT_KEY":          "/usr/share/keyrings/datadog-archive-keyring.gpg",
		"TESTING_APT_URL":          "apt.datadoghq.com",
		"TESTING_APT_REPO_VERSION": "",
		"TESTING_YUM_URL":          "yum.datadoghq.com",
		"TESTING_YUM_VERSION_PATH": "",
	}
	var environment []string
	for key, value := range env {
		switch key {
		case "DD_REMOTE_UPDATES":
			fmt.Fprintf(&vars, "    datadog_remote_updates: %s\n", value)
		case "DD_APM_INSTRUMENTATION_ENABLED":
			fmt.Fprintf(&vars, "    datadog_apm_instrumentation_enabled: \"%s\"\n", value)
		case "DD_APM_INSTRUMENTATION_LIBRARIES":
			fmt.Fprintf(&vars, "    datadog_apm_instrumentation_libraries: [%s]\n", value)
		case "DD_INSTALLER":
			fmt.Fprintf(&vars, "    datadog_installer_enabled: %s\n", value)
		case "DD_INSTALLER_REGISTRY_AUTH_INSTALLER_PACKAGE":
			fmt.Fprintf(&vars, "    datadog_installer_auth: %s\n", value)
			environment = append(environment, fmt.Sprintf("%s: %s", key, value))
		case "DD_INSTALLER_REGISTRY_URL_INSTALLER_PACKAGE":
			fmt.Fprintf(&vars, "    datadog_installer_registry: %s\n", value)
			environment = append(environment, fmt.Sprintf("%s: %s", key, value))
		case "TESTING_APT_REPO_VERSION", "TESTING_APT_URL", "TESTING_APT_KEY", "TESTING_YUM_URL", "TESTING_YUM_VERSION_PATH":
			repoEnv[key] = value
			environment = append(environment, fmt.Sprintf("%s: %s", key, value))
		case "DD_INSTALLER_DEFAULT_PKG_VERSION_DATADOG_INSTALLER":
			fmt.Fprintf(&vars, "    datadog_installer_version: %s\n", value)
			environment = append(environment, fmt.Sprintf("%s: \"%s\"", key, value))
		case "DD_INSTALLER_DEFAULT_PKG_VERSION_DATADOG_APM_INJECT":
			fmt.Fprintf(&vars, "    datadog_apm_inject_version: %s\n", value)
			environment = append(environment, fmt.Sprintf("%s: \"%s\"", key, value))
		case "TESTING_KEYS_URL":
			// The key name must be kept in sync with "datadog_apt_key_current_name" in the role.
			fmt.Fprintf(&vars, "    datadog_apt_default_keys:\n      - key: \"DATADOG_APT_KEY_CURRENT\"\n        value: https://%s/DATADOG_APT_KEY_CURRENT.public\n", value)
			fmt.Fprintf(&vars, "    datadog_yum_gpgkey_current: https://%s/DATADOG_RPM_KEY_CURRENT.public\n", value)
			fmt.Fprintf(&vars, "    datadog_zypper_gpgkey_current: https://%s/DATADOG_RPM_KEY_CURRENT.public\n", value)
		default:
			environment = append(environment, fmt.Sprintf("%s: \"%s\"", key, value))
		}
	}
	if repoEnv["TESTING_APT_REPO_VERSION"] != "" {
		fmt.Fprintf(&vars, "    datadog_apt_repo: \"deb [signed-by=%s] https://%s/ %s\"\n", repoEnv["TESTING_APT_KEY"], repoEnv["TESTING_APT_URL"], repoEnv["TESTING_APT_REPO_VERSION"])
	}
	if repoEnv["TESTING_YUM_VERSION_PATH"] != "" {
		yumArch := "x86_64"
		if arch == e2eos.ARM64Arch {
			yumArch = "aarch64"
		}
		fmt.Fprintf(&vars, "    datadog_yum_repo: \"https://%s/%s/%s/\"\n", repoEnv["TESTING_YUM_URL"], repoEnv["TESTING_YUM_VERSION_PATH"], yumArch)
	}
	if len(environment) > 0 {
		playbookPrefix += "      environment:\n        " + strings.Join(environment, "\n        ") + "\n"
	}
	return playbookPrefix + vars.String()
}
