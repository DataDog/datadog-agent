// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package diagnostics

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/utils/e2e/client"
)

type fakeHost struct {
	responses map[string]fakeResponse
	executed  []string
	fetched   map[string]string
}

type fakeResponse struct {
	output string
	err    error
}

func newFakeHost() *fakeHost {
	return &fakeHost{responses: map[string]fakeResponse{}, fetched: map[string]string{}}
}

func (h *fakeHost) Execute(command string, _ ...client.ExecuteOption) (string, error) {
	h.executed = append(h.executed, command)
	if r, ok := h.responses[command]; ok {
		return r.output, r.err
	}
	if strings.HasPrefix(command, "test -x ") {
		return "", errors.New("exit status 1")
	}
	return "output of " + command, nil
}

func (h *fakeHost) GetFile(src string, dst string) error {
	h.fetched[src] = dst
	return os.WriteFile(dst, []byte("archive"), 0644)
}

func noLog(string, ...any) {}

func TestOutputDirIsInsideTheBaseSuitePerTestDir(t *testing.T) {
	assert.Equal(t,
		filepath.Join("/session", "TestUpgradeAgent", "fleet-diagnostics"),
		OutputDir("/session", "TestUpgradeAgent"),
	)
}

func TestLinuxCommandStepsAreBoundedAndQuotable(t *testing.T) {
	steps := linuxCommandSteps(time.Unix(1_700_000_000, 0))

	files := map[string]bool{}
	for _, step := range steps {
		assert.False(t, files[step.file], "duplicate output file %s", step.file)
		files[step.file] = true
		assert.True(t, strings.HasPrefix(step.command, "sudo timeout "), step.command)
		assert.True(t, strings.HasSuffix(step.command, "| head -c 10485760"), step.command)
		script := strings.TrimSuffix(strings.TrimPrefix(step.command, "sudo timeout 60 sh -c '"), "' 2>&1 | head -c 10485760")
		assert.NotContains(t, script, "'", "the script is wrapped in single quotes: %s", step.command)
	}
	assert.Equal(t, map[string]bool{
		"systemctl-list-units.txt":        true,
		"systemctl-status.txt":            true,
		"journalctl-datadog.log":          true,
		"opt-datadog-packages-run.ls.txt": true,
		"installer-status.txt":            true,
		"installer-rc-status.txt":         true,
	}, files)
}

func TestJournalIsBoundedByTestStartMinusSkewMargin(t *testing.T) {
	start := time.Unix(1_700_000_000, 0)
	journal := findStep(t, linuxCommandSteps(start), "journalctl-datadog.log")
	assert.Contains(t, journal.command, `-u "datadog*" --since @1699999880 -n 20000`)

	journal = findStep(t, linuxCommandSteps(time.Time{}), "journalctl-datadog.log")
	assert.NotContains(t, journal.command, "--since")
	assert.Contains(t, journal.command, "-n 20000")
}

func TestInstallerCommandsFallBackToTheBundledInstaller(t *testing.T) {
	steps := linuxCommandSteps(time.Time{})
	assert.Contains(t, findStep(t, steps, "installer-rc-status.txt").command,
		"datadog-installer daemon rc-status || DD_BUNDLED_AGENT=installer datadog-agent daemon rc-status")
	assert.Contains(t, findStep(t, steps, "installer-status.txt").command,
		"datadog-installer status --json || DD_BUNDLED_AGENT=installer datadog-agent status --json")
}

func TestArchiveCommandUsesKilobyteSizeBound(t *testing.T) {
	cmd := archiveCommand(archiveStep{file: "f.tar.gz", sourceDir: "/var/log/datadog", maxFileKB: 20480}, "/tmp/x.tar.gz")
	assert.Contains(t, cmd, "find /var/log/datadog -type f -size -20480k -print0")
	assert.Contains(t, cmd, "tar -czf /tmp/x.tar.gz --null -T - && chmod 644 /tmp/x.tar.gz")
}

