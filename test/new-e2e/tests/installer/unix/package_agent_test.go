// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package installer

import (
	"encoding/json"
	"fmt"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	e2eos "github.com/DataDog/datadog-agent/test/e2e-framework/components/os"
	scenec2 "github.com/DataDog/datadog-agent/test/e2e-framework/scenarios/aws/ec2"

	awshost "github.com/DataDog/datadog-agent/test/e2e-framework/testing/provisioners/aws/host"
	"github.com/DataDog/datadog-agent/test/new-e2e/tests/fleet/framework/install"
	"github.com/DataDog/datadog-agent/test/new-e2e/tests/fleet/framework/procmgr"
	"github.com/DataDog/datadog-agent/test/new-e2e/tests/installer/host"
)

const (
	agentUnit       = "datadog-agent.service"
	agentUnitXP     = "datadog-agent-exp.service"
	ddotUnit        = "datadog-agent-ddot.service"
	ddotUnitXP      = "datadog-agent-ddot-exp.service"
	traceUnit       = "datadog-agent-trace.service"
	traceUnitXP     = "datadog-agent-trace-exp.service"
	processUnit     = "datadog-agent-process.service"
	processUnitXP   = "datadog-agent-process-exp.service"
	probeUnit       = "datadog-agent-sysprobe.service"
	probeUnitXP     = "datadog-agent-sysprobe-exp.service"
	securityUnit    = "datadog-agent-security.service"
	securityUnitXP  = "datadog-agent-security-exp.service"
	dataPlaneUnit   = "datadog-agent-data-plane.service"
	dataPlaneUnitXP = "datadog-agent-data-plane-exp.service"
	installerUnit   = "datadog-agent-installer.service"
	procmgrUnit     = "datadog-agent-procmgr.service"
	procmgrUnitXP   = "datadog-agent-procmgr-exp.service"

	ddotProcess = "datadog-agent-ddot.yaml"
)

type packageAgentSuite struct {
	packageBaseSuite
}

func testAgent(os e2eos.Descriptor, arch e2eos.Architecture, method InstallMethodOption) packageSuite {
	return &packageAgentSuite{
		packageBaseSuite: newPackageSuite("agent", os, arch, method, awshost.WithRunOptions(scenec2.WithoutFakeIntake())),
	}
}

// waitForCoreUnitsActive waits for the units assertUnits expects Running, including procmgrUnit
// when procmgr is the active service manager (assertUnits checks it conditionally too).
func (s *packageBaseSuite) waitForCoreUnitsActive() {
	units := []string{agentUnit, traceUnit, probeUnit}
	if procmgr.ProcmgrConfigured(s.T(), s.Env().RemoteHost) {
		units = append(units, procmgrUnit)
	}
	s.host.WaitForUnitActive(s.T(), units...)
}

func (s *packageAgentSuite) TestInstall() {
	s.testInstall()
}

// testInstall holds the TestInstall assertions, shared with packageAgentFapolicydSuite so that
// suite embeds packageBaseSuite instead of packageAgentSuite and doesn't promote every other
// packageAgentSuite Test* method (experiment lifecycle, NSS-user, FIPS, ...) into its own run.
func (s *packageBaseSuite) testInstall() {
	s.RunInstallScript("DD_REMOTE_UPDATES=true")
	defer install.Purge(s.T(), s.Env().RemoteHost)
	s.host.AssertPackageInstalledByPackageManager("datadog-agent")
	s.waitForCoreUnitsActive()
	s.host.WaitForUnitExited(s.T(), 0, processUnit)
	// data_plane.enabled defaults to true, so ADP keeps running.
	s.host.WaitForUnitActive(s.T(), dataPlaneUnit)

	state := s.host.State()
	s.assertUnits(state, true)

	state.AssertFileExistsAnyUser("/etc/datadog-agent/install_info", 0644)
	state.AssertFileExists("/etc/datadog-agent/datadog.yaml", 0640, "dd-agent", "dd-agent")

	agentVersion := s.host.AgentStableVersion()
	agentDir := "/opt/datadog-agent"
	agentRunSymlink := "/opt/datadog-packages/run/datadog-agent/" + agentVersion
	installerSymlink := path.Join(agentDir, "embedded/bin/installer")
	agentSymlink := path.Join(agentDir, "bin/agent/agent")

	state.AssertDirExists(agentDir, 0755, "dd-agent", "dd-agent")

	state.AssertFileExists(path.Join(agentDir, "processes.d/datadog-agent-ddot.yaml"), 0644, "dd-agent", "dd-agent")
	state.AssertFileExists(path.Join(agentDir, "embedded/bin/system-probe"), 0755, "root", "root")
	state.AssertFileExists(path.Join(agentDir, "embedded/bin/security-agent"), 0755, "root", "root")
	state.AssertDirExists(path.Join(agentDir, "embedded/share/system-probe/ebpf"), 0755, "root", "root")
	state.AssertFileExists(path.Join(agentDir, "embedded/share/system-probe/ebpf/dns.o"), 0644, "root", "root")
	s.assertClangBPFHardened(state, agentDir)

	state.AssertSymlinkExists("/opt/datadog-packages/datadog-agent/stable", agentRunSymlink, "root", "root")
	state.AssertSymlinkExists("/usr/bin/datadog-agent", agentSymlink, "root", "root")
	state.AssertSymlinkExists("/usr/bin/datadog-installer", installerSymlink, "root", "root")
	state.AssertFileExistsAnyUser("/etc/datadog-agent/install.json", 0644)
}

