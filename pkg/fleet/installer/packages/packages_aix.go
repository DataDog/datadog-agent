// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build aix

package packages

import (
	"context"

	"github.com/DataDog/datadog-agent/pkg/fleet/installer/repository"
)

var (
	// packagesHooks is a map of package names to their hooks
	packagesHooks = map[string]hooks{
		"datadog-agent": datadogAgentPackage,
	}

	// AsyncPreRemoveHooks is called before a package is removed from the disk.
	AsyncPreRemoveHooks = map[string]repository.PreRemoveHook{}

	// packageCommands is a map of package names to their command handlers
	packageCommands = map[string]PackageCommandHandler{
		"datadog-agent": runDatadogAgentPackageCommand,
	}
)

// InstrumentAPMInjector instruments the APM injector
func InstrumentAPMInjector(_ context.Context, _ string) (err error) {
	return nil
}

// UninstrumentAPMInjector uninstruments the APM injector
func UninstrumentAPMInjector(_ context.Context, _ string) (err error) {
	return nil
}

// InstrumentAPMInjectorStart is a no-op on AIX
func InstrumentAPMInjectorStart(_ context.Context) error {
	return nil
}

// UninstrumentAPMInjectorStop is a no-op on AIX
func UninstrumentAPMInjectorStop(_ context.Context) error {
	return nil
}
