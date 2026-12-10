// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package diagnostics

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/cenkalti/backoff/v7"

	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/components"
	windowscommon "github.com/DataDog/datadog-agent/test/new-e2e/tests/windows/common"
)

const (
	// WERDumpFolder is where windowscommon.EnableWERGlobalDumps is pointed by the Windows installer
	// suites. FleetSuite does not enable WER dumps, so on its hosts the folder normally does not exist.
	WERDumpFolder = `C:\dumps`
	// WERDumpWaitTimeout gives WER time to finish writing full dumps (DumpType=2).
	WERDumpWaitTimeout = 30 * time.Second

	werReportArchiveDir       = `C:\ProgramData\Microsoft\Windows\WER\ReportArchive`
	werPowerShellReportPrefix = "AppCrash_powershell.exe"
	installerTmpDir           = "C:/ProgramData/Datadog/Installer/tmp"
	windowsInstallerCLI       = `C:\Program Files\Datadog\Datadog Agent\bin\datadog-installer.exe`
)

// EventLogNames are the event logs exported on failure.
var EventLogNames = []string{"System", "Application"}

// CollectWindows exports the event logs, downloads the agent logs, the installer tmp logs, the
// PowerShell WER reports and any WER dumps already in WERDumpFolder, and saves the installer daemon
// state. It does not wait for WER dumps: without EnableWERGlobalDumps none are written there.
func CollectWindows(host *components.RemoteHost, outputDir string, logf Logf) error {
	errs := []error{
		ExportEventLogs(host, outputDir, logf),
		CollectAgentLogs(host, outputDir, logf),
		CollectInstallerTmpLogs(host, outputDir, logf),
		CollectPowerShellWERReports(host, outputDir),
		collectExistingWERDumps(host, outputDir, logf),
		runCommandSteps(host, outputDir, windowsCommandSteps(), logf),
	}
	return errors.Join(errs...)
}

func windowsCommandSteps() []commandStep {
	return []commandStep{
		{file: "installer-status.txt", command: windowsInstallerCommand("status --json")},
		{file: "installer-rc-status.txt", command: windowsInstallerCommand("daemon rc-status")},
	}
}

func windowsInstallerCommand(args string) string {
	return fmt.Sprintf(`& "%s" %s 2>&1 | Out-String -Width 4096`, windowsInstallerCLI, args)
}

// ExportEventLogs exports each of EventLogNames to <name>.evtx in outputDir and logs its errors
// and warnings.
func ExportEventLogs(host *components.RemoteHost, outputDir string, logf Logf) error {
	var errs []error
	for _, logName := range EventLogNames {
		logf("Exporting %s event log", logName)
		if err := windowscommon.ExportEventLog(host, logName, filepath.Join(outputDir, logName+".evtx")); err != nil {
			errs = append(errs, fmt.Errorf("exporting %s event log: %w", logName, err))
		}
		out, err := windowscommon.GetEventLogErrorsAndWarnings(host, logName)
		if err != nil {
			errs = append(errs, fmt.Errorf("getting errors and warnings from %s event log: %w", logName, err))
			continue
		}
		if out != "" {
			logf("Errors and warnings from %s event log:\n%s", logName, out)
		}
	}
	return errors.Join(errs...)
}

// CollectAgentLogs downloads every file and directory of the agent logs folder into outputDir.
func CollectAgentLogs(host *components.RemoteHost, outputDir string, logf Logf) error {
	logf("Collecting agent logs")
	logsFolder, err := host.GetLogsFolder()
	if err != nil {
		return fmt.Errorf("getting logs folder: %w", err)
	}
	entries, err := host.ReadDir(logsFolder)
	if err != nil {
		return fmt.Errorf("reading log folder: %w", err)
	}
	var errs []error
	for _, entry := range entries {
		sourcePath := filepath.Join(logsFolder, entry.Name())
		destPath := filepath.Join(outputDir, entry.Name())
		if entry.IsDir() {
			logf("Found log directory: %s", entry.Name())
			err = host.GetFolder(sourcePath, destPath)
		} else {
			logf("Found log file: %s", entry.Name())
			err = host.GetFile(sourcePath, destPath)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("downloading %s: %w", entry.Name(), err))
		}
	}
	return errors.Join(errs...)
}

type remoteFileReader interface {
	ReadDir(path string) ([]fs.DirEntry, error)
	GetFile(src string, dst string) error
}

