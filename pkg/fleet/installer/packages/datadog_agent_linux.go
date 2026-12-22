// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package packages

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"go.yaml.in/yaml/v3"
	"golang.org/x/sys/unix"

	"github.com/DataDog/datadog-agent/pkg/fleet/installer/env"
	"github.com/DataDog/datadog-agent/pkg/fleet/installer/installinfo"
	"github.com/DataDog/datadog-agent/pkg/fleet/installer/packages/embedded"
	extensionsPkg "github.com/DataDog/datadog-agent/pkg/fleet/installer/packages/extensions"
	"github.com/DataDog/datadog-agent/pkg/fleet/installer/packages/fapolicyd"
	"github.com/DataDog/datadog-agent/pkg/fleet/installer/packages/file"
	"github.com/DataDog/datadog-agent/pkg/fleet/installer/packages/integrations"
	"github.com/DataDog/datadog-agent/pkg/fleet/installer/packages/packagemanager"
	"github.com/DataDog/datadog-agent/pkg/fleet/installer/packages/selinux"
	"github.com/DataDog/datadog-agent/pkg/fleet/installer/packages/service"
	"github.com/DataDog/datadog-agent/pkg/fleet/installer/packages/service/systemd"
	"github.com/DataDog/datadog-agent/pkg/fleet/installer/packages/service/sysvinit"
	"github.com/DataDog/datadog-agent/pkg/fleet/installer/packages/service/upstart"
	"github.com/DataDog/datadog-agent/pkg/fleet/installer/packages/user"
	"github.com/DataDog/datadog-agent/pkg/fleet/installer/paths"
	"github.com/DataDog/datadog-agent/pkg/fleet/installer/telemetry"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

var datadogAgentPackage = hooks{
	preInstall:  preInstallDatadogAgent,
	postInstall: postInstallDatadogAgent,
	preRemove:   preRemoveDatadogAgent,

	preStartExperiment:    preStartExperimentDatadogAgent,
	postStartExperiment:   postStartExperimentDatadogAgent,
	postPromoteExperiment: postPromoteExperimentDatadogAgent,
	preStopExperiment:     preStopExperimentDatadogAgent,
	prePromoteExperiment:  prePromoteExperimentDatadogAgent,

	postStartConfigExperiment:   postStartConfigExperimentDatadogAgent,
	preStopConfigExperiment:     preStopConfigExperimentDatadogAgent,
	postPromoteConfigExperiment: postPromoteConfigExperimentDatadogAgent,

	preInstallExtension:  preInstallExtensionDatadogAgent,
	postInstallExtension: postInstallExtensionDatadogAgent,
	preRemoveExtension:   preRemoveExtensionDatadogAgent,
}

const (
	agentSymlink     = "/usr/bin/datadog-agent"
	installerSymlink = "/usr/bin/datadog-installer"

	privilegedRshellBinaryRelPath  = "embedded/bin/rshell"
	privilegedRshellPolicyDir      = "/etc/datadog-agent-rshell"
	privilegedRshellMinLandlockABI = 3
	privilegedRshellSocketStable   = "datadog-agent-rshell-privileged.socket"
	privilegedRshellSocketExp      = "datadog-agent-rshell-privileged-exp.socket"
	privilegedRshellEnabledEnv     = "DD_PRIVATE_ACTION_RUNNER_RESTRICTED_SHELL_PRIVILEGED_ENABLED"
)

