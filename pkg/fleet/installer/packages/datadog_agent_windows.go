// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package packages

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/DataDog/datadog-agent/pkg/util/winutil"
	"github.com/DataDog/datadog-agent/pkg/version"

	"github.com/DataDog/datadog-agent/pkg/fleet/installer/config"
	"github.com/DataDog/datadog-agent/pkg/fleet/installer/env"
	"github.com/DataDog/datadog-agent/pkg/fleet/installer/exec"
	extensionsPkg "github.com/DataDog/datadog-agent/pkg/fleet/installer/packages/extensions"
	windowssvc "github.com/DataDog/datadog-agent/pkg/fleet/installer/packages/service/windows"
	windowsuser "github.com/DataDog/datadog-agent/pkg/fleet/installer/packages/user/windows"
	"github.com/DataDog/datadog-agent/pkg/fleet/installer/repository"
	"github.com/DataDog/datadog-agent/pkg/fleet/installer/telemetry"
	"github.com/DataDog/datadog-agent/pkg/util/log"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
	"golang.org/x/sys/windows/svc"

	"github.com/DataDog/datadog-agent/pkg/fleet/installer/msi"
	"github.com/DataDog/datadog-agent/pkg/fleet/installer/paths"
	"github.com/DataDog/datadog-agent/pkg/fleet/installer/units"
	"github.com/DataDog/datadog-agent/pkg/fleet/installer/units/windowsunits"
)

// datadogAgentPackage is the package for the Datadog Agent
//
// Any hooks that cause the daemon to stop, e.g. uninstall/reinstall the Agent
// or stop/start the Agent services, must run in the background to allow the
// daemon to stop correctly. The Agent package manager for Linux relies on the
// async behavior of systemd to be able to run the hooks synchronously and return
// when they are done. However on Windows we need to perform this work ourselves.
// If this is not followed, then the daemon will fail to report the remote config
// task as DONE, and upon shutdown will hang until the fx timeout is hit.
// Use a custom packag-command to perform this background work.
var datadogAgentPackage = hooks{
	postInstall: postInstallDatadogAgent,
	preRemove:   preRemoveDatadogAgent,

	preStartExperiment:    preStartExperimentDatadogAgent,
	postStartExperiment:   postStartExperimentDatadogAgent,
	preStopExperiment:     preStopExperimentDatadogAgent,
	postStopExperiment:    postStopExperimentDatadogAgent,
	postPromoteExperiment: postPromoteExperimentDatadogAgent,

	postStartConfigExperiment:   postStartConfigExperimentDatadogAgent,
	preStopConfigExperiment:     preStopConfigExperimentDatadogAgent,
	postPromoteConfigExperiment: postPromoteConfigExperimentDatadogAgent,

	preInstallExtension:  preInstallExtensionDatadogAgent,
	postInstallExtension: postInstallExtensionDatadogAgent,
	preRemoveExtension:   preRemoveExtensionDatadogAgent,
}

const (
	watchdogStopEventName = "Global\\DatadogInstallerStop"
	// configExperimentRemovalTimeout bounds how long the services restart waits for
	// remove-config-experiment to restore the stable config.
	configExperimentRemovalTimeout = 2 * time.Minute
	oldInstallerDir                = "C:\\ProgramData\\Datadog Installer"
)

// getExtensionStoragePath returns the path where extension lists should be stored.
// On Windows, this is always the protected directory to ensure persistence across MSI upgrades.
func getExtensionStoragePath(_ string) string {
	return paths.ProtectedDir
}

// getAgentPackageState returns the current repository state for the agent package.
func getAgentPackageState() (repository.State, error) {
	repos := repository.NewRepositories(paths.PackagesPath, AsyncPreRemoveHooks)
	return repos.Get(agentPackage).GetState()
}

// postInstallDatadogAgent runs post install scripts for a given package.
func postInstallDatadogAgent(ctx HookContext) error {
	if ctx.PackageType != units.PackageTypeMSI {
		// OCI path: Remove old agent, install via MSI
		env := getenv()

		// remove the installer if it is installed
		// if nothing is installed this will return without an error
		err := removeInstallerIfInstalled(ctx)
		if err != nil {
			// failed to remove the installer
			return fmt.Errorf("failed to remove installer: %w", err)
		}

		// remove the Agent if it is installed
		// if nothing is installed this will return without an error
		err = removeAgentAndRecoverOnFailure(ctx)
		if err != nil {
			return fmt.Errorf("failed to remove Agent: %w", err)
		}

		// Install the new stable Agent without starting services.
		// Services are started after extensions are installed so that
		// the core agent discovers and starts extension services (e.g. DDOT).
		installOnlyArgs := append(ctx.WindowsArgs, "DD_INSTALL_ONLY=1")
		err = installAgentPackage(ctx, env, "stable", installOnlyArgs, "setup_agent.log")
		if err != nil {
			return err
		}
	}

	// Common for both OCI and MSI: Restore extensions.
	// For OCI fleet installs the MSI custom action fires RunPostInstallHook (PackageTypeMSI)
	// AND the OCI hook chain also calls restoreAgentExtensions. The Install() call inside
	// Restore is idempotent (extensions already marked in the DB are skipped), so the
	// double-restore is harmless.
	// Call SetPackage separately (not inside restoreAgentExtensions)
	agentVersion := getCurrentAgentVersion()
	// Detect whether this install is an experiment so hooks use the correct package path.
	// When the experiment MSI runs postInstall, isExperiment=true ensures PostInstallExtension
	// uses ExperimentPath() (resolved to the versioned dir) rather than StablePath().
	state, err := getAgentPackageState()
	if err != nil {
		log.Warnf("failed to get agent package state: %s", err)
	}
	isExperiment := state.Experiment == agentVersion
	if err := extensionsPkg.SetPackage(ctx, agentPackage, agentVersion, isExperiment); err != nil {
		return fmt.Errorf("failed to set package version in extensions db: %w", err)
	}
	if err := restoreAgentExtensions(ctx, agentVersion, isExperiment); err != nil {
		log.Warnf("failed to restore extensions: %s", err)
	}

	// install new extensions provided via environment variables
	// not during experiments, we don't expect new extensions to be installed, only restored
	if !isExperiment {
		if err := installAgentExtensions(ctx, agentVersion, isExperiment); err != nil {
			log.Warnf("failed to install extensions: %s", err)
		}
	}

	if err := ensureAgentProcmgrConfigs(); err != nil {
		return err
	}

	// No need to explicitly start the Agent here
	// - MSI: done at the end in StartDDServices custom action
	// - OCI: done at the end of setup script (setup.go)

	return nil
}