// TestODBCDriverConfigSurvivesReinstall verifies that a package-manager
// reinstall keeps a user-edited embedded/etc/odbcinst.ini.
func (s *packageAgentSuite) TestODBCDriverConfigSurvivesReinstall() {
	s.RunInstallScript()
	defer install.Purge(s.T(), s.Env().RemoteHost)
	s.host.AssertPackageInstalledByPackageManager("datadog-agent")

	agentDir := "/opt/datadog-agent"
	state := s.host.State()
	state.AssertFileExistsAnyUser(path.Join(agentDir, "embedded/share/odbc/odbcinst.ini"), 0644)
	state.AssertFileExistsAnyUser(path.Join(agentDir, "embedded/etc/odbcinst.ini"), 0644)

	custom := "[ODBC Driver 18 for SQL Server]\nDriver=/opt/microsoft/msodbcsql18/lib64/libmsodbcsql-18.6.so.1.1\n"
	s.host.Run(fmt.Sprintf(`sudo sh -c 'printf "%s" > %s/embedded/etc/odbcinst.ini'`, strings.ReplaceAll(custom, "\n", `\n`), agentDir))

	switch s.host.GetPkgManager() {
	case "apt":
		s.host.Run("sudo apt-get install --reinstall -y datadog-agent")
	case "yum":
		s.host.Run("sudo yum reinstall -y datadog-agent")
	case "zypper":
		s.host.Run("sudo zypper --non-interactive install -f datadog-agent")
	default:
		s.T().Fatalf("unsupported package manager: %s", s.host.GetPkgManager())
	}

	odbcInst := s.host.Run("sudo cat " + path.Join(agentDir, "embedded/etc/odbcinst.ini"))
	s.Require().Equal(strings.TrimSpace(custom), strings.TrimSpace(odbcInst))
}

func (s *packageBaseSuite) assertUnits(state host.State, oldUnits bool) {
	loadedUnits := []string{agentUnit, traceUnit, processUnit, probeUnit, securityUnit, dataPlaneUnit}
	if procmgr.ProcmgrConfigured(s.T(), s.Env().RemoteHost) {
		loadedUnits = append(loadedUnits, procmgrUnit)
	}
	state.AssertUnitsLoaded(loadedUnits...)
	state.AssertUnitsEnabled(agentUnit)
	if procmgr.ProcmgrConfigured(s.T(), s.Env().RemoteHost) {
		state.AssertProcessesLoaded(ddotProcess)
	}

	// we cannot assert here on process-agent/agent-data-plane/system-probe being either running or dead due to timing issues,
	// so it has to be checked prior (i.e., using WaitForUnitExited)
	runningUnits := []string{agentUnit, traceUnit}
	if procmgr.ProcmgrConfigured(s.T(), s.Env().RemoteHost) {
		runningUnits = append(runningUnits, procmgrUnit)
	}
	state.AssertUnitsRunning(runningUnits...)
	state.AssertUnitsDead(securityUnit)
	if procmgr.ProcmgrConfigured(s.T(), s.Env().RemoteHost) {
		state.AssertProcessesDead(ddotProcess)
	}

	systemdPath := "/etc/systemd/system"
	if oldUnits || s.installMethod == InstallMethodAnsible {
		pkgManager := s.host.GetPkgManager()
		switch pkgManager {
		case "apt":
			if s.os.Flavor == e2eos.Ubuntu {
				// Ubuntu 24.04 moved to a new systemd path
				systemdPath = "/usr/lib/systemd/system"
			} else {
				systemdPath = "/lib/systemd/system"
			}
		case "yum", "zypper":
			systemdPath = "/usr/lib/systemd/system"
		default:
			s.Require().FailNow("unsupported package manager", "%s", pkgManager)
		}
	}

	for _, unit := range loadedUnits {
		s.host.AssertUnitProperty(unit, "FragmentPath", filepath.Join(systemdPath, unit))
	}

	if procmgr.ProcmgrConfigured(s.T(), s.Env().RemoteHost) {
		s.host.AssertUnitProperty(procmgrUnit, "KillMode", "mixed")
	}
}

// stopOrderFixture declares a process that logs when it gets SIGTERM and, if drain is set, takes a few seconds to exit.
// It touches a ready marker once its SIGTERM handler is installed. The handler ignores further SIGTERMs, so a
// second signal to the process group cannot cut the drain short.
func stopOrderFixture(name, fixtureDir string, drain bool, after ...string) string {
	logPath := fixtureDir + "/order.log"
	onTerm := fmt.Sprintf("trap \"\" TERM; echo %s-term >> %s; ", name, logPath)
	if drain {
		onTerm += fmt.Sprintf("sleep 3; echo %s-done >> %s; ", name, logPath)
	}
	afterYAML := ""
	if len(after) > 0 {
		afterYAML = "after:\n  - " + strings.Join(after, "\n  - ") + "\n"
	}
	return fmt.Sprintf(`description: Stop order e2e fixture
command: /bin/sh
args:
  - -c
  - trap '%sexit 0' TERM; touch %s/%s.ready; while :; do sleep 1; done
auto_start: true
stop_timeout: 30
restart: never
%s`, onTerm, fixtureDir, name, afterYAML)
}