var (
	// agentDirectories are the directories that the agent needs to function
	agentDirectories = file.Directories{
		{Path: "/etc/datadog-agent", Mode: 0755, Owner: "dd-agent", Group: "dd-agent"},
		{Path: privilegedRshellPolicyDir, Mode: 0755, Owner: "root", Group: "root"},
		{Path: "/etc/datadog-agent/managed", Mode: 0755, Owner: "dd-agent", Group: "dd-agent"},
		{Path: "/var/log/datadog", Mode: 0750, Owner: "dd-agent", Group: "dd-agent"},
		{Path: "/opt/datadog-packages/run", Mode: 0755, Owner: "dd-agent", Group: "dd-agent"},
		{Path: "/opt/datadog-packages/tmp", Mode: 0755, Owner: "dd-agent", Group: "dd-agent"},
	}

	// agentConfigPermissions are the ownerships and modes that are enforced on the agent configuration files
	agentConfigPermissions = file.Permissions{
		{Path: ".", Owner: "dd-agent", Group: "dd-agent", Recursive: true},
		{Path: "managed", Owner: "dd-agent", Group: "dd-agent", Recursive: true},
		{Path: "inject", Owner: "root", Group: "root", Recursive: true},
		{Path: "compliance.d", Owner: "root", Group: "root", Recursive: true},
		{Path: "runtime-security.d", Owner: "root", Group: "root", Recursive: true},
		{Path: "system-probe.yaml", Owner: "dd-agent", Group: "dd-agent", Mode: 0440},
		{Path: "system-probe.yaml.example", Owner: "dd-agent", Group: "dd-agent", Mode: 0440},
		{Path: "security-agent.yaml", Owner: "dd-agent", Group: "dd-agent", Mode: 0440},
		{Path: "security-agent.yaml.example", Owner: "dd-agent", Group: "dd-agent", Mode: 0440},
	}

	// agentPackagePermissions are the ownerships and modes that are enforced on the agent package files
	agentPackagePermissions = file.Permissions{
		{Path: ".", Owner: "dd-agent", Group: "dd-agent", Recursive: true},
		{Path: "embedded/bin/system-probe", Owner: "root", Group: "root"},
		{Path: "embedded/bin/system-probe-lite", Owner: "root", Group: "root"},
		{Path: "embedded/bin/security-agent", Owner: "root", Group: "root"},
		{Path: "embedded/bin/clang-bpf", Owner: "root", Group: "root"},
		{Path: "embedded/share/system-probe/ebpf", Owner: "root", Group: "root", Recursive: true},
	}

	// privilegedRshellPackagePermissions protects the directories below the
	// package root that contain the privileged helper. The package root keeps
	// the ownership established by agentPackagePermissions.
	privilegedRshellPackagePermissions = file.Permissions{
		{Path: "embedded", Owner: "root", Group: "root", Mode: 0755},
		{Path: "embedded/bin", Owner: "root", Group: "root", Mode: 0755},
		{Path: privilegedRshellBinaryRelPath, Owner: "root", Group: "root", Mode: 0755},
	}

	// integrationRestorePermissions re-applies dd-agent ownership to embedded/lib after
	// RestoreCustomIntegrations runs pip as root. pip inherits the installer's root UID so
	// newly-installed integration files land as root:root; this targeted chown fixes that
	// without re-walking the entire package tree (which would redundantly re-chown
	// system-probe binaries back to root).
	integrationRestorePermissions = file.Permission{
		Path:      ".",
		Owner:     "dd-agent",
		Group:     "dd-agent",
		Recursive: true,
	}

	logsRegistryPermissions = file.Permissions{
		{Path: "run", Owner: "dd-agent", Group: "dd-agent"},
		{Path: "run/registry.json", Owner: "dd-agent", Group: "dd-agent", Mode: 0644},
	}

	// agentPackageUninstallPaths are the agent paths that are deleted during an uninstall
	agentPackageUninstallPaths = file.Paths{
		"processes.d",
		"embedded/ssl/fipsmodule.cnf",
		"run",
		".pre_python_installed_packages.txt",
		".post_python_installed_packages.txt",
		".diff_python_installed_packages.txt",
	}

	// installerPackageUninstallPaths are the installer paths that are deleted during an uninstall
	// The only one left is packages.db, which is owned by root and will cause no issue during reinstallation.
	installerPackageUninstallPaths = file.Paths{
		"run", // Includes RC DB & Task DB
		"tmp",
	}

	// agentConfigUninstallPaths are the files that are deleted during an uninstall
	agentConfigUninstallPaths = file.Paths{
		"install_info",
		"install.json",
	}

	// agentServiceOCI are the services that are part of the agent package
	agentService = datadogAgentService{
		SystemdMainUnitStable: "datadog-agent.service",
		SystemdMainUnitExp:    "datadog-agent-exp.service",
		SystemdUnitsStable:    []string{"datadog-agent.service", "datadog-agent-installer.service", "datadog-agent-trace.service", "datadog-agent-process.service", "datadog-agent-sysprobe.service", "datadog-agent-security.service", "datadog-agent-data-plane.service", "datadog-agent-action.service", "datadog-agent-rshell-privileged.service", privilegedRshellSocketStable, "datadog-agent-ddot.service"},
		SystemdUnitsExp:       []string{"datadog-agent-exp.service", "datadog-agent-installer-exp.service", "datadog-agent-trace-exp.service", "datadog-agent-process-exp.service", "datadog-agent-sysprobe-exp.service", "datadog-agent-security-exp.service", "datadog-agent-data-plane-exp.service", "datadog-agent-action-exp.service", "datadog-agent-rshell-privileged-exp.service", privilegedRshellSocketExp, "datadog-agent-ddot-exp.service"},

		ProcmgrMainUnitStable: "datadog-agent.service",
		ProcmgrMainUnitExp:    "datadog-agent-exp.service",
		ProcmgrUnitsStable:    []string{"datadog-agent.service", "datadog-agent-installer.service", "datadog-agent-trace.service", "datadog-agent-process.service", "datadog-agent-sysprobe.service", "datadog-agent-security.service", "datadog-agent-data-plane.service", "datadog-agent-action.service", "datadog-agent-rshell-privileged.service", privilegedRshellSocketStable, "datadog-agent-procmgr.service"},
		ProcmgrUnitsExp:       []string{"datadog-agent-exp.service", "datadog-agent-installer-exp.service", "datadog-agent-trace-exp.service", "datadog-agent-process-exp.service", "datadog-agent-sysprobe-exp.service", "datadog-agent-security-exp.service", "datadog-agent-data-plane-exp.service", "datadog-agent-action-exp.service", "datadog-agent-rshell-privileged-exp.service", privilegedRshellSocketExp, "datadog-agent-procmgr-exp.service"},
		ProcmgrProcesses:      []string{"datadog-agent-ddot.yaml", "datadog-agent-action-executor.yaml", "datadog-agent-par-control.yaml"},

		// The procmgr job is a static package file on Upstart and SysV, so these lists keep it with procmgr on or off:
		// an opted-out host still has to stop it and remove its links.
		UpstartMainService: "datadog-agent",
		UpstartServices:    []string{"datadog-agent", "datadog-agent-trace", "datadog-agent-process", "datadog-agent-sysprobe", "datadog-agent-security", "datadog-agent-data-plane", "datadog-agent-procmgr", "datadog-agent-action"},

		SysvinitMainService: "datadog-agent",
		SysvinitServices:    []string{"datadog-agent", "datadog-agent-trace", "datadog-agent-process", "datadog-agent-security", "datadog-agent-data-plane", "datadog-agent-procmgr", "datadog-agent-action"},
	}

	// oldInstallerUnitsPaths are the deb/rpm/oci installer package unit paths
	oldInstallerUnitPaths = file.Paths{
		"datadog-installer-exp.service",
		"datadog-installer.service",
	}

	// legacyProcmgrUnitNames are pre-rename systemd units for dd-procmgrd (retired on upgrade).
	legacyProcmgrUnitNames = []string{
		"datadog-agent-procmgrd.service",
		"datadog-agent-procmgrd-exp.service",
	}

	legacyProcmgrUnitPaths = file.Paths{
		"datadog-agent-procmgrd.service",
		"datadog-agent-procmgrd-exp.service",
	}

	// retiredIntegrationConfigPaths are the default config files of integrations removed from the Agent,
	// relative to /etc/datadog-agent. deb/rpm upgrades delete them with the old package, but the OCI config
	// layer is extracted on top of /etc/datadog-agent and never deletes files, so the Agent keeps scheduling
	// them and reports a loading error for a check that no longer exists. Only list *.default files: the
	// package owns them, while user-written configs next to them must be kept.
	retiredIntegrationConfigPaths = []string{
		// service_discovery was removed in 7.71.0 and replaced by the discovery check
		"conf.d/service_discovery.d/conf.yaml.default",
	}
)

// fixRestoredIntegrationOwnership re-applies dd-agent ownership to the embedded/lib subtree
// after RestoreCustomIntegrations has installed integration files as root. It is a no-op when
// the path does not exist.
func fixRestoredIntegrationOwnership(ctx HookContext) error {
	return integrationRestorePermissions.Ensure(ctx, filepath.Join(ctx.PackagePath, "embedded/lib"))
}