// preRemoveDatadogAgent runs pre remove scripts for a given package.
func preRemoveDatadogAgent(ctx HookContext) (err error) {
	// Don't return an error if the Agent is already not installed.
	// returning an error here will prevent the package from being removed
	// from the local repository.

	// Save and remove extensions (all package types)
	if ctx.Upgrade {
		if err := saveAgentExtensions(ctx, false); err != nil {
			log.Warnf("failed to save extensions: %s", err)
		}
	}
	if err := removeAgentExtensions(ctx, false); err != nil {
		log.Warnf("failed to remove extensions: %s", err)
	}

	if ctx.PackageType == units.PackageTypeMSI {
		// MSI custom action calling hook - done.
		// Note: the save file written above lives in ProtectedDir which intentionally persists
		// across MSI upgrades. It is not cleaned up on full uninstall so that a subsequent
		// reinstall can potentially re-use it, which is an acceptable trade-off.
		return nil
	}

	// OCI path: Run MSI to uninstall
	if !ctx.Upgrade {
		return removeAgentAndRecoverOnFailure(ctx, ctx.WindowsArgs...)
	}
	return nil
}

func resolveDatadogProgramFilesInstallRoot() (string, error) {
	installRoot := paths.ResolveDatadogProgramFilesDir()
	if installRoot == "" {
		return "", errors.New("cannot resolve Datadog Agent install path for processes.d")
	}
	if resolved, err := filepath.EvalSymlinks(installRoot); err == nil {
		installRoot = resolved
	}
	paths.DatadogProgramFilesDir = installRoot
	return installRoot, nil
}

// agentProcmgrConfigs are the processes.d entries of the Agent package, written only when the
// binary they run, relative to the install root, is installed.
var agentProcmgrConfigs = []struct {
	unit   units.Unit
	binary string
}{
	{windowsunits.Procmgr.DataPlane, `bin\agent\agent-data-plane.exe`},
	{windowsunits.Procmgr.Action, `bin\agent\privateactionrunner.exe`},
	{windowsunits.Procmgr.ActionExecutor, `bin\agent\privateactionrunner.exe`},
	{windowsunits.Procmgr.ParControl, `bin\agent\par-control.exe`},
	{windowsunits.Procmgr.Process, `bin\agent\process-agent.exe`},
	{windowsunits.Procmgr.Sysprobe, `bin\agent\system-probe.exe`},
	{windowsunits.Procmgr.Trace, `bin\agent\trace-agent.exe`},
	{windowsunits.Procmgr.Security, `bin\agent\security-agent.exe`},
}

func ensureAgentProcmgrConfigs() error {
	installRoot, err := resolveDatadogProgramFilesInstallRoot()
	if err != nil {
		return err
	}
	for _, config := range agentProcmgrConfigs {
		name := config.unit.ServiceName(false)
		if !env.FromEnv().ProcessManagerEnabled {
			if err := removeUnit(config.unit, units.PackageTypeMSI, false); err != nil {
				log.Warnf("could not remove stale process manager config %s: %v", name, err)
			}
			continue
		}
		if _, err := os.Stat(filepath.Join(installRoot, config.binary)); err != nil {
			log.Debugf("processes.d: skip writing %s: %v", name, err)
			continue
		}
		if err := writeUnit(config.unit, units.PackageTypeMSI, false); err != nil {
			return fmt.Errorf("failed to write %s process manager config: %w", name, err)
		}
	}
	return nil
}

var checkAgentFlavorForExperiment = msi.CheckAgentFlavor

// preStartExperimentDatadogAgent checks prerequisites before starting the experiment
//
// These checks are intended to prevent entering a state where we are unable to reinstall stable
// and the host is left without the Agent installed.
//
// Performing the checks in the "pre" hook allows us to return an error before the
// experiment state is created, which allows us to skip stop_experiment which would
// otherwise unecessarily try to uninstall and then reinstall the stable Agent.
func preStartExperimentDatadogAgent(_ HookContext) error {
	env := getenv()
	// Reject a cross-flavor update before the experiment is recorded or any services
	// are stopped. The downloader selects the experiment flavor using FIPSMode.
	// A FIPS installation may otherwise be upgraded with a standard Agent package.
	// Detailed MSI registration is recorded at the removal boundary instead.
	if err := checkAgentFlavorForExperiment(env.FIPSMode); err != nil {
		return fmt.Errorf("cannot start remote update: %w", err)
	}
	if err := windowsuser.ValidateAgentUserRemoteUpdatePrerequisites(env.MsiParams.AgentUserName); err != nil {
		return fmt.Errorf("cannot start remote update: %w", err)
	}
	return nil
}

// observeAgentMSIInventory adds current-flavor details only for an anomaly.
// Diagnostic reads must not prevent an MSI operation. No raw registry values,
// source paths or credentials are included in the snapshot.
func observeAgentMSIInventory(span *telemetry.Span, phase string, fipsMode bool) {
	inventory, err := msi.InspectAgentMSIInventory(fipsMode)
	if err != nil {
		span.SetTag("msi_registration_"+phase+"_inspection_error", "inventory_unavailable")
		log.Warnf("Could not inspect Agent MSI registration (%s): %v", phase, err)
		return
	}
	data, err := json.Marshal(inventory)
	if err != nil {
		span.SetTag("msi_registration_"+phase+"_inspection_error", "encoding_failed")
		log.Warnf("Could not encode Agent MSI inventory (%s): %v", phase, err)
		return
	}
	span.SetTag("msi_registration_"+phase+"_products", string(data))
	log.Warnf("Unusual Agent MSI inventory (%s): %s", phase, data)
}

// postStartExperimentDatadogAgent stops the watchdog and launches a new process to start the experiment in the background.
func postStartExperimentDatadogAgent(ctx HookContext) error {
	// open event that signal the end of the experiment
	// this will terminate other running instances of the watchdog
	// this allows for running multiple experiments in sequence
	_ = setWatchdogStopEvent()

	return launchPackageCommandInBackground(ctx.Context, getenv(), "postStartExperimentBackground")
}

