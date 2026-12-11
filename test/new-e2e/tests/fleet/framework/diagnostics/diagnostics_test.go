// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package diagnostics

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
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

var sudoShellScript = regexp.MustCompile(`sudo timeout 60 sh -c '([^']*)' >"\$out" 2>&1`)

func TestLinuxCommandStepsAreBoundedAndQuotable(t *testing.T) {
	steps := linuxCommandSteps(time.Unix(1_700_000_000, 0))

	files := map[string]bool{}
	for _, step := range steps {
		assert.False(t, files[step.file], "duplicate output file %s", step.file)
		files[step.file] = true
		assert.True(t, strings.HasPrefix(step.command, "(out=$(mktemp) || exit 1; "), step.command)
		assert.Contains(t, step.command, `head -c 10485760 "$out"`)
		assert.True(t, strings.HasSuffix(step.command, "exit $status)"), step.command)
		assert.Regexp(t, sudoShellScript, step.command)
		assert.Equal(t, 2, strings.Count(step.command, "'"), "the script is wrapped in single quotes: %s", step.command)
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

// shellHost runs commands with the local /bin/sh, the way the remote login shell runs them, with
// a fake sudo first on a PATH that leaves out any Agent installed on the machine running the test. Like the SSH executor, it returns the output inside the error when the
// command exits non-zero.
type shellHost struct {
	binDir string
	tmpDir string
}

const (
	passthroughSudo = `[ "$1" = timeout ] && shift 2; exec "$@"`
	// expiringSudo runs the command, then exits like timeout does when it kills it.
	expiringSudo = `[ "$1" = timeout ] && shift 2; "$@"; exit 124`
)

func newShellHost(t *testing.T, sudoScript string) *shellHost {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("needs a POSIX /bin/sh, like the Linux hosts these commands run on")
	}
	h := &shellHost{binDir: t.TempDir(), tmpDir: t.TempDir()}
	require.NoError(t, os.WriteFile(filepath.Join(h.binDir, "sudo"), []byte("#!/bin/sh\n"+sudoScript+"\n"), 0755))
	return h
}

func (h *shellHost) Execute(command string, _ ...client.ExecuteOption) (string, error) {
	cmd := exec.Command("/bin/sh", "-c", command)
	cmd.Env = []string{"PATH=" + h.binDir + ":/usr/bin:/bin", "TMPDIR=" + h.tmpDir}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("%s: %w", out, err)
	}
	return string(out), nil
}

func (h *shellHost) GetFile(src string, dst string) error {
	content, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	return os.WriteFile(dst, content, 0644)
}

func TestSudoShellKeepsTheOutputOfASuccessfulScript(t *testing.T) {
	host := newShellHost(t, passthroughSudo)

	out, err := host.Execute(sudoShell("echo ok"))

	require.NoError(t, err)
	assert.Equal(t, "ok\n", out)
	assert.Empty(t, listDir(t, host.tmpDir), "the temp output file is removed")
}

func TestSudoShellReportsTheScriptExitStatus(t *testing.T) {
	host := newShellHost(t, passthroughSudo)

	_, err := host.Execute(sudoShell(installerCommand("daemon rc-status")))

	require.Error(t, err)
	assert.Contains(t, err.Error(), "exit status 127")
	assert.Contains(t, err.Error(), "datadog-agent")
	assert.Empty(t, listDir(t, host.tmpDir), "the temp output file is removed")
}

func TestSudoShellReportsTheTimeoutExit(t *testing.T) {
	host := newShellHost(t, expiringSudo)

	_, err := host.Execute(sudoShell("echo partial"))

	require.Error(t, err)
	assert.Contains(t, err.Error(), "exit status 124")
	assert.Contains(t, err.Error(), "partial")
}

func TestSudoShellBoundsTheOutputAndKeepsTheStatus(t *testing.T) {
	host := newShellHost(t, passthroughSudo)

	_, err := host.Execute(boundedSudoShell("printf 0123456789; exit 3", 4))

	require.Error(t, err)
	assert.True(t, strings.HasPrefix(err.Error(), "0123: "), err.Error())
	assert.Contains(t, err.Error(), "exit status 3")
}

