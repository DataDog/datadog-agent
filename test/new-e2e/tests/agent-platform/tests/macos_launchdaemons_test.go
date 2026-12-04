// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package agentplatform

import (
	"encoding/json"
	"fmt"
	stdos "os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/fleet/installer/units"
	"github.com/DataDog/datadog-agent/pkg/fleet/installer/units/darwinunits"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/components"
	"github.com/DataDog/datadog-agent/test/new-e2e/tests/agent-platform/common"
	"github.com/DataDog/datadog-agent/test/new-e2e/tests/agent-platform/install"
	"github.com/DataDog/datadog-agent/test/new-e2e/tests/agent-platform/install/installparams"
)

const (
	// macosInstallerBinary is the installer the .dmg postinstall script runs to do the install.
	macosInstallerBinary = "/opt/datadog-agent/embedded/bin/installer"
	// macosProcmgrCLI talks to dd-procmgrd over its root:daemon 0660 socket. Mutations need root: _dd-agent is in
	// group daemon, so it can connect but is not root.
	macosProcmgrCLI         = "/opt/datadog-agent/embedded/bin/dd-procmgr"
	macosPostinstallLogPath = "/opt/datadog-agent/logs/postinstall.log"
	macosPreinstallLogPath  = "/opt/datadog-agent/logs/preinstall.log"
	macosProcmgrLogPath     = "/opt/datadog-agent/logs/launchd_procmgr.log"

	macosInstallDir        = "/opt/datadog-agent"
	macosProcessesDir      = macosInstallDir + "/processes.d"
	macosSysprobeProcess   = "datadog-agent-sysprobe"
	macosSysprobeEntryPath = macosProcessesDir + "/" + macosSysprobeProcess + ".yaml"

	// Lines omnibus/package-scripts/agent-dmg/preinst writes to its log.
	macosPreinstPreRemoveRan    = "# Running the installed version's pre-remove"
	macosPreinstPreRemoveFailed = "WARNING: The installed version's pre-remove"

	// Lines omnibus/package-scripts/agent-dmg/postinst writes to its log.
	macosPostinstInstallerSucceeded = "# The installer postinst succeeded"
	macosPostinstInstallerFailed    = "ERROR: The installer postinst failed"
	macosPostinstInstallerMissing   = "ERROR: " + macosInstallerBinary + " is missing"
)

// macosInstallerLaunchDaemon is the root installer daemon's job. The installer loads it after the
// Agent's own jobs.
const macosInstallerLaunchDaemon = "com.datadoghq.installer"

// macosInstallerOwnDirs are the directories only root may write to: the packages root, which holds
// the package entry the installer daemon reports the Agent from.
var macosInstallerOwnDirs = []string{
	"/opt/datadog-packages",
}

// macosStableLaunchDaemons are the Agent's stable LaunchDaemons, in load order.
var macosStableLaunchDaemons = []string{
	"com.datadoghq.procmgr",
	"com.datadoghq.agent",
	"com.datadoghq.sysprobe",
	"com.datadoghq.data-plane",
}

// macosUnexpectedLaunchDaemons are jobs no package install may leave behind: the experiment jobs
// only exist while a configuration experiment runs, and the process manager has no experiment
// variant at all.
var macosUnexpectedLaunchDaemons = []string{
	"com.datadoghq.installer-exp",
	"com.datadoghq.agent-exp",
	"com.datadoghq.sysprobe-exp",
	"com.datadoghq.data-plane-exp",
	"com.datadoghq.procmgr-exp",
}

func macosEmbeddedLaunchDaemon(t *testing.T, label string) []byte {
	for _, u := range units.Fields(darwinunits.Launchd) {
		if u.ServiceName(false) == label {
			content, err := u.Content(units.PackageTypeDMG, false)
			require.NoError(t, err)
			return content
		}
	}
	require.FailNow(t, "the installer embeds no LaunchDaemon "+label)
	return nil
}

func macosLaunchDaemonPath(label string) string {
	return "/Library/LaunchDaemons/" + label + ".plist"
}

// waitForHealthyMacosAgent polls until `datadog-agent status` succeeds. Safe in t.Cleanup: CollectT
// recovers failures internally.
func waitForHealthyMacosAgent(t *testing.T, client *common.MacOSTestClient, timeout time.Duration) {
	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		client.MustExecuteOn(c, macosAgentStatusCmd)
	}, timeout, 1*time.Second)
}