func TestCollectLinuxWritesEveryFileWithoutProcmgr(t *testing.T) {
	host := newFakeHost()
	host.responses[findStep(t, linuxCommandSteps(time.Time{}), "installer-rc-status.txt").command] = fakeResponse{
		output: "sh: datadog-installer: not found", err: errors.New("exit status 127"),
	}
	outputDir := t.TempDir()

	err := CollectLinux(host, outputDir, time.Time{}, noLog)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "installer-rc-status.txt")
	assert.ElementsMatch(t, []string{
		"systemctl-list-units.txt",
		"systemctl-status.txt",
		"journalctl-datadog.log",
		"opt-datadog-packages-run.ls.txt",
		"installer-status.txt",
		"installer-rc-status.txt",
		"var-log-datadog.tar.gz",
		"opt-datadog-packages-run.tar.gz",
	}, listDir(t, outputDir))
	rcStatus, readErr := os.ReadFile(filepath.Join(outputDir, "installer-rc-status.txt"))
	require.NoError(t, readErr)
	assert.Contains(t, string(rcStatus), "datadog-installer: not found")
	assert.Contains(t, string(rcStatus), "# command failed: exit status 127")
	assert.Contains(t, host.executed, "sudo rm -f /tmp/e2e-diagnostics-var-log-datadog.tar.gz")
	assert.Contains(t, host.executed, "sudo rm -f /tmp/e2e-diagnostics-opt-datadog-packages-run.tar.gz")
}

func TestCollectLinuxDescribesEveryProcmgrProcess(t *testing.T) {
	host := newFakeHost()
	cli := procmgrCLICandidates[1]
	host.responses["test -x "+cli] = fakeResponse{}
	host.responses[procmgrCommand(cli, "list --json")] = fakeResponse{
		output: `[{"name":"datadog-agent-trace"},{"name":"ddot"}]`,
	}
	outputDir := t.TempDir()

	require.NoError(t, CollectLinux(host, outputDir, time.Time{}, noLog))

	files := listDir(t, outputDir)
	assert.Contains(t, files, "procmgr-list.txt")
	assert.Contains(t, files, "procmgr-describe-datadog-agent-trace.txt")
	assert.Contains(t, files, "procmgr-describe-ddot.txt")
	assert.Contains(t, host.executed, "sudo -u dd-agent timeout 60 "+cli+" describe 'ddot' --json")
}

func TestCollectLinuxReportsUnparseableProcmgrList(t *testing.T) {
	host := newFakeHost()
	cli := procmgrCLICandidates[0]
	host.responses["test -x "+cli] = fakeResponse{}
	host.responses[procmgrCommand(cli, "list --json")] = fakeResponse{output: "connection refused"}

	err := CollectLinux(host, t.TempDir(), time.Time{}, noLog)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "parsing dd-procmgr list output")
}

func TestProcmgrDescribeFileNamesAreSanitized(t *testing.T) {
	steps := procmgrDescribeSteps("/cli", []string{"a/b c", "it's"})
	assert.Equal(t, "procmgr-describe-a_b_c.txt", steps[0].file)
	assert.Equal(t, "procmgr-describe-it_s.txt", steps[1].file)
	assert.Equal(t, `sudo -u dd-agent timeout 60 /cli describe 'it'\''s' --json`, steps[1].command)
}

func TestWindowsCommandStepsQueryTheInstallerDaemon(t *testing.T) {
	steps := windowsCommandSteps()
	assert.Equal(t, `& "C:\Program Files\Datadog\Datadog Agent\bin\datadog-installer.exe" daemon rc-status 2>&1 | Out-String -Width 4096`,
		findStep(t, steps, "installer-rc-status.txt").command)
	assert.Equal(t, `& "C:\Program Files\Datadog\Datadog Agent\bin\datadog-installer.exe" status --json 2>&1 | Out-String -Width 4096`,
		findStep(t, steps, "installer-status.txt").command)
}

func TestWERReportFileNameKeepsTheBaseSuiteLayout(t *testing.T) {
	assert.Equal(t, "WER_AppCrash_powershell.exe_123_Report.wer", werReportFileName("AppCrash_powershell.exe_123", "Report.wer"))
}

func findStep(t *testing.T, steps []commandStep, file string) commandStep {
	t.Helper()
	for _, step := range steps {
		if step.file == file {
			return step
		}
	}
	require.FailNow(t, "no step writes "+file)
	return commandStep{}
}

func listDir(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}