func TestCollectArchiveKeepsOnlyTheSmallFiles(t *testing.T) {
	host := newShellHost(t, passthroughSudo)
	sourceDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(sourceDir, "small.log"), []byte("small"), 0644))
	require.NoError(t, os.WriteFile(filepath.Join(sourceDir, "big.log"), make([]byte, 8<<10), 0644))
	outputDir := t.TempDir()

	err := collectArchive(host, outputDir, archiveStep{file: "logs.tar.gz", sourceDir: sourceDir, maxFileKB: 4})

	require.NoError(t, err)
	listing, err := exec.Command("tar", "-tzf", filepath.Join(outputDir, "logs.tar.gz")).CombinedOutput()
	require.NoError(t, err, string(listing))
	assert.Contains(t, string(listing), "small.log")
	assert.NotContains(t, string(listing), "big.log")
}

func TestArchiveCommandFailsWhenTarCannotWrite(t *testing.T) {
	host := newShellHost(t, passthroughSudo)
	step := archiveStep{file: "logs.tar.gz", sourceDir: t.TempDir(), maxFileKB: 4}

	_, err := host.Execute(archiveCommand(step, filepath.Join(t.TempDir(), "missing", "logs.tar.gz")))

	require.Error(t, err)
	assert.Contains(t, err.Error(), "exit status")
}

func TestArchiveCommandUsesKilobyteSizeBound(t *testing.T) {
	cmd := archiveCommand(archiveStep{file: "f.tar.gz", sourceDir: "/var/log/datadog", maxFileKB: 20480}, "/tmp/x.tar.gz")
	assert.Contains(t, cmd, "find /var/log/datadog -type f -size -20480k -print0")
	assert.Contains(t, cmd, "tar -czf /tmp/x.tar.gz --null -T - && chmod 644 /tmp/x.tar.gz")
}

func TestCollectLinuxWritesEveryFileWithoutProcmgr(t *testing.T) {
	host := newFakeHost()
	// The real Execute returns no output on error and puts the output in the error.
	host.responses[findStep(t, linuxCommandSteps(time.Time{}), "installer-rc-status.txt").command] = fakeResponse{
		err: errors.New("sh: datadog-installer: not found: exit status 127"),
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
	assert.Contains(t, string(rcStatus), "# command failed: sh: datadog-installer: not found: exit status 127")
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

type fakeDirEntry struct {
	name  string
	isDir bool
}

func (e fakeDirEntry) Name() string               { return e.name }
func (e fakeDirEntry) IsDir() bool                { return e.isDir }
func (e fakeDirEntry) Type() fs.FileMode          { return 0 }
func (e fakeDirEntry) Info() (fs.FileInfo, error) { return nil, errors.New("not implemented") }

type fakeFileReader struct {
	dirs map[string][]fs.DirEntry
}

func (r fakeFileReader) ReadDir(path string) ([]fs.DirEntry, error) {
	entries, ok := r.dirs[path]
	if !ok {
		return nil, fs.ErrNotExist
	}
	return entries, nil
}

func (r fakeFileReader) GetFile(src string, dst string) error {
	return os.WriteFile(dst, []byte(src), 0644)
}

func TestCollectInstallerTmpLogsKeepsEachTmpDirApart(t *testing.T) {
	host := fakeFileReader{dirs: map[string][]fs.DirEntry{
		installerTmpDir: {
			fakeDirEntry{name: "datadog-agent-111", isDir: true},
			fakeDirEntry{name: "datadog-agent-222", isDir: true},
			fakeDirEntry{name: "other-333", isDir: true},
			fakeDirEntry{name: "datadog-agent.lock"},
		},
		filepath.Join(installerTmpDir, "datadog-agent-111"): {fakeDirEntry{name: "setup_agent.log"}},
		filepath.Join(installerTmpDir, "datadog-agent-222"): {fakeDirEntry{name: "setup_agent.log"}},
	}}
	outputDir := t.TempDir()

	require.NoError(t, CollectInstallerTmpLogs(host, outputDir, noLog))

	assert.ElementsMatch(t, []string{"datadog-agent-111", "datadog-agent-222"}, listDir(t, outputDir))
	for _, dir := range []string{"datadog-agent-111", "datadog-agent-222"} {
		content, err := os.ReadFile(filepath.Join(outputDir, dir, "setup_agent.log"))
		require.NoError(t, err)
		assert.Equal(t, filepath.Join(installerTmpDir, dir, "setup_agent.log"), string(content))
	}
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