// macosReadRemoteFile returns the content of a root-readable file on the host.
func macosReadRemoteFile(t require.TestingT, client *common.MacOSTestClient, path string) string {
	out, err := client.Execute("sudo cat " + path)
	require.NoError(t, err, "could not read %s", path)
	return out
}

// macosLogLaunchDaemonDiagnostics logs what is needed to understand a LaunchDaemon failure: the
// tail of the postinstall and procmgr logs, the job definitions on disk and launchd's view of each job.
func macosLogLaunchDaemonDiagnostics(t *testing.T, client *common.MacOSTestClient) {
	out, _ := client.Execute("sudo tail -n 100 " + macosPostinstallLogPath + " 2>&1")
	t.Logf("tail of %s:\n%s", macosPostinstallLogPath, out)
	out, _ = client.Execute("sudo tail -n 100 " + macosProcmgrLogPath + " 2>&1")
	t.Logf("tail of %s:\n%s", macosProcmgrLogPath, out)
	out, _ = client.Execute("ls -le /Library/LaunchDaemons/ " + macosInstallerBinary + "* 2>&1")
	t.Logf("job definitions and installer:\n%s", out)
	for _, label := range append(append(append([]string{}, macosStableLaunchDaemons...), macosInstallerLaunchDaemon), macosUnexpectedLaunchDaemons...) {
		out, _ = client.Execute("sudo launchctl print system/" + label + " 2>&1 | head -n 40")
		t.Logf("launchctl print system/%s:\n%s", label, out)
	}
	out, _ = client.Execute("sudo " + macosProcmgrCLI + " status --json 2>&1")
	t.Logf("dd-procmgr status:\n%s", out)
	out, _ = client.Execute("sudo " + macosProcmgrCLI + " list 2>&1")
	t.Logf("dd-procmgr list:\n%s", out)
	out, _ = client.Execute("sudo /bin/ls -led " + macosInstallDir + " " + macosProcessesDir + " 2>&1")
	t.Logf("install root and processes.d:\n%s", out)
	out, _ = client.Execute("sudo /bin/ls -le " + macosProcessesDir + " 2>&1")
	t.Logf("processes.d entries:\n%s", out)
}

// macosLogDiagnosticsOnFailure registers a cleanup that logs LaunchDaemon diagnostics if the test
// failed. Register it after any cleanup that restores the host, so it runs first and captures the
// failing state.
func macosLogDiagnosticsOnFailure(t *testing.T, client *common.MacOSTestClient) {
	t.Cleanup(func() {
		if t.Failed() {
			macosLogLaunchDaemonDiagnostics(t, client)
		}
	})
}

// assertMacosInstallerPostinstSucceeded checks the postinstall log shows the installer did the
// install.
func assertMacosInstallerPostinstSucceeded(t *testing.T, client *common.MacOSTestClient) {
	postinstallLog := macosReadRemoteFile(t, client, macosPostinstallLogPath)
	assert.Contains(t, postinstallLog, macosPostinstInstallerSucceeded)
	assert.NotContains(t, postinstallLog, "ERROR:", "the postinstall script reported a failure")
}

// assertMacosStableLaunchDaemons checks each stable LaunchDaemon is installed from the definition
// the installer embeds, owned by root:wheel with mode 644, and loaded. It also checks that
// dd-procmgrd answers on its socket and lists the inert system-probe entry without running it.
func assertMacosStableLaunchDaemons(t *testing.T, client *common.MacOSTestClient) {
	for _, label := range macosStableLaunchDaemons {
		plist := macosLaunchDaemonPath(label)
		expected := macosEmbeddedLaunchDaemon(t, label)
		installed := macosReadRemoteFile(t, client, plist)
		assert.Equal(t, string(expected), installed, "%s differs from the definition the installer embeds", plist)

		attributes, err := client.Execute("sudo stat -f '%Su:%Sg %Lp' " + plist)
		require.NoError(t, err)
		assert.Equal(t, "root:wheel 644", strings.TrimSpace(attributes), "%s has the wrong owner or mode", plist)
	}

	// The jobs are bootstrapped by the time the postinstall script returns, but give launchd time
	// to settle rather than racing it.
	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		for _, label := range macosStableLaunchDaemons {
			_, err := client.Execute("sudo launchctl print system/" + label)
			assert.NoError(c, err, "%s is not loaded", label)
		}
	}, 60*time.Second, 2*time.Second)

	assertMacosProcmgrAnswers(t, client, 1)
	assertMacosProcmgrCatalogFiles(t, client)
}

