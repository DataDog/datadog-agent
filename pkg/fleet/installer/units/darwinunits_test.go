// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package units_test

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/fleet/installer/units"
	"github.com/DataDog/datadog-agent/pkg/fleet/installer/units/darwinunits"
)

// launchdStableJobs are the launchd jobs the installer loads on macOS.
var launchdStableJobs = []string{
	"com.datadoghq.procmgr",
	"com.datadoghq.agent",
	"com.datadoghq.sysprobe",
	"com.datadoghq.data-plane",
	"com.datadoghq.installer",
}

// launchdExperimentJobs are the launchd jobs a configuration experiment swaps for their -exp
// variant. The process manager is never part of an experiment.
var launchdExperimentJobs = []string{
	"com.datadoghq.agent",
	"com.datadoghq.sysprobe",
	"com.datadoghq.data-plane",
	"com.datadoghq.installer",
}

func launchdJob(label string, exp bool) ([]byte, error) {
	for _, job := range units.Fields(darwinunits.Launchd) {
		if job.ServiceName(false) == label {
			return job.Content(units.PackageTypeDMG, exp)
		}
	}
	return nil, fmt.Errorf("no job %s", label)
}

// TestLaunchdJobsEmbedBothSets ensures every launchd job is actually compiled in, in both
// variants, and that the definitions are property lists rather than whatever the template
// happened to emit.
func TestLaunchdJobsEmbedBothSets(t *testing.T) {
	var stable, experiment []string
	for _, job := range units.Fields(darwinunits.Launchd) {
		if job == darwinunits.Launchd.Supervisor {
			continue
		}
		stable = append(stable, job.ServiceName(false))
		if _, err := job.Content(units.PackageTypeDMG, true); err == nil {
			experiment = append(experiment, job.ServiceName(false))
		}
	}
	assert.ElementsMatch(t, launchdStableJobs, stable)
	assert.ElementsMatch(t, launchdExperimentJobs, experiment)

	for _, label := range launchdStableJobs {
		t.Run(label, func(t *testing.T) {
			content, err := launchdJob(label, false)
			require.NoError(t, err)
			assert.NotEmpty(t, content)

			assertPropertyList(t, content)
			// RunAtLoad is what starts the job at boot with no login session, so it is
			// required on every stable definition rather than merely typical of them.
			assert.Regexp(t, `<key>RunAtLoad</key>\s*<true/>`, string(content))
			// Every stable job is supervised: launchd relaunches a job that exits unsuccessfully.
			assert.Contains(t, string(content), "KeepAlive")
			assert.Contains(t, string(content), fmt.Sprintf("<string>%s</string>", label))
		})
	}
	for _, label := range launchdExperimentJobs {
		t.Run(label+"-exp", func(t *testing.T) {
			content, err := launchdJob(label, true)
			require.NoError(t, err)
			assertPropertyList(t, content)
			assert.Contains(t, string(content), fmt.Sprintf("<string>%s</string>", label+"-exp"))
		})
	}
}

// TestLaunchdExperimentJobsAreNotSupervised is the property the config experiment's failure
// detection rests on: launchd must never start or relaunch an experiment job by itself, so an
// -exp exit is a terminal event rather than one iteration of a respawn loop, and a reboot
// mid-experiment brings back only the stable set.
func TestLaunchdExperimentJobsAreNotSupervised(t *testing.T) {
	for _, label := range launchdExperimentJobs {
		t.Run(label, func(t *testing.T) {
			experiment, err := launchdJob(label, true)
			require.NoError(t, err)
			assert.NotContains(t, string(experiment), "KeepAlive")
			assert.Regexp(t, `<key>RunAtLoad</key>\s*<false/>`, string(experiment))
		})
	}
	_, err := launchdJob("com.datadoghq.procmgr", true)
	assert.Error(t, err, "the process manager must have no experiment variant")
	// Both installer daemons run the same commands: neither needs to know which one it is.
	for _, exp := range []bool{false, true} {
		installer, err := launchdJob("com.datadoghq.installer", exp)
		require.NoError(t, err)
		assert.NotContains(t, string(installer), "DD_INSTALLER_EXPERIMENT_DAEMON")
	}
}