// postStartExperimentDatadogAgentBackground uninstalls the Agent, installs the experiment,
// and then stays running to ensure the experiment is running.
//
// Function requirements:
//   - be its own process, not run within the daemon
//   - be run from a copy of the installer, not from the install path,
//     to avoid locking the executable
//
// Rollback notes:
// The Agent package uses an MSI to manage the installation.
// This restricts us to one install present at a time, the previous version
// must always be removed before installing the new version.
// Thus we need a way to rollback to the previous version if installing the
// new version fails, or if the new version fails to start.
// This function/process will stay running for a time after installing the
// new Agent version to ensure the new daemon is running.
//   - If the new daemon is working properly then it will receive "promote"
//     from the backend and will set an event to stop the watchdog.
//   - If the new daemon fails to start, then after a timeout the watchdog will
//     restore the previous version, which should start and then receive
//     "stop experiment" from the backend.
func postStartExperimentDatadogAgentBackground(ctx context.Context) error {
	// must get env before uninstalling the Agent since it may read from the registry
	env := getenv()
	hookCtx := HookContext{Context: ctx, PackagePath: paths.DatadogProgramFilesDir}

	// Save and remove stable extensions before uninstalling the stable agent.
	// PreRemoveExtension cleans up after the stable version (stops DDOT service, etc.).
	if err := saveAgentExtensions(hookCtx, false); err != nil {
		log.Warnf("failed to save extensions: %s", err)
	}
	if err := removeAgentExtensions(hookCtx, false); err != nil {
		log.Warnf("failed to remove extensions: %s", err)
	}

	// remove the Agent if it is installed
	// if nothing is installed this will return without an error
	removeCtx, cancelRemoveCtx := context.WithTimeout(ctx, 5*time.Minute)
	defer cancelRemoveCtx()
	err := removeAgentAndRecoverOnFailure(removeCtx)
	if err != nil {
		return err
	}

	args := getStartExperimentMSIArgs()
	// Note: Do not change this timeout without considering the timeout in the fleet backend.
	//       If our retry exceeds the fleet backend timeout then the experiment will fail anyway.
	//       At time of writing, the fleet backend timeouts are:
	//       - 10 minutes for the update task to be marked as DONE
	//       - 15 minutes for the installer to poll remote config
	installCtx, cancelInstallCtx := context.WithTimeout(ctx, 5*time.Minute)
	defer cancelInstallCtx()
	err = installAgentPackage(installCtx, env, "experiment", args, "start_agent_experiment.log")
	if err != nil {
		// we failed to install the Agent, we need to restore the stable Agent
		// to leave the system in a consistent state.
		// if the reinstall of the stable fails again we can't do much.
		restoreErr := restoreStableAgentFromExperiment(ctx, env)
		if restoreErr != nil {
			log.Error(restoreErr)
			err = fmt.Errorf("%w, %w", err, restoreErr)
		}
		return err
	}

	// now we start our watchdog to make sure the Agent is running
	// and we can restore the stable Agent if it stops.
	err = startWatchdog(ctx, time.Now().Add(getWatchdogTimeout()))
	if err != nil {
		log.Errorf("Watchdog failed: %s", err)
		// we failed to start the watchdog, the Agent stopped, or we received a timeout
		// we need to restore the stable Agent to leave the system in a consistent state.
		restoreErr := restoreStableAgentFromExperiment(ctx, env)
		if restoreErr != nil {
			log.Error(restoreErr)
			err = fmt.Errorf("%w, %w", err, restoreErr)
		}
		return err
	}

	return nil
}

// preStopExperimentDatadogAgent checks the rollback MSI before state changes.
func preStopExperimentDatadogAgent(_ HookContext) error {
	_, err := msi.FindAgentMSI(filepath.Join(paths.PackagesPath, agentPackage, "stable"), env.FromEnv().FIPSMode)
	if err != nil {
		return fmt.Errorf("invalid rollback MSI: %w", err)
	}
	return nil
}

// postStopExperimentDatadogAgent stops the watchdog and launches a new process to stop the experiment.
func postStopExperimentDatadogAgent(ctx HookContext) (err error) {
	// set watchdog stop to make sure the watchdog stops
	// don't care if it fails cause we will proceed with the stop anyway
	// this will just stop a watchdog that is running
	_ = setWatchdogStopEvent()

	return launchPackageCommandInBackground(ctx.Context, getenv(), "postStopExperimentBackground")
}

// postStopExperimentDatadogAgentBackground uninstalls the Agent and then reinstalls the stable Agent,
//
// Function requirements:
//   - be its own process, not run within the daemon
//   - be run from a copy of the installer, not from the install path,
//     to avoid locking the executable
func postStopExperimentDatadogAgentBackground(ctx context.Context) (err error) {
	// Recheck before uninstalling the running Agent.
	if err := preStopExperimentDatadogAgent(HookContext{Context: ctx}); err != nil {
		return err
	}
	// must get env before uninstalling the Agent since it may read from the registry
	env := getenv()
	hookCtx := HookContext{Context: ctx, PackagePath: paths.DatadogProgramFilesDir}

	if err := removeAgentExtensions(hookCtx, true); err != nil {
		log.Warnf("failed to remove experiment extensions: %s", err)
	}

	// remove the Agent
	err = removeAgentAndRecoverOnFailure(ctx)
	if err != nil {
		return fmt.Errorf("failed to remove Agent: %w", err)
	}

	// reinstall the stable Agent
	// The fleet backend does no more work after sending stop_experiment,
	// so we do not need to limit the timeout here as we do when starting the experiment.
	err = installAgentPackage(ctx, env, "stable", nil, "restore_stable_agent.log")
	if err != nil {
		// we failed to reinstall the stable Agent
		// we can't do much here
		return fmt.Errorf("failed to reinstall stable Agent: %w", err)
	}

	return nil
}

// postPromoteExperimentDatadogAgent runs post promote scripts for a given package.
func postPromoteExperimentDatadogAgent(ctx HookContext) error {
	err := setWatchdogStopEvent()
	if err != nil {
		// if we can't set the event it means the watchdog has failed
		// In this case, we were already premoting the experiment
		// so we can return without an error as all we were about to do
		// is stop the watchdog
		log.Errorf("failed to set promote event: %s", err)
	}

	// Promote extensions from experiment to stable
	if err := extensionsPkg.Promote(ctx.Context, agentPackage); err != nil {
		log.Warnf("failed to promote extensions: %s", err)
	}

	return nil
}