// TestProcmgrStopsInDependencyOrder stops the procmgr unit and checks that a dependent finishes
// draining before its dependency receives SIGTERM, which only holds if systemd signals dd-procmgrd alone.
func (s *packageAgentSuite) TestProcmgrStopsInDependencyOrder() {
	s.RunInstallScript("DD_REMOTE_UPDATES=true")
	defer install.Purge(s.T(), s.Env().RemoteHost)
	if !procmgr.ProcmgrConfigured(s.T(), s.Env().RemoteHost) {
		s.T().Skip("procmgr is not the active service manager")
	}
	s.host.WaitForUnitActive(s.T(), procmgrUnit)

	const (
		fixtureDir = "/var/tmp/procmgr-stop-e2e"
		logPath    = fixtureDir + "/order.log"
		baseName   = "e2e-stop-base"
		depName    = "e2e-stop-dependent"
		procDir    = "/opt/datadog-packages/datadog-agent/stable/processes.d"
		procmgrBin = "/opt/datadog-packages/datadog-agent/stable/embedded/bin/dd-procmgr"
	)
	remote := s.Env().RemoteHost
	s.host.Run("sudo install -d -o dd-agent -g dd-agent " + fixtureDir)
	defer s.host.DeletePath(fixtureDir)
	defer func() {
		if !s.T().Failed() {
			return
		}
		for _, command := range []string{
			"sudo systemctl status " + procmgrUnit + " --no-pager",
			"sudo journalctl -u " + procmgrUnit + " --no-pager -n 200",
			"sudo cat " + logPath,
		} {
			output, err := remote.Execute(command)
			s.T().Logf("%s (err: %v):\n%s", command, err, output)
		}
	}()
	// The unit is Type=simple, so it can be active before the daemon answers RPCs. Wait for it before touching its config.
	s.Require().EventuallyWithT(func(c *assert.CollectT) {
		_, err := remote.Execute("sudo -u dd-agent " + procmgrBin + " list --json")
		assert.NoError(c, err, "dd-procmgrd is not answering RPCs yet")
	}, time.Minute, 2*time.Second)
	defer s.host.Run(fmt.Sprintf("sudo rm -f %[1]s/%[2]s.yaml %[1]s/%[3]s.yaml", procDir, baseName, depName))
	// The dependent declares `after` on its dependency, so shutdown stops it first.
	for _, fixture := range []struct{ name, content string }{
		{baseName, stopOrderFixture(baseName, fixtureDir, false)},
		{depName, stopOrderFixture(depName, fixtureDir, true, baseName)},
	} {
		tmp := path.Join("/tmp", fixture.name+".yaml")
		s.Require().NoError(s.host.WriteFile(tmp, []byte(fixture.content)))
		s.host.Run(fmt.Sprintf("sudo install -m 0644 -o dd-agent -g dd-agent %s %s/%s.yaml && rm -f %s", tmp, procDir, fixture.name, tmp))
	}
	s.host.Run("sudo -u dd-agent " + procmgrBin + " reload")
	procmgr.AssertProcessRunning(s.T(), remote, baseName)
	procmgr.AssertProcessRunning(s.T(), remote, depName)
	// Running only means the shell was spawned. Wait for it to install its SIGTERM handler.
	s.host.WaitForFileExists(false, fixtureDir+"/"+baseName+".ready", fixtureDir+"/"+depName+".ready")

	s.host.Run("sudo systemctl stop " + procmgrUnit)

	output, err := remote.Execute("sudo cat " + logPath)
	s.Require().NoError(err, "expected the stop order log at %s", logPath)
	assert.Equal(s.T(), []string{depName + "-term", depName + "-done", baseName + "-term"}, strings.Fields(output),
		"the dependent must finish draining before its dependency receives SIGTERM")
}

// TestPARStopTimeout checks that procmgr loads the PAR process definitions with a 70s stop_timeout.
func (s *packageAgentSuite) TestPARStopTimeout() {
	s.RunInstallScript("DD_REMOTE_UPDATES=true")
	defer install.Purge(s.T(), s.Env().RemoteHost)
	if !procmgr.ProcmgrConfigured(s.T(), s.Env().RemoteHost) {
		s.T().Skip("procmgr is not the active service manager")
	}
	s.host.WaitForUnitActive(s.T(), procmgrUnit)

	const (
		installDir = "/opt/datadog-packages/datadog-agent/stable"
		procmgrBin = installDir + "/embedded/bin/dd-procmgr"
	)
	remote := s.Env().RemoteHost
	stopTimeoutRe := regexp.MustCompile(`(?m)^stop_timeout:\s*(\d+)\s*$`)

	for _, name := range []string{"datadog-agent-par-control", "datadog-agent-action-executor"} {
		var detail struct {
			Name        string `json:"name"`
			ConfigError string `json:"config_error"`
		}
		s.Require().EventuallyWithT(func(c *assert.CollectT) {
			output, err := remote.Execute("sudo -u dd-agent " + procmgrBin + " describe --json " + name)
			require.NoError(c, err, "dd-procmgrd does not know %s yet", name)
			require.NoError(c, json.Unmarshal([]byte(output), &detail), output)
		}, time.Minute, 2*time.Second)
		assert.Equal(s.T(), name, detail.Name)
		assert.Empty(s.T(), detail.ConfigError, "procmgr rejected the %s definition", name)

		// stop_timeout is not exposed over RPC.
		content, err := s.host.ReadFile(path.Join(installDir, "processes.d", name+".yaml"))
		s.Require().NoError(err)
		match := stopTimeoutRe.FindSubmatch(content)
		s.Require().NotNil(match, "%s must set stop_timeout explicitly:\n%s", name, content)
		assert.Equal(s.T(), "70", string(match[1]), "stop_timeout of %s", name)
	}
}