// TestLaunchdExperimentJobsReadTheExperimentConfig pins that an experiment job reads etc-exp
// everywhere the stable job reads etc, and logs to its own file.
func TestLaunchdExperimentJobsReadTheExperimentConfig(t *testing.T) {
	for _, label := range launchdExperimentJobs {
		t.Run(label, func(t *testing.T) {
			stable, err := launchdJob(label, false)
			require.NoError(t, err)
			experiment, err := launchdJob(label, true)
			require.NoError(t, err)
			assert.NotContains(t, string(experiment), "/opt/datadog-agent/etc/")
			assert.NotContains(t, string(experiment), "<string>/opt/datadog-agent/etc</string>")
			assert.Contains(t, string(experiment), "/opt/datadog-agent/etc-exp")
			assert.Regexp(t, `<key>StandardOutPath</key>\s*<string>/opt/datadog-agent/logs/[a-z_]+-exp\.log</string>`, string(experiment))
			assert.NotContains(t, string(stable), "-exp")
		})
	}
	agent, err := launchdJob("com.datadoghq.agent", true)
	require.NoError(t, err)
	assert.Regexp(t, `<key>DD_CONFD_PATH</key>\s*<string>/opt/datadog-agent/etc-exp/conf.d</string>`, string(agent),
		"the Agent's default conf.d is under etc, so the experiment must name its own")
}

func TestLaunchdAgentAndSysprobeReadTheSameConfig(t *testing.T) {
	const etcDir = "/opt/datadog-agent/etc"
	for _, label := range []string{"com.datadoghq.agent", "com.datadoghq.sysprobe"} {
		content, err := launchdJob(label, false)
		require.NoError(t, err)
		var plist struct {
			Args []string `xml:"dict>array>string"`
		}
		require.NoError(t, xml.Unmarshal(content, &plist))
		require.GreaterOrEqual(t, len(plist.Args), 4)
		assert.Equal(t, []string{"run", "-c", etcDir}, plist.Args[1:4])
		if label == "com.datadoghq.agent" {
			require.GreaterOrEqual(t, len(plist.Args), 5)
			assert.Equal(t, "--sysprobecfgpath="+etcDir+"/system-probe.yaml", plist.Args[4],
				"the Agent loads system-probe config separately from its main config")
			// No pidfile: nothing reads it, and the Agent refuses to start when a stale one
			// names a PID that another process has since reused, which launchd's KeepAlive
			// would turn into a restart loop.
			assert.Len(t, plist.Args, 5)
			assert.NotContains(t, plist.Args, "-p")
		}
	}
}

// TestLaunchdInstallerJob pins the root installer daemon's job: it runs as root, logs next to the
// Agent's other jobs, leaves run_path to the configuration and writes its pidfile in the Agent's run
// directory, as on Linux.
func TestLaunchdInstallerJob(t *testing.T) {
	content, err := launchdJob("com.datadoghq.installer", false)
	require.NoError(t, err)
	definition := string(content)

	assert.NotContains(t, definition, "DD_RUN_PATH")
	assert.Regexp(t, `<key>StandardOutPath</key>\s*<string>/opt/datadog-agent/logs/launchd_installer.log</string>`, definition)
	assert.Regexp(t, `<key>StandardErrorPath</key>\s*<string>/opt/datadog-agent/logs/launchd_installer.log</string>`, definition)
	assert.Regexp(t, `<key>UserName</key>\s*<string>root</string>`, definition)

	var plist struct {
		Args []string `xml:"dict>array>string"`
	}
	require.NoError(t, xml.Unmarshal(content, &plist))
	assert.Equal(t, []string{"/opt/datadog-agent/embedded/bin/installer", "run", "-c", "/opt/datadog-agent/etc", "-p", "/opt/datadog-packages/run/installer.pid"}, plist.Args)

	// The experiment daemon runs the installer directly too, on the experiment configuration.
	experiment, err := launchdJob("com.datadoghq.installer", true)
	require.NoError(t, err)
	plist.Args = nil
	require.NoError(t, xml.Unmarshal(experiment, &plist))
	assert.Equal(t, []string{"/opt/datadog-agent/embedded/bin/installer", "run", "-c", "/opt/datadog-agent/etc-exp", "-p", "/opt/datadog-packages/run/installer.pid"}, plist.Args)
}

