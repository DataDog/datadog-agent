// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package diagnostics

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"
)

const (
	journalMaxLines = 20000
	// commandOutputMaxBytes caps what a single command can pull over SSH into memory.
	commandOutputMaxBytes = 10 << 20
	// commandTimeout keeps a wedged daemon or procmgr RPC from stalling the test's teardown.
	commandTimeout = "60"
	// journalClockSkewMargin covers the clock difference between the test runner and the VM,
	// since journalctl --since is evaluated with the VM's clock.
	journalClockSkewMargin = 2 * time.Minute

	varLogDatadogDir       = "/var/log/datadog"
	varLogDatadogMaxFileKB = 20 << 10
	packagesRunDir         = "/opt/datadog-packages/run"
	packagesRunMaxFileKB   = 64
	remoteArchiveDir       = "/tmp"
)

// procmgrCLICandidates are the dd-procmgr locations of an OCI install, then of a deb/rpm install.
var procmgrCLICandidates = []string{
	"/opt/datadog-packages/datadog-agent/stable/embedded/bin/dd-procmgr",
	"/opt/datadog-agent/embedded/bin/dd-procmgr",
}

type archiveStep struct {
	file      string
	sourceDir string
	maxFileKB int
}

// CollectLinux collects the systemd journal and state of the datadog units, /var/log/datadog,
// /opt/datadog-packages/run, the dd-procmgr view of the supervised processes and the installer
// daemon state.
func CollectLinux(host remoteExecutor, outputDir string, since time.Time, logf Logf) error {
	errs := []error{runCommandSteps(host, outputDir, linuxCommandSteps(since), logf)}
	for _, step := range linuxArchiveSteps() {
		if err := collectArchive(host, outputDir, step); err != nil {
			logf("diagnostics: %s: %v", step.file, err)
			errs = append(errs, fmt.Errorf("%s: %w", step.file, err))
		}
	}
	if err := collectProcmgr(host, outputDir, logf); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func linuxCommandSteps(since time.Time) []commandStep {
	journalSince := ""
	if !since.IsZero() {
		journalSince = fmt.Sprintf(" --since @%d", since.Add(-journalClockSkewMargin).Unix())
	}
	return []commandStep{
		{file: "systemctl-list-units.txt", command: sudoShell(`systemctl list-units --all --no-pager "datadog*"`)},
		{file: "systemctl-status.txt", command: sudoShell(`systemctl status --all --no-pager --full "datadog*"`)},
		{file: "journalctl-datadog.log", command: sudoShell(fmt.Sprintf(`journalctl --no-pager -o short-precise -u "datadog*"%s -n %d`, journalSince, journalMaxLines))},
		{file: "opt-datadog-packages-run.ls.txt", command: sudoShell("ls -laR " + packagesRunDir)},
		{file: "installer-status.txt", command: sudoShell(installerCommand("status --json"))},
		{file: "installer-rc-status.txt", command: sudoShell(installerCommand("daemon rc-status"))},
	}
}

func linuxArchiveSteps() []archiveStep {
	return []archiveStep{
		{file: "var-log-datadog.tar.gz", sourceDir: varLogDatadogDir, maxFileKB: varLogDatadogMaxFileKB},
		{file: "opt-datadog-packages-run.tar.gz", sourceDir: packagesRunDir, maxFileKB: packagesRunMaxFileKB},
	}
}

// installerCommand falls back to the installer bundled in datadog-agent, for agent versions whose
// datadog-installer binary lacks the subcommand or is absent.
func installerCommand(args string) string {
	return fmt.Sprintf("datadog-installer %[1]s || DD_BUNDLED_AGENT=installer datadog-agent %[1]s", args)
}

// sudoShell runs script as root through sh, bounded in time and output size, and exits with the
// script's status (124 when the timeout kills it). script must not contain single quotes.
func sudoShell(script string) string {
	return boundedSudoShell(script, commandOutputMaxBytes)
}

// boundedSudoShell bounds the output through a temp file rather than a pipe into head: a pipeline
// exits with head's status, and pipefail is not POSIX, while the login shell is not always bash.
func boundedSudoShell(script string, maxBytes int) string {
	return fmt.Sprintf(
		`(out=$(mktemp) || exit 1; sudo timeout %s sh -c '%s' >"$out" 2>&1; status=$?; head -c %d "$out"; rm -f "$out"; exit $status)`,
		commandTimeout, script, maxBytes,
	)
}

// collectArchive packs the regular files of sourceDir smaller than maxFileKB into a tarball on the
// host, downloads it, then removes the remote copy.
func collectArchive(host remoteExecutor, outputDir string, step archiveStep) error {
	remotePath := remoteArchiveDir + "/e2e-diagnostics-" + step.file
	output, err := host.Execute(archiveCommand(step, remotePath))
	if err != nil {
		return fmt.Errorf("archiving %s: %w, output: %s", step.sourceDir, err, output)
	}
	getErr := host.GetFile(remotePath, filepath.Join(outputDir, step.file))
	_, rmErr := host.Execute("sudo rm -f " + remotePath)
	return errors.Join(getErr, rmErr)
}

// archiveCommand uses find's k unit on purpose: find rounds sizes up to whole units, so
// "-size -1M" would only match empty files.
func archiveCommand(step archiveStep, remotePath string) string {
	return sudoShell(fmt.Sprintf(
		"find %s -type f -size -%dk -print0 2>/dev/null | tar -czf %s --null -T - && chmod 644 %s",
		step.sourceDir, step.maxFileKB, remotePath, remotePath,
	))
}

func collectProcmgr(host remoteExecutor, outputDir string, logf Logf) error {
	cli, found := findProcmgrCLI(host)
	if !found {
		logf("diagnostics: dd-procmgr not found in %s, skipping procmgr state", strings.Join(procmgrCLICandidates, ", "))
		return nil
	}
	listStep := commandStep{file: "procmgr-list.txt", command: procmgrCommand(cli, "list --json")}
	listOutput, err := runCommandStep(host, outputDir, listStep)
	if err != nil {
		logf("diagnostics: %s: %v", listStep.file, err)
		return fmt.Errorf("%s: %w", listStep.file, err)
	}
	names, err := procmgrProcessNames(listOutput)
	if err != nil {
		logf("diagnostics: %v", err)
		return err
	}
	return runCommandSteps(host, outputDir, procmgrDescribeSteps(cli, names), logf)
}

func findProcmgrCLI(host remoteExecutor) (string, bool) {
	for _, cli := range procmgrCLICandidates {
		if _, err := host.Execute("test -x " + cli); err == nil {
			return cli, true
		}
	}
	return "", false
}

// procmgrCommand runs the CLI as dd-agent, the only user dd-procmgrd accepts on its socket.
// Its output is not merged with stderr so that it stays parseable JSON.
func procmgrCommand(cli, args string) string {
	return fmt.Sprintf("sudo -u dd-agent timeout %s %s %s", commandTimeout, cli, args)
}

func procmgrDescribeSteps(cli string, names []string) []commandStep {
	steps := make([]commandStep, 0, len(names))
	for _, name := range names {
		steps = append(steps, commandStep{
			file:    "procmgr-describe-" + sanitizeFileName(name) + ".txt",
			command: procmgrCommand(cli, "describe "+shellQuote(name)+" --json"),
		})
	}
	return steps
}

func procmgrProcessNames(listOutput string) ([]string, error) {
	var processes []struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(listOutput)), &processes); err != nil {
		return nil, fmt.Errorf("parsing dd-procmgr list output: %w", err)
	}
	names := make([]string, 0, len(processes))
	for _, process := range processes {
		if process.Name != "" {
			names = append(names, process.Name)
		}
	}
	return names, nil
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func sanitizeFileName(name string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			return r
		default:
			return '_'
		}
	}, name)
}