func startWatchdog(_ context.Context, timeout time.Time) error {

	// open events that signal the end of the experiment
	stopEvent, err := createEvent()
	if err != nil {
		return fmt.Errorf("could not create events: %w", err)
	}
	defer windows.CloseHandle(stopEvent)

	// open services we are watching
	// use winutil.OpenSCManager so we can narrow the access permissions
	m, err := winutil.OpenSCManager(windows.SC_MANAGER_CONNECT)
	if err != nil {
		return fmt.Errorf("failed to connect to service manager: %w", err)
	}
	defer m.Disconnect()

	instService, err := winutil.OpenService(m, windowsunits.SCM.Installer.ServiceName(false), windows.SERVICE_QUERY_STATUS|windows.SERVICE_START)
	if err != nil {
		return fmt.Errorf("could not access service: %w", err)
	}
	defer instService.Close()

	dataDogService, err := winutil.OpenService(m, windowsunits.SCM.CoreAgent.ServiceName(false), windows.SERVICE_QUERY_STATUS|windows.SERVICE_START)
	if err != nil {
		return fmt.Errorf("could not access service: %w", err)
	}
	defer dataDogService.Close()

	// Start the services we intend to monitor
	// Relying on the MSI or another tool to start the services before this
	// call can be racy, particularly since the MSI only starts the Agent
	// service, which in turn starts the Installer service sometime later.
	// On success, Start() blocks until the service enters StartPending state.
	_ = instService.Start()
	_ = dataDogService.Start()
	// Ignore errors from starting the services, the following loop will
	// detect if the services are not running and return an error.

	// main watchdog loop
	// Watch the Installer and Agent services and ensure they stay running
	// The Agent MSI starts them initially.
	for time.Now().Before(timeout) {
		// check the Installer service
		status, err := instService.Query()
		if err != nil {
			return fmt.Errorf("could not query service: %w", err)
		}
		if status.State != svc.Running && status.State != svc.StartPending {
			// the service has died
			// we need to restore the stable Agent
			// return an error to signal the caller to restore the stable Agent
			return errors.New("Datadog Installer is not running")
		}

		// check the Agent service
		status, err = dataDogService.Query()
		if err != nil {
			return fmt.Errorf("could not query service: %w", err)
		}
		if status.State != svc.Running && status.State != svc.StartPending {
			// the service has died
			// we need to restore the stable Agent
			// return an error to signal the caller to restore the stable Agent
			return errors.New("Datadog Agent is not running")
		}

		// wait for the events to be signaled with a timeout
		events, err := windows.WaitForMultipleObjects([]windows.Handle{stopEvent}, false, 1000)
		if err != nil {
			return fmt.Errorf("could not wait for events: %w", err)
		}
		if events == windows.WAIT_OBJECT_0 {
			// the promote event was signaled
			// this means we are done with the experiment
			// we can return without an error
			return nil
		}

	}

	return errors.New("watchdog timeout")

}

func installAgentPackage(ctx context.Context, env *env.Env, target string, args []string, logFileName string) (err error) {
	span, ctx := telemetry.StartSpanFromContext(ctx, "install_agent")
	defer func() { span.Finish(err) }()

	rootPath := ""
	_, err = os.Stat(paths.RootTmpDir)
	// If bootstrap has not been called before, `paths.RootTmpDir` might not exist
	if err == nil {
		// we can use the default tmp dir because it exists
		rootPath = paths.RootTmpDir
	}
	tempDir, err := os.MkdirTemp(rootPath, "datadog-agent")
	if err != nil {
		return err
	}
	logFile := path.Join(tempDir, logFileName)

	// create args
	// need to carry these over as we are uninstalling the agent first
	// and we need to reinstall it with the same configuration
	// and we wipe out our registry keys containing the configuration
	// that the next install would have used
	props := map[string]string{
		"FLEET_INSTALL":     "1",
		"SKIP_INSTALL_INFO": "1",
		// carry over directories directly
		"APPLICATIONDATADIRECTORY": env.MsiParams.ApplicationDataDirectory,
		"PROJECTLOCATION":          env.MsiParams.ProjectLocation,
	}

	opts := []msi.MsiexecOption{
		msi.Install(),
		msi.WithMsiFromPackagePath(target, agentPackage, env.FIPSMode),
		msi.WithLogFile(logFile),
		msi.WithAgentInventoryOnError(env.FIPSMode),
	}
	// msi.Cmd() places typed properties after raw args on the command line regardless of
	// option order, so a getenv() fallback (AgentUserName, AgentUserKeepRights) would
	// silently win over an explicit value already in args. Guard against that.
	// AgentUserPassword has no fallback, so it's not at risk.
	if env.MsiParams.AgentUserName != "" && !argsHaveProperty(args, "DDAGENTUSER_NAME") {
		opts = append(opts, msi.WithDdAgentUserName(env.MsiParams.AgentUserName))
	}
	if env.MsiParams.AgentUserPassword != "" {
		opts = append(opts, msi.WithDdAgentUserPassword(env.MsiParams.AgentUserPassword))
	}
	if env.MsiParams.AgentUserKeepRights != "" && !argsHaveProperty(args, "DDAGENTUSER_KEEP_RIGHTS") {
		opts = append(opts, msi.WithDdAgentUserKeepRights(env.MsiParams.AgentUserKeepRights))
	}
	opts = append(opts, msi.WithProperties(props))
	// append input args last so they can take precedence
	opts = append(opts, msi.WithAdditionalArgs(args))

	cmd, err := msi.Cmd(opts...)
	if err != nil {
		return fmt.Errorf("failed to create MSI command: %w", err)
	}
	err = cmd.Run(ctx)
	if err != nil {
		err = fmt.Errorf("failed to install Agent %s: %w\nLog file located at: %s", target, err, logFile)
		var msiErr *msi.MsiexecError
		if errors.As(err, &msiErr) {
			err = fmt.Errorf("%w\n%s", err, msiErr.ProcessedLog)
		}
		return err
	}
	return nil
}

// argsHaveProperty returns true if args already contains an explicit "property=value" entry
// for the given MSI property.
func argsHaveProperty(args []string, property string) bool {
	prefix := property + "="
	for _, arg := range args {
		if strings.HasPrefix(arg, prefix) {
			return true
		}
	}
	return false
}

// uninstallProduct handles the shared Fleet /x properties and telemetry.
// The caller chooses whether the target comes from an Uninstall name lookup
// or an already-selected MSI ProductCode.
func uninstallProduct(ctx context.Context, target msi.MsiexecOption, windowsArgs []string, extra ...msi.MsiexecOption) (err error) {
	span, ctx := telemetry.StartSpanFromContext(ctx, "remove_agent")
	defer func() { span.Finish(err) }()
	options := []msi.MsiexecOption{
		msi.WithProperties(map[string]string{"FLEET_INSTALL": "1"}),
		msi.WithAdditionalArgs(windowsArgs),
	}
	return msi.RemoveProduct(ctx, target, append(options, extra...)...)
}

// agentRemovalPlan keeps the read-only MSI state-5 lookup separate from
// stopping services, invoking msiexec, and reconciling registry entries.
// An empty installedCodes list is a normal not-installed case, not an anomaly.
type agentRemovalPlan struct {
	fipsMode       bool
	installedCodes []string
	code           string
}