// assertMacosProcmgrAnswers checks dd-procmgrd lists the shipped entries, all skipped and none
// running. auto_start_false must be the only skip reason: a missing binary would add path_missing.
// It returns false when a non-fatal check failed; fatal checks stop the caller.
func assertMacosProcmgrAnswers(t *testing.T, client *common.MacOSTestClient, expected int) bool {
	ready := assert.EventuallyWithT(t, func(c *assert.CollectT) {
		out, err := client.Execute(macosBoundedProcmgrCommand(macosProcmgrRPCTimeout, "status --json"))
		if !assert.NoError(c, err, "dd-procmgr status failed:\n%s", out) {
			return
		}
		var status struct {
			Ready                  bool `json:"ready"`
			TotalProcesses         int  `json:"total_processes"`
			RunningProcesses       int  `json:"running_processes"`
			SkippedProcesses       int  `json:"skipped_processes"`
			InvalidConfigProcesses int  `json:"invalid_config_processes"`
		}
		if !assert.NoError(c, json.Unmarshal([]byte(strings.TrimSpace(out)), &status), "dd-procmgr status output:\n%s", out) {
			return
		}
		assert.True(c, status.Ready, "dd-procmgrd is not ready:\n%s", out)
		assert.Equal(c, expected, status.TotalProcesses, "dd-procmgrd should list the shipped catalog:\n%s", out)
		assert.Equal(c, 0, status.RunningProcesses, "dd-procmgrd should be running nothing yet:\n%s", out)
		assert.Equal(c, expected, status.SkippedProcesses, "every shipped entry should be skipped:\n%s", out)
		assert.Equal(c, 0, status.InvalidConfigProcesses, "a shipped entry did not parse:\n%s", out)
	}, 60*time.Second, 2*time.Second)

	if expected != 1 {
		return ready
	}

	out, err := client.Execute(macosBoundedProcmgrCommand(macosProcmgrRPCTimeout, "list --json"))
	require.NoError(t, err, "dd-procmgr list failed:\n%s", out)
	var list []struct {
		Name        string   `json:"name"`
		State       string   `json:"state"`
		SkipReasons []string `json:"skip_reasons"`
	}
	require.NoError(t, json.Unmarshal([]byte(strings.TrimSpace(out)), &list), "dd-procmgr list output:\n%s", out)
	require.Len(t, list, 1, "dd-procmgr list output:\n%s", out)
	ok := assert.Equal(t, macosSysprobeProcess, list[0].Name) && ready
	ok = assert.Equal(t, "Skipped", list[0].State) && ok
	ok = assert.Equal(t, []string{"auto_start_false"}, list[0].SkipReasons) && ok

	out, err = client.Execute(macosBoundedProcmgrCommand(macosProcmgrRPCTimeout, "describe "+macosSysprobeProcess+" --json"))
	require.NoError(t, err, "dd-procmgr describe failed:\n%s", out)
	var detail struct {
		Command string   `json:"command"`
		Args    []string `json:"args"`
	}
	require.NoError(t, json.Unmarshal([]byte(strings.TrimSpace(out)), &detail), "dd-procmgr describe output:\n%s", out)
	ok = assert.Equal(t, macosInstallDir+"/embedded/bin/system-probe", detail.Command) && ok
	ok = assert.Equal(t, []string{"run", "-c", macosInstallDir + "/etc"}, detail.Args) && ok
	return ok
}

// assertMacosProcmgrCatalogFiles checks the owner and mode of the install root, processes.d,
// and the entry.
func assertMacosProcmgrCatalogFiles(t *testing.T, client *common.MacOSTestClient) {
	for path, expected := range map[string]string{
		macosInstallDir:        "root 755",
		macosProcessesDir:      "root 755",
		macosSysprobeEntryPath: "root 644",
	} {
		attributes, err := client.Execute("sudo /usr/bin/stat -f '%Su %Lp' " + path)
		require.NoError(t, err)
		assert.Equal(t, expected, strings.TrimSpace(attributes), "%s has the wrong owner or mode", path)
	}
}

