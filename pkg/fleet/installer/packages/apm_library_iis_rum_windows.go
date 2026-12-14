// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build windows

package packages

import (
	"bytes"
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
	installDir, err := filepath.EvalSymlinks(getIISRumTargetPath("stable"))
	if err != nil {
		return err
	}
	return runIISRumTools(ctx, installDir, "Install-Datadog-RUMModule")
}

// postStartExperimentAPMLibraryIISRum points the IIS RUM module to the experiment version.
func postStartExperimentAPMLibraryIISRum(ctx HookContext) (err error) {
	span, ctx := ctx.StartSpan("start_apm_library_iis_rum_experiment")
	defer func() { span.Finish(err) }()
	installDir, err := filepath.EvalSymlinks(getIISRumTargetPath("experiment"))
	if err != nil {
		return err
	}
	return runIISRumTools(ctx, installDir, "Install-Datadog-RUMModule")
}

// preStopExperimentAPMLibraryIISRum points the IIS RUM module back to the stable version.
func preStopExperimentAPMLibraryIISRum(ctx HookContext) (err error) {
	span, ctx := ctx.StartSpan("stop_apm_library_iis_rum_experiment")
	defer func() { span.Finish(err) }()
	installDir, err := filepath.EvalSymlinks(getIISRumTargetPath("stable"))
	if err != nil {
		return err
	}
	return runIISRumTools(ctx, installDir, "Install-Datadog-RUMModule")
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
	return runIISRumTools(ctx, installDir, "Uninstall-Datadog-RUMModule")
}

// asyncPreRemoveHookAPMLibraryIISRum keeps a version directory while applicationHost.config references its DLL.
// The repository deletes old versions before the new postInstall points the module away from them.
func asyncPreRemoveHookAPMLibraryIISRum(_ context.Context, pkgRepositoryPath string) (bool, error) {
	systemDir, err := windows.GetSystemDirectory()
	if err != nil {
		return false, fmt.Errorf("error getting Windows system directory: %w", err)
	}
	config, err := os.ReadFile(filepath.Join(systemDir, "inetsrv", "config", "applicationHost.config"))
	if errors.Is(err, fs.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return !iisConfigReferencesIISRumVersion(string(config), pkgRepositoryPath), nil
}

// iisConfigReferencesIISRumVersion reports whether config references the DLL of the version.
// It matches on the path suffix: IIS may store the path with another prefix.
func iisConfigReferencesIISRumVersion(config, pkgRepositoryPath string) bool {
	dll := `\` + packageAPMLibraryIISRum + `\` + filepath.Base(pkgRepositoryPath) + `\library\injector_IIS.dll`
	return strings.Contains(strings.ToLower(config), strings.ToLower(dll))
}

// runIISRumTools runs a function of the RUMTools.ps1 script of installDir.
func runIISRumTools(ctx context.Context, installDir, function string) error {
	systemDir, err := windows.GetSystemDirectory()
	if err != nil {
		return fmt.Errorf("error getting Windows system directory: %w", err)
	}
	powershell := filepath.Join(systemDir, "WindowsPowerShell", "v1.0", "powershell.exe")
	cmd := telemetry.CommandContext(ctx, powershell, "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass",
		"-Command", iisRumToolsCommand(installDir, function))
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s failed: %w", function, err)
	}
	if out := strings.TrimSpace(stdout.String() + stderr.String()); out != "" {
		log.Infof("%s: %s", function, out)
	}
	return nil
}

// iisRumToolsCommand returns the PowerShell command that calls function from RUMTools.ps1.
func iisRumToolsCommand(installDir, function string) string {
	dir := strings.ReplaceAll(installDir, "'", "''")
	return fmt.Sprintf(`$ErrorActionPreference = 'Stop'; . '%s\installer\RUMTools.ps1'; %s -PackagePath '%s'`, dir, function, dir)
}
