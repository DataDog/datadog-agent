// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package sbom

import (
	"fmt"
	"path"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/DataDog/agent-payload/v5/cyclonedx_v1_4"
	"github.com/DataDog/agent-payload/v5/sbom"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/test/e2e-framework/components/command"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/datadog/agentparams"
	e2eos "github.com/DataDog/datadog-agent/test/e2e-framework/components/os"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/remote"
	"github.com/DataDog/datadog-agent/test/e2e-framework/resources/aws"
	scenec2 "github.com/DataDog/datadog-agent/test/e2e-framework/scenarios/aws/ec2"
	"github.com/DataDog/datadog-agent/test/e2e-framework/scenarios/aws/fakeintake"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/e2e"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/environments"
	awshost "github.com/DataDog/datadog-agent/test/e2e-framework/testing/provisioners/aws/host"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/runner"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/runner/parameters"
)

// hostInstallUsageAgentConfig turns on the host SBOM and its runtime usage
// enrichment, which system-probe runs with CWS off.
const hostInstallUsageAgentConfig = `sbom:
  enabled: true
  host:
    enabled: true
  enrichment:
    usage:
      enabled: true
`

// hostInstallUsageSystemProbeConfig shortens the enrichment interval, the time
// a package's usage must move by before system-probe reports it again, and the
// forward interval, so that usage reaches the core agent within the test.
const hostInstallUsageSystemProbeConfig = `runtime_security_config:
  sbom:
    enrichment_interval: 10s
    forward_interval: 20s
`

// hostInstallUsageSBOMCheck scans the host every three minutes, since a usage
// report of the host rides the next host scan, hourly by default. That period
// is also the usage window of the host, long enough for its first SBOMs to go
// out while the window is open.
const hostInstallUsageSBOMCheck = `ad_identifiers:
  - _sbom
init_config:
instances:
  - host_periodic_refresh_seconds: 180
`

// hostInstallUsageWindow is the usage window of the host, the period of its
// scans hostInstallUsageSBOMCheck sets.
const hostInstallUsageWindow = 3 * time.Minute

// installedPackage is the dpkg package TestHostUsage installs once the Agent
// runs. Its binary of the same name is a copy of true.
const installedPackage = "sbom-installed-test"

// runningPackage is the dpkg package the upgraded-while-running subtest
// installs and upgrades while a daemon runs its binary, a copy of sleep.
const runningPackage = "sbom-running-test"

// interpreterPackage is the dpkg package the shebang subtest installs. Its
// binary of the same name, a copy of true, is the interpreter of shebangScript
// alone.
const (
	interpreterPackage = "sbom-interpreter-test"
	shebangScript      = "/usr/local/bin/sbom-shebang-test"
)

// scannedPackage and readPackage are the dpkg packages the readers subtest
// installs, each with a copy of libz in a directory of its own, and
// ldconfigCopy is the copy of ldconfig it scans the second with.
const (
	scannedPackage = "sbom-scanned-test"
	readPackage    = "sbom-read-test"
	ldconfigCopy   = "/usr/local/bin/sbom-ldconfig"
)

// idlePackage is the dpkg package the agent subtest installs and leaves idle.
// Its binary of the same name is a copy of true.
const idlePackage = "sbom-idle-test"

// jmxfetchJar is the jar of JMXFetch, which the Agent runs for the JMX checks
// alone.
const jmxfetchJar = "/opt/datadog-agent/bin/agent/dist/jmx/jmxfetch.jar"

// importingCheck is the Python check the agent subtest runs. Its module,
// importingCheckModule, imports datadog-checks-base, as all Python checks do.
const (
	importingCheck       = "sbom_import"
	importingCheckModule = `from datadog_checks.base import AgentCheck


class SBOMImportCheck(AgentCheck):
    def check(self, instance):
        pass
`
)

// buildDeb returns the script that builds version of the dpkg package name,
// which ships a copy of the file src as dst, and prints the path of the
// package.
func buildDeb(name, version, src, dst string) string {
	return fmt.Sprintf(`set -e
umask 022
d=$(mktemp -d)
mkdir -p "$d/pkg/DEBIAN" "$d/pkg$(dirname %[4]s)"
printf 'Package: %[1]s\nVersion: %[2]s\nArchitecture: all\nMaintainer: Datadog <package@datadoghq.com>\nDescription: package of the SBOM e2e tests\n' >"$d/pkg/DEBIAN/control"
cp %[3]s "$d/pkg%[4]s"
dpkg-deb --root-owner-group --build "$d/pkg" "$d/%[1]s.deb" >/dev/null
echo "$d/%[1]s.deb"`, name, version, src, dst)
}

type hostInstallUsageSuite struct {
	baseSuite[environments.Host]
}

// TestSBOMHostInstallUsageSuite installs the Agent package on an Ubuntu 22.04
// host with the host SBOM and its runtime usage enrichment on and CWS off. dpkg
// lists the files of gzip and libc6 under /bin and /lib, which the merged /usr
// of Ubuntu turns into aliases of the paths the kernel reports.
func TestSBOMHostInstallUsageSuite(t *testing.T) {
	e2e.Run(t, &hostInstallUsageSuite{}, e2e.WithProvisioner(awshost.Provisioner(
		awshost.WithRunOptions(
			scenec2.WithEC2InstanceOptions(scenec2.WithOS(e2eos.Ubuntu2204)),
			scenec2.WithFakeIntakeOptions(fakeintake.WithRetentionPeriod(sbomHostRetentionPeriod)),
			scenec2.WithPreAgentInstallHook(startCron),
			scenec2.WithPreAgentInstallHook(startScriptDaemon),
			scenec2.WithPreAgentInstallHook(startExplicitDaemon),
			scenec2.WithPreAgentInstallHook(startReplacedDaemon),
			scenec2.WithAgentOptions(
				agentparams.WithAgentConfig(hostInstallUsageAgentConfig),
				agentparams.WithSystemProbeConfig(hostInstallUsageSystemProbeConfig),
				agentparams.WithIntegration("sbom.d", hostInstallUsageSBOMCheck),
				agentparams.WithIntegration(importingCheck+".d", "init_config:\ninstances: [{}]\n"),
				agentparams.WithFile("/etc/datadog-agent/checks.d/"+importingCheck+".py", importingCheckModule, true),
			),
		),
	)))
}

// startCron starts cron before the Agent is installed, so the probe of
// system-probe finds it running when it starts.
func startCron(_ *aws.Environment, host *remote.Host) (pulumi.Resource, error) {
	return host.OS.Runner().Command("start-cron", &command.Args{
		Create: pulumi.String("sudo systemctl enable --now cron"),
	})
}

// scriptDaemonPackage is the dpkg package startScriptDaemon installs. Its
// /usr/bin/sbom-script-daemon is a shell script whose shebang argument puts
// the script third among the arguments of the shell, and whose name, longer
// than 15 bytes, is cut in the name of its process.
const scriptDaemonPackage = "sbom-script-daemon"