// assertMacosInstallerLaunchDaemon checks the installer loaded its own daemon's job, root:wheel 644,
// and that the directories the daemon keeps its state in are root-owned and writable by root only,
// since the daemon runs as root and trusts what they hold.
func assertMacosInstallerLaunchDaemon(t *testing.T, client *common.MacOSTestClient) {
	plist := macosLaunchDaemonPath(macosInstallerLaunchDaemon)
	attributes, err := client.Execute("sudo stat -f '%Su:%Sg %Lp' " + plist)
	require.NoError(t, err, "the installer daemon has no job definition")
	assert.Equal(t, "root:wheel 644", strings.TrimSpace(attributes), "%s has the wrong owner or mode", plist)

	for _, dir := range macosInstallerOwnDirs {
		attributes, err := client.Execute("sudo stat -f '%HT %Su:%Sg %Lp' " + dir)
		require.NoError(t, err, "%s is missing", dir)
		assert.Equal(t, "Directory root:wheel 755", strings.TrimSpace(attributes), "%s must be a root-owned directory only root can write to", dir)
	}

	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		_, err := client.Execute("sudo launchctl print system/" + macosInstallerLaunchDaemon)
		assert.NoError(c, err, "%s is not loaded", macosInstallerLaunchDaemon)
	}, 60*time.Second, 2*time.Second)
}

// assertNoMacosUnexpectedLaunchDaemons checks no experiment job is loaded or has a job definition.
func assertNoMacosUnexpectedLaunchDaemons(t *testing.T, client *common.MacOSTestClient) {
	for _, label := range macosUnexpectedLaunchDaemons {
		_, err := client.Execute("sudo launchctl print system/" + label)
		assert.Error(t, err, "%s is loaded", label)
		_, err = client.Execute("sudo test -e " + macosLaunchDaemonPath(label))
		assert.Error(t, err, "%s has a job definition", label)
	}
}

const macosPostinstallWorkDir = "/tmp/e2e-dmg-postinstall"

// macosExtractPipelinePostinstall downloads this pipeline's .dmg and extracts the postinstall
// script of the .pkg it ships. See macosExtractPostinstall.
func macosExtractPipelinePostinstall(t *testing.T, client *common.MacOSTestClient, dmgURL string) string {
	return macosExtractPostinstall(t, client, fmt.Sprintf(
		"for i in 1 2 3 4 5; do curl -fsSL %s -o %s/agent.dmg && break || sleep $((2**i)); done", dmgURL, macosPostinstallWorkDir))
}

// macosExtractLocalPostinstall copies the local .dmg to the host and extracts the postinstall
// script of the .pkg it ships. See macosExtractPostinstall.
func macosExtractLocalPostinstall(t *testing.T, host *components.RemoteHost, client *common.MacOSTestClient, localDMG string) string {
	const remoteDMG = "/tmp/e2e-postinstall-local-agent.dmg"
	t.Cleanup(func() {
		if _, err := client.Execute("rm -f " + remoteDMG); err != nil {
			t.Logf("cleanup: failed to remove %s: %v", remoteDMG, err)
		}
	})
	host.CopyFile(localDMG, remoteDMG)
	return macosExtractPostinstall(t, client, fmt.Sprintf("cp %s %s/agent.dmg", remoteDMG, macosPostinstallWorkDir))
}

// macosExtractPostinstall runs fetchDMG to put a .dmg at <work dir>/agent.dmg, then extracts the
// postinstall script of the .pkg it ships, so the script can be re-run on its own. Returns the
// script's path on the host. A reinstall cannot be used to exercise the fallback: the .pkg
// payload, which replaces the installer binary, is laid down before the postinstall script runs.
func macosExtractPostinstall(t *testing.T, client *common.MacOSTestClient, fetchDMG string) string {
	const (
		workDir    = macosPostinstallWorkDir
		mountPoint = "/Volumes/e2e_datadog_agent"
	)
	t.Cleanup(func() {
		if _, err := client.Execute(fmt.Sprintf("sudo hdiutil detach %s -force >/dev/null 2>&1; sudo rm -rf %s", mountPoint, workDir)); err != nil {
			t.Logf("cleanup: failed to remove %s: %v", workDir, err)
		}
	})
	client.MustExecuteOn(t, fmt.Sprintf(`set -e
sudo rm -rf %[1]s
mkdir -p %[1]s/scripts
%[3]s
test -s %[1]s/agent.dmg
sudo hdiutil detach %[2]s >/dev/null 2>&1 || true
sudo hdiutil attach %[1]s/agent.dmg -mountpoint %[2]s -nobrowse >/dev/null
pkg=$(find %[2]s -name '*.pkg' | head -n 1)
pkgutil --expand "$pkg" %[1]s/expanded
sudo hdiutil detach %[2]s >/dev/null 2>&1 || sudo hdiutil detach %[2]s -force >/dev/null
postinstall=$(find %[1]s/expanded -path '*/Scripts/postinstall' -type f | head -n 1)
if [ -n "$postinstall" ]; then
    cp "$postinstall" %[1]s/scripts/postinstall
else
    scripts=$(find %[1]s/expanded -name Scripts -type f | head -n 1)
    if [ -n "$scripts" ]; then
        # Keep decompression separate so cpio cannot mask a gzip failure.
        gzip -dc "$scripts" > %[1]s/scripts.cpio
        (cd %[1]s/scripts && cpio -i --quiet < %[1]s/scripts.cpio)
    fi
fi
if [ ! -f %[1]s/scripts/postinstall ]; then
    echo "Could not find postinstall: expected Scripts/postinstall or a Scripts archive containing postinstall. Expanded package contents:" >&2
    find %[1]s/expanded -ls >&2
    exit 1
fi
`, workDir, mountPoint, fetchDMG))
	return workDir + "/scripts/postinstall"
}

