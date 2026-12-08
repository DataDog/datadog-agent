// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package packages

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"

	"github.com/DataDog/datadog-agent/pkg/fleet/installer/packages/apminject"
	"github.com/DataDog/datadog-agent/pkg/fleet/installer/packages/packagemanager"
	"github.com/DataDog/datadog-agent/pkg/fleet/installer/packages/selinux"
	"github.com/DataDog/datadog-agent/pkg/fleet/installer/telemetry"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

var (
	apmInjectPackage = hooks{
		preInstall:          preInstallAPMInjector,
		postInstall:         postInstallAPMInjector,
		preRemove:           preRemoveAPMInjector,
		postStartExperiment: postStartExperimentAPMInjector,
	}

	apmDebRPMPackages = []string{
		"datadog-apm-inject",
		"datadog-apm-library-all",
		"datadog-apm-library-dotnet",
		"datadog-apm-library-js",
		"datadog-apm-library-java",
		"datadog-apm-library-python",
		"datadog-apm-library-ruby",
		"datadog-apm-library-nginx",
	}
)

// preInstallAPMInjector is called before the APM injector is installed
func preInstallAPMInjector(ctx HookContext) (err error) {
	span, ctx := ctx.StartSpan("pre_install_injector")
	defer func() { span.Finish(err) }()
	// Remove DEB/RPM packages if they exist

	for _, pkg := range apmDebRPMPackages {
		if err := packagemanager.RemovePackage(ctx, pkg); err != nil {
			return err
		}
	}
	return nil
}

// postInstallAPMInjector is called after the APM injector is installed
func postInstallAPMInjector(ctx HookContext) (err error) {
	span, ctx := ctx.StartSpan("setup_injector")
	defer func() { span.Finish(err) }()
	installer := apminject.NewInstaller()
	defer func() { installer.Finish(err) }()
	if err = installer.Setup(ctx); err != nil {
		return err
	}
	startInstallScan(ctx.PackagePath)
	return nil
}

// installScanBinary is an optional one-shot binary shipped in the injector package. It reports
// processes that were already running before the injector was installed, which the injector
// itself never sees because it only loads into processes started afterwards.
const installScanBinary = "inject/listener_scan"

// startInstallScan starts the package's install scan, if present, detached from the installer
// so it can wait for the Agent to come up without delaying or failing the install.
func startInstallScan(packagePath string) {
	if packagePath == "" {
		return
	}
	path := filepath.Join(packagePath, installScanBinary)
	if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
		return
	}
	cmd := exec.Command(path)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		log.Warnf("failed to start install scan %s: %v", path, err)
		return
	}
	_ = cmd.Process.Release()
}

// postStartExperimentAPMInjector restores the SELinux labels of the experiment payload.
// Once promoted, nothing relabels it before the next boot, and confined programs cannot
// load an unlabeled injector. Failures are only logged: labeling must not fail the upgrade.
func postStartExperimentAPMInjector(ctx HookContext) error {
	if err := selinux.RestoreContexts(ctx, ctx.PackagePath); err != nil {
		log.Warnf("failed to restore SELinux labels on %s: %v", ctx.PackagePath, err)
	}
	return nil
}

// preRemoveAPMInjector is called before the APM injector is removed
func preRemoveAPMInjector(ctx HookContext) (err error) {
	span, ctx := ctx.StartSpan("remove_injector")
	defer func() { span.Finish(err) }()
	installer := apminject.NewInstaller()
	defer func() { installer.Finish(err) }()
	return installer.Remove(ctx)
}

// InstrumentAPMInjector instruments the APM injector
func InstrumentAPMInjector(ctx context.Context, method string) (err error) {
	span, ctx := telemetry.StartSpanFromContext(ctx, "instrument_injector")
	defer func() { span.Finish(err) }()
	installer := apminject.NewInstaller()
	installer.Env.InstallScript.APMInstrumentationEnabled = method
	defer func() { installer.Finish(err) }()
	return installer.Instrument(ctx)
}

// UninstrumentAPMInjector uninstruments the APM injector
func UninstrumentAPMInjector(ctx context.Context, method string) (err error) {
	span, ctx := telemetry.StartSpanFromContext(ctx, "uninstrument_injector")
	defer func() { span.Finish(err) }()
	installer := apminject.NewInstaller()
	installer.Env.InstallScript.APMInstrumentationEnabled = method
	defer func() { installer.Finish(err) }()
	return installer.Uninstrument(ctx)
}

// InstrumentAPMInjectorStart directly adds the injector library to /etc/ld.so.preload.
// It is called by the datadog-apm-inject systemd service on start and must not
// attempt to manage systemd itself.
func InstrumentAPMInjectorStart(ctx context.Context) (err error) {
	span, ctx := telemetry.StartSpanFromContext(ctx, "instrument_injector_start")
	defer func() { span.Finish(err) }()
	installer := apminject.NewInstaller()
	defer func() { installer.Finish(err) }()
	// Invoked by the datadog-apm-inject service on every boot: use the
	// reboot-safe tmpfs symlink path so the service repopulates /run after the
	// tmpfs is wiped on boot.
	return installer.InstrumentLDPreload(ctx, apminject.ViaTmpfsLink)
}

// UninstrumentAPMInjectorStop removes the tmpfs launcher entry from
// /etc/ld.so.preload and the tmpfs symlink. It is called by the
// datadog-apm-inject systemd service on stop and must not attempt to manage
// systemd itself.
func UninstrumentAPMInjectorStop(ctx context.Context) (err error) {
	span, ctx := telemetry.StartSpanFromContext(ctx, "uninstrument_injector_stop")
	defer func() { span.Finish(err) }()
	installer := apminject.NewInstaller()
	defer func() { installer.Finish(err) }()
	return installer.UninstrumentLDPreloadTmpfs(ctx)
}