func ensurePrivilegedRshellPermissions(ctx HookContext) error {
	binaryPath := filepath.Join(ctx.PackagePath, privilegedRshellBinaryRelPath)
	info, err := os.Lstat(binaryPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("failed to inspect privileged rshell helper: %w", err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("privileged rshell helper is not a regular file: %s", binaryPath)
	}
	return privilegedRshellPackagePermissions.Ensure(ctx, ctx.PackagePath)
}

// installFilesystem sets up the filesystem for the agent installation
func installFilesystem(ctx HookContext) (err error) {
	span, ctx := ctx.StartSpan("setup_filesystem")
	defer func() {
		span.Finish(err)
	}()

	// 1. Ensure the dd-agent user and group exist
	if err = user.EnsureAgentUserAndGroup(ctx, "/opt/datadog-agent"); err != nil {
		return fmt.Errorf("failed to create dd-agent user and group: %v", err)
	}

	// 2. Write procmgr processes (ownership enforced next step)
	if err = agentService.WriteProcesses(ctx.PackagePath); err != nil {
		return fmt.Errorf("failed to write processes: %s", err)
	}

	// 3. Ensure config/run/log/package directories are created and have the correct permissions
	if err = agentDirectories.Ensure(ctx); err != nil {
		return fmt.Errorf("failed to create directories: %v", err)
	}
	if err = agentPackagePermissions.Ensure(ctx, ctx.PackagePath); err != nil {
		return fmt.Errorf("failed to set package ownerships: %v", err)
	}
	if err = ensurePrivilegedRshellPermissions(ctx); err != nil {
		return fmt.Errorf("failed to protect privileged rshell helper: %w", err)
	}
	if err := file.EnsureConfigFromExample("/etc/datadog-agent", "private-action-runner/script-config.yaml"); err != nil {
		log.Warnf("failed to initialize PAR script config: %v", err)
	}
	if err = agentConfigPermissions.Ensure(ctx, "/etc/datadog-agent"); err != nil {
		return fmt.Errorf("failed to set config ownerships: %v", err)
	}
	agentRunPath := file.Directory{Path: filepath.Join(ctx.PackagePath, "run"), Mode: 0755, Owner: "dd-agent", Group: "dd-agent"}
	if err = agentRunPath.Ensure(ctx); err != nil {
		return fmt.Errorf("failed to create run directory: %v", err)
	}

	// 4. Create symlinks
	if err = file.EnsureSymlink(ctx, filepath.Join(ctx.PackagePath, "bin/agent/agent"), agentSymlink); err != nil {
		return fmt.Errorf("failed to create symlink: %v", err)
	}
	if err = file.EnsureSymlink(ctx, filepath.Join(ctx.PackagePath, "embedded/bin/installer"), installerSymlink); err != nil {
		return fmt.Errorf("failed to create symlink: %v", err)
	}

	// 5. Set up SELinux permissions
	// The shared run directory also contains executables, which must retain their default labels.
	if err = selinux.SetRuntimePermissions(ctx, agentRunPath.Path); err != nil {
		log.Warnf("failed to set SELinux runtime permissions: %v", err)
	}
	if err = selinux.SetAgentPermissions(ctx, "/etc/datadog-agent", ctx.PackagePath); err != nil {
		log.Warnf("failed to set SELinux permissions: %v", err)
	}

	// 6. Handle install info
	if err = installinfo.WriteInstallInfo(ctx, string(ctx.PackageType)); err != nil {
		return fmt.Errorf("failed to write install info: %v", err)
	}

	// 7. Remove old installer units if they exist
	if err = oldInstallerUnitPaths.EnsureAbsent(ctx, "/etc/systemd/system"); err != nil {
		return fmt.Errorf("failed to remove old installer units: %v", err)
	}

	// 8. Stop and remove legacy procmgr unit names so only datadog-agent-procmgr.service runs dd-procmgrd
	if err = retireLegacyProcmgrUnits(ctx); err != nil {
		log.Warnf("failed to retire legacy procmgr units: %v", err)
	}
	return nil
}

// retireLegacyProcmgrUnits stops, disables, and deletes pre-rename procmgr systemd units.
// A host that upgraded from datadog-agent-procmgrd.service could otherwise run two dd-procmgrd
// instances (socket and processes.d conflicts).
func retireLegacyProcmgrUnits(ctx HookContext) error {
	switch currentInitSystem() {
	case service.SystemdType:
	default:
		log.Debugf("retire legacy procmgr units: skipping, systemd not in use")
		return nil
	}
	running, err := systemd.IsRunning()
	if err != nil {
		log.Debugf("retire legacy procmgr units: check systemd running failed: %v", err)
		return fmt.Errorf("check systemd running: %w", err)
	}
	log.Debugf("retire legacy procmgr units: systemd running=%t", running)
	if running {
		log.Debugf("retire legacy procmgr units: stopping units %v", legacyProcmgrUnitNames)
		if err := systemd.StopUnits(ctx, legacyProcmgrUnitNames...); err != nil {
			log.Debugf("retire legacy procmgr units: stop failed: %v", err)
			return fmt.Errorf("stop legacy procmgr units: %w", err)
		}
		log.Debugf("retire legacy procmgr units: disabling units %v", legacyProcmgrUnitNames)
		if err := systemd.DisableUnits(ctx, legacyProcmgrUnitNames...); err != nil {
			log.Debugf("retire legacy procmgr units: disable failed: %v", err)
			return fmt.Errorf("disable legacy procmgr units: %w", err)
		}
	} else {
		log.Debugf("retire legacy procmgr units: skipping stop/disable, systemd not running")
	}
	for _, unitsPath := range unitInstallPaths {
		if err := legacyProcmgrUnitPaths.EnsureAbsent(ctx, unitsPath); err != nil {
			log.Debugf("retire legacy procmgr units: remove unit files from %q failed: %v", unitsPath, err)
			return fmt.Errorf("remove legacy procmgr unit files from %s: %w", unitsPath, err)
		}
	}
	log.Debugf("retire legacy procmgr units: reloading systemd")
	if err := systemd.Reload(ctx); err != nil {
		log.Debugf("retire legacy procmgr units: reload failed: %v", err)
		return fmt.Errorf("reload systemd after retiring legacy procmgr units: %w", err)
	}
	log.Debugf("retire legacy procmgr units: done")
	return nil
}

// removeRetiredIntegrationConfigs deletes the default config files of integrations removed from the Agent.
// It only runs once the new version is stable (install, upgrade, promote) and never when an experiment
// starts, so that a rollback still finds the files the stable version shipped. Removal goes through an
// os.Root, so it never deletes a directory recursively nor follows a symlink out of configDir, and a
// symlinked integration directory is skipped, as it may point to the directory of an active integration.
func removeRetiredIntegrationConfigs(configDir string) {
	root, err := os.OpenRoot(configDir)
	if err != nil {
		log.Warnf("failed to open %s to remove the default configs of retired integrations: %v", configDir, err)
		return
	}
	defer root.Close()
	for _, path := range retiredIntegrationConfigPaths {
		if info, err := root.Lstat(filepath.Dir(path)); err != nil || !info.IsDir() {
			continue
		}
		if err := root.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Warnf("failed to remove the default config of a retired integration: %v", err)
		}
	}
}

// uninstallFilesystem cleans the filesystem by removing various temporary files, symlinks and installation metadata
func uninstallFilesystem(ctx HookContext) (err error) {
	span, _ := telemetry.StartSpanFromContext(ctx, "remove_filesystem")
	defer func() {
		span.Finish(err)
	}()

	err = agentPackageUninstallPaths.EnsureAbsent(ctx, ctx.PackagePath)
	if err != nil {
		return fmt.Errorf("failed to remove package paths: %w", err)
	}
	err = installerPackageUninstallPaths.EnsureAbsent(ctx, paths.PackagesPath)
	if err != nil {
		return fmt.Errorf("failed to remove installer package paths: %w", err)
	}
	err = agentConfigUninstallPaths.EnsureAbsent(ctx, "/etc/datadog-agent")
	if err != nil {
		return fmt.Errorf("failed to remove config paths: %w", err)
	}
	err = file.EnsureSymlinkAbsent(ctx, agentSymlink)
	if err != nil {
		return fmt.Errorf("failed to remove agent symlink: %w", err)
	}

	installerTarget, err := os.Readlink(installerSymlink)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("failed to read installer symlink: %w", err)
	}
	if err == nil && strings.HasPrefix(installerTarget, ctx.PackagePath) {
		err = file.EnsureSymlinkAbsent(ctx, installerSymlink)
		if err != nil {
			return fmt.Errorf("failed to remove installer symlink: %w", err)
		}
	}
	return nil
}

// preInstallDatadogAgent performs pre-installation steps for the agent
func preInstallDatadogAgent(ctx HookContext) error {
	if err := agentService.StopStable(ctx); err != nil {
		log.Warnf("failed to stop stable unit: %s", err)
	}
	if err := agentService.DisableStable(ctx); err != nil {
		log.Warnf("failed to disable stable unit: %s", err)
	}
	if err := agentService.RemoveStable(ctx); err != nil {
		log.Warnf("failed to remove stable unit: %s", err)
	}
	if ctx.PackageType == PackageTypeOCI {
		// Must be called in the OCI preinst, before re-executing into the installer
		if err := fapolicyd.SetAgentPermissions(ctx); err != nil {
			return fmt.Errorf("failed to ensure host security context: %w", err)
		}
	}
	return packagemanager.RemovePackage(ctx, agentPackage)
}