// planAgentRemoval chooses at most one installed Agent ProductCode for /x,
// or none if no Agent MSI reports installed.
//
// Uninstall registry entries and MSI's installed-product state can disagree.
// An MSI bug can also make multiple Agent products report as installed. Running
// /x for each might work, but it would run our custom actions multiple times
// and could cause undefined or undesirable behavior.
//
// For now, when multiple products report installed, we select one target
// rather than attempting to uninstall them all. The later reconciliation can
// unregister another state-5 code after that single successful /x; this is an
// intentional tradeoff until repeated Agent custom actions can be made safe.
func planAgentRemoval(fipsMode bool) (agentRemovalPlan, error) {
	plan := agentRemovalPlan{fipsMode: fipsMode}
	var err error
	// Step 1: Collect all installed Agent MSI ProductCodes.
	plan.installedCodes, err = msi.InstalledAgentProductCodes(fipsMode)
	if err != nil {
		return plan, err
	}
	// Step 2: Select at most one Agent MSI ProductCode to remove.
	// Short path: no Agent is installed, or only one code needs removal.
	switch len(plan.installedCodes) {
	case 0:
		return plan, nil // No Agent installed; no /x needed.
	case 1:
		plan.code = plan.installedCodes[0]
		return plan, nil
	}
	// Long path: prefer the stable package MSI if it is among the installed codes.
	// If it is missing, unreadable, or not installed, use version evidence instead.
	stableCode := ""
	if filename, findErr := msi.FindAgentMSI(filepath.Join(paths.PackagesPath, agentPackage, "stable"), fipsMode); findErr == nil {
		stableCode, _ = msi.ReadMSIProductCode(filename)
	}
	binaryVersion := ""
	if executable, executableErr := os.Executable(); executableErr == nil {
		if info, infoErr := winutil.GetFileVersionInfoStrings(executable); infoErr == nil {
			binaryVersion = info.FileVersionNumeric
		}
	}
	uninstall, _ := msi.FindUninstallRegistryProductCodes(msi.AgentProductName(fipsMode))
	plan.code = selectAgentRemovalCode(plan.installedCodes, stableCode, binaryVersion, msi.AgentMSIProductVersion, uninstall)
	return plan, nil
}

// compareMSIVersions compares numeric MSI version components, never strings.
func compareMSIVersions(left, right string) int {
	l, lOK := parseMSIVersion(left)
	r, rOK := parseMSIVersion(right)
	if !lOK || !rOK {
		return 0
	}
	for i := range l {
		if l[i] < r[i] {
			return -1
		}
		if l[i] > r[i] {
			return 1
		}
	}
	return 0
}

func parseMSIVersion(version string) ([4]uint64, bool) {
	var result [4]uint64
	parts := strings.Split(version, ".")
	if len(parts) < 3 || len(parts) > 4 {
		return result, false
	}
	for i, part := range parts {
		number, err := strconv.ParseUint(part, 10, 32)
		if err != nil {
			return result, false
		}
		result[i] = number
	}
	return result, true
}

// selectAgentRemovalCode chooses one /x target when multiple Agent ProductCodes
// report installed. Prefer the stable package's code if it is installed, then
// a product whose MSI version matches the running binary, then the highest
// readable MSI version. Codes are sorted to break version ties deterministically.
//
// If no version is readable, prefer the first Uninstall entry whose code is
// confirmed installed. Only when none matches do we preserve the legacy first
// Uninstall entry (or skip /x when none exists).
func selectAgentRemovalCode(codes []string, stableCode, binaryVersion string, productVersion func(string) (string, error), uninstall []*msi.Product) string {
	for _, code := range codes {
		if stableCode != "" && strings.EqualFold(code, stableCode) {
			return code
		}
	}
	ordered := append([]string(nil), codes...)
	sort.Strings(ordered) // deterministic tie-breaking
	bestCode, bestVersion := "", ""
	for _, code := range ordered {
		v, err := productVersion(code)
		if err != nil {
			continue
		}
		if _, valid := parseMSIVersion(v); !valid {
			continue
		}
		if _, valid := parseMSIVersion(binaryVersion); valid && compareMSIVersions(v, binaryVersion) == 0 {
			return code
		}
		if bestCode == "" || compareMSIVersions(v, bestVersion) > 0 {
			bestCode, bestVersion = code, v
		}
	}
	if bestCode != "" {
		return bestCode
	}
	for _, product := range uninstall {
		guid, err := windows.GUIDFromString(product.Code)
		if err != nil {
			continue
		}
		for _, code := range codes {
			if strings.EqualFold(code, guid.String()) {
				return code
			}
		}
	}
	if len(uninstall) > 0 {
		return uninstall[0].Code // Legacy fallback when no Uninstall entry matches an installed product.
	}
	return "" // Legacy behavior when no Uninstall entry is available.
}

// Record one full inventory for unusual removals that did not fail msiexec.
// Failed /x and /i commands capture their own inventory in the msiexec span.
func recordAgentRemovalAnomaly(ctx context.Context, plan agentRemovalPlan) {
	span, _ := telemetry.StartSpanFromContext(ctx, "agent_msi_registration_anomaly")
	span.SetTag("msi_uninstall_installed_product_codes", strings.Join(plan.installedCodes, ","))
	if len(plan.installedCodes) > 1 {
		if plan.code == "" {
			span.SetTag("msi_uninstall_selection", "no_target")
		} else {
			span.SetTag("msi_uninstall_selection", "selected_target")
		}
	} else {
		span.SetTag("msi_uninstall_selection", "single_installed_product")
	}
	if plan.code != "" {
		span.SetTag("msi_uninstall_selected_product_code", plan.code)
	}
	observeAgentMSIInventory(span, "after_removal", plan.fipsMode)
	span.Finish(nil)
}

