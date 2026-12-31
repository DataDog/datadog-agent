// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package coat

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// Collector gathers procmgr daemon and service supervision snapshots.
type Collector struct {
	installRoot string
	client      Client
}

// NewCollector creates a collector using the default dd-procmgr gRPC client.
func NewCollector() *Collector {
	installRoot := agentInstallRoot()
	return NewCollectorWithClient(installRoot, newDefaultClient())
}

// NewCLICollector creates a collector using the dd-procmgr CLI instead of dialing gRPC directly,
// so binaries that only need this collector (e.g. datadog-installer) don't link
// google.golang.org/grpc or the generated procmgr protobuf stubs.
func NewCLICollector() *Collector {
	installRoot := agentInstallRoot()
	return NewCollectorWithClient(installRoot, newCLIClient(installRoot))
}

// NewCollectorWithClient creates a collector with a custom install root and procmgr client.
func NewCollectorWithClient(installRoot string, client Client) *Collector {
	return &Collector{
		installRoot: installRoot,
		client:      client,
	}
}

// Collect returns the current procmgr daemon and service supervision snapshot.
func (c *Collector) Collect(ctx context.Context) Snapshot {
	ctx, cancel := clientContext(ctx)
	defer cancel()

	// The daemon calls run on a tighter budget than the service sweep below them, which is local and
	// still worth reporting when dd-procmgrd is the thing that failed.
	daemonCtx, cancelDaemon := daemonPhaseContext(ctx)
	defer cancelDaemon()

	snapshot := Snapshot{
		Services: make([]ServiceSnapshot, 0, len(migratableServices)),
	}

	var processes map[string]ProcessSnapshot

	sess, err := c.client.Connect(daemonCtx)
	if err != nil {
		logCoatProcmgrErr("coat: dd-procmgrd connect", err)
		snapshot.Daemon = DaemonSnapshot{}
		processes = map[string]ProcessSnapshot{}
	} else {
		defer func() { _ = sess.Disconnect() }()
		snapshot.Daemon, err = sess.Status(daemonCtx)
		if err != nil {
			logCoatProcmgrErr("coat: dd-procmgrd status", err)
			snapshot.Daemon = DaemonSnapshot{}
			processes = map[string]ProcessSnapshot{}
		} else {
			processes, err = sess.List(daemonCtx)
			if err != nil {
				logCoatProcmgrErr("coat: dd-procmgrd list", err)
				processes = map[string]ProcessSnapshot{}
			}
		}
	}

	// The OS unit/SCM state does not go through dd-procmgrd, so it is collected whether or not the
	// calls above succeeded: a unit that is stopped or failed is what COAT needs to see, and that is
	// when the daemon cannot answer. It runs ahead of the service sweep, on a bounded slice of what
	// the daemon phase left, so neither it nor the sweep hands the other an expired context.
	serviceStateCtx, cancelServiceState := daemonServiceStateContext(ctx)
	snapshot.Daemon.ServiceState = detectDaemonServiceState(serviceStateCtx)
	cancelServiceState()

	for _, service := range migratableServices {
		snapshot.Services = append(snapshot.Services, c.collectService(ctx, service, processes))
	}
	return snapshot
}

// logCoatProcmgrErr logs expected "procmgr not there / not ready" conditions at debug and
// everything else at warn so hosts without dd-procmgrd are not noisy by default.
func logCoatProcmgrErr(msg string, err error) {
	if debugProcmgrClientErr(err) {
		log.Debugf("%s: %v", msg, err)
		return
	}
	log.Warnf("%s: %v", msg, err)
}