// postInstallDatadogAgent performs post-installation steps for the agent
func postInstallDatadogAgent(ctx HookContext) (err error) {
	if err := installFilesystem(ctx); err != nil {
		return err
	}
	removeRetiredIntegrationConfigs("/etc/datadog-agent")
	if err := integrations.RestoreCustomIntegrations(ctx, ctx.PackagePath); err != nil {
		log.Errorf("failed to restore custom integrations: %s", err)
	}
	if err := fixRestoredIntegrationOwnership(ctx); err != nil {
		log.Warnf("failed to fix restored integration file ownership: %s", err)
	}
	if err := restoreODBCConfig(ctx.PackagePath); err != nil {
		log.Warnf("failed to restore ODBC config: %s", err)
	}
	if err := ensureODBCDriverConfig(ctx.PackagePath); err != nil {
		log.Warnf("failed to configure ODBC drivers: %s", err)
	}
	if err := restoreLogsRegistry(ctx); err != nil {
		log.Warnf("failed to restore logs registry: %s", err)
	}
	agentVersion := getCurrentAgentVersion()
	if err := extensionsPkg.SetPackage(ctx, agentPackage, agentVersion, false); err != nil {
		return fmt.Errorf("failed to set package version in extensions db: %w", err)
	}
	if err := restoreAgentExtensions(ctx, agentVersion, false); err != nil {
		log.Warnf("failed to restore extensions: %s", err)
	}
	if err := installAgentExtensions(ctx, agentVersion, false); err != nil {
		log.Warnf("failed to install extensions: %s", err)
	}
	if err := agentService.WriteStable(ctx); err != nil {
		return fmt.Errorf("failed to write stable units: %s", err)
	}
	if err := agentService.EnableStable(ctx); err != nil {
		return fmt.Errorf("failed to install stable unit: %s", err)
	}
	if err := agentService.RestartStable(ctx); err != nil {
		return fmt.Errorf("failed to restart stable unit: %s", err)
	}
	return nil
}

// preRemoveDatadogAgent performs pre-removal steps for the agent
// All the steps are allowed to fail
func preRemoveDatadogAgent(ctx HookContext) error {
	err := agentService.StopExperiment(ctx)
	if err != nil {
		log.Warnf("failed to stop experiment unit: %s", err)
	}
	err = agentService.RemoveExperiment(ctx)
	if err != nil {
		log.Warnf("failed to remove experiment unit: %s", err)
	}
	err = agentService.StopStable(ctx)
	if err != nil {
		log.Warnf("failed to stop stable unit: %s", err)
	}
	err = agentService.DisableStable(ctx)
	if err != nil {
		log.Warnf("failed to disable stable unit: %s", err)
	}
	err = agentService.RemoveStable(ctx)
	if err != nil {
		log.Warnf("failed to remove stable unit: %s", err)
	}
	switch ctx.Upgrade {
	case false:
		if err := integrations.RemoveCustomIntegrations(ctx, ctx.PackagePath); err != nil {
			log.Warnf("failed to remove custom integrations: %s\n", err.Error())
		}
		if err := removeAgentExtensions(ctx, false); err != nil {
			log.Warnf("failed to remove agent extensions: %s", err)
		}
		if err := integrations.RemoveCompiledFiles(ctx.PackagePath); err != nil {
			log.Warnf("failed to remove compiled files: %s", err)
		}
		if err := removeDefaultODBCDriverConfig(ctx.PackagePath); err != nil {
			log.Warnf("failed to remove default ODBC config: %s", err)
		}
		if err := uninstallFilesystem(ctx); err != nil {
			log.Warnf("failed to uninstall filesystem: %s", err)
		}
	case true:
		if err := integrations.SaveCustomIntegrations(ctx, ctx.PackagePath); err != nil {
			log.Warnf("failed to save custom integrations: %s", err)
		}
		if err := integrations.RemoveCustomIntegrations(ctx, ctx.PackagePath); err != nil {
			log.Warnf("failed to remove custom integrations: %s\n", err.Error())
		}
		if err := saveAgentExtensions(ctx, false); err != nil {
			log.Warnf("failed to save agent extensions: %s", err)
		}
		if err := removeAgentExtensions(ctx, false); err != nil {
			log.Warnf("failed to remove agent extensions: %s", err)
		}
		if err := integrations.RemoveCompiledFiles(ctx.PackagePath); err != nil {
			log.Warnf("failed to remove compiled files: %s", err)
		}
		if err := saveODBCConfig(ctx.PackagePath); err != nil {
			log.Warnf("failed to save ODBC config: %s", err)
		}
		if err := saveLogsRegistry(ctx.PackagePath); err != nil {
			log.Warnf("failed to save logs registry: %s", err)
		}
	}
	return nil
}

// preStartExperimentDatadogAgent performs pre-start steps for the experiment.
// It must be executed by the stable unit before starting the experiment & before PostStartExperiment.
func preStartExperimentDatadogAgent(ctx HookContext) error {
	err := agentService.RemoveExperiment(ctx)
	if err != nil {
		return fmt.Errorf("failed to remove experiment units: %s", err)
	}
	if err := integrations.SaveCustomIntegrations(ctx, ctx.PackagePath); err != nil {
		log.Warnf("failed to save custom integrations: %s", err)
	}
	if err := saveAgentExtensions(ctx, false); err != nil {
		log.Warnf("failed to save agent extensions: %s", err)
	}
	if err := saveODBCConfig(ctx.PackagePath); err != nil {
		log.Warnf("failed to save ODBC config: %s", err)
	}
	if err := saveLogsRegistry(ctx.PackagePath); err != nil {
		log.Warnf("failed to save logs registry: %s", err)
	}
	return nil
}

// postStartExperimentDatadogAgent performs post-start steps for the experiment.
// It must be executed by the experiment unit before starting the experiment & after PreStartExperiment.
func postStartExperimentDatadogAgent(ctx HookContext) error {
	if err := installFilesystem(ctx); err != nil {
		return err
	}
	if err := integrations.RestoreCustomIntegrations(ctx, ctx.PackagePath); err != nil {
		log.Errorf("failed to restore custom integrations: %s", err)
	}
	if err := fixRestoredIntegrationOwnership(ctx); err != nil {
		log.Warnf("failed to fix restored integration file ownership: %s", err)
	}
	experimentVersion := getCurrentAgentVersion()
	if err := extensionsPkg.SetPackage(ctx, agentPackage, experimentVersion, true); err != nil {
		return fmt.Errorf("failed to set package version in extensions db: %w", err)
	}
	if err := restoreAgentExtensions(ctx, experimentVersion, true); err != nil {
		log.Warnf("failed to restore agent extensions: %s", err)
	}
	if err := restoreODBCConfig(ctx.PackagePath); err != nil {
		log.Warnf("failed to restore ODBC config: %s", err)
	}
	if err := ensureODBCDriverConfig(ctx.PackagePath); err != nil {
		log.Warnf("failed to configure ODBC drivers: %s", err)
	}
	if err := restoreLogsRegistry(ctx); err != nil {
		log.Warnf("failed to restore logs registry: %s", err)
	}
	if err := agentService.WriteExperiment(ctx); err != nil {
		return err
	}
	if err := agentService.StartExperiment(ctx); err != nil {
		return err
	}
	return nil
}

// preStopExperimentDatadogAgent performs pre-stop steps for the experiment.
// It must be executed by the experiment unit before stopping the experiment & before PostStopExperiment.
func preStopExperimentDatadogAgent(ctx HookContext) error {
	detachedCtx := context.WithoutCancel(ctx.Context)
	ctx.Context = detachedCtx
	if err := agentService.StopExperiment(ctx); err != nil {
		return fmt.Errorf("failed to stop experiment unit: %s", err)
	}
	if err := extensionsPkg.DeletePackage(ctx, agentPackage, true); err != nil {
		return fmt.Errorf("failed to delete agent extensions: %s", err)
	}
	if err := agentService.RemoveExperiment(ctx); err != nil {
		return fmt.Errorf("failed to remove experiment unit: %s", err)
	}
	return nil
}