// removeAgentAndRecoverOnFailure plans, uninstalls and reconciles the Agent.
// If stopping services or /x fails, it restarts services. Registration cleanup
// is best-effort; the caller can proceed with installation or removal.
func removeAgentAndRecoverOnFailure(ctx context.Context, windowsArgs ...string) (err error) {
	// Capture MSI settings before uninstalling: /x can erase their registry values.
	previousEnv := getenv()

	// Step 1: Resolve ambiguous selection before stopping services. A read-only
	// preflight error must not trigger either recovery path.
	plan, err := planAgentRemoval(previousEnv.FIPSMode)
	if err != nil {
		return err
	}

	// Service stop or /x failure needs recovery. /x should have rolled back,
	// so restart services (including after a partial stop).
	defer func() {
		if err != nil {
			if startErr := windowssvc.NewWinServiceManager().StartAgentServices(ctx); startErr != nil {
				err = errors.Join(err, startErr)
			}
		}
	}()

	// Step 2: Stop all Agent services only after read-only preflight. This helps
	// avoid the InstallValidate delay in msi.dll. Even a partial stop needs a
	// restart if the service manager returns an error.
	if err := windowssvc.NewWinServiceManager().StopAllAgentServices(ctx); err != nil {
		return fmt.Errorf("failed to stop all Agent services: %w", err)
	}

	// Step 3: Run /x at most once. If multiple products report installed but no
	// target can be selected, preserve the legacy skip of /x and let /i decide.
	if len(plan.installedCodes) > 1 && plan.code == "" {
		log.Warnf("Multiple %s MSIs report installed (%s), but no uninstall target could be selected; preserving the legacy skip of /x", msi.AgentProductName(plan.fipsMode), strings.Join(plan.installedCodes, ", "))
		recordAgentRemovalAnomaly(ctx, plan)
		return nil // Legacy behavior: no selected Uninstall code means no /x.
	}
	if plan.code != "" {
		if err := uninstallProduct(ctx, msi.WithProductCode(plan.code), windowsArgs,
			msi.WithAgentInventoryOnError(plan.fipsMode),
		); err != nil {
			return err // In particular, do not hide a missing-source 1612.
		}
		if len(plan.installedCodes) > 1 {
			recordAgentRemovalAnomaly(ctx, plan)
		}
	}
	// Step 4: A successful /x (or no installed Agent) is the cleanup boundary.
	// Reconciliation may also unregister a second state-5 product: we deliberately
	// avoid running /x twice and repeating Agent custom actions. Cleanup is
	// best-effort: leftover entries may cause an MSI install to fail, but after
	// removing the Agent we must run an MSI to install the experiment or restore
	// stable anyway. For explicit removal, finish without reinstalling. Do not
	// restart services after /x has removed them.
	cleanup, cleanupErr := msi.CleanAgentRegistration(ctx, plan.fipsMode)
	if cleanupErr != nil {
		log.Warnf("Could not reconcile Agent MSI registration after uninstall: %v", cleanupErr)
	}
	if cleanup.Repaired > 0 {
		log.Infof("Removed %d stale Agent MSI registration entries; retained backups at %v", cleanup.Repaired, cleanup.BackupPaths)
	}
	return nil
}

func removeInstallerIfInstalled(ctx context.Context) (err error) {
	const productName = "Datadog Installer"
	if msi.IsProductInstalled(productName) {
		if err := uninstallProduct(ctx, msi.WithProductName(productName), nil); err != nil {
			// MSI rollback might have restored the Installer, but we cannot be sure.
			log.Errorf("failed to remove product %s: %s", productName, err)
			return err
		}
		// remove the old installer directory
		// check that owner of oldInstallerDir is admin/system
		if nil == paths.IsDirSecure(oldInstallerDir) {
			err = os.RemoveAll(oldInstallerDir)
			if err != nil {
				return fmt.Errorf("could not remove old installer directory: %w", err)
			}
		} else {
			log.Warnf("old installer directory is not secure, not removing: %s", oldInstallerDir)
		}
	}
	return nil
}

// createEvent returns a new manual reset event that stops the watchdog when set.
// it is expected to be set by the new daemon upon promoteExperiment
//
// https://learn.microsoft.com/en-us/windows/win32/api/synchapi/nf-synchapi-createeventw
func createEvent() (windows.Handle, error) {
	return windows.CreateEvent(nil, 1, 0, windows.StringToUTF16Ptr(watchdogStopEventName))
}

func setWatchdogStopEvent() error {
	event, err := windows.OpenEvent(windows.EVENT_MODIFY_STATE, false, windows.StringToUTF16Ptr(watchdogStopEventName))
	if err != nil {
		return fmt.Errorf("failed to open event: %w", err)
	}
	defer windows.CloseHandle(event)

	err = windows.SetEvent(event)
	if err != nil {
		return fmt.Errorf("failed to set event: %w", err)
	}
	return nil
}

// getWatchdogTimeout returns the duration the watchdog will run before stopping the experiment
// and restoring the stable Agent.
//
// Default is 60 minutes.
//
// The timeout can be configured by setting the registry key to the desired timeout in minutes:
// `HKEY_LOCAL_MACHINE\SOFTWARE\Datadog\Datadog Agent\WatchdogTimeout`
func getWatchdogTimeout() time.Duration {
	defaultTimeout := 60 * time.Minute

	// open the registry key
	keyname := "SOFTWARE\\Datadog\\Datadog Agent"
	k, err := registry.OpenKey(registry.LOCAL_MACHINE,
		keyname,
		registry.ALL_ACCESS)
	if err != nil {
		// if the key isn't there, we might be running a standalone binary that wasn't installed through MSI
		log.Debugf("Windows installation key root not found, using default")
		return defaultTimeout
	}
	defer k.Close()
	val, _, err := k.GetIntegerValue("WatchdogTimeout")
	if err != nil {
		log.Warnf("Windows installation key watchdogTimeout not found, using default")
		return defaultTimeout
	}
	return time.Duration(val) * time.Minute
}

// getAgentUserKeepRightsFromRegistry is a package-level var so tests can override it without
// touching the real registry.
var getAgentUserKeepRightsFromRegistry = windowsuser.GetAgentUserKeepRightsFromRegistry

// getenv returns an Env struct with values from the environment, supplemented by values from the registry.
//
// See also env.FromEnv()
//
// This function prefers values from the environment, falling back to the registry if not set, for values:
//   - Agent user name
//   - Project location
//   - Application data directory
//   - Agent user keep-rights opt-out
//
// This accomplishes the following:
//   - ensures setup carries over settings from previous installs (i.e. before remote updates)
//   - ensures subcommands provide the correct options even if the MSI removes the registry keys (like during rollback)
func getenv() *env.Env {
	env := env.FromEnv()

	// This function prefers values from the environment, with a fallback if not set, for values:
	//   - Agent user name (fallback to service user)
	//   - Project location
	//   - Application data directory
	//   - Agent user keep-rights opt-out (fallback to registry)
	//
	// Using service allows for remote updates to work when the hostname changes
	if env.MsiParams.AgentUserName == "" {
		user, err := windowsuser.GetAgentUserFromService()
		if err != nil {
			if !errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST) {
				log.Warnf("Could not read Agent user from service: %v", err)
			}
		} else {
			env.MsiParams.AgentUserName = user
		}
	}

	// fallback to registry for custom paths
	if env.MsiParams.ProjectLocation == "" {
		env.MsiParams.ProjectLocation = paths.DatadogProgramFilesDir
	}
	if env.MsiParams.ApplicationDataDirectory == "" {
		env.MsiParams.ApplicationDataDirectory = paths.DatadogDataDir
	}

	// fallback to registry for the DDAGENTUSER_KEEP_RIGHTS opt-out. Fleet upgrades uninstall
	// then reinstall the MSI as two transactions, wiping the registry copy in between, so we
	// read it here - before the uninstall - to carry it forward.
	if env.MsiParams.AgentUserKeepRights == "" {
		keepRights, err := getAgentUserKeepRightsFromRegistry()
		if err != nil {
			log.Warnf("Could not read DDAGENTUSER_KEEP_RIGHTS from registry: %v", err)
		} else if keepRights != "" {
			env.MsiParams.AgentUserKeepRights = keepRights
		}
	}

	return env
}