// TestLaunchdUnitSupervisorJob pins the configuration experiment's unit supervisor job: it runs the
// installer's superviseUnits package command as root, never starts at load, is kept running by
// launchd while there is an experiment to supervise or to wind down, aborts on a Go fatal error so
// launchd sees one, and has no experiment variant.
func TestLaunchdUnitSupervisorJob(t *testing.T) {
	content, err := launchdJob("com.datadoghq.supervisor", false)
	require.NoError(t, err)
	assertPropertyList(t, content)
	definition := string(content)

	assert.Contains(t, definition, "<string>com.datadoghq.supervisor</string>")
	assert.Regexp(t, `<key>RunAtLoad</key>\s*<false/>`, definition)
	// SuccessfulExit would imply RunAtLoad, and start the supervisor at boot.
	assert.Regexp(t, `<key>KeepAlive</key>\s*<dict>\s*<key>Crashed</key>\s*<true/>`, definition)
	// While the deadline or the experiment installer daemon's definition exists, launchd keeps the
	// supervisor alive, so a SIGKILL is recovered. It removes that definition last, then exits.
	assert.Regexp(t, `<key>PathState</key>\s*<dict>\s*<key>/opt/datadog-packages/run/experiment-deadline</key>\s*<true/>\s*<key>/Library/LaunchDaemons/com.datadoghq.installer-exp.plist</key>\s*<true/>\s*</dict>\s*</dict>`, definition)
	assert.NotContains(t, definition, "SuccessfulExit")
	// A Go fatal error exits with status 2, which KeepAlive Crashed does not relaunch: GOTRACEBACK=crash
	// makes it abort with SIGABRT instead.
	assert.Regexp(t, `<key>GOTRACEBACK</key>\s*<string>crash</string>`, definition)
	assert.Regexp(t, `<key>UserName</key>\s*<string>root</string>`, definition)
	assert.Regexp(t, `<key>StandardOutPath</key>\s*<string>/opt/datadog-agent/logs/launchd_supervisor.log</string>`, definition)

	var plist struct {
		Args []string `xml:"dict>array>string"`
	}
	require.NoError(t, xml.Unmarshal(content, &plist))
	assert.Equal(t, []string{"/opt/datadog-agent/embedded/bin/installer", "package-command", "datadog-agent", "superviseUnits"}, plist.Args)

	_, err = launchdJob("com.datadoghq.supervisor", true)
	assert.Error(t, err, "the supervisor must have no experiment variant")
}

// assertPropertyList checks that content is a well-formed XML property list. The repository has no
// plist decoder, and pulling one in for a structural check would be a dependency for one
// assertion; launchd will refuse a definition that is not well-formed XML rooted at <plist>, which
// is what this catches.
func assertPropertyList(t *testing.T, content []byte) {
	t.Helper()

	decoder := xml.NewDecoder(bytes.NewReader(content))
	var root string
	for {
		token, err := decoder.Token()
		if err == io.EOF {
			break
		}
		require.NoError(t, err, "definition is not well-formed XML")
		if start, ok := token.(xml.StartElement); ok && root == "" {
			root = start.Name.Local
		}
	}
	assert.Equal(t, "plist", root, "definition is not rooted at <plist>")
}

func TestDarwinProcmgrProcessesAreInert(t *testing.T) {
	for _, process := range units.Fields(darwinunits.Procmgr) {
		t.Run(process.ServiceName(false), func(t *testing.T) {
			content, err := process.Content(units.PackageTypeDMG, false)
			require.NoError(t, err)
			require.NotEmpty(t, content)
			text := string(content)
			assert.Contains(t, text, "auto_start: false")
			assert.Contains(t, text, "/opt/datadog-agent/embedded/bin/")
			assert.NotContains(t, text, "{{", "a template action was left unrendered")
			assert.NotContains(t, text, "__", "an install-time placeholder would never be replaced on macOS")
			assert.NotContains(t, text, ".exe")
			assert.NotRegexp(t, `[A-Za-z]:\\`, text, "a Windows drive path")
		})
	}
}