// prePromoteExperimentDatadogAgent performs pre-promote steps for the experiment.
// It must be executed by the stable unit before promoting the experiment & before PostPromoteExperiment.
func prePromoteExperimentDatadogAgent(ctx HookContext) error {
	if err := agentService.StopStable(ctx); err != nil {
		return fmt.Errorf("failed to stop stable unit: %s", err)
	}
	if err := agentService.DisableStable(ctx); err != nil {
		return fmt.Errorf("failed to disable stable unit: %s", err)
	}
	if err := agentService.RemoveStable(ctx); err != nil {
		return fmt.Errorf("failed to remove stable unit: %s", err)
	}
	return nil
}

// postPromoteExperimentDatadogAgent performs post-promote steps for the experiment.
// It must be executed by the experiment unit (now the new stable) before promoting the experiment & after PrePromoteExperiment.
func postPromoteExperimentDatadogAgent(ctx HookContext) error {
	if err := installFilesystem(ctx); err != nil {
		return err
	}
	removeRetiredIntegrationConfigs("/etc/datadog-agent")
	detachedCtx := context.WithoutCancel(ctx.Context)
	ctx.Context = detachedCtx
	err := agentService.WriteStable(ctx)
	if err != nil {
		return err
	}
	err = agentService.EnableStable(ctx)
	if err != nil {
		return err
	}
	err = extensionsPkg.Promote(ctx, agentPackage)
	if err != nil {
		return fmt.Errorf("failed to promote extensions: %s", err)
	}
	err = agentService.RestartStable(ctx)
	if err != nil {
		return err
	}
	return nil
}

// postStartConfigExperimentDatadogAgent performs post-start steps for the config experiment.
func postStartConfigExperimentDatadogAgent(ctx HookContext) error {
	if err := agentService.WriteExperiment(ctx); err != nil {
		return err
	}
	if err := agentService.StartExperiment(ctx); err != nil {
		return err
	}
	return nil
}

// preStopConfigExperimentDatadogAgent performs pre-stop steps for the config experiment.
func preStopConfigExperimentDatadogAgent(ctx HookContext) error {
	detachedCtx := context.WithoutCancel(ctx.Context)
	ctx.Context = detachedCtx
	if err := agentService.StopExperiment(ctx); err != nil {
		return fmt.Errorf("failed to stop experiment unit: %s", err)
	}
	if err := agentService.RemoveExperiment(ctx); err != nil {
		return fmt.Errorf("failed to remove experiment unit: %s", err)
	}
	return nil
}

// postPromoteConfigExperimentDatadogAgent performs post-promote steps for the config experiment.
func postPromoteConfigExperimentDatadogAgent(ctx HookContext) error {
	detachedCtx := context.WithoutCancel(ctx.Context)
	ctx.Context = detachedCtx
	err := agentService.RestartStable(ctx)
	if err != nil {
		return err
	}
	return nil
}

// preInstallExtensionDatadogAgent runs pre-installation steps for agent extensions
func preInstallExtensionDatadogAgent(ctx HookContext) error {
	switch ctx.Extension {
	case "ddot":
		return preInstallDDOTExtension(ctx)
	default:
		return nil
	}
}

// postInstallExtensionDatadogAgent runs post-installation steps for agent extensions
func postInstallExtensionDatadogAgent(ctx HookContext) error {
	extensionPath := filepath.Join(ctx.PackagePath, "ext", ctx.Extension)

	// Set ownership recursively to dd-agent:dd-agent for all extensions
	extensionPermissions := file.Permissions{
		{Path: ".", Owner: "dd-agent", Group: "dd-agent", Recursive: true},
	}
	if err := extensionPermissions.Ensure(ctx, extensionPath); err != nil {
		return fmt.Errorf("failed to set extension ownerships: %v", err)
	}

	switch ctx.Extension {
	case "ddot":
		return postInstallDDOTExtension(ctx)
	default:
		return nil
	}
}

// preRemoveExtensionDatadogAgent runs pre-removal steps for agent extensions
func preRemoveExtensionDatadogAgent(ctx HookContext) error {
	switch ctx.Extension {
	case "ddot":
		return preRemoveDDOTExtension(ctx)
	default:
		return nil
	}
}

type datadogAgentService struct {
	SystemdMainUnitStable string
	SystemdMainUnitExp    string
	SystemdUnitsStable    []string
	SystemdUnitsExp       []string

	ProcmgrMainUnitStable string
	ProcmgrMainUnitExp    string
	ProcmgrUnitsStable    []string
	ProcmgrUnitsExp       []string
	ProcmgrProcesses      []string

	UpstartMainService string
	UpstartServices    []string

	SysvinitMainService string
	SysvinitServices    []string
}

var getLandlockABIVersion = func() (int, error) {
	version, _, errno := syscall.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET, 0, 0, unix.LANDLOCK_CREATE_RULESET_VERSION)
	if errno != 0 {
		return 0, errno
	}
	return int(version), nil
}

// privilegedRshellSupported reports whether this package and host can run the
// privileged rshell helper. Checking the kernel capability directly accounts
// for vendor backports and kernels built without Landlock more accurately than
// comparing distro or kernel release strings.
func privilegedRshellSupported(packagePath string) bool {
	if runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64" {
		return false
	}
	binaryPath := filepath.Join(packagePath, privilegedRshellBinaryRelPath)
	info, err := os.Stat(binaryPath)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	version, err := getLandlockABIVersion()
	return err == nil && version >= privilegedRshellMinLandlockABI
}

type privilegedRshellConfig struct {
	PrivateActionRunner struct {
		RestrictedShell struct {
			Privileged struct {
				Enabled bool `yaml:"enabled"`
			} `yaml:"privileged"`
		} `yaml:"restricted_shell"`
	} `yaml:"private_action_runner"`
}

var privilegedRshellConfigDir = func(ctx HookContext) string {
	if ctx.Hook == "postStartExperiment" || ctx.Hook == "postStartConfigExperiment" {
		return "/etc/datadog-agent-exp"
	}
	return "/etc/datadog-agent"
}

// privilegedRshellEnabled reports whether the effective Agent configuration
// explicitly opts in to the privileged helper. It intentionally fails closed:
// package hooks must not install or activate a root-capable service when the
// configuration is absent or invalid.
func privilegedRshellEnabled(ctx HookContext) bool {
	if value, ok := os.LookupEnv(privilegedRshellEnabledEnv); ok {
		enabled, err := strconv.ParseBool(value)
		if err != nil {
			log.Warnf("invalid %s value %q: %v", privilegedRshellEnabledEnv, value, err)
			return false
		}
		return enabled
	}

	configDir := privilegedRshellConfigDir(ctx)
	configFiles := []string{
		filepath.Join(configDir, "datadog.yaml"),
		filepath.Join(configDir, "managed", agentPackage, "stable", "datadog.yaml"),
	}
	var config privilegedRshellConfig
	for _, configFile := range configFiles {
		contents, err := os.ReadFile(configFile)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			log.Warnf("failed to read Agent config %s while checking privileged rshell opt-in: %v", configFile, err)
			return false
		}
		if err := yaml.Unmarshal(contents, &config); err != nil {
			log.Warnf("failed to parse Agent config %s while checking privileged rshell opt-in: %v", configFile, err)
			return false
		}
	}
	return config.PrivateActionRunner.RestrictedShell.Privileged.Enabled
}