// CollectInstallerTmpLogs downloads the files of the datadog-agent* directories the installer
// leaves in its tmp folder (MSI and setup logs) into one subdirectory of outputDir per tmp
// directory. The installer reuses the same log names in each of them, and they persist across the
// tests of a suite, so a flat layout would let an earlier test's log overwrite the failing test's.
// base_suite.go still uses the flat layout; T3 switches it to this function.
func CollectInstallerTmpLogs(host remoteFileReader, outputDir string, logf Logf) error {
	logf("Collecting installer logs")
	tmpEntries, err := host.ReadDir(installerTmpDir)
	if err != nil {
		return fmt.Errorf("reading tmp folder: %w", err)
	}
	var errs []error
	for _, entry := range tmpEntries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), "datadog-agent") {
			continue
		}
		logsFolder := filepath.Join(installerTmpDir, entry.Name())
		logEntries, err := host.ReadDir(logsFolder)
		if err != nil {
			errs = append(errs, fmt.Errorf("reading logs folder %s: %w", logsFolder, err))
			continue
		}
		destDir := filepath.Join(outputDir, entry.Name())
		if err := os.MkdirAll(destDir, 0755); err != nil {
			errs = append(errs, fmt.Errorf("creating %s: %w", destDir, err))
			continue
		}
		for _, log := range logEntries {
			logf("Found log file: %s/%s", entry.Name(), log.Name())
			if err := host.GetFile(filepath.Join(logsFolder, log.Name()), filepath.Join(destDir, log.Name())); err != nil {
				errs = append(errs, fmt.Errorf("downloading %s/%s: %w", entry.Name(), log.Name(), err))
			}
		}
	}
	return errors.Join(errs...)
}

// CollectPowerShellWERReports copies the files of the PowerShell crash reports in the WER
// ReportArchive into outputDir. A missing archive and individual copy failures are ignored.
func CollectPowerShellWERReports(host *components.RemoteHost, outputDir string) error {
	entries, err := host.ReadDir(werReportArchiveDir)
	if err != nil {
		return nil
	}
	for _, e := range entries {
		if !e.IsDir() || !strings.HasPrefix(strings.ToLower(e.Name()), strings.ToLower(werPowerShellReportPrefix)) {
			continue
		}
		dir := filepath.Join(werReportArchiveDir, e.Name())
		files, err := host.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, f := range files {
			if f.IsDir() {
				continue
			}
			_ = host.GetFile(filepath.Join(dir, f.Name()), filepath.Join(outputDir, werReportFileName(e.Name(), f.Name())))
		}
	}
	return nil
}

func werReportFileName(reportDir, file string) string {
	return fmt.Sprintf("WER_%s_%s", reportDir, file)
}

// WaitForWERDumps polls dumpFolder until it holds a .dmp file or timeout elapses.
func WaitForWERDumps(ctx context.Context, host *components.RemoteHost, dumpFolder string, timeout time.Duration) {
	_, _ = backoff.Retry(ctx, func() (struct{}, error) {
		entries, _ := host.ReadDir(dumpFolder)
		if hasDumpFile(entries) {
			return struct{}{}, nil
		}
		return struct{}{}, errors.New("no dump yet")
	}, backoff.WithBackOff(backoff.NewConstantBackOff(time.Second)), backoff.WithMaxElapsedTime(timeout))
}

func hasDumpFile(entries []fs.DirEntry) bool {
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(strings.ToLower(e.Name()), ".dmp") {
			return true
		}
	}
	return false
}

// DownloadWERDumps downloads every dump of dumpFolder into outputDir and splits them into the
// dumps that should fail a test and those from windowscommon.DefaultIgnoredCrashDumpImages.
func DownloadWERDumps(host *components.RemoteHost, dumpFolder, outputDir string) (failing, ignored []windowscommon.DownloadedWERDump, err error) {
	dumps, err := windowscommon.DownloadAllWERDumps(host, dumpFolder, outputDir)
	failing, ignored = windowscommon.PartitionDownloadedWERDumps(dumps, windowscommon.DefaultIgnoredCrashDumpImages)
	return failing, ignored, err
}

// LogWERDumps logs the downloaded dumps, ignored ones first.
func LogWERDumps(failing, ignored []windowscommon.DownloadedWERDump, logf Logf) {
	if len(ignored) > 0 {
		logf("Ignoring %d crash dumps from known-noisy processes:", len(ignored))
		for _, dump := range ignored {
			logf("  %s -> %s", dump.Source.FileName, dump.LocalPath)
		}
	}
	if len(failing) > 0 {
		logf("Found unexpected crash dumps:")
		for _, dump := range failing {
			logf("  %s -> %s", dump.Source.FileName, dump.LocalPath)
		}
	}
}

func collectExistingWERDumps(host *components.RemoteHost, outputDir string, logf Logf) error {
	if exists, err := host.FileExists(WERDumpFolder); err != nil || !exists {
		return nil
	}
	failing, ignored, err := DownloadWERDumps(host, WERDumpFolder, outputDir)
	LogWERDumps(failing, ignored, logf)
	if err != nil {
		return fmt.Errorf("downloading crash dumps: %w", err)
	}
	return nil
}