func (s *packageAgentSuite) TestExperimentTimeout() {
	s.RunInstallScript("DD_REMOTE_UPDATES=true")
	defer install.Purge(s.T(), s.Env().RemoteHost)
	s.host.AssertPackageInstalledByInstaller("datadog-agent")
	s.host.WaitForUnitActive(s.T(), agentUnit, traceUnit)

	s.host.SetupFakeAgentExp().
		SetStopWithSigtermExit0("core-agent").
		SetStopWithSigtermExit0("trace-agent")

	// shorten timeout for tests
	s.host.Run(`sudo sed -i 's/3000s/15s/' /etc/systemd/system/datadog-agent-exp.service`)
	s.host.Run(`sudo systemctl daemon-reload`)

	timestamp := s.host.LastJournaldTimestamp()
	s.host.Run(`sudo systemctl start datadog-agent-exp --no-block`)

	s.host.AssertSystemdEvents(timestamp, host.SystemdEvents().
		// first stop agent dependency
		Unordered(host.SystemdEvents().
			Stopped(traceUnit),
		).
		// then agent
		Stopping(agentUnit).
		Stopped(agentUnit).

		// start experiment dependency
		Unordered(host.SystemdEvents().
			Started(agentUnitXP).
			Started(traceUnitXP).
			Skipped(securityUnitXP),
		).

		// timeout
		Unordered(host.SystemdEvents().
			Failed(agentUnitXP).
			Stopped(traceUnitXP),
		).

		// start stable agents
		Started(agentUnit).
		Unordered(host.SystemdEvents().
			Started(traceUnit).
			Skipped(securityUnit),
		),
	)
}

func (s *packageAgentSuite) TestExperimentIgnoringSigterm() {
	s.RunInstallScript("DD_REMOTE_UPDATES=true")
	defer install.Purge(s.T(), s.Env().RemoteHost)
	s.host.AssertPackageInstalledByInstaller("datadog-agent")
	s.host.WaitForUnitActive(s.T(), agentUnit, traceUnit)

	s.host.SetupFakeAgentExp().
		SetStopWithSigkill("core-agent").
		SetStopWithSigkill("trace-agent")

	defer func() { s.host.Run("sudo rm -rf /etc/systemd/system/datadog*.d/override.conf") }()
	for _, unit := range []string{traceUnitXP, agentUnitXP} {
		s.T().Logf("Testing timeoutStop of unit %s", unit)
		s.host.Run(fmt.Sprintf("sudo rm -rf /etc/systemd/system/%s.d/override.conf", unit))
		s.host.AssertUnitProperty(unit, "TimeoutStopUSec", "1min 30s")
		s.host.Run(fmt.Sprintf("sudo mkdir -p /etc/systemd/system/%s.d/", unit))
		s.host.Run(fmt.Sprintf(`echo -e "[Service]\nTimeoutStopSec=1" | sudo tee /etc/systemd/system/%s.d/override.conf > /dev/null`, unit))
		if unit == agentUnitXP {
			// Override the timeout for the agent unit
			s.host.Run(`sudo sed -i 's/3000s/5s/' /etc/systemd/system/datadog-agent-exp.service`)
		}
		s.host.Run(`sudo systemctl daemon-reload`)
		s.host.AssertUnitProperty(unit, "TimeoutStopUSec", "1s")
	}

	timestamp := s.host.LastJournaldTimestamp()
	s.host.Run(`sudo systemctl start datadog-agent-exp --no-block`)

	s.host.AssertSystemdEvents(timestamp, host.SystemdEvents().
		// first stop agent dependency
		Unordered(host.SystemdEvents().
			Stopped(traceUnit),
		).
		// then agent
		Stopping(agentUnit).
		Stopped(agentUnit).

		// start experiment dependency
		Unordered(host.SystemdEvents().
			Started(agentUnitXP).
			Started(traceUnitXP).
			Skipped(securityUnitXP),
		).

		// timeout
		Unordered(host.SystemdEvents().
			// No agent XP sigterm because the timeout is done with /usr/bin/timeout
			SigtermTimed(traceUnitXP).
			Sigkill(agentUnitXP).
			Sigkill(traceUnitXP).
			Failed(agentUnitXP).
			Stopped(traceUnitXP),
		).

		// start stable agents
		Started(agentUnit).
		Unordered(host.SystemdEvents().
			Started(traceUnit).
			Skipped(securityUnit),
		),
	)
}

