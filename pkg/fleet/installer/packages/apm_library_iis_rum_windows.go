// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build windows

package packages

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"

	"github.com/DataDog/datadog-agent/pkg/fleet/installer/paths"
	"github.com/DataDog/datadog-agent/pkg/fleet/installer/telemetry"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// No postPromoteExperiment: the IIS module already points at the experiment
// version directory, which becomes the stable one.
var apmLibraryIISRumPackage = hooks{
	postInstall:         postInstallAPMLibraryIISRum,
	preRemove:           preRemoveAPMLibraryIISRum,
	postStartExperiment: postStartExperimentAPMLibraryIISRum,
	preStopExperiment:   preStopExperimentAPMLibraryIISRum,
}

const (
	packageAPMLibraryIISRum = "datadog-apm-library-iis-rum"
)

func getIISRumTargetPath(target string) string {
	return filepath.Join(paths.PackagesPath, packageAPMLibraryIISRum, target)
}

// postInstallAPMLibraryIISRum registers the IIS RUM module of the stable version.
func postInstallAPMLibraryIISRum(ctx HookContext) (err error) {
	span, ctx := ctx.StartSpan("setup_apm_library_iis_rum")
	defer func() { span.Finish(err) }()
	return runIISRumTools(ctx, "stable", "Install-Datadog-RUMModule")
}

// postStartExperimentAPMLibraryIISRum points the IIS RUM module to the experiment version.
func postStartExperimentAPMLibraryIISRum(ctx HookContext) (err error) {
	span, ctx := ctx.StartSpan("start_apm_library_iis_rum_experiment")
	defer func() { span.Finish(err) }()
	return runIISRumTools(ctx, "experiment", "Install-Datadog-RUMModule")
}

// preStopExperimentAPMLibraryIISRum points the IIS RUM module back to the stable version.
func preStopExperimentAPMLibraryIISRum(ctx HookContext) (err error) {
	span, ctx := ctx.StartSpan("stop_apm_library_iis_rum_experiment")
	defer func() { span.Finish(err) }()
	return runIISRumTools(ctx, "stable", "Install-Datadog-RUMModule")
}

// preRemoveAPMLibraryIISRum unregisters the IIS RUM module.
func preRemoveAPMLibraryIISRum(ctx HookContext) (err error) {
	span, ctx := ctx.StartSpan("remove_apm_library_iis_rum")
	defer func() { span.Finish(err) }()
	if ctx.Upgrade {
		// Keep the module registered until the new version is on disk:
		// its postInstall points the module to it.
		return nil
	}
	installDir, err := filepath.EvalSymlinks(getIISRumTargetPath("stable"))
	if err != nil {
		// If the remove is being retried after a failed first attempt, the stable symlink may have been removed
		// so we do not consider this an error
		if errors.Is(err, fs.ErrNotExist) {
			log.Warn("Stable symlink does not exist, assuming the package has already been partially removed and skipping Uninstall-Datadog-RUMModule")
			return nil
		}
		return err
	}
	hasUninstall, err := iisRumToolsHasFunction(installDir, "Uninstall-Datadog-RUMModule")
	if err != nil {
		return err
	}
	if !hasUninstall {
		// Versions without the function predate these hooks and never registered the module.
		log.Warn("RUMTools.ps1 has no Uninstall-Datadog-RUMModule, skipping it")
		return nil
	}
	return runIISRumTools(ctx, "stable", "Uninstall-Datadog-RUMModule")
}

// iisRumToolsHasFunction reports whether the RUMTools.ps1 of installDir defines function.
func iisRumToolsHasFunction(installDir, function string) (bool, error) {
	script, err := os.ReadFile(filepath.Join(installDir, "installer", "RUMTools.ps1"))
	if err != nil {
		return false, err
	}
	return strings.Contains(string(script), "function "+function), nil
}

// runIISRumTools runs a function of the package RUMTools.ps1 script on the target version.
func runIISRumTools(ctx context.Context, target, function string) error {
	installDir, err := filepath.EvalSymlinks(getIISRumTargetPath(target))
	if err != nil {
		return err
	}
	systemDir, err := windows.GetSystemDirectory()
	if err != nil {
		return fmt.Errorf("error getting Windows system directory: %w", err)
	}
	powershell := filepath.Join(systemDir, "WindowsPowerShell", "v1.0", "powershell.exe")
	err = telemetry.CommandContext(ctx, powershell, "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass",
		"-Command", iisRumToolsCommand(installDir, function)).Run()
	if err != nil {
		return fmt.Errorf("%s failed: %w", function, err)
	}
	return nil
}

// iisRumToolsCommand returns the PowerShell command that calls function from RUMTools.ps1.
func iisRumToolsCommand(installDir, function string) string {
	dir := strings.ReplaceAll(installDir, "'", "''")
	return fmt.Sprintf(`$ErrorActionPreference = 'Stop'; try { . '%s\installer\RUMTools.ps1'; %s -PackagePath '%s' } catch { Write-Error $_; exit 1 }`, dir, function, dir)
}