// startScriptDaemonScript builds scriptDaemonPackage with dpkg-deb, installs
// it, and runs its script as a transient service. The shell forks sleep and
// waits for it, so the shell running the script stays the main process.
const startScriptDaemonScript = `set -e
umask 022
cloud-init status --wait >/dev/null 2>&1 || true
d=$(mktemp -d)
mkdir -p "$d/pkg/DEBIAN" "$d/pkg/usr/bin"
printf 'Package: sbom-script-daemon\nVersion: 1.0\nArchitecture: all\nMaintainer: Datadog <package@datadoghq.com>\nDescription: package of the SBOM e2e tests\n' >"$d/pkg/DEBIAN/control"
printf '#!/bin/sh -e\nsleep infinity\n' >"$d/pkg/usr/bin/sbom-script-daemon"
chmod 755 "$d/pkg/usr/bin/sbom-script-daemon"
dpkg-deb --root-owner-group --build "$d/pkg" "$d/sbom-script-daemon.deb" >/dev/null
n=0
until sudo dpkg -i "$d/sbom-script-daemon.deb"; do
	n=$((n + 1))
	[ "$n" -lt 30 ]
	sleep 10
done
sudo systemd-run --unit=sbom-script-daemon /usr/bin/sbom-script-daemon`

// startScriptDaemon starts the script of scriptDaemonPackage before the Agent
// is installed, so the probe of system-probe finds it running when it starts.
// dpkg retries while the boot of the host holds its lock.
func startScriptDaemon(_ *aws.Environment, host *remote.Host) (pulumi.Resource, error) {
	return host.OS.Runner().Command("start-script-daemon", &command.Args{
		Create: pulumi.String(startScriptDaemonScript),
	})
}

// explicitDaemonPackage is the dpkg package startExplicitDaemon installs. Its
// /usr/bin/sbom-explicit-daemon is a Python script of mode 0644, which systemd
// runs as the operand of python3, as it runs waagent, so its process takes the
// name of python3.
const explicitDaemonPackage = "sbom-explicit-daemon"

// startExplicitDaemonScript builds explicitDaemonPackage with dpkg-deb,
// installs it, and runs its script as the operand of python3 in a transient
// service.
const startExplicitDaemonScript = `set -e
umask 022
cloud-init status --wait >/dev/null 2>&1 || true
d=$(mktemp -d)
mkdir -p "$d/pkg/DEBIAN" "$d/pkg/usr/bin"
printf 'Package: sbom-explicit-daemon\nVersion: 1.0\nArchitecture: all\nMaintainer: Datadog <package@datadoghq.com>\nDescription: package of the SBOM e2e tests\n' >"$d/pkg/DEBIAN/control"
printf 'import time\nwhile True:\n    time.sleep(3600)\n' >"$d/pkg/usr/bin/sbom-explicit-daemon"
chmod 644 "$d/pkg/usr/bin/sbom-explicit-daemon"
dpkg-deb --root-owner-group --build "$d/pkg" "$d/sbom-explicit-daemon.deb" >/dev/null
n=0
until sudo dpkg -i "$d/sbom-explicit-daemon.deb"; do
	n=$((n + 1))
	[ "$n" -lt 30 ]
	sleep 10
done
sudo systemd-run --unit=sbom-explicit-daemon /usr/bin/python3 -u /usr/bin/sbom-explicit-daemon`

// startExplicitDaemon starts the script of explicitDaemonPackage before the
// Agent is installed, so the probe of system-probe finds it running when it
// starts.
func startExplicitDaemon(_ *aws.Environment, host *remote.Host) (pulumi.Resource, error) {
	return host.OS.Runner().Command("start-explicit-daemon", &command.Args{
		Create: pulumi.String(startExplicitDaemonScript),
	})
}

// replacedDaemonPackage and replacedLibPackage are the dpkg packages
// startReplacedDaemon installs. The binary of the first, a copy of sleep, runs
// as a daemon that preloads replacedLib, the library of the second, a copy of
// libutil.so.1, a stub glibc keeps for compatibility. Copies of both replace
// them once the daemon runs, as an upgrade renames a new build over a file.
const (
	replacedDaemonPackage = "sbom-replaced-daemon"
	replacedLibPackage    = "sbom-replaced-lib"
	replacedLib           = "/usr/lib/sbom-replaced-lib/libsbomreplaced.so"
)

// startReplacedDaemonScript builds replacedDaemonPackage and
// replacedLibPackage with dpkg-deb, installs them, runs the daemon as a
// transient service that preloads the library, then renames a copy of the
// binary and of the library over them, so procfs names both with the suffix
// of a replaced file. The library comes from the directory of the libc of
// sleep, as the loader ignores a library of another ABI, such as the x32 one
// ldconfig lists first on a multilib host. Type=exec makes systemd-run return
// once the daemon runs its binary, and the script waits up to 5 s for the
// loader to map the library before the renames. The replaced subtest checks
// the mapping. A retry first stops the daemon of an earlier attempt.
// needrestart, which restarts the services running a replaced file once apt
// installs the Agent, is told to leave the service alone.
const startReplacedDaemonScript = `set -e
umask 022
cloud-init status --wait >/dev/null 2>&1 || true
sudo systemctl stop sbom-replaced-daemon 2>/dev/null || true
sudo systemctl reset-failed sbom-replaced-daemon 2>/dev/null || true
d=$(mktemp -d)
mkdir -p "$d/daemon/DEBIAN" "$d/daemon/usr/bin" "$d/lib/DEBIAN" "$d/lib/usr/lib/sbom-replaced-lib"
printf 'Package: sbom-replaced-daemon\nVersion: 1.0\nArchitecture: all\nMaintainer: Datadog <package@datadoghq.com>\nDescription: package of the SBOM e2e tests\n' >"$d/daemon/DEBIAN/control"
printf 'Package: sbom-replaced-lib\nVersion: 1.0\nArchitecture: all\nMaintainer: Datadog <package@datadoghq.com>\nDescription: package of the SBOM e2e tests\n' >"$d/lib/DEBIAN/control"
cp /usr/bin/sleep "$d/daemon/usr/bin/sbom-replaced-daemon"
libc=$(ldd /usr/bin/sleep | awk '$1 == "libc.so.6" {print $3}')
cp "${libc%/*}/libutil.so.1" "$d/lib/usr/lib/sbom-replaced-lib/libsbomreplaced.so"
dpkg-deb --root-owner-group --build "$d/daemon" "$d/sbom-replaced-daemon.deb" >/dev/null
dpkg-deb --root-owner-group --build "$d/lib" "$d/sbom-replaced-lib.deb" >/dev/null
n=0
until sudo dpkg -i "$d/sbom-replaced-daemon.deb" "$d/sbom-replaced-lib.deb"; do
	n=$((n + 1))
	[ "$n" -lt 30 ]
	sleep 10
done
if [ -d /etc/needrestart/conf.d ]; then
	echo '$nrconf{override_rc}{qr(^sbom-replaced-daemon)} = 0;' | sudo tee /etc/needrestart/conf.d/sbom-replaced-daemon.conf >/dev/null
fi
sudo systemd-run --unit=sbom-replaced-daemon --property=Type=exec --setenv=LD_PRELOAD=/usr/lib/sbom-replaced-lib/libsbomreplaced.so /usr/bin/sbom-replaced-daemon infinity
pid=$(systemctl show -p MainPID --value sbom-replaced-daemon)
n=0
until sudo grep -qF /usr/lib/sbom-replaced-lib/libsbomreplaced.so "/proc/$pid/maps" || [ "$n" -ge 50 ]; do
	n=$((n + 1))
	sleep 0.1
done
for f in /usr/bin/sbom-replaced-daemon /usr/lib/sbom-replaced-lib/libsbomreplaced.so; do
	sudo cp -p "$f" "$f.new"
	sudo mv -f "$f.new" "$f"
done`