// TestZYPostinstFailsWhenTheInstallerFails pins omnibus/package-scripts/agent-dmg/postinst's
// handling of a broken installer: when the installer is missing or `installer postinst
// datadog-agent dmg` fails, the script logs why and exits non-zero, so Installer.app, MDM or
// `installer -pkg` report a failed install. It does not touch the LaunchDaemons itself, so the
// Agent left running before keeps running.
//
// The postinstall script of the build under test (the pipeline's .dmg, or the local .dmg named
// by E2E_MACOS_LOCAL_DMG) is re-run on its own after the installer is removed or replaced with one
// that always fails: a reinstall cannot be used, since the .pkg payload, which replaces the
// installer binary, is laid down before the postinstall script runs.
//
// The ZY prefix runs this after the read-only tests and before TestZZUninstallAgent. Each case
// restores the real installer and leaves the Agent healthy.
func (m *macosInstallSuite) TestZYPostinstFailsWhenTheInstallerFails() {
	macosTestClient := common.NewMacOSTestClient(m.Env().RemoteHost)
	var postinstall string
	if localDMG := stdos.Getenv(macosLocalDMGEnvVar); localDMG != "" {
		postinstall = macosExtractLocalPostinstall(m.T(), m.Env().RemoteHost, macosTestClient, localDMG)
	} else {
		params := installparams.NewParams(installparams.WithArch(macosPipelineArch(m.Env().RemoteHost)))
		if params.PipelineID == "" {
			m.T().Skip("neither E2E_PIPELINE_ID nor " + macosLocalDMGEnvVar + " is set: there is no .dmg to extract the postinstall script from")
		}
		postinstall = macosExtractPipelinePostinstall(m.T(), macosTestClient, install.MacOSPipelineRepoURL(params.PipelineID, params.Arch)+"/datadog-agent-7-latest.dmg")
	}

	const savedInstaller = macosInstallerBinary + ".e2e-orig"
	for _, tc := range []struct {
		name string
		// breakInstaller runs after the real installer has been moved to savedInstaller.
		breakInstaller string
		expectedLog    string
	}{
		{
			name: "installer fails",
			breakInstaller: fmt.Sprintf(`printf '#!/bin/sh\necho "installer made to fail by the e2e test" >&2\nexit 1\n' | sudo tee %[1]s >/dev/null
sudo chown root:wheel %[1]s
sudo chmod 755 %[1]s`, macosInstallerBinary),
			expectedLog: macosPostinstInstallerFailed,
		},
		{
			name:           "installer missing",
			breakInstaller: "true",
			expectedLog:    macosPostinstInstallerMissing,
		},
	} {
		m.Run(tc.name, func() {
			t := m.T()
			// Registered before anything is changed, so the host is restored whatever fails below.
			t.Cleanup(func() {
				if _, err := macosTestClient.Execute(fmt.Sprintf("if sudo test -e %[1]s; then sudo mv -f %[1]s %[2]s; fi", savedInstaller, macosInstallerBinary)); err != nil {
					t.Logf("cleanup: failed to restore %s: %v", macosInstallerBinary, err)
				}
				waitForHealthyMacosAgent(t, macosTestClient, 60*time.Second)
			})
			macosLogDiagnosticsOnFailure(t, macosTestClient)

			agentPIDBefore := macosLaunchdPID(t, macosTestClient, "system/com.datadoghq.agent")

			macosTestClient.MustExecuteOn(t, fmt.Sprintf("sudo mv %s %s", macosInstallerBinary, savedInstaller))
			macosTestClient.MustExecuteOn(t, tc.breakInstaller)

			_, err := macosTestClient.Execute("sudo /bin/sh " + postinstall)
			assert.Error(t, err, "the postinstall script must fail the install when the installer cannot do it")

			postinstallLog := macosReadRemoteFile(t, macosTestClient, macosPostinstallLogPath)
			assert.Contains(t, postinstallLog, tc.expectedLog)
			assert.NotContains(t, postinstallLog, macosPostinstInstallerSucceeded)

			assertMacosStableLaunchDaemons(t, macosTestClient)
			assert.Equal(t, agentPIDBefore, macosLaunchdPID(t, macosTestClient, "system/com.datadoghq.agent"),
				"the postinstall script must leave the running Agent alone")
			assertNoMacosUnexpectedLaunchDaemons(t, macosTestClient)
		})
	}
}

