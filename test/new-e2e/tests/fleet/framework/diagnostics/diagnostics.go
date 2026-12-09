// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package diagnostics collects installer and agent diagnostics from a remote host when a fleet e2e
// test fails. Every collection step is best-effort: a step that fails is logged and the next one
// runs, so a broken host never hides the original test failure.
package diagnostics

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	e2eos "github.com/DataDog/datadog-agent/test/e2e-framework/components/os"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/components"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/utils/common"
	"github.com/DataDog/datadog-agent/test/e2e-framework/testing/utils/e2e/client"
)

// outputSubdir keeps the collected files apart from what e2e.BaseSuite.AfterTest writes to the
// same per-test directory (the agent flare, when the environment has an Agent component).
const outputSubdir = "fleet-diagnostics"

// Logf matches testing.T.Logf.
type Logf func(format string, args ...any)

type remoteExecutor interface {
	Execute(command string, options ...client.ExecuteOption) (string, error)
	GetFile(src string, dst string) error
}

// OutputDir returns the directory the diagnostics of testName are written to. It sits inside the
// per-test directory e2e.BaseSuite.AfterTest creates for a failed test.
func OutputDir(sessionOutputDir, testName string) string {
	return filepath.Join(sessionOutputDir, common.SanitizeDirectoryName(testName), outputSubdir)
}

// Collect writes the diagnostics of host to outputDir, choosing the collector by the host's OS
// family. since bounds the time-ranged sources (the journal) to the test's lifetime. It never
// panics; the returned error lists every step that failed.
func Collect(host *components.RemoteHost, outputDir string, since time.Time, logf Logf) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = errors.Join(err, fmt.Errorf("diagnostics collection panicked: %v", r))
		}
	}()
	if host == nil {
		return errors.New("no remote host to collect diagnostics from")
	}
	if err := os.MkdirAll(outputDir, 0755); err != nil {
		return fmt.Errorf("creating diagnostics output dir: %w", err)
	}
	logf("Collecting fleet diagnostics into %s", outputDir)
	switch host.OSFamily {
	case e2eos.LinuxFamily:
		return CollectLinux(host, outputDir, since, logf)
	case e2eos.WindowsFamily:
		return CollectWindows(host, outputDir, logf)
	default:
		return fmt.Errorf("no diagnostics collector for OS family %v", host.OSFamily)
	}
}

// commandStep runs a remote command and saves its combined output as file in the output dir.
type commandStep struct {
	file    string
	command string
}

func runCommandSteps(host remoteExecutor, outputDir string, steps []commandStep, logf Logf) error {
	var errs []error
	for _, step := range steps {
		if _, err := runCommandStep(host, outputDir, step); err != nil {
			logf("diagnostics: %s: %v", step.file, err)
			errs = append(errs, fmt.Errorf("%s: %w", step.file, err))
		}
	}
	return errors.Join(errs...)
}

// runCommandStep returns the command output so that callers can parse it; the saved file is
// prefixed with the command line.
func runCommandStep(host remoteExecutor, outputDir string, step commandStep) (string, error) {
	output, execErr := host.Execute(step.command)
	content := "$ " + step.command + "\n" + output
	if execErr != nil {
		content += "\n\n# command failed: " + execErr.Error() + "\n"
	}
	if err := os.WriteFile(filepath.Join(outputDir, step.file), []byte(content), 0644); err != nil {
		return output, errors.Join(execErr, err)
	}
	return output, execErr
}