// startReplacedDaemon starts the daemon of replacedDaemonPackage and replaces
// its binary and its library before the Agent is installed, so the probe of
// system-probe finds it running replaced files when it starts.
func startReplacedDaemon(_ *aws.Environment, host *remote.Host) (pulumi.Resource, error) {
	return host.OS.Runner().Command("start-replaced-daemon", &command.Args{
		Create: pulumi.String(startReplacedDaemonScript),
	})
}

// mapsExecutable reports whether maps, the content of /proc/<pid>/maps, maps
// the file at path with execute permission.
func mapsExecutable(maps, path string) bool {
	for line := range strings.SplitSeq(maps, "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 6 && strings.Contains(fields[1], "x") && strings.HasSuffix(line, " "+path) {
			return true
		}
	}
	return false
}

// hostInt runs cmd on the host and returns the integer it prints.
func (s *hostInstallUsageSuite) hostInt(cmd string) int64 {
	out := strings.TrimSpace(s.Env().RemoteHost.MustExecute(cmd))
	n, err := strconv.ParseInt(out, 10, 64)
	s.Require().NoErrorf(err, "%s printed %q", cmd, out)
	return n
}

// unitStart returns the monotonic time, in microseconds, at which the main
// process of the systemd unit started.
func (s *hostInstallUsageSuite) unitStart(unit string) int64 {
	return s.hostInt("systemctl show -p ExecMainStartTimestampMonotonic --value " + unit)
}

// mainPID returns the main process of the systemd unit, which must run.
func (s *hostInstallUsageSuite) mainPID(unit string) string {
	pid := s.hostInt("systemctl show -p MainPID --value " + unit)
	s.Require().NotZerof(pid, "the service %s has no main process", unit)
	return strconv.FormatInt(pid, 10)
}

func (s *hostInstallUsageSuite) SetupSuite() {
	s.baseSuite.SetupSuite()
	s.Fakeintake = s.Env().FakeIntake.Client()
}

// Test00UpAndRunning checks the premise of the suite: system-probe brings up
// the usage consumer alone.
func (s *hostInstallUsageSuite) Test00UpAndRunning() {
	host := s.Env().RemoteHost
	if !s.EventuallyWithTf(func(c *assert.CollectT) {
		out, err := host.Execute("sudo grep -h 'event monitoring' /var/log/datadog/system-probe.log")
		require.NoError(c, err, "system-probe logged no event monitoring consumer yet")
		assert.Contains(c, out, "event monitoring usage consumer initialized")
		assert.NotContains(c, out, "event monitoring cws consumer initialized")
	}, 5*time.Minute, 10*time.Second, "system-probe never ran the usage enrichment alone") {
		out, _ := host.Execute("sudo systemctl status datadog-agent-sysprobe --no-pager; sudo journalctl -u datadog-agent-sysprobe -n 50 --no-pager")
		s.T().Logf("system-probe service:\n%s", out)
	}
}