func (s *packageAgentSuite) TestExperimentExits() {
	s.RunInstallScript("DD_REMOTE_UPDATES=true")
	defer install.Purge(s.T(), s.Env().RemoteHost)
	s.host.AssertPackageInstalledByInstaller("datadog-agent")
	s.host.WaitForUnitActive(s.T(), agentUnit, traceUnit)

	xpAgent := s.host.SetupFakeAgentExp()

	for _, exitProgram := range []string{"exit0", "exit1"} {
		s.T().Logf("Testing exit code of %s", exitProgram)
		if exitProgram == "exit0" {
			xpAgent.SetExit0("core-agent")
		} else {
			xpAgent.SetExit1("core-agent")
		}

		timestamp := s.host.LastJournaldTimestamp()
		s.host.Run(`sudo systemctl start datadog-agent-exp --no-block`)

		s.host.AssertSystemdEvents(timestamp, host.SystemdEvents().
			// first stop agent dependency
			Unordered(host.SystemdEvents().
				Stopped(traceUnit),
			).
			// then agent
			Stopping(agentUnit).
			Stopped(agentUnit).

			// start experiment dependency
			Unordered(host.SystemdEvents().
				Started(agentUnitXP).
				Started(traceUnitXP).
				Skipped(securityUnitXP),
			).

			// failed agent XP unit
			Unordered(host.SystemdEvents().
				Failed(agentUnitXP).
				Stopped(traceUnitXP),
			).

			// start stable agents
			Started(agentUnit).
			Unordered(host.SystemdEvents().
				Started(traceUnit).
				Skipped(securityUnit),
			),
		)
	}
}

func (s *packageAgentSuite) TestExperimentStopped() {
	s.RunInstallScript("DD_REMOTE_UPDATES=true")
	defer install.Purge(s.T(), s.Env().RemoteHost)
	s.host.AssertPackageInstalledByInstaller("datadog-agent")
	s.host.WaitForUnitActive(s.T(), agentUnit, traceUnit)

	s.host.SetupFakeAgentExp()

	for _, stopCommand := range []string{"start datadog-agent", "stop datadog-agent-exp"} {
		s.T().Logf("Testing stop experiment command %s", stopCommand)
		timestamp := s.host.LastJournaldTimestamp()
		s.host.Run(`sudo systemctl start datadog-agent-exp --no-block`)

		// ensure experiment is running
		s.host.WaitForUnitActive(s.T(),
			"datadog-agent-trace-exp.service",
		)
		s.host.AssertSystemdEvents(timestamp, host.SystemdEvents().Started(traceUnitXP))
		s.host.AssertSystemdEvents(timestamp, host.SystemdEvents().Skipped(securityUnitXP))

		// stop experiment
		timestamp = s.host.LastJournaldTimestamp()
		s.host.Run("sudo systemctl " + stopCommand)

		s.host.AssertSystemdEvents(timestamp, host.SystemdEvents().
			// stop order
			Unordered(host.SystemdEvents().
				Stopped(agentUnitXP).
				Stopped(traceUnitXP),
			).

			// start stable agents
			Started(agentUnit).
			Unordered(host.SystemdEvents().
				Started(traceUnit).
				Skipped(securityUnit),
			),
		)
	}
}

func (s *packageAgentSuite) TestInstallWithGroupPreviouslyCreated() {
	s.host.Run("sudo userdel dd-agent || true")
	s.host.Run("sudo groupdel dd-agent || true")
	s.host.Run("sudo groupadd --system datadog")

	s.RunInstallScript("DD_REMOTE_UPDATES=true")
	defer install.Purge(s.T(), s.Env().RemoteHost)

	assert.True(s.T(), s.host.UserExists("dd-agent"), "dd-agent user should exist")
	assert.True(s.T(), s.host.GroupExists("dd-agent"), "dd-agent group should exist")
}

func (s *packageAgentSuite) TestNoWorldWritableFiles() {
	s.RunInstallScript()
	defer install.Purge(s.T(), s.Env().RemoteHost)

	state := s.host.State()
	for path, file := range state.FS {
		if !strings.HasPrefix(path, "/opt/datadog") || file.IsSymlink {
			continue
		}

		// Skip this file if it's already _not_ world writable.
		if file.Perms&002 == 0 {
			continue
		}

		// Skip files that are world writable but not _accessible_ to the world transitively.
		//
		// Some files -- like those in ADP's "pre-flight" mode -- are made world writable outside of our
		// control _but_ they're located in non-world-writable/readable directories, preserving the
		// intended permissioning scheme that we're enforcing here.
		if dir, unreachable := unreachableAncestor(state.FS, path); unreachable {
			s.T().Logf("file %v is world writable but unreachable: %v denies traversal to other users", path, dir)
			continue
		}

		s.Require().FailNow("file is world writable", "path: %v", path)
	}
}

// assertClangBPFHardened checks that the clang-bpf binary system-probe runs as root for eBPF
// runtime compilation is root-owned, and that the dynamic loader does not search any
// RPATH/RUNPATH directory for it: $ORIGIN/../lib would resolve to the dd-agent-owned
// embedded/lib and let dd-agent plant a library that runs as root.
func (s *packageBaseSuite) assertClangBPFHardened(state host.State, agentDir string) {
	clangBPF := path.Join(agentDir, "embedded/bin/clang-bpf")
	state.AssertFileExists(clangBPF, 0744, "root", "root")

	// LD_DEBUG=libs makes the loader print every library search path, labelled with where
	// it comes from, e.g. "search path=/opt/datadog-agent/embedded/bin/../lib (RPATH from file ...)".
	out := s.host.Run(fmt.Sprintf("sudo env LD_DEBUG=libs %s --version 2>&1", clangBPF))
	s.Require().NotRegexp(`\((RPATH|RUNPATH) from file`, out, "clang-bpf has a library search path")
}