func privilegedRshellUsable(ctx HookContext) bool {
	return privilegedRshellEnabled(ctx) && privilegedRshellSupported(ctx.PackagePath)
}

func withoutPrivilegedRshellUnits(units []string) []string {
	return slices.DeleteFunc(slices.Clone(units), func(unit string) bool {
		return strings.HasPrefix(unit, "datadog-agent-rshell-privileged")
	})
}

func installableUnits(ctx HookContext, units []string) []string {
	if privilegedRshellUsable(ctx) {
		return units
	}
	return withoutPrivilegedRshellUnits(units)
}

func experimentStartUnits(ctx HookContext, mainUnit string) []string {
	units := []string{mainUnit}
	if privilegedRshellUsable(ctx) {
		units = append(units, privilegedRshellSocketExp)
	}
	return units
}

func (s *datadogAgentService) checkPlatformSupport(ctx HookContext) error {
	switch currentInitSystem() {
	case service.SystemdType:
		return nil
	case service.UpstartType:
		if ctx.PackageType != PackageTypeDEB && ctx.PackageType != PackageTypeRPM {
			return errors.New("upstart is only supported in DEB and RPM packages")
		}
	case service.SysvinitType:
		if ctx.PackageType != PackageTypeDEB {
			return errors.New("sysvinit is only supported in DEB packages")
		}
	default:
		return errors.New("could not determine service manager type, platform is not supported")
	}
	return nil
}

const procmgrServiceName = "datadog-agent-procmgr"

var (
	currentServiceManager = service.GetServiceManagerType
	currentInitSystem     = service.InitSystemType
)

var stopProcmgrService = func(ctx HookContext, manager service.Type) error {
	switch manager {
	case service.SysvinitType:
		return sysvinit.Stop(ctx, procmgrServiceName)
	case service.UpstartType:
		return upstart.Stop(ctx, procmgrServiceName)
	default:
		return nil
	}
}

// stopProcmgrOnOptOut stops a running SysV or Upstart dd-procmgrd when this install opts out.
// The process definitions are removed separately. A manual postinst re-run does not pass through preInstall, so the stop stays here.
func stopProcmgrOnOptOut(ctx HookContext) {
	manager := currentInitSystem()
	switch manager {
	case service.SysvinitType, service.UpstartType:
	default:
		return
	}
	if env.FromEnv().ProcessManagerEnabled {
		return
	}
	if err := stopProcmgrService(ctx, manager); err != nil {
		log.Warnf("failed to stop %s: %v", procmgrServiceName, err)
	}
}

// stopOwnedProcmgrOnOptOut stops dd-procmgrd only for a service that owns the procmgr job.
// DDOT shares EnableStable, and its install must not stop the main Agent's process manager.
func (s *datadogAgentService) stopOwnedProcmgrOnOptOut(ctx HookContext) {
	ownsProcmgr := slices.Contains(s.UpstartServices, procmgrServiceName) ||
		slices.Contains(s.SysvinitServices, procmgrServiceName)
	if !ownsProcmgr {
		return
	}
	stopProcmgrOnOptOut(ctx)
}

// EnableStable enables the stable unit
func (s *datadogAgentService) EnableStable(ctx HookContext) error {
	if err := s.checkPlatformSupport(ctx); err != nil {
		return err
	}
	s.stopOwnedProcmgrOnOptOut(ctx)
	switch currentServiceManager(ctx.PackagePath) {
	case service.SystemdType:
		if err := systemd.EnableUnit(ctx, s.SystemdMainUnitStable); err != nil {
			return err
		}
		if privilegedRshellUsable(ctx) {
			return systemd.EnableUnit(ctx, privilegedRshellSocketStable)
		}
		return nil
	case service.ProcmgrType:
		switch currentInitSystem() {
		case service.SystemdType:
			if err := systemd.EnableUnit(ctx, s.ProcmgrMainUnitStable); err != nil {
				return err
			}
			if privilegedRshellUsable(ctx) {
				return systemd.EnableUnit(ctx, privilegedRshellSocketStable)
			}
			return nil
		case service.UpstartType:
			return nil // Nothing to do, this is defined directly in the upstart job file
		case service.SysvinitType:
			return sysvinit.InstallAll(ctx, s.SysvinitServices...)
		default:
			return errors.New("unsupported service manager")
		}
	case service.UpstartType:
		return nil // Nothing to do, this is defined directly in the upstart job file
	case service.SysvinitType:
		return sysvinit.InstallAll(ctx, s.SysvinitServices...)
	default:
		return errors.New("unsupported service manager")
	}
}

// DisableStable disables the stable unit
func (s *datadogAgentService) DisableStable(ctx HookContext) error {
	if err := s.checkPlatformSupport(ctx); err != nil {
		return err
	}
	switch currentServiceManager(ctx.PackagePath) {
	case service.SystemdType:
		return systemd.DisableUnits(ctx, s.SystemdUnitsStable...)
	case service.ProcmgrType:
		switch currentInitSystem() {
		case service.SystemdType:
			return systemd.DisableUnits(ctx, s.ProcmgrUnitsStable...)
		case service.UpstartType:
			return nil // Nothing to do, this is defined directly in the upstart job file
		case service.SysvinitType:
			return sysvinit.RemoveAll(ctx, s.SysvinitServices...)
		default:
			return errors.New("unsupported service manager")
		}
	case service.UpstartType:
		return nil // Nothing to do, this is defined directly in the upstart job file
	case service.SysvinitType:
		return sysvinit.RemoveAll(ctx, s.SysvinitServices...)
	default:
		return errors.New("unsupported service manager")
	}
}

// RestartStable restarts the stable unit. It will only attempt to restart if the config exists.
// The systemd unit will be reset first to avoid triggering the restart limit.
func (s *datadogAgentService) RestartStable(ctx HookContext) error {
	if err := s.checkPlatformSupport(ctx); err != nil {
		return err
	}
	present, err := isAgentConfigFilePresent()
	if err != nil {
		return fmt.Errorf("failed to check if /etc/datadog-agent/datadog.yaml exists: %v", err)
	}
	if !present {
		return nil
	}
	switch currentServiceManager(ctx.PackagePath) {
	case service.SystemdType:
		if err := systemd.RestartUnit(ctx, s.SystemdMainUnitStable); err != nil {
			return err
		}
	case service.ProcmgrType:
		switch currentInitSystem() {
		case service.SystemdType:
			if err := systemd.RestartUnit(ctx, s.ProcmgrMainUnitStable); err != nil {
				return err
			}
		case service.UpstartType:
			return upstart.Restart(ctx, s.UpstartMainService)
		case service.SysvinitType:
			return sysvinit.Restart(ctx, s.SysvinitMainService)
		default:
			return errors.New("unsupported service manager")
		}
	case service.UpstartType:
		return upstart.Restart(ctx, s.UpstartMainService)
	case service.SysvinitType:
		return sysvinit.Restart(ctx, s.SysvinitMainService)
	default:
		return errors.New("unsupported service manager")
	}
	if privilegedRshellUsable(ctx) {
		return systemd.StartUnit(ctx, privilegedRshellSocketStable)
	}
	return nil
}