// TestHostUsage checks the usage of the host packages: a daemon and two scripts
// started before the Agent, one through its shebang and one as the operand of
// python3, the interpreter of a script run by root, a daemon and its library
// replaced on disk before the Agent, a binary and its library run by root, and
// a setuid binary.
func (s *hostInstallUsageSuite) TestHostUsage() {
	host := s.Env().RemoteHost
	defer func() {
		if s.T().Failed() {
			for _, log := range []string{"system-probe", "agent"} {
				out, _ := host.Execute("sudo grep -iE 'sbom|usage consumer' /var/log/datadog/" + log + ".log | tail -n 100")
				s.T().Logf("PKG-IN-USE[host] SBOM lines of the %s log:\n%s", log, out)
			}
		}
	}()

	// The first host SBOM waits for the usage of the host, so it holds that of
	// cron. A second host SBOM settles which one came first, and sudo keeps
	// the usage, and so the host SBOMs, coming.
	s.Run("first-sbom", func() {
		var first []*cyclonedx_v1_4.Component
		s.EventuallyWithTf(func(c *assert.CollectT) {
			_, err := host.Execute("sudo true")
			require.NoError(c, err, "sudo true")

			var bodies int
			first, bodies = oldestHostSBOM(c, s.Fakeintake)
			require.GreaterOrEqualf(c, bodies, 2, "a single host SBOM with a body in fake intake yet")
			// 10m: run on its own, the subtest also waits out the Agent start and
			// its first host scans.
		}, 10*time.Minute, 15*time.Second, "the host SBOM never went out twice")

		cron := findComponent(first, "cron")
		s.Require().NotNil(cron, "no cron in the first host SBOM")
		ts, _ := lastSeenRunning(cron)
		s.T().Logf("PKG-IN-USE[host] first-sbom: cron LastSeenRunning=%d", ts)
		s.Positivef(ts, "the first host SBOM went out without the usage of cron")
	})

	// While the usage of the host was recorded for less than its window, the
	// unseen packages lose their runtime properties, and cron, running since
	// before the Agent, carries its usage. Past the window, most OS packages
	// carry them, and the unseen ones read "0". sudo keeps the usage, and so
	// the host SBOMs, coming.
	s.Run("observation-window", func() {
		s.EventuallyWithTf(func(c *assert.CollectT) {
			_, err := host.Execute("sudo true")
			require.NoError(c, err, "sudo true")

			open, closed := 0, 0
			for _, sb := range hostUsageSBOMs(c, s.Fakeintake) {
				inWindow, pastWindow := usageWindowOf(sb, hostInstallUsageWindow)
				if inWindow {
					open++
					assertUsageUnknown(c, sb)
					ts, _ := lastSeenRunning(findComponent(sb.components, "cron"))
					assert.Positivef(c, ts, "cron is unused in the usage window, in the SBOM of %s", sb.collected)
				}
				if pastWindow {
					closed++
					assertUsageDefaulted(c, sb)
				}
			}
			s.T().Logf("PKG-IN-USE[host] observation-window: %d host SBOMs in the usage window, %d past it", open, closed)
			require.Positivef(c, open, "no host SBOM went out in the usage window")
			require.Positivef(c, closed, "no host SBOM past the usage window yet")
		}, 10*time.Minute, 15*time.Second, "the host SBOMs never covered both sides of the usage window")
	})

	// dpkg installs a package once the Agent runs, and root runs its binary
	// right away, before a host scan of the core agent indexes the package.
	// system-probe records the run all the same, and the scan that indexes
	// the package credits it the run.
	s.T().Cleanup(func() {
		_, _ = host.Execute("sudo dpkg --purge " + installedPackage)
	})
	var ranAt int64
	s.Run("installed", func() {
		deb := strings.TrimSpace(host.MustExecute(buildDeb(installedPackage, "1.0", "/usr/bin/true", "/usr/bin/"+installedPackage)))
		var err error
		ranAt, err = strconv.ParseInt(strings.TrimSpace(host.MustExecute("date +%s")), 10, 64)
		s.Require().NoError(err, "date")
		s.EventuallyWithTf(func(c *assert.CollectT) {
			_, err := host.Execute("sudo dpkg -i " + deb + " && sudo " + installedPackage)
			require.NoErrorf(c, err, "dpkg -i %s, then %s", deb, installedPackage)
		}, 10*time.Minute, 10*time.Second, "dpkg never installed %s", deb)

		s.EventuallyWithTf(func(c *assert.CollectT) {
			comp := findComponent(newestHostSBOM(c, s.Fakeintake, time.Time{}), installedPackage)
			require.NotNilf(c, comp, "no %s in the host SBOM", installedPackage)
			ts, _ := lastSeenRunning(comp)
			s.T().Logf("PKG-IN-USE[host] installed: %s LastSeenRunning=%d, ranAt=%d", installedPackage, ts, ranAt)
			assert.GreaterOrEqualf(c, ts, ranAt, "%s LastSeenRunning %d predates its run at %d", installedPackage, ts, ranAt)
			assert.Equalf(c, []string{"true"}, propertyValues(comp.GetProperties(), propRunningAsRoot), "%s %s, root ran it", installedPackage, propRunningAsRoot)
		}, 10*time.Minute, 15*time.Second, "the host SBOM never reported %s in use", installedPackage)
	})

	// The upgrade of the package renames its new binary over the one that ran,
	// whose usage stays with the build that ran: once the host scans list
	// 2.0, it reads unused until it runs.
	s.Run("upgraded", func() {
		s.Require().Positivef(ranAt, "%s never ran", installedPackage)
		deb := strings.TrimSpace(host.MustExecute(buildDeb(installedPackage, "2.0", "/usr/bin/true", "/usr/bin/"+installedPackage)))
		s.EventuallyWithTf(func(c *assert.CollectT) {
			_, err := host.Execute("sudo dpkg -i " + deb)
			require.NoErrorf(c, err, "dpkg -i %s", deb)
		}, 10*time.Minute, 10*time.Second, "dpkg never upgraded %s", installedPackage)

		s.EventuallyWithTf(func(c *assert.CollectT) {
			comp := findComponent(newestHostSBOM(c, s.Fakeintake, time.Time{}), installedPackage)
			require.NotNilf(c, comp, "no %s in the host SBOM", installedPackage)
			require.Equalf(c, "2.0", comp.GetVersion(), "%s version in the host SBOM", installedPackage)
			ts, stamped := lastSeenRunning(comp)
			s.T().Logf("PKG-IN-USE[host] upgraded: %s %s LastSeenRunning=%d, 1.0 ran at %d", installedPackage, comp.GetVersion(), ts, ranAt)
			require.Truef(c, stamped, "%s 2.0 carries no %s", installedPackage, propLastSeenRunning)
			assert.Zerof(c, ts, "%s 2.0 LastSeenRunning %d, with 1.0 alone run", installedPackage, ts)
		}, 10*time.Minute, 15*time.Second, "the host SBOM never reported %s 2.0 unused", installedPackage)

		rerunAt := s.hostInt("date +%s")
		s.EventuallyWithTf(func(c *assert.CollectT) {
			_, err := host.Execute("sudo " + installedPackage)
			require.NoErrorf(c, err, "sudo %s", installedPackage)

			comp := findComponent(newestHostSBOM(c, s.Fakeintake, time.Time{}), installedPackage)
			require.NotNilf(c, comp, "no %s in the host SBOM", installedPackage)
			require.Equalf(c, "2.0", comp.GetVersion(), "%s version in the host SBOM", installedPackage)
			ts, _ := lastSeenRunning(comp)
			s.T().Logf("PKG-IN-USE[host] upgraded: %s 2.0 LastSeenRunning=%d, rerun at %d", installedPackage, ts, rerunAt)
			assert.GreaterOrEqualf(c, ts, rerunAt, "%s 2.0 LastSeenRunning %d predates its run at %d", installedPackage, ts, rerunAt)
			assert.Equalf(c, []string{"true"}, propertyValues(comp.GetProperties(), propRunningAsRoot), "%s %s, root ran it", installedPackage, propRunningAsRoot)
		}, 10*time.Minute, 15*time.Second, "the host SBOM never reported %s 2.0 in use after its run", installedPackage)
	})

	// A daemon keeps running the binary that an upgrade of its package
	// replaces. The installed build names the replaced one in RunningReplaced
	// until the daemon stops, and reads unused, as it never ran. The host
	// scans list 1.0 before the upgrade, which names the replaced build.
	s.Run("upgraded-while-running", func() {
		s.T().Cleanup(func() {
			_, _ = host.Execute("sudo systemctl stop " + runningPackage + "; sudo dpkg --purge " + runningPackage)
		})
		install := func(version string) {
			deb := strings.TrimSpace(host.MustExecute(buildDeb(runningPackage, version, "/usr/bin/sleep", "/usr/bin/"+runningPackage)))
			s.EventuallyWithTf(func(c *assert.CollectT) {
				_, err := host.Execute("sudo dpkg -i " + deb)
				require.NoErrorf(c, err, "dpkg -i %s", deb)
			}, 10*time.Minute, 10*time.Second, "dpkg never installed %s %s", runningPackage, version)
		}
		component := func(c require.TestingT, version string) *cyclonedx_v1_4.Component {
			comp := findComponent(newestHostSBOM(c, s.Fakeintake, time.Time{}), runningPackage)
			require.NotNilf(c, comp, "no %s in the host SBOM", runningPackage)
			require.Equalf(c, version, comp.GetVersion(), "%s version in the host SBOM", runningPackage)
			return comp
		}

		install("1.0")
		startedAt := s.hostInt("date +%s")
		host.MustExecute("sudo systemd-run --unit=" + runningPackage + " /usr/bin/" + runningPackage + " 3600")
		s.EventuallyWithTf(func(c *assert.CollectT) {
			ts, _ := lastSeenRunning(component(c, "1.0"))
			assert.GreaterOrEqualf(c, ts, startedAt, "%s 1.0 LastSeenRunning %d predates its start at %d", runningPackage, ts, startedAt)
		}, 10*time.Minute, 15*time.Second, "the host SBOM never reported %s 1.0 in use", runningPackage)

		install("2.0")
		s.EventuallyWithTf(func(c *assert.CollectT) {
			comp := component(c, "2.0")
			replaced := propertyValues(comp.GetProperties(), propRunningReplaced)
			ts, stamped := lastSeenRunning(comp)
			s.T().Logf("PKG-IN-USE[host] upgraded-while-running: %s 2.0 LastSeenRunning=%d RunningReplaced=%v", runningPackage, ts, replaced)
			require.Lenf(c, replaced, 1, "%s 2.0 %s", runningPackage, propRunningReplaced)
			assert.Truef(c, strings.HasPrefix(replaced[0], "pkg:deb/ubuntu/"+runningPackage+"@1.0"), "%s 2.0 names %s as its replaced build", runningPackage, replaced[0])
			require.Truef(c, stamped, "%s 2.0 carries no %s", runningPackage, propLastSeenRunning)
			assert.Zerof(c, ts, "%s 2.0 LastSeenRunning %d, a build that never ran", runningPackage, ts)
		}, 10*time.Minute, 15*time.Second, "the host SBOM never named the running build of %s 1.0", runningPackage)

		host.MustExecute("sudo systemctl stop " + runningPackage)
		s.EventuallyWithTf(func(c *assert.CollectT) {
			assert.Emptyf(c, propertyValues(component(c, "2.0").GetProperties(), propRunningReplaced), "%s 2.0 names a replaced build after the daemon stopped", runningPackage)
		}, 10*time.Minute, 15*time.Second, "the host SBOM kept naming the replaced build of %s after the daemon stopped", runningPackage)
	})

	// The kernel runs a script through the interpreter its #! line names, and
	// the exec reports the script, which no package owns. Run by root, the
	// script names the binary of interpreterPackage.
	s.Run("shebang", func() {
		s.T().Cleanup(func() {
			_, _ = host.Execute("sudo dpkg --purge " + interpreterPackage + "; sudo rm -f " + shebangScript)
		})
		deb := strings.TrimSpace(host.MustExecute(buildDeb(interpreterPackage, "1.0", "/usr/bin/true", "/usr/bin/"+interpreterPackage)))
		s.EventuallyWithTf(func(c *assert.CollectT) {
			_, err := host.Execute("sudo dpkg -i " + deb)
			require.NoErrorf(c, err, "dpkg -i %s", deb)
		}, 10*time.Minute, 10*time.Second, "dpkg never installed %s", deb)
		host.MustExecute(fmt.Sprintf(`sudo sh -c 'printf "#!/usr/bin/%[1]s\n" >%[2]s && chmod 755 %[2]s'`, interpreterPackage, shebangScript))
		ranAt := s.hostInt("date +%s")

		s.EventuallyWithTf(func(c *assert.CollectT) {
			_, err := host.Execute("sudo " + shebangScript)
			require.NoErrorf(c, err, "sudo %s", shebangScript)

			comp := findComponent(newestHostSBOM(c, s.Fakeintake, time.Time{}), interpreterPackage)
			require.NotNilf(c, comp, "no %s in the host SBOM", interpreterPackage)
			ts, _ := lastSeenRunning(comp)
			s.T().Logf("PKG-IN-USE[host] shebang: %s LastSeenRunning=%d, ranAt=%d", interpreterPackage, ts, ranAt)
			assert.GreaterOrEqualf(c, ts, ranAt, "%s LastSeenRunning %d predates the run of %s at %d", interpreterPackage, ts, shebangScript, ranAt)
			assert.Equalf(c, []string{"true"}, propertyValues(comp.GetProperties(), propRunningAsRoot), "%s %s, root ran %s", interpreterPackage, propRunningAsRoot, shebangScript)
		}, 10*time.Minute, 15*time.Second, "the host SBOM never reported %s in use", interpreterPackage)
	})

	// cron starts before the Agent, so its use comes from the processes the
	// probe finds running when it starts.
	s.Run("daemon", func() {
		s.EventuallyWithTf(func(c *assert.CollectT) {
			cron := findComponent(newestHostSBOM(c, s.Fakeintake, time.Time{}), "cron")
			require.NotNilf(c, cron, "no cron in the host SBOM")
			ts, _ := lastSeenRunning(cron)
			s.T().Logf("PKG-IN-USE[host] daemon: cron LastSeenRunning=%d", ts)
			assert.Positivef(c, ts, "cron is unused, with its daemon started before the Agent")
			assert.Equalf(c, []string{"true"}, propertyValues(cron.GetProperties(), propRunningAsRoot), "cron %s, cron runs as root", propRunningAsRoot)
			// 10m: run on its own, the subtest also waits out the Agent start and
			// its first host scans.
		}, 10*time.Minute, 15*time.Second, "the host SBOM never reported cron in use")
	})

	// The script of scriptDaemonPackage starts before the Agent too, and procfs
	// gives the shell running it as the executable of its process, so its use
	// comes from the script the probe finds in the arguments of the process.
	s.Run("script", func() {
		pid := s.mainPID(scriptDaemonPackage)
		exe := strings.TrimSpace(host.MustExecute("sudo readlink /proc/" + pid + "/exe"))
		s.Require().Equalf("/usr/bin/dash", exe, "the main process of %s runs %s", scriptDaemonPackage, exe)
		s.Require().Lessf(s.unitStart(scriptDaemonPackage), s.unitStart("datadog-agent-sysprobe"), "%s started after system-probe", scriptDaemonPackage)

		s.EventuallyWithTf(func(c *assert.CollectT) {
			script := findComponent(newestHostSBOM(c, s.Fakeintake, time.Time{}), scriptDaemonPackage)
			require.NotNilf(c, script, "no %s in the host SBOM", scriptDaemonPackage)
			ts, _ := lastSeenRunning(script)
			s.T().Logf("PKG-IN-USE[host] script: %s LastSeenRunning=%d", scriptDaemonPackage, ts)
			assert.Positivef(c, ts, "%s is unused, with its script running since before the Agent", scriptDaemonPackage)
			assert.Equalf(c, []string{"true"}, propertyValues(script.GetProperties(), propRunningAsRoot), "%s %s, systemd runs it as root", scriptDaemonPackage, propRunningAsRoot)
		}, 10*time.Minute, 15*time.Second, "the host SBOM never reported %s in use", scriptDaemonPackage)
	})

	// The script of explicitDaemonPackage runs as the operand of python3 from
	// before the Agent, so its process takes the name of python3, and its use
	// comes from the script the probe finds past the options of python3.
	s.Run("explicit", func() {
		pid := s.mainPID(explicitDaemonPackage)
		exe := strings.TrimSpace(host.MustExecute("sudo readlink /proc/" + pid + "/exe"))
		s.Require().Regexpf(`^/usr/bin/python3\.[0-9]+$`, exe, "the main process of %s runs %s", explicitDaemonPackage, exe)
		comm := strings.TrimSpace(host.MustExecute("cat /proc/" + pid + "/comm"))
		s.Require().Equalf("python3", comm, "the main process of %s is named %s", explicitDaemonPackage, comm)
		s.Require().Lessf(s.unitStart(explicitDaemonPackage), s.unitStart("datadog-agent-sysprobe"), "%s started after system-probe", explicitDaemonPackage)

		s.EventuallyWithTf(func(c *assert.CollectT) {
			explicit := findComponent(newestHostSBOM(c, s.Fakeintake, time.Time{}), explicitDaemonPackage)
			require.NotNilf(c, explicit, "no %s in the host SBOM", explicitDaemonPackage)
			ts, _ := lastSeenRunning(explicit)
			s.T().Logf("PKG-IN-USE[host] explicit: %s LastSeenRunning=%d", explicitDaemonPackage, ts)
			assert.Positivef(c, ts, "%s is unused, with its script running as the operand of python3 since before the Agent", explicitDaemonPackage)
			assert.Equalf(c, []string{"true"}, propertyValues(explicit.GetProperties(), propRunningAsRoot), "%s %s, systemd runs it as root", explicitDaemonPackage, propRunningAsRoot)
		}, 10*time.Minute, 15*time.Second, "the host SBOM never reported %s in use", explicitDaemonPackage)
	})

	// The binary of replacedDaemonPackage and replacedLib, which the daemon
	// preloads, are replaced on disk once the daemon runs, before the Agent, so
	// procfs names both with the suffix of a replaced file, and their use comes
	// from the replay of those paths: the executable of the daemon and its
	// mappings.
	s.Run("replaced", func() {
		pid := s.mainPID(replacedDaemonPackage)
		exe := strings.TrimSpace(host.MustExecute("sudo readlink /proc/" + pid + "/exe"))
		s.Require().Truef(strings.HasSuffix(exe, " (deleted)"), "the daemon of %s runs %s, a binary in place", replacedDaemonPackage, exe)
		maps := host.MustExecute("sudo cat /proc/" + pid + "/maps")
		if !mapsExecutable(maps, replacedLib+" (deleted)") {
			journal := host.MustExecute("sudo journalctl --no-pager -u " + replacedDaemonPackage)
			s.Require().Failf("premise", "the daemon of %s maps %s in place, or not at all:\n%s\n%s", replacedDaemonPackage, replacedLib, maps, journal)
		}
		sysprobeStart := s.hostInt(`date -d "$(systemctl show -p ExecMainStartTimestamp --value datadog-agent-sysprobe)" +%s`)
		for _, file := range []string{"/usr/bin/" + replacedDaemonPackage, replacedLib} {
			s.Require().Lessf(s.hostInt("stat -c %Z "+file), sysprobeStart, "%s was replaced after system-probe started", file)
		}
		s.Require().Lessf(s.unitStart(replacedDaemonPackage), s.unitStart("datadog-agent-sysprobe"), "%s started after system-probe", replacedDaemonPackage)

		s.EventuallyWithTf(func(c *assert.CollectT) {
			comps := newestHostSBOM(c, s.Fakeintake, time.Time{})
			for _, name := range []string{replacedDaemonPackage, replacedLibPackage} {
				comp := findComponent(comps, name)
				require.NotNilf(c, comp, "no %s in the host SBOM", name)
				ts, _ := lastSeenRunning(comp)
				s.T().Logf("PKG-IN-USE[host] replaced: %s LastSeenRunning=%d", name, ts)
				assert.Positivef(c, ts, "%s is unused, with its replaced file running since before the Agent", name)
				assert.Equalf(c, []string{"true"}, propertyValues(comp.GetProperties(), propRunningAsRoot), "%s %s, systemd runs it as root", name, propRunningAsRoot)
			}
		}, 10*time.Minute, 15*time.Second, "the host SBOM never reported %s and %s in use", replacedDaemonPackage, replacedLibPackage)
	})

	// sudo runs gzip as root from its setuid binary, and the loader opens
	// libc.so.6 for every process of the run. The probe samples those opens,
	// and dpkg lists libc.so.6 under /lib, the alias of the path they open.
	s.Run("in-use", func() {
		startedAt, err := strconv.ParseInt(strings.TrimSpace(host.MustExecute("date +%s")), 10, 64)
		s.Require().NoError(err, "date")

		s.EventuallyWithTf(func(c *assert.CollectT) {
			_, err := host.Execute("sudo gzip --version")
			require.NoError(c, err, "sudo gzip --version")

			comps := newestHostSBOM(c, s.Fakeintake, time.Time{})
			gzip := findComponent(comps, "gzip")
			require.NotNilf(c, gzip, "no gzip in the host SBOM")
			libc := findComponent(comps, "libc6")
			require.NotNilf(c, libc, "no libc6 in the host SBOM")
			sudo := findComponent(comps, "sudo")
			require.NotNilf(c, sudo, "no sudo in the host SBOM")

			gzipTS, _ := lastSeenRunning(gzip)
			libcTS, _ := lastSeenRunning(libc)
			suid := propertyValues(sudo.GetProperties(), propHasSetSuidBit)
			s.T().Logf("PKG-IN-USE[host] in-use: gzip LastSeenRunning=%d, libc6 LastSeenRunning=%d, sudo HasSetSuidBit=%v, startedAt=%d", gzipTS, libcTS, suid, startedAt)

			assert.GreaterOrEqualf(c, gzipTS, startedAt, "gzip LastSeenRunning %d predates the run at %d", gzipTS, startedAt)
			assert.Equalf(c, []string{"true"}, propertyValues(gzip.GetProperties(), propRunningAsRoot), "gzip %s, sudo runs it as root", propRunningAsRoot)
			assert.GreaterOrEqualf(c, libcTS, startedAt, "libc6 LastSeenRunning %d predates the run at %d", libcTS, startedAt)
			assert.Equalf(c, []string{"true"}, suid, "sudo %s, its setuid binary ran", propHasSetSuidBit)
			osComp := findOSComponent(comps)
			if osComp == nil {
				osComp = findComponent(comps, "ubuntu")
			}
			require.NotNilf(c, osComp, "no OS component in the host SBOM")
			assertNoRuntimeProperties(c, "host", osComp)
		}, 10*time.Minute, 15*time.Second, "the host SBOM never reported gzip, libc6 and sudo in use")
	})

	// ldconfig, run by every library install, opens each library of the
	// directories it scans to read its soname, and leaves their packages
	// unused, while libc-bin, the package of ldconfig, runs. A copy of
	// ldconfig under another name, the positive control, scans the directory
	// of a second package, which goes in use. The copy opens the same way and
	// runs first, so its scan counting shows that the opens of ldconfig reach
	// system-probe and that its name alone keeps them out.
	s.Run("readers", func() {
		s.T().Cleanup(func() {
			_, _ = host.Execute("sudo dpkg --purge " + scannedPackage + " " + readPackage + "; sudo rm -f " + ldconfigCopy)
		})
		host.MustExecute(`sudo sh -c 'cp "$(command -v ldconfig.real || command -v ldconfig)" ` + ldconfigCopy + `'`)
		for _, name := range []string{scannedPackage, readPackage} {
			deb := strings.TrimSpace(host.MustExecute(buildDeb(name, "1.0", "/usr/lib/x86_64-linux-gnu/libz.so.1", "/usr/lib/"+name+"/libz.so.1")))
			s.EventuallyWithTf(func(c *assert.CollectT) {
				_, err := host.Execute("sudo dpkg -i " + deb)
				require.NoErrorf(c, err, "dpkg -i %s", deb)
			}, 10*time.Minute, 10*time.Second, "dpkg never installed %s", deb)
		}
		startedAt, err := strconv.ParseInt(strings.TrimSpace(host.MustExecute("date +%s")), 10, 64)
		s.Require().NoError(err, "date")

		s.EventuallyWithTf(func(c *assert.CollectT) {
			_, err := host.Execute("sudo " + ldconfigCopy + " -n /usr/lib/" + readPackage + " && sudo ldconfig -n /usr/lib/" + scannedPackage)
			require.NoError(c, err, "the copy of ldconfig, then ldconfig")

			comps := newestHostSBOM(c, s.Fakeintake, time.Time{})
			read := findComponent(comps, readPackage)
			require.NotNilf(c, read, "no %s in the host SBOM", readPackage)
			readTS, _ := lastSeenRunning(read)
			require.GreaterOrEqualf(c, readTS, startedAt, "%s not reported in use since the scan of the copy of ldconfig yet", readPackage)
			scanned := findComponent(comps, scannedPackage)
			require.NotNilf(c, scanned, "no %s in the host SBOM", scannedPackage)
			scannedTS, present := lastSeenRunning(scanned)
			require.Truef(c, present, "%s carries no %s property", scannedPackage, propLastSeenRunning)
			libcBin := findComponent(comps, "libc-bin")
			require.NotNilf(c, libcBin, "no libc-bin in the host SBOM")
			libcBinTS, _ := lastSeenRunning(libcBin)
			s.T().Logf("PKG-IN-USE[host] readers: %s LastSeenRunning=%d, %s LastSeenRunning=%d, libc-bin LastSeenRunning=%d, startedAt=%d", scannedPackage, scannedTS, readPackage, readTS, libcBinTS, startedAt)
			assert.Lessf(c, scannedTS, startedAt, "the scan of ldconfig put %s in use", scannedPackage)
			assert.GreaterOrEqualf(c, libcBinTS, startedAt, "libc-bin LastSeenRunning %d predates the run of ldconfig at %d", libcBinTS, startedAt)
		}, 10*time.Minute, 15*time.Second, "the host SBOM never reported %s in use after the scan of the copy of ldconfig", readPackage)
	})

	// The host scans of the core agent open the executables and the archives
	// of the host, and those idle since startedAt stay out of use: the binary
	// of idlePackage, and jmxfetch.jar until cat reads it. What the core agent
	// runs counts: ddtrivy, which it alone holds, and what a check imports.
	s.Run("agent", func() {
		s.T().Cleanup(func() {
			_, _ = host.Execute("sudo dpkg --purge " + idlePackage)
		})
		deb := strings.TrimSpace(host.MustExecute(buildDeb(idlePackage, "1.0", "/usr/bin/true", "/usr/bin/"+idlePackage)))
		s.EventuallyWithTf(func(c *assert.CollectT) {
			_, err := host.Execute("sudo dpkg -i " + deb)
			require.NoErrorf(c, err, "dpkg -i %s", deb)
		}, 10*time.Minute, 10*time.Second, "dpkg never installed %s", deb)
		startedAt := s.hostInt("date +%s")
		// The opens of a scan show in the host SBOM of the next scan: the SBOM
		// to check comes a period and the forward of the opens after startedAt.
		scanned := time.Unix(startedAt, 0).Add(hostInstallUsageWindow + 30*time.Second)
		s.EventuallyWithTf(func(c *assert.CollectT) {
			_, err := host.Execute("sudo datadog-agent check " + importingCheck)
			require.NoErrorf(c, err, "sudo datadog-agent check %s", importingCheck)

			sboms := hostUsageSBOMs(c, s.Fakeintake)
			require.NotEmpty(c, sboms, "no host SBOM with a body in fake intake yet")
			newest := lo.MaxBy(sboms, func(a, b usageSBOM) bool { return a.collected.After(b.collected) })
			require.Truef(c, newest.collected.After(scanned), "the newest host SBOM, of %s, can lack the opens of the host scans since %d", newest.collected, startedAt)
			_, pastWindow := usageWindowOf(newest, hostInstallUsageWindow)
			require.Truef(c, pastWindow, "the newest host SBOM, of %s, went out in the usage window", newest.collected)
			for _, comp := range applicationComponents(newest.components) {
				assertApplicationUsage(c, "the host SBOM", comp)
			}
			baseTS := componentLastSeen(c, newest.components, "datadog-checks-base")
			ddtrivyTS := componentLastSeen(c, newest.components, "github.com/DataDog/ddtrivy")
			jmxfetchTS := componentLastSeen(c, newest.components, "jmxfetch")
			idle := findComponent(newest.components, idlePackage)
			require.NotNilf(c, idle, "no %s in the host SBOM", idlePackage)
			idleTS, stamped := lastSeenRunning(idle)
			require.Truef(c, stamped, "%s carries no %s", idlePackage, propLastSeenRunning)
			s.T().Logf("PKG-IN-USE[host] agent: LastSeenRunning of datadog-checks-base=%d, of ddtrivy=%d, of jmxfetch=%d, of %s=%d, startedAt=%d", baseTS, ddtrivyTS, jmxfetchTS, idlePackage, idleTS, startedAt)
			require.GreaterOrEqualf(c, baseTS, startedAt, "datadog-checks-base not in use since the run of %s yet", importingCheck)
			assert.GreaterOrEqual(c, ddtrivyTS, startedAt, "ddtrivy not in use since the run of the core agent")
			assert.Lessf(c, jmxfetchTS, startedAt, "the host scans put jmxfetch in use since %d", startedAt)
			assert.Zero(c, idleTS, "the host scans put %s in use", idlePackage)
		}, 10*time.Minute, 15*time.Second, "the host SBOM never reported datadog-checks-base and ddtrivy in use, with jmxfetch and %s idle", idlePackage)

		readAt := s.hostInt("date +%s")
		s.EventuallyWithTf(func(c *assert.CollectT) {
			_, err := host.Execute("sudo cat " + jmxfetchJar + " >/dev/null")
			require.NoErrorf(c, err, "cat %s", jmxfetchJar)

			ts := componentLastSeen(c, newestHostSBOM(c, s.Fakeintake, time.Time{}), "jmxfetch")
			s.T().Logf("PKG-IN-USE[host] agent: LastSeenRunning of jmxfetch=%d, readAt=%d", ts, readAt)
			assert.GreaterOrEqual(c, ts, readAt, "jmxfetch not in use since the read of its jar")
		}, 10*time.Minute, 15*time.Second, "the host SBOM never reported jmxfetch in use after the read of its jar")
	})
}