// unreachableAncestor returns the closest ancestor directory of path that other users cannot
// traverse, if there is one. Without the execute bit on every directory above it, a file cannot
// be opened by another user whatever its own mode says. Ancestors missing from the state -- the
// directories host.State() prunes -- are treated as traversable, so an unknown path is reported
// rather than skipped.
func unreachableAncestor(files map[string]host.FileInfo, path string) (string, bool) {
	for dir := filepath.Dir(path); dir != "/" && dir != "."; dir = filepath.Dir(dir) {
		info, ok := files[dir]
		if !ok {
			continue
		}
		if info.Perms&001 == 0 {
			return dir, true
		}
	}
	return "", false
}

func (s *packageAgentSuite) TestInstallWithNSSUser() {
	// This test verifies that the agent installer works correctly when dd-agent
	// user/group exist in NSS (Name Service Switch) but not in /etc/passwd or /etc/group.
	// This simulates scenarios where users are managed via LDAP, Active Directory, or other
	// NSS-compatible systems.

	// Step 1: Clean up any existing dd-agent user/group
	s.host.Run("sudo userdel dd-agent 2>/dev/null || true")
	s.host.Run("sudo groupdel dd-agent 2>/dev/null || true")

	// Capture initial state of /etc/passwd and /etc/group to verify no changes
	initialPasswd := s.host.Run("cat /etc/passwd")
	initialGroup := s.host.Run("cat /etc/group")

	// Step 2: Set up NSS extrausers
	// We use libnss-extrausers which reads from /var/lib/extrausers
	// This works through nsswitch.conf without needing environment variables

	// libnss-extrausers is only available on apt systems
	if s.host.GetPkgManager() != "apt" {
		s.T().Skip("libnss-extrausers not available on this system")
		return
	}

	// Create the extrausers directory structure
	s.host.Run("sudo mkdir -p /var/lib/extrausers")
	s.host.Run("sudo touch /var/lib/extrausers/passwd /var/lib/extrausers/group")
	s.host.Run("sudo chmod 644 /var/lib/extrausers/passwd /var/lib/extrausers/group")

	// Find an available UID/GID that doesn't conflict with existing users/groups
	// Check UIDs/GIDs from 900-999 to find unused ones
	var uid, gid int
	for id := 900; id < 1000; id++ {
		// Check if GID is available
		_, err := s.Env().RemoteHost.Execute(fmt.Sprintf("getent group %d", id))
		if err != nil {
			// GID is available
			gid = id
			break
		}
	}
	if gid == 0 {
		s.Require().FailNow("could not find available GID in range 900-999")
	}

	for id := 900; id < 1000; id++ {
		// Check if UID is available
		_, err := s.Env().RemoteHost.Execute(fmt.Sprintf("getent passwd %d", id))
		if err != nil {
			// UID is available
			uid = id
			break
		}
	}
	if uid == 0 {
		s.Require().FailNow("could not find available UID in range 900-999")
	}

	s.T().Logf("Using UID=%d GID=%d for dd-agent user/group", uid, gid)

	// Create dd-agent group in extrausers
	s.host.Run(fmt.Sprintf("echo 'dd-agent:x:%d:' | sudo tee /var/lib/extrausers/group", gid))

	// Create dd-agent user in extrausers (without home directory)
	s.host.Run(fmt.Sprintf("echo 'dd-agent:x:%d:%d:Datadog Agent:/nonexistent:/usr/sbin/nologin' | sudo tee /var/lib/extrausers/passwd", uid, gid))

	// Backup and update nsswitch.conf
	s.host.Run("sudo cp /etc/nsswitch.conf /etc/nsswitch.conf.backup")
	s.host.Run("sudo sed -i 's/^passwd:.*/passwd:         files extrausers/' /etc/nsswitch.conf")
	s.host.Run("sudo sed -i 's/^group:.*/group:          files extrausers/' /etc/nsswitch.conf")

	// Set up cleanup in defer to remove extrausers configuration
	// This MUST run regardless of test outcome
	defer func() {
		s.T().Log("Cleaning up NSS extrausers configuration")
		// Restore nsswitch.conf
		s.host.Run("sudo mv /etc/nsswitch.conf.backup /etc/nsswitch.conf")
		// Clean up the extrausers directory
		s.host.Run("sudo rm -rf /var/lib/extrausers")
		// Also clean up the dd-agent user/group if they were created
		s.host.Run("sudo userdel dd-agent 2>/dev/null || true")
		s.host.Run("sudo groupdel dd-agent 2>/dev/null || true")
		// Restart nscd if it's running to clear NSS cache
		s.host.Run("sudo systemctl restart nscd 2>/dev/null || true")
	}()

	// Step 3: Verify that getent can find the user/group (confirming NSS is working)
	getentUser := s.host.Run("getent passwd dd-agent")
	assert.Contains(s.T(), getentUser, "dd-agent", "dd-agent user should be visible via getent")

	getentGroup := s.host.Run("getent group dd-agent")
	assert.Contains(s.T(), getentGroup, "dd-agent", "dd-agent group should be visible via getent")

	// Verify user is NOT in /etc/passwd
	etcPasswd := s.host.Run("cat /etc/passwd")
	assert.NotContains(s.T(), etcPasswd, "dd-agent", "dd-agent should NOT be in /etc/passwd before install")

	// Verify group is NOT in /etc/group
	etcGroup := s.host.Run("cat /etc/group")
	assert.NotContains(s.T(), etcGroup, "dd-agent", "dd-agent should NOT be in /etc/group before install")

	// Step 4: Install the agent
	s.RunInstallScript("DD_REMOTE_UPDATES=true")
	defer install.Purge(s.T(), s.Env().RemoteHost)

	// Step 5: Verify no new entries were added to /etc/passwd or /etc/group
	finalPasswd := s.host.Run("cat /etc/passwd")
	finalGroup := s.host.Run("cat /etc/group")

	assert.Equal(s.T(), initialPasswd, finalPasswd, "/etc/passwd should not change during installation")
	assert.Equal(s.T(), initialGroup, finalGroup, "/etc/group should not change during installation")

	// Step 6: Verify the agent is installed and running
	s.host.AssertPackageInstalledByInstaller("datadog-agent")
	s.host.WaitForUnitActive(s.T(), agentUnit, traceUnit)

	state := s.host.State()
	state.AssertUserExists("dd-agent")
	state.AssertGroupExists("dd-agent")

	// Verify agent files have correct ownership
	state.AssertDirExists("/opt/datadog-agent", 0755, "dd-agent", "dd-agent")
	state.AssertFileExists("/etc/datadog-agent/datadog.yaml", 0640, "dd-agent", "dd-agent")

	s.T().Log("Successfully installed agent with NSS-managed user/group")
}