// StopStable stops the stable units
func (s *datadogAgentService) StopStable(ctx HookContext) error {
	if err := s.checkPlatformSupport(ctx); err != nil {
		return err
	}
	switch currentServiceManager(ctx.PackagePath) {
	case service.SystemdType:
		return systemd.StopUnits(ctx, reverseStringSlice(s.SystemdUnitsStable)...)
	case service.ProcmgrType:
		switch currentInitSystem() {
		case service.SystemdType:
			return systemd.StopUnits(ctx, reverseStringSlice(s.ProcmgrUnitsStable)...)
		case service.UpstartType:
			return upstart.StopAll(ctx, reverseStringSlice(s.UpstartServices)...)
		case service.SysvinitType:
			return sysvinit.StopAll(ctx, reverseStringSlice(s.SysvinitServices)...)
		default:
			return errors.New("unsupported service manager")
		}
	case service.UpstartType:
		return upstart.StopAll(ctx, reverseStringSlice(s.UpstartServices)...)
	case service.SysvinitType:
		return sysvinit.StopAll(ctx, reverseStringSlice(s.SysvinitServices)...)
	default:
		return errors.New("unsupported service manager")
	}
}

// WriteProcesses writes the processes for the given package path.
func (s *datadogAgentService) WriteProcesses(packagePath string) error {
	switch currentServiceManager(packagePath) {
	case service.ProcmgrType:
		return writeEmbeddedProcmgrProcesses(packagePath, s.ProcmgrProcesses...)
	default:
		// An opt-out leaves the packaged directory in place and removes only the definitions this installer writes.
		return removeProcmgrProcesses(packagePath, s.ProcmgrProcesses...)
	}
}

func removeProcmgrProcesses(packagePath string, processes ...string) error {
	dir := service.ConfigDir(packagePath)
	for _, process := range processes {
		path := filepath.Join(dir, process)
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("failed to remove %s: %w", path, err)
		}
	}
	return nil
}

// WriteStable writes the stable units to the system and reloads the systemd daemon
func (s *datadogAgentService) WriteStable(ctx HookContext) error {
	if err := s.checkPlatformSupport(ctx); err != nil {
		return err
	}
	switch currentServiceManager(ctx.PackagePath) {
	case service.SystemdType:
		return writeEmbeddedSystemdUnitsAndReload(ctx, installableUnits(ctx, s.SystemdUnitsStable)...)
	case service.ProcmgrType:
		switch currentInitSystem() {
		case service.SystemdType:
			return writeEmbeddedProcmgrUnitsAndReload(ctx, installableUnits(ctx, s.ProcmgrUnitsStable)...)
		case service.UpstartType, service.SysvinitType:
			return nil // Nothing to do, files are embedded in the package
		default:
			return errors.New("unsupported service manager")
		}
	case service.UpstartType, service.SysvinitType:
		return nil // Nothing to do, files are embedded in the package
	default:
		return errors.New("unsupported service manager")
	}
}

// RemoveStable removes the stable units
func (s *datadogAgentService) RemoveStable(ctx HookContext) error {
	if err := s.checkPlatformSupport(ctx); err != nil {
		return err
	}
	switch currentServiceManager(ctx.PackagePath) {
	case service.SystemdType:
		return removeUnits(ctx, s.SystemdUnitsStable...)
	case service.ProcmgrType:
		switch currentInitSystem() {
		case service.SystemdType:
			return removeUnits(ctx, s.ProcmgrUnitsStable...)
		case service.UpstartType, service.SysvinitType:
			return nil // Nothing to do, files are embedded in the package
		default:
			return errors.New("unsupported service manager")
		}
	case service.UpstartType, service.SysvinitType:
		return nil // Nothing to do, files are embedded in the package
	default:
		return errors.New("unsupported service manager")
	}
}

// StartExperiment starts the experiment unit
func (s *datadogAgentService) StartExperiment(ctx HookContext) error {
	if err := s.checkPlatformSupport(ctx); err != nil {
		return err
	}
	switch currentServiceManager(ctx.PackagePath) {
	case service.SystemdType:
		units := experimentStartUnits(ctx, s.SystemdMainUnitExp)
		return systemd.StartUnit(ctx, units[0], units[1:]...)
	case service.ProcmgrType:
		switch currentInitSystem() {
		case service.SystemdType:
			units := experimentStartUnits(ctx, s.ProcmgrMainUnitExp)
			return systemd.StartUnit(ctx, units[0], units[1:]...)
		case service.UpstartType:
			return errors.New("experiments are not supported on upstart")
		case service.SysvinitType:
			return errors.New("experiments are not supported on sysvinit")
		default:
			return errors.New("unsupported service manager")
		}
	case service.UpstartType:
		return errors.New("experiments are not supported on upstart")
	case service.SysvinitType:
		return errors.New("experiments are not supported on sysvinit")
	default:
		return errors.New("unsupported service manager")
	}
}

// StopExperiment stops the experiment units
func (s *datadogAgentService) StopExperiment(ctx HookContext) error {
	if err := s.checkPlatformSupport(ctx); err != nil {
		return err
	}
	switch currentServiceManager(ctx.PackagePath) {
	case service.SystemdType:
		return systemd.StopUnits(ctx, s.SystemdMainUnitExp)
	case service.ProcmgrType:
		switch currentInitSystem() {
		case service.SystemdType:
			return systemd.StopUnits(ctx, s.ProcmgrMainUnitExp)
		case service.UpstartType, service.SysvinitType:
			return nil // Experiments are not supported on upstart or sysvinit
		default:
			return errors.New("unsupported service manager")
		}
	case service.UpstartType, service.SysvinitType:
		return nil // Experiments are not supported on upstart or sysvinit
	default:
		return errors.New("unsupported service manager")
	}
}

// WriteExperiment writes the experiment units to the system and reloads the systemd daemon
func (s *datadogAgentService) WriteExperiment(ctx HookContext) error {
	if err := s.checkPlatformSupport(ctx); err != nil {
		return err
	}
	switch currentServiceManager(ctx.PackagePath) {
	case service.SystemdType:
		return writeEmbeddedSystemdUnitsAndReload(ctx, installableUnits(ctx, s.SystemdUnitsExp)...)
	case service.ProcmgrType:
		switch currentInitSystem() {
		case service.SystemdType:
			return writeEmbeddedProcmgrUnitsAndReload(ctx, installableUnits(ctx, s.ProcmgrUnitsExp)...)
		case service.UpstartType:
			return errors.New("experiments are not supported on upstart")
		case service.SysvinitType:
			return errors.New("experiments are not supported on sysvinit")
		default:
			return errors.New("unsupported service manager")
		}
	case service.UpstartType:
		return errors.New("experiments are not supported on upstart")
	case service.SysvinitType:
		return errors.New("experiments are not supported on sysvinit")
	default:
		return errors.New("unsupported service manager")
	}
}

// RemoveExperiment removes the experiment units from the disk
func (s *datadogAgentService) RemoveExperiment(ctx HookContext) error {
	if err := s.checkPlatformSupport(ctx); err != nil {
		return err
	}
	switch currentServiceManager(ctx.PackagePath) {
	case service.SystemdType:
		return removeUnits(ctx, s.SystemdUnitsExp...)
	case service.ProcmgrType:
		switch currentInitSystem() {
		case service.SystemdType:
			return removeUnits(ctx, s.ProcmgrUnitsExp...)
		case service.UpstartType, service.SysvinitType:
			return nil // Experiments are not supported on upstart or sysvinit
		default:
			return errors.New("unsupported service manager")
		}
	case service.UpstartType, service.SysvinitType:
		return nil // Experiments are not supported on upstart or sysvinit
	default:
		return errors.New("unsupported service manager")
	}
}