// componentLastSeen returns the LastSeenRunning of the component name of
// comps, or 0 when it carries none.
func componentLastSeen(c require.TestingT, comps []*cyclonedx_v1_4.Component, name string) int64 {
	comp := findComponent(comps, name)
	require.NotNilf(c, comp, "no %s in the host SBOM", name)
	ts, _ := lastSeenRunning(comp)
	return ts
}

// hiddenStaticDir hides usr/share/rapidfort/curated.json, a static path of the
// RapidFort analyzer, one of the OS analyzers, from dd-agent.
const hiddenStaticDir = "/usr/share/rapidfort"

// osOnlyDropIn is a drop-in of the Agent's unit that runs its host scans with
// the os analyzer alone.
const osOnlyDropIn = "/etc/systemd/system/datadog-agent.service.d/sbom-os-only.conf"

// agentLogTime is the layout of the time that starts each line of the Agent's
// log, in the time zone of the host.
const agentLogTime = "2006-01-02 15:04:05 MST"

// saveCoverageBeforeRestart flushes the Agent's coverage counters before a
// stop or restart resets them in coverage pipelines.
func (s *hostInstallUsageSuite) saveCoverageBeforeRestart() {
	on, _ := runner.GetProfile().ParamStore().GetBoolWithDefault(parameters.CoveragePipeline, false)
	dir, _ := runner.GetProfile().ParamStore().GetWithDefault(parameters.CoverageOutDir, "")
	if on && dir != "" && s.Env().Agent.Client.IsReady() {
		assert.NoError(s.T(), s.SaveCoverage(dir), "save coverage before restarting the Agent")
	}
}