// debugProcmgrClientErr reports whether err is an expected client condition (missing socket,
// refused connection, shutdown/cancel, common gRPC transport states) and should be logged at debug.
func debugProcmgrClientErr(err error) bool {
	if errors.Is(err, os.ErrNotExist) {
		return true
	}
	if errors.Is(err, syscall.ECONNREFUSED) {
		return true
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	if s, ok := status.FromError(err); ok {
		switch s.Code() {
		case codes.Canceled, codes.DeadlineExceeded, codes.Unavailable:
			return true
		}
	}
	return false
}

// findProcmgrProcess returns the process dd-procmgrd lists for service, under its host name or, in an
// all-in-one container, the name that catalog uses. That catalog also lists services the image does not
// ship (DDOT in the default image). Without an install marker, the container name only counts when the
// process state shows that the service is there or its definition is invalid. That covers derived images
// that install the service outside the marker paths.
// Names that both catalogs share are not covered: a process skipped because its binary is missing still
// counts as managed by dd-procmgrd.
func findProcmgrProcess(processes map[string]ProcessSnapshot, service MigratableService, installed bool) (ProcessSnapshot, bool) {
	if process, ok := processes[service.ProcmgrProcessName]; ok {
		return process, true
	}
	if service.ContainerProcmgrProcessName == "" {
		return ProcessSnapshot{}, false
	}
	process, ok := processes[service.ContainerProcmgrProcessName]
	if !ok {
		return ProcessSnapshot{}, false
	}
	if !installed {
		switch process.State {
		case ProcessStateSkipped, ProcessStateCreated, ProcessStateUnknown:
			return ProcessSnapshot{}, false
		case ProcessStateFailed:
			// A manual start does not check that the binary exists, so a missing one also ends up here.
			if !failedProcessInstalled(process) {
				return ProcessSnapshot{}, false
			}
		}
	}
	return process, true
}

// failedProcessInstalled reports whether the executable of a failed process exists. A command that is not
// an absolute path cannot be looked up from here, so it needs an exit code or signal, which a process that
// never ran does not have.
func failedProcessInstalled(process ProcessSnapshot) bool {
	if !filepath.IsAbs(process.Command) {
		return process.LastExitCode != nil || process.LastSignal != nil
	}
	info, err := os.Stat(process.Command)
	return err == nil && info.Mode().IsRegular()
}

// runsAllInOneCatalog reports whether dd-procmgrd loaded the all-in-one container catalog, the only one
// that defines the core Agent. The file check rules out a host where someone created a process with that
// name at runtime, since host packages do not ship this catalog.
func runsAllInOneCatalog(installRoot string, processes map[string]ProcessSnapshot) bool {
	if _, ok := processes[coreAgentProcessName]; !ok {
		return false
	}
	// dd-procmgrd loads both extensions, and a derived image can use either.
	for _, file := range []string{coreAgentConfigFile, coreAgentProcessName + ".yml"} {
		if _, err := os.Stat(procmgrConfigPath(installRoot, filepath.Join(allInOneCatalogDir, file))); err == nil {
			return true
		}
	}
	return false
}

func (c *Collector) collectService(ctx context.Context, service MigratableService, processes map[string]ProcessSnapshot) ServiceSnapshot {
	status := ServiceSnapshot{
		ID:             service.ID,
		ManagementMode: ManagementModeNone,
		ProcmgrState:   ProcessStateUnknown,
	}

	for _, marker := range installMarkerPaths(c.installRoot, service) {
		if marker == "" {
			continue
		}
		if info, err := os.Stat(marker); err == nil && !info.IsDir() {
			status.Installed = true
			break
		}
	}

	if _, err := os.Stat(procmgrConfigPath(c.installRoot, service.ProcmgrConfigFile)); err == nil {
		status.ProcmgrConfigured = true
	}

	if process, ok := findProcmgrProcess(processes, service, status.Installed); ok {
		// The all-in-one definitions are under processes.d/aio, which every container image ships even when
		// dd-procmgrd does not load it, so there the process list is the evidence. On hosts the list can also
		// hold processes created at runtime without a file, so only the file counts.
		if runsAllInOneCatalog(c.installRoot, processes) {
			status.ProcmgrConfigured = true
		}
		status.ProcmgrState = process.State
		if process.State != ProcessStateInvalidConfig {
			// Install marker may be missing for layouts the marker paths don't cover
			// (e.g. Windows DDOT installed outside the checked roots); procmgr
			// supervision is as strong an install signal as systemd/SCM below.
			status.Installed = true
			status.ManagementMode = ManagementModeProcmgr
			return status
		}
	}

	if legacyMode := detectLegacySupervisor(ctx, service); legacyMode != ManagementModeNone {
		// Install marker may be missing for pre-extension installs that still run under
		// systemd/SCM; treat legacy supervision as sufficient evidence the service is installed.
		status.Installed = true
		status.ManagementMode = legacyMode
	}

	return status
}