func (s *packageAgentSuite) TestInstallFips() {
	if s.installMethod == InstallMethodAnsible {
		s.T().Skip("Can't install datadog-fips-agent test version with Ansible")
	}

	s.RunInstallScript("DD_REMOTE_UPDATES=true", "DD_AGENT_FLAVOR=datadog-fips-agent")
	defer install.Purge(s.T(), s.Env().RemoteHost)
	s.host.AssertPackageInstalledByPackageManager("datadog-fips-agent")
	s.waitForCoreUnitsActive()
	s.host.WaitForUnitExited(s.T(), 0, processUnit)
	// data_plane.enabled defaults to true, so ADP keeps running.
	s.host.WaitForUnitActive(s.T(), dataPlaneUnit)

	s.host.WaitForUnitExited(s.T(), 0, installerUnit)

	state := s.host.State()
	s.assertUnits(state, true)

	state.AssertFileExistsAnyUser("/etc/datadog-agent/install_info", 0644)
	state.AssertFileExists("/etc/datadog-agent/datadog.yaml", 0640, "dd-agent", "dd-agent")

	agentVersion := s.host.AgentStableVersion()
	agentDir := "/opt/datadog-agent"
	agentRunSymlink := "/opt/datadog-packages/run/datadog-agent/" + agentVersion
	installerSymlink := path.Join(agentDir, "embedded/bin/installer")
	agentSymlink := path.Join(agentDir, "bin/agent/agent")

	state.AssertDirExists(agentDir, 0755, "dd-agent", "dd-agent")

	state.AssertFileExists(path.Join(agentDir, "processes.d/datadog-agent-ddot.yaml"), 0644, "dd-agent", "dd-agent")
	state.AssertFileExists(path.Join(agentDir, "embedded/bin/system-probe"), 0755, "root", "root")
	state.AssertFileExists(path.Join(agentDir, "embedded/bin/security-agent"), 0755, "root", "root")
	state.AssertDirExists(path.Join(agentDir, "embedded/share/system-probe/ebpf"), 0755, "root", "root")
	state.AssertFileExists(path.Join(agentDir, "embedded/share/system-probe/ebpf/dns.o"), 0644, "root", "root")
	s.assertClangBPFHardened(state, agentDir)

	state.AssertSymlinkExists("/opt/datadog-packages/datadog-agent/stable", agentRunSymlink, "root", "root")
	state.AssertSymlinkExists("/usr/bin/datadog-agent", agentSymlink, "root", "root")
	state.AssertSymlinkExists("/usr/bin/datadog-installer", installerSymlink, "root", "root")
	state.AssertFileExistsAnyUser("/etc/datadog-agent/install.json", 0644)
}