func newInstallerExec(env *env.Env) (*exec.InstallerExec, error) {
	installerBin, err := exec.GetExecutable()
	if err != nil {
		return nil, fmt.Errorf("could not get installer executable path: %w", err)
	}
	installerBin, err = filepath.EvalSymlinks(installerBin)
	if err != nil {
		return nil, fmt.Errorf("could not get resolve installer executable path: %w", err)
	}
	installer := exec.NewInstallerExec(env, installerBin)
	return installer, nil
}

// restoreStableAgentFromExperiment restores the stable Agent using the remove-experiment command.
//
// call remove-experiment to:
//   - remove current version and reinstall stable version
//   - update repository state / remove experiment link
//
// The updated repository state will cause the stable daemon to skip the stop-experiment
// operation received from the backend, which avoids reinstalling the stable Agent again.
func restoreStableAgentFromExperiment(ctx context.Context, env *env.Env) error {
	installer, err := newInstallerExec(env)
	if err != nil {
		return fmt.Errorf("failed to create installer exec: %w", err)
	}
	err = installer.RemoveExperiment(ctx, agentPackage)
	if err != nil {
		return fmt.Errorf("failed to restore stable Agent: %w", err)
	}
	return nil
}

// getStartExperimentMSIArgs returns additional MSI arguments to be passed during experiment installation.
//
// This is primarily used for testing purposes to inject custom MSI arguments during experiment installation,
// for example, to add WIXFAILWHENDEFERRED=1 to test MSI rollback.
// The arguments are read from the registry key "HKLM\SOFTWARE\Datadog\Datadog Agent\ExperimentMSIArgs".
func getStartExperimentMSIArgs() []string {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE,
		`SOFTWARE\Datadog\Datadog Agent`,
		registry.ALL_ACCESS)
	if err != nil {
		return []string{}
	}
	defer k.Close()

	args, _, err := k.GetStringsValue("StartExperimentMSIArgs")
	if err != nil {
		return []string{}
	}

	return args
}

// setFleetPoliciesDir sets the fleet_policies_dir registry value to the given path.
//
// On Agent start, the config package copies this registry key to the Agent config value
// of the same name using Config.AddOverrideFunc.
func setFleetPoliciesDir(path string) error {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE,
		"SOFTWARE\\Datadog\\Datadog Agent",
		registry.ALL_ACCESS)
	if err != nil {
		return fmt.Errorf("failed to open registry key: %w", err)
	}
	defer k.Close()

	err = k.SetStringValue("fleet_policies_dir", path)
	if err != nil {
		return fmt.Errorf("failed to set fleet_policies_dir registry key: %w", err)
	}
	return nil
}

// postStartConfigExperimentDatadogAgent stops the watchdog, sets the fleet_policies_dir to experiment,
// and launches a new process to start the experiment in the background.
func postStartConfigExperimentDatadogAgent(ctx HookContext) error {
	// open event that signal the end of the experiment
	// this will terminate other running instances of the watchdog
	// this allows for running multiple experiments in sequence
	_ = setWatchdogStopEvent()

	// Set the registry key to point to the experiment config
	experimentPath := filepath.Join(paths.ConfigsPath, "datadog-agent", "experiment")
	err := setFleetPoliciesDir(experimentPath)
	if err != nil {
		return err
	}

	return launchPackageCommandInBackground(ctx.Context, getenv(), "postStartConfigExperimentBackground")
}

// postStartConfigExperimentDatadogAgentBackground restarts the Agent services and then
// stays running to ensure the experiment is running.
//
// Function requirements:
//   - be its own process, not run within the daemon
//
// Rollback notes:
// The config experiment uses a watchdog to monitor the Agent service.
// If the service fails to start or stops running, the watchdog will restore
// the stable config using the remove-config-experiment command.
// This ensures the system remains in a consistent state even if the experiment
// config causes issues.
//   - If the new config is working properly then it will receive "promote"
//     from the backend and will set an event to stop the watchdog.
//   - If the new config fails to start the Agent, then after a timeout the
//     watchdog will restore the stable config.
func postStartConfigExperimentDatadogAgentBackground(ctx context.Context) error {
	// Start the agent service to pick up the new config
	err := windowssvc.NewWinServiceManager().RestartAgentServices(ctx)
	if err != nil {
		// Agent failed to start, restore stable config
		restoreErr := restoreStableConfigFromExperiment(ctx)
		if restoreErr != nil {
			log.Error(restoreErr)
			err = fmt.Errorf("%w, %w", err, restoreErr)
		}
		return fmt.Errorf("failed to start agent service: %w", err)
	}

	// Start watchdog to monitor the agent service
	timeout := getWatchdogTimeout()
	err = startWatchdog(ctx, time.Now().Add(timeout))
	if err != nil {
		log.Errorf("Config watchdog failed: %s", err)
		// If watchdog fails, restore stable config
		restoreErr := restoreStableConfigFromExperiment(ctx)
		if restoreErr != nil {
			log.Error(restoreErr)
			err = fmt.Errorf("%w, %w", err, restoreErr)
		}
		return err
	}

	return nil
}

// restoreStableConfigFromExperiment restores the stable config using the remove-config-experiment command.
//
// call remove-config-experiment to:
//   - restore stable config
//   - update repository state / remove experiment link
//
// The updated repository state will cause the stable daemon to skip the stop-experiment
// operation received from the backend, which avoids restarting the services again.
func restoreStableConfigFromExperiment(ctx context.Context) error {
	env := getenv()
	installer, err := newInstallerExec(env)
	if err != nil {
		return fmt.Errorf("failed to create installer exec: %w", err)
	}
	err = installer.RemoveConfigExperiment(ctx, agentPackage)
	if err != nil {
		return fmt.Errorf("failed to restore stable config: %w", err)
	}

	return nil
}