// isAgentConfigFilePresent checks if the agent config file exists
func isAgentConfigFilePresent() (bool, error) {
	_, err := os.Stat("/etc/datadog-agent/datadog.yaml")
	if err != nil && !os.IsNotExist(err) {
		return false, fmt.Errorf("failed to check if /etc/datadog-agent/datadog.yaml exists: %v", err)
	}
	return !os.IsNotExist(err), nil
}

const (
	ociUnitsPath = "/etc/systemd/system"
	debUnitsPath = "/lib/systemd/system"
	rpmUnitsPath = "/usr/lib/systemd/system"
)

var unitInstallPaths = []string{ociUnitsPath, debUnitsPath, rpmUnitsPath}

// unitsPath returns the directory the package's unit files are installed to.
func unitsPath(ctx HookContext) (string, error) {
	switch ctx.PackageType {
	case PackageTypeDEB:
		return debUnitsPath, nil
	case PackageTypeRPM:
		return rpmUnitsPath, nil
	case PackageTypeOCI:
		return ociUnitsPath, nil
	default:
		return "", fmt.Errorf("unsupported package type: %s", ctx.PackageType)
	}
}

// unitType returns the generated unit flavor for the package type.
func unitType(ctx HookContext) (embedded.UnitType, error) {
	switch ctx.PackageType {
	case PackageTypeDEB, PackageTypeRPM:
		return embedded.UnitTypeDebRpm, nil
	case PackageTypeOCI:
		return embedded.UnitTypeOCI, nil
	default:
		return "", fmt.Errorf("unsupported package type: %s", ctx.PackageType)
	}
}

func removeUnits(ctx HookContext, units ...string) error {
	unitsPath, err := unitsPath(ctx)
	if err != nil {
		return err
	}
	for _, unit := range units {
		err := os.Remove(filepath.Join(unitsPath, unit))
		if err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("failed to remove unit: %v", err)
		}
	}
	return nil
}

func writeEmbeddedSystemdUnitsAndReload(ctx HookContext, units ...string) error {
	if err := writeUnitsAndReload(ctx, embedded.GetSystemdUnit, units...); err != nil {
		return err
	}
	return systemd.Reload(ctx)
}

func writeEmbeddedProcmgrUnitsAndReload(ctx HookContext, units ...string) error {
	if err := writeUnitsAndReload(ctx, embedded.GetProcmgrUnit, units...); err != nil {
		return err
	}
	return systemd.Reload(ctx)
}

type embeddedUnitGetter func(name string, unitType embedded.UnitType, ambiantCapabilitiesSupported bool) ([]byte, error)

func writeUnitsAndReload(ctx HookContext, get embeddedUnitGetter, units ...string) error {
	ambiantCapabilitiesSupported, err := isAmbiantCapabilitiesSupported()
	if err != nil {
		log.Errorf("failed to check if ambiant capabilities are supported: %v", err)
		ambiantCapabilitiesSupported = true // Assume true if we can't check
	}
	unitType, err := unitType(ctx)
	if err != nil {
		return err
	}
	unitsPath, err := unitsPath(ctx)
	if err != nil {
		return err
	}
	for _, unit := range units {
		content, err := get(unit, unitType, ambiantCapabilitiesSupported)
		if err != nil {
			return err
		}
		err = writeEmbeddedUnit(unitsPath, unit, content)
		if err != nil {
			return err
		}
	}
	return nil
}

func writeEmbeddedProcmgrProcesses(packagePath string, processes ...string) error {
	if len(processes) == 0 {
		return nil
	}
	for _, process := range processes {
		content, err := embedded.GetProcmgrProcess(process)
		if err != nil {
			return err
		}
		if err := service.WriteProcess(packagePath, process, content); err != nil {
			return err
		}
	}
	return nil
}

func writeEmbeddedUnit(dir string, unit string, content []byte) error {
	err := os.MkdirAll(dir, 0755)
	if err != nil {
		return fmt.Errorf("failed to create directory: %v", err)
	}
	err = os.WriteFile(filepath.Join(dir, unit), content, 0644)
	if err != nil {
		return fmt.Errorf("failed to write file: %v", err)
	}
	return nil
}

func reverseStringSlice(slice []string) []string {
	reversed := make([]string, len(slice))
	copy(reversed, slice)
	slices.Reverse(reversed)
	return reversed
}

func isAmbiantCapabilitiesSupported() (bool, error) {
	content, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return false, fmt.Errorf("failed to read /proc/self/status: %v", err)
	}
	return strings.Contains(string(content), "CapAmb:"), nil
}

// RestartDatadogAgent restarts the datadog-agent service if it is running
func RestartDatadogAgent(ctx context.Context) error {
	if ok, err := systemd.IsRunning(); err != nil || !ok {
		return nil
	}
	return systemd.RestartUnit(ctx, "datadog-agent.service")
}

var odbcConfigFiles = []string{"odbc.ini", "odbcinst.ini"}

// saveODBCConfig saves the ODBC configuration files from embedded/etc/ to the
// temporary directory so they can be restored after an upgrade.
func saveODBCConfig(packagePath string) error {
	for _, filename := range odbcConfigFiles {
		src := filepath.Join(packagePath, "embedded", "etc", filename)
		dst := filepath.Join(paths.RootTmpDir, filename)
		data, err := os.ReadFile(src)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return fmt.Errorf("failed to read %s: %w", src, err)
		}
		if err := os.WriteFile(dst, data, 0644); err != nil {
			return fmt.Errorf("failed to write %s: %w", dst, err)
		}
	}
	return nil
}

// restoreODBCConfig restores the ODBC configuration files from the temporary
// directory into the new package's embedded/etc/ directory after an upgrade.
func restoreODBCConfig(packagePath string) error {
	for _, filename := range odbcConfigFiles {
		src := filepath.Join(paths.RootTmpDir, filename)
		dstDir := filepath.Join(packagePath, "embedded", "etc")
		dst := filepath.Join(dstDir, filename)
		data, err := os.ReadFile(src)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return fmt.Errorf("failed to read %s: %w", src, err)
		}
		if err := os.MkdirAll(dstDir, 0755); err != nil {
			return fmt.Errorf("failed to create directory %s: %w", dstDir, err)
		}
		if err := os.WriteFile(dst, data, 0644); err != nil {
			return fmt.Errorf("failed to write %s: %w", dst, err)
		}
		_ = os.Remove(src)
	}
	return nil
}

func saveLogsRegistry(packagePath string) error {
	src := filepath.Join(packagePath, "run", "registry.json")
	dst := filepath.Join(paths.RootTmpDir, "registry.json")
	data, err := os.ReadFile(src)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("failed to read %s: %w", src, err)
	}
	if err := os.WriteFile(dst, data, 0644); err != nil {
		return fmt.Errorf("failed to write %s: %w", dst, err)
	}
	return nil
}

func restoreLogsRegistry(ctx HookContext) error {
	src := filepath.Join(paths.RootTmpDir, "registry.json")
	dstDir := filepath.Join(ctx.PackagePath, "run")
	dst := filepath.Join(dstDir, "registry.json")
	data, err := os.ReadFile(src)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("failed to read %s: %w", src, err)
	}
	if err := os.MkdirAll(dstDir, 0755); err != nil {
		return fmt.Errorf("failed to create directory %s: %w", dstDir, err)
	}
	if err := os.WriteFile(dst, data, 0644); err != nil {
		return fmt.Errorf("failed to write %s: %w", dst, err)
	}
	if err := logsRegistryPermissions.Ensure(ctx, ctx.PackagePath); err != nil {
		return fmt.Errorf("failed to set permissions on %s: %w", dst, err)
	}
	_ = os.Remove(src)
	return nil
}