func (s *packageAgentSuite) TestFleetUpgradeAndReboot() {
	remote := s.Env().RemoteHost
	defer install.Purge(s.T(), s.Env().RemoteHost)
	defer func() {
		if !s.T().Failed() {
			return
		}
		for _, command := range []string{
			"sudo systemctl status datadog-agent datadog-agent-trace datadog-agent-installer --no-pager",
			"sudo journalctl -b -u datadog-agent -u datadog-agent-trace -u datadog-agent-installer --no-pager -n 200",
			"readlink -f /opt/datadog-packages/datadog-agent/stable",
			"sudo ls -ldZ /opt/datadog-packages/datadog-agent/stable/run; sudo ls -lZ /opt/datadog-packages/datadog-agent/stable/run/",
			"sudo datadog-installer status",
			"sudo journalctl -b -u datadog-agent-installer-exp --no-pager -n 200",
			"sudo ausearch -m AVC,USER_AVC -ts boot",
		} {
			output, err := remote.Execute(command)
			s.T().Logf("%s: %v\n%s", command, err, output)
		}
	}()
	s.RunInstallScript("DD_REMOTE_UPDATES=true")
	s.host.AssertPackageInstalledByPackageManager("datadog-agent")
	baselinePath := strings.TrimSpace(remote.MustExecute("readlink -f /opt/datadog-packages/datadog-agent/stable"))
	remote.MustExecute("sudo systemctl restart datadog-agent")
	s.host.WaitForUnitActive(s.T(), agentUnit, traceUnit, installerUnit)
	upgrade := &upgradeScenarioSuite{packageBaseSuite: &s.packageBaseSuite}
	require.NoError(s.T(), upgrade.installerDaemon().SetCatalog(upgrade.testCatalog()))
	require.NoError(s.T(), upgrade.installerDaemon().StartExperiment(datadogAgent, s.pipelineAgentVersion))
	s.host.WaitForUnitActive(s.T(), agentUnitXP, traceUnitXP, "datadog-agent-installer-exp.service")
	if procmgr.ProcmgrConfigured(s.T(), s.Env().RemoteHost) {
		// The experiment unit is only written once the experiment starts.
		// Stable and experiment are both pipeline builds here, so the stable processes.d check covers the experiment too.
		s.host.AssertUnitProperty(procmgrUnitXP, "KillMode", "mixed")
	}
	s.EventuallyWithT(func(c *assert.CollectT) {
		_, err := upgrade.installerDaemon().RemoteConfigStatus()
		require.NoError(c, err)
	}, time.Minute, time.Second)
	require.NoError(s.T(), upgrade.installerDaemon().PromoteExperiment(datadogAgent))
	s.host.WaitForUnitActive(s.T(), agentUnit, traceUnit, installerUnit)
	s.EventuallyWithT(func(c *assert.CollectT) {
		state := upgrade.getInstallerStatus().Packages.States["datadog-agent"]
		assert.Equal(c, s.pipelineAgentVersion, state.Stable)
		assert.Empty(c, state.Experiment)
	}, 2*time.Minute, time.Second)
	upgradedPath := strings.TrimSpace(remote.MustExecute("readlink -f /opt/datadog-packages/datadog-agent/stable"))
	require.NotEqual(s.T(), baselinePath, upgradedPath)
	require.Equal(s.T(), "/opt/datadog-packages/datadog-agent/"+s.pipelineAgentVersion, upgradedPath)
	s.assertRuntimeLabels()
	before := strings.TrimSpace(remote.MustExecute("cat /proc/sys/kernel/random/boot_id"))
	if _, err := remote.Execute("sudo systemctl --no-block reboot"); err != nil {
		s.T().Logf("reboot request: %v", err)
	}
	s.EventuallyWithT(func(c *assert.CollectT) {
		require.NoError(c, remote.Reconnect())
		after, err := remote.Execute("cat /proc/sys/kernel/random/boot_id")
		require.NoError(c, err)
		require.NotEmpty(c, strings.TrimSpace(after))
		assert.NotEqual(c, before, strings.TrimSpace(after))
	}, 20*time.Minute, 15*time.Second)
	s.host.WaitForUnitActive(s.T(), agentUnit, traceUnit, installerUnit)
	state := upgrade.getInstallerStatus().Packages.States["datadog-agent"]
	require.Equal(s.T(), s.pipelineAgentVersion, state.Stable)
	require.Empty(s.T(), state.Experiment)
	s.Require().EventuallyWithT(func(c *assert.CollectT) {
		output, err := remote.Execute("sudo datadog-agent status")
		require.NoError(c, err, "%s", output)
	}, time.Minute, time.Second)
	s.assertRuntimeLabels()
}

func (s *packageAgentSuite) assertRuntimeLabels() {
	s.T().Helper()
	if s.os != e2eos.RedHat9SELinuxNPM {
		return
	}
	require.Equal(s.T(), "Enforcing", strings.TrimSpace(s.Env().RemoteHost.MustExecute("getenforce")))
	remote := s.Env().RemoteHost
	const run = "/opt/datadog-packages/datadog-agent/stable/run"
	for _, dir := range []string{run, "/opt/datadog-packages/run"} {
		require.Equal(s.T(), "dd-agent:dd-agent 755", strings.TrimSpace(remote.MustExecute("stat -Lc '%U:%G %a' "+dir)))
	}
	s.assertRuntimeType(run)
	// Socket activation starts trace-agent only after application traffic arrives.
	s.EventuallyWithT(func(c *assert.CollectT) {
		_, err := remote.Execute("curl --fail --silent --show-error --max-time 10 http://127.0.0.1:8126/info")
		require.NoError(c, err)
	}, time.Minute, time.Second)
	for _, process := range []struct{ unit, file string }{{agentUnit, "agent.pid"}, {traceUnit, "trace-agent.pid"}} {
		s.EventuallyWithT(func(c *assert.CollectT) {
			pid, err := remote.Execute("cat " + run + "/" + process.file)
			require.NoError(c, err)
			number, err := strconv.Atoi(strings.TrimSpace(pid))
			require.NoError(c, err)
			require.Positive(c, number)
			mainPID, err := remote.Execute("systemctl show -p MainPID --value " + process.unit)
			require.NoError(c, err)
			assert.Equal(c, strings.TrimSpace(mainPID), strings.TrimSpace(pid))
		}, time.Minute, time.Second)
		s.assertRuntimeType(run + "/" + process.file)
	}
	files := remote.MustExecute("find -H " + run + " -maxdepth 1 -type f -name '*.pid'")
	for _, file := range strings.Fields(files) {
		s.assertRuntimeType(file)
	}
}

func (s *packageAgentSuite) assertRuntimeType(path string) {
	s.T().Helper()
	context := strings.TrimSpace(s.Env().RemoteHost.MustExecute(fmt.Sprintf("stat -Lc '%%C' %q", path)))
	fields := strings.Split(context, ":")
	require.GreaterOrEqual(s.T(), len(fields), 3, "missing SELinux context for %s: %s", path, context)
	require.Equal(s.T(), "var_run_t", fields[2], path)
}
