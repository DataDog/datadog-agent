// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build windows

package winservice

import (
	"context"
	"testing"

	"github.com/DataDog/datadog-agent/pkg/rshell/builtins"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
)

func TestReadKnownLocalService(t *testing.T) {
	c := Client{}
	ctx := context.Background()
	status, err := c.Status(ctx, "EventLog")
	require.NoError(t, err)
	require.Equal(t, "EventLog", status.Name)
	require.NotEmpty(t, status.State)
	config, err := c.Config(ctx, "EventLog")
	require.NoError(t, err)
	require.Equal(t, "EventLog", config.Name)
	require.NotEmpty(t, config.DisplayName)
	require.NotEmpty(t, config.BinaryPath)
}

func TestPlanReadOnlyForInstalledService(t *testing.T) {
	plan, err := (Client{}).Plan(context.Background(), "EventLog", builtins.WindowsServiceStop)
	require.NoError(t, err)
	require.Contains(t, plan.Affected, "EventLog")
	require.Equal(t, "EventLog", plan.StopOrder[len(plan.StopOrder)-1])
}

func TestPlanStartLeavesRunningPrerequisitesUntouched(t *testing.T) {
	// Winmgmt depends on RPCSS, which is always running.
	plan, err := (Client{}).Plan(context.Background(), "Winmgmt", builtins.WindowsServiceStart)
	require.NoError(t, err)
	require.Equal(t, []string{"Winmgmt"}, plan.Affected)
}

func TestCheckTransition(t *testing.T) {
	for _, tc := range []struct {
		name    string
		current svc.State
		target  svc.State
		done    bool
		wantErr string
	}{
		{name: "already stopped", current: svc.Stopped, target: svc.Stopped, done: true},
		{name: "already running", current: svc.Running, target: svc.Running, done: true},
		{name: "stop running", current: svc.Running, target: svc.Stopped},
		{name: "stop paused dependent", current: svc.Paused, target: svc.Stopped},
		{name: "start stopped", current: svc.Stopped, target: svc.Running},
		{name: "start paused refused", current: svc.Paused, target: svc.Running, wantErr: "cannot change state from paused"},
		{name: "stop pending refused", current: svc.StopPending, target: svc.Stopped, wantErr: "stop-pending; wait for the pending transition"},
		{name: "start pending refused", current: svc.StartPending, target: svc.Stopped, wantErr: "start-pending; wait for the pending transition"},
		{name: "pause pending refused", current: svc.PausePending, target: svc.Stopped, wantErr: "pause-pending"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			done, err := checkTransition("Svc", tc.current, tc.target)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				require.False(t, done)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.done, done)
		})
	}
}

func TestStartModeServiceTypes(t *testing.T) {
	for _, tc := range []struct {
		name        string
		serviceType uint32
		driver      bool
		wantErr     bool
	}{
		{name: "own process", serviceType: windows.SERVICE_WIN32_OWN_PROCESS},
		{name: "shared process", serviceType: windows.SERVICE_WIN32_SHARE_PROCESS},
		{name: "interactive", serviceType: windows.SERVICE_WIN32_OWN_PROCESS | windows.SERVICE_INTERACTIVE_PROCESS},
		{name: "kernel driver", serviceType: windows.SERVICE_KERNEL_DRIVER, driver: true},
		{name: "file-system driver", serviceType: windows.SERVICE_FILE_SYSTEM_DRIVER, driver: true},
		{name: "interactive only", serviceType: windows.SERVICE_INTERACTIVE_PROCESS, wantErr: true},
		{name: "driver mixed with win32", serviceType: windows.SERVICE_KERNEL_DRIVER | windows.SERVICE_WIN32_OWN_PROCESS, wantErr: true},
		{name: "user service template", serviceType: windows.SERVICE_WIN32_OWN_PROCESS | 0x40, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			driver, err := isDriver(tc.serviceType)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.driver, driver)
		})
	}
}

func TestStartModeAllowedForServiceClass(t *testing.T) {
	for _, mode := range []builtins.WindowsServiceStartMode{builtins.WindowsServiceDisabled, builtins.WindowsServiceManual, builtins.WindowsServiceAutomatic} {
		require.NoError(t, checkStartModeForType(mode, false, ""), mode)
		require.NoError(t, checkStartModeForType(mode, true, ""), mode)
	}
	require.NoError(t, checkStartModeForType(builtins.WindowsServiceAutomaticDelayed, false, ""))
	require.ErrorContains(t, checkStartModeForType(builtins.WindowsServiceAutomaticDelayed, true, ""), "not supported for drivers")
	for _, mode := range []builtins.WindowsServiceStartMode{builtins.WindowsServiceBoot, builtins.WindowsServiceSystem} {
		require.NoError(t, checkStartModeForType(mode, true, ""), mode)
		require.ErrorContains(t, checkStartModeForType(mode, false, ""), "only for drivers", mode)
	}
	// Windows rejects delayed start for a grouped service (for example
	// Spooler in SpoolerGroup) only after changing its start type, so the
	// request is refused before any write. Other modes stay allowed.
	require.ErrorContains(t, checkStartModeForType(builtins.WindowsServiceAutomaticDelayed, false, "SpoolerGroup"), `load-order group ("SpoolerGroup")`)
	for _, mode := range []builtins.WindowsServiceStartMode{builtins.WindowsServiceDisabled, builtins.WindowsServiceManual, builtins.WindowsServiceAutomatic} {
		require.NoError(t, checkStartModeForType(mode, false, "SpoolerGroup"), mode)
	}
}

func TestRejectUnsupportedModeBeforeOpeningService(t *testing.T) {
	err := (Client{}).SetStartMode(context.Background(), "does-not-exist", builtins.WindowsServiceStartMode("binary-path"))
	require.ErrorContains(t, err, "unsupported start mode")
}