// waitForAgentReady waits for the Agent IPC server to accept commands after a
// systemd start or restart, so the next test and suite coverage teardown do
// not race a starting Agent.
func (s *hostInstallUsageSuite) waitForAgentReady() {
	assert.Eventually(s.T(), s.Env().Agent.Client.IsReady, time.Minute, time.Second, "the Agent never became ready")
}

// TestUnreadableStaticPath checks that an OS-only host scan names the directory
// that hides a static path from dd-agent, and keeps /root quiet, which hides
// root/buildinfo/content_manifests. A scan for languages would name /root.
func (s *hostInstallUsageSuite) TestUnreadableStaticPath() {
	host := s.Env().RemoteHost
	s.T().Cleanup(func() {
		s.saveCoverageBeforeRestart()
		host.MustExecute("sudo rm -rf " + hiddenStaticDir + " " + osOnlyDropIn + " && sudo systemctl daemon-reload && sudo systemctl restart datadog-agent")
		s.waitForAgentReady()
	})
	s.saveCoverageBeforeRestart()
	host.MustExecute(fmt.Sprintf(`set -e
sudo install -d -m 0700 %[1]s
sudo touch %[1]s/curated.json
sudo mkdir -p %[2]s
printf '[Service]\nEnvironment=DD_SBOM_HOST_ANALYZERS=os\n' | sudo tee %[3]s >/dev/null
sudo systemctl daemon-reload
sudo systemctl stop datadog-agent`, hiddenStaticDir, path.Dir(osOnlyDropIn), osOnlyDropIn))
	// The stop takes the form of the times of the log, so that both parse in
	// the same zone.
	stopped, err := time.Parse(agentLogTime, strings.TrimSpace(host.MustExecute("date '+%Y-%m-%d %H:%M:%S %Z'")))
	s.Require().NoError(err)
	host.MustExecute("sudo systemctl start datadog-agent")
	s.waitForAgentReady()

	s.EventuallyWithTf(func(c *assert.CollectT) {
		out, err := host.Execute("sudo grep -h 'SBOM scan of / could not read' /var/log/datadog/agent.log")
		require.NoError(c, err, "the Agent logged no unreadable path yet")
		lines := strings.Split(strings.TrimSpace(out), "\n")
		last := lines[len(lines)-1]
		stamp, _, _ := strings.Cut(last, " | ")
		at, err := time.Parse(agentLogTime, stamp)
		require.NoErrorf(c, err, "no time at the start of %q", last)
		require.Truef(c, at.After(stopped), "no host scan logged its unreadable paths since the restart at %s yet", stopped)
		assert.Contains(c, last, strconv.Quote(hiddenStaticDir))
		assert.NotRegexp(c, `"/root[/"]`, last)
	}, 10*time.Minute, 15*time.Second, "no host scan logged %s as unreadable with /root quiet", hiddenStaticDir)
}