// TestZYReinstallSameVersion reinstalls the same package over itself through the install script and
// checks the installer reinstalls the LaunchDaemons idempotently:
//   - the preinstall script hands the teardown to the installed installer's pre-remove, which
//     succeeds;
//   - the installer postinst succeeds;
//   - each job definition is byte-for-byte what it was before, and still the embedded definition,
//     root:wheel 644;
//   - all stable jobs are loaded and the Agent is healthy;
//   - the Agent's pid changes: the preinstall script unloads every job before the payload is laid
//     down, so a running Agent with the old pid would mean the reinstall left the previous process
//     behind instead of starting the reinstalled binaries;
//   - the configuration in etc/ is kept.
//
// Runs after TestZYPostinstFailsWhenTheInstallerFails (alphabetical order), so it also proves a
// regular install recovers a host whose last install failed.
func (m *macosInstallSuite) TestZYReinstallSameVersion() {
	t := m.T()
	macosTestClient := common.NewMacOSTestClient(m.Env().RemoteHost)
	confFilePath := macosConfDefaultConfPath + "/datadog.yaml"
	const marker = "# added by e2e TestZYReinstallSameVersion"

	t.Cleanup(func() {
		if _, err := macosTestClient.Execute(fmt.Sprintf(`sudo sed -i '' "/%s/d" %s`, marker, confFilePath)); err != nil {
			t.Logf("cleanup: failed to remove %q from %s: %v", marker, confFilePath, err)
		}
	})
	macosLogDiagnosticsOnFailure(t, macosTestClient)

	versionBefore := macosTestClient.MustExecuteOn(t, macosAgentBinary+" version")
	definitionsBefore := map[string]string{}
	for _, label := range macosStableLaunchDaemons {
		definitionsBefore[label] = macosReadRemoteFile(t, macosTestClient, macosLaunchDaemonPath(label))
	}
	agentPIDBefore := macosLaunchdPID(t, macosTestClient, "system/com.datadoghq.agent")
	macosTestClient.MustExecuteOn(t, fmt.Sprintf("echo %q | sudo tee -a %s >/dev/null", marker, confFilePath))

	macosInstallAgentUnderTest(t, m.Env().RemoteHost, macosTestClient)
	require.False(t, t.Failed(), "the reinstall failed")

	assert.Equal(t, versionBefore, macosTestClient.MustExecuteOn(t, macosAgentBinary+" version"), "the same version should have been reinstalled")
	preinstallLog := macosReadRemoteFile(t, macosTestClient, macosPreinstallLogPath)
	assert.Contains(t, preinstallLog, macosPreinstPreRemoveRan, "the preinstall script should hand the teardown to the installed installer")
	assert.NotContains(t, preinstallLog, macosPreinstPreRemoveFailed)
	assertMacosInstallerPostinstSucceeded(t, macosTestClient)
	for _, label := range macosStableLaunchDaemons {
		assert.Equal(t, definitionsBefore[label], macosReadRemoteFile(t, macosTestClient, macosLaunchDaemonPath(label)),
			"reinstalling the same version should not change %s", macosLaunchDaemonPath(label))
	}
	assertMacosStableLaunchDaemons(t, macosTestClient)
	assertMacosInstallerLaunchDaemon(t, macosTestClient)
	waitForHealthyMacosAgent(t, macosTestClient, 60*time.Second)
	assert.NotEqual(t, agentPIDBefore, macosLaunchdPID(t, macosTestClient, "system/com.datadoghq.agent"),
		"the Agent should have been restarted from the reinstalled binaries")
	assert.Contains(t, macosReadRemoteFile(t, macosTestClient, confFilePath), marker, "the reinstall should keep datadog.yaml")
	assertNoMacosUnexpectedLaunchDaemons(t, macosTestClient)
}