// preStopConfigExperimentDatadogAgent stops the watchdog, sets the fleet_policies_dir to stable,
// and launches a new process to restart the Agent services in the background once the stable
// config is restored.
//
// The process is launched before remove-config-experiment changes anything, so if the launch
// fails the experiment is kept and the stop can be retried.
func preStopConfigExperimentDatadogAgent(ctx HookContext) error {
	// set watchdog stop to make sure the watchdog stops
	// don't care if it fails cause we will proceed with the stop anyway
	// this will just stop a watchdog that is running
	_ = setWatchdogStopEvent()

	// Set the registry key to point to the previous stable config
	stablePath := filepath.Join(paths.ConfigsPath, "datadog-agent", "stable")
	err := setFleetPoliciesDir(stablePath)
	if err != nil {
		return err
	}

	return launchPackageCommandInBackground(ctx.Context, getenv(), "preStopConfigExperimentBackground")
}

// preStopConfigExperimentDatadogAgentBackground restarts the Agent services once
// remove-config-experiment has restored the stable config.
//
// The experiment is applied in place, so restarting the services before the restore
// could leave the Agent running with the experiment config.
func preStopConfigExperimentDatadogAgentBackground(ctx context.Context) error {
	dirs := &config.Directories{
		StablePath:     paths.AgentConfigDir,
		ExperimentPath: paths.AgentConfigDirExp,
	}
	err := dirs.WaitForExperimentRemoval(ctx, configExperimentRemovalTimeout, time.Second)
	if err != nil {
		// Restart anyway, so the services don't stay stopped if the restore failed.
		log.Warnf("restarting Agent services before the config experiment was removed: %s", err)
	}

	// Start the agent service to pick up the stable config
	err = windowssvc.NewWinServiceManager().RestartAgentServices(ctx)
	if err != nil {
		return fmt.Errorf("failed to start agent service: %w", err)
	}
	return nil
}

// postPromoteConfigExperimentDatadogAgent stops the watchdog, sets the fleet_policies_dir to stable,
// and launches a new process to promote the experiment in the background.
func postPromoteConfigExperimentDatadogAgent(ctx HookContext) error {
	err := setWatchdogStopEvent()
	if err != nil {
		// if we can't set the event it means the watchdog has failed
		// In this case, we were already promoting the experiment
		// so we can continue without error
		log.Errorf("failed to set promote event: %s", err)
	}

	// Set the registry key to point to the stable config (which now contains the promoted experiment)
	stablePath := filepath.Join(paths.ConfigsPath, "datadog-agent", "stable")
	err = setFleetPoliciesDir(stablePath)
	if err != nil {
		return err
	}

	return launchPackageCommandInBackground(ctx.Context, getenv(), "postPromoteConfigExperimentBackground")
}

// postPromoteConfigExperimentDatadogAgentBackground restarts the Agent services.
func postPromoteConfigExperimentDatadogAgentBackground(ctx context.Context) error {
	// Start the agent service to pick up the promoted config
	err := windowssvc.NewWinServiceManager().RestartAgentServices(ctx)
	if err != nil {
		return fmt.Errorf("failed to start agent service: %w", err)
	}
	return nil
}

// updateRegistryInstallSource updates the install source and package name to the current stable MSI.
//
// Called from the MSI to ensure the install source is our copy of the MSI and not the path run by the user.
// This helps ensure the MSI is available even when the original path is a temp dir, which is common
// with remote deployment scripts, or the Windows installer cache was removed for some reason.
func updateRegistryInstallSource() error {
	fipsMode := getenv().FIPSMode
	msiName := msi.AgentMSIName(version.AgentPackageVersion, fipsMode)

	stablePath := filepath.Join(paths.PackagesPath, "datadog-agent", "stable")
	err := msi.SetSourceList(msi.AgentProductName(fipsMode), stablePath, msiName)
	if err != nil {
		return fmt.Errorf("failed to update MSI source list: %w", err)
	}

	return nil
}

// runDatadogAgentPackageCommand maps the package specific command names to their corresponding functions.
func runDatadogAgentPackageCommand(ctx context.Context, command string) (err error) {
	span, ctx := telemetry.StartSpanFromContext(ctx, command)
	defer func() { span.Finish(err) }()

	switch command {
	case "postStartExperimentBackground":
		return postStartExperimentDatadogAgentBackground(ctx)
	case "postStopExperimentBackground":
		return postStopExperimentDatadogAgentBackground(ctx)
	case "postStartConfigExperimentBackground":
		return postStartConfigExperimentDatadogAgentBackground(ctx)
	case "preStopConfigExperimentBackground":
		return preStopConfigExperimentDatadogAgentBackground(ctx)
	case "postPromoteConfigExperimentBackground":
		return postPromoteConfigExperimentDatadogAgentBackground(ctx)
	case "updateRegistryInstallSource":
		return updateRegistryInstallSource()
	default:
		return fmt.Errorf("unknown command: %s", command)
	}
}

// launchPackageCommandInBackground launches a package command in the background using the installer.
func launchPackageCommandInBackground(ctx context.Context, env *env.Env, command string) error {
	installer, err := newInstallerExec(env)
	if err != nil {
		return fmt.Errorf("failed to create installer exec: %w", err)
	}

	err = installer.StartPackageCommandDetached(ctx, agentPackage, command)
	if err != nil {
		return fmt.Errorf("failed to start background process: %w", err)
	}

	return nil
}

// preInstallExtensionDatadogAgent performs pre-installation steps for extensions.
func preInstallExtensionDatadogAgent(ctx HookContext) error {
	switch ctx.Extension {
	case "ddot":
		return preInstallDDOTExtension(ctx)
	case "eudm":
		return preInstallEUDMExtension(ctx)
	default:
		return nil
	}
}

// postInstallExtensionDatadogAgent performs post-installation steps for extensions.
func postInstallExtensionDatadogAgent(ctx HookContext) error {
	switch ctx.Extension {
	case "ddot":
		return postInstallDDOTExtension(ctx)
	case "eudm":
		return postInstallEUDMExtension(ctx)
	default:
		return nil
	}
}

// preRemoveExtensionDatadogAgent performs pre-removal steps for extensions.
func preRemoveExtensionDatadogAgent(ctx HookContext) error {
	switch ctx.Extension {
	case "ddot":
		return preRemoveDDOTExtension(ctx)
	case "eudm":
		return preRemoveEUDMExtension(ctx)
	default:
		return nil
	}
}

// RestartDatadogAgent restarts the datadog-agent service if it is running
func RestartDatadogAgent(ctx context.Context) error {
	return windowssvc.NewWinServiceManager().RestartAgentServices(ctx)
}