// The Agent reads HOST_ROOT only when DOCKER_DD_AGENT says it runs in a
// container, so a drop-in of its unit sets both to scan another root.
const hostRootDropIn = "/etc/systemd/system/datadog-agent.service.d/sbom-host-root.conf"

// TestZZHostRootEmpty checks that a host scan of an empty root fails, keeping
// the inventory of the host, and that a flare notes the wait for a host SBOM.
func (s *hostInstallUsageSuite) TestZZHostRootEmpty() {
	const root = "/srv/sbom-empty"
	hostname, stopped := s.restartOnHostRoot(root, "sudo install -d -m 0755 "+root)
	if !s.hostScansFail(hostname, root, "holds no os-release file", stopped) {
		return
	}
	s.assertFlareBeforeFirstSBOM(root, stopped)
}

// TestZZHostRootUnreadable checks that a host scan of a root the Agent cannot
// read fails, and that a flare keeps the host SBOM sent before the failed scan.
func (s *hostInstallUsageSuite) TestZZHostRootUnreadable() {
	const root = "/srv/sbom-closed"
	hostname, stopped := s.restartOnHostRoot(root, fmt.Sprintf(`sudo install -d -m 0755 %[1]s %[1]s/etc %[1]s/var/lib/dpkg
sudo cp /etc/os-release %[1]s/etc/
sudo cp /var/lib/dpkg/status %[1]s/var/lib/dpkg/`, root))
	if !s.EventuallyWithTf(func(c *assert.CollectT) {
		agg := fetchSBOMs(c, s.Fakeintake)
		scanned := false
		for _, id := range agg.GetNames() {
			for _, p := range agg.GetPayloadsByName(id) {
				if p.GetType() != sbom.SBOMSourceType_HOST_FILE_SYSTEM || p.GetGeneratedAt().AsTime().Before(stopped) || p.Status != sbom.SBOMStatus_SUCCESS || p.GetCyclonedx() == nil {
					continue
				}
				assert.Equalf(c, hostname, id, "the Agent changed hostnames as a container")
				scanned = true
			}
		}
		assert.Truef(c, scanned, "no host SBOM of %s since the restart yet", root)
	}, 6*time.Minute, 15*time.Second, "the host scan of %s never went out in full", root) {
		return
	}
	// A scan can start in the second of the chmod, so the cutoff is the next.
	closed := time.Unix(s.hostInt("sudo chmod 0700 "+root+" && date +%s")+1, 0)
	if !s.hostScansFail(hostname, root, "permission denied", closed) {
		return
	}
	s.assertFlareKeepsSBOMAfterFailure(root)
}

// restartOnHostRoot restarts the Agent on HOST_ROOT=root, which the shell
// lines of setup make, until the test ends. It returns the hostname, and the
// time on the host clock while the Agent is stopped. TestZZ callers run last.
func (s *hostInstallUsageSuite) restartOnHostRoot(root, setup string) (hostname string, stopped time.Time) {
	host := s.Env().RemoteHost
	s.Require().Eventually(s.Env().Agent.Client.IsReady, time.Minute, time.Second, "the Agent never became ready")
	hostname = strings.TrimSpace(s.Env().Agent.Client.Hostname())
	s.T().Cleanup(func() {
		s.saveCoverageBeforeRestart()
		host.MustExecute("sudo rm -rf " + root + " " + hostRootDropIn + " && sudo systemctl daemon-reload && sudo systemctl restart datadog-agent")
		s.waitForAgentReady()
	})
	s.saveCoverageBeforeRestart()
	host.MustExecute(fmt.Sprintf(`set -e
%[4]s
sudo mkdir -p %[2]s
printf '[Service]\nEnvironment=DOCKER_DD_AGENT=true\nEnvironment=HOST_ROOT=%[1]s\n' | sudo tee %[3]s >/dev/null
sudo systemctl daemon-reload
sudo systemctl stop datadog-agent`, root, path.Dir(hostRootDropIn), hostRootDropIn, setup))
	// The SBOMs carry the time of their scan, on the clock of the host.
	stopped = time.Unix(s.hostInt("date +%s"), 0)
	host.MustExecute("sudo systemctl start datadog-agent")
	s.waitForAgentReady()
	return hostname, stopped
}

// hostScansFail checks that the host scans of root at since or later fail, the
// first with an error naming root and want, and reports whether they did.
func (s *hostInstallUsageSuite) hostScansFail(hostname, root, want string, since time.Time) bool {
	return s.EventuallyWithTf(func(c *assert.CollectT) {
		agg := fetchSBOMs(c, s.Fakeintake)
		var failed []string
		for _, id := range agg.GetNames() {
			for _, p := range agg.GetPayloadsByName(id) {
				if p.GetType() != sbom.SBOMSourceType_HOST_FILE_SYSTEM || p.GetGeneratedAt().AsTime().Before(since) {
					continue
				}
				if !assert.Equalf(c, sbom.SBOMStatus_FAILED, p.Status, "the host SBOM of %s scanned at %s went out as %s", id, p.GetGeneratedAt().AsTime(), p.Status) {
					continue
				}
				assert.Equalf(c, hostname, id, "the Agent changed hostnames as a container")
				failed = append(failed, p.GetError())
			}
		}
		require.NotEmptyf(c, failed, "no failed host SBOM of %s since %s yet", root, since)
		assert.Contains(c, failed[0], root)
		assert.Contains(c, failed[0], want)
	}, 5*time.Minute, 15*time.Second, "the host scan of %s never failed", root)
}
