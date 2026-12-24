// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build windows

// Package winservice provides bounded local SCM operations for rshell.
package winservice

import (
	"context"
	"errors"
	"fmt"
	"time"
	"unsafe"

	"github.com/DataDog/datadog-agent/pkg/rshell/builtins"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"
)

// Client never accepts remote SCM targets or exposes its handles to builtins.
type Client struct{}

func open(name string, access uint32) (*mgr.Service, error) {
	scm, err := windows.OpenSCManager(nil, nil, windows.SC_MANAGER_CONNECT)
	if err != nil {
		return nil, fmt.Errorf("Windows service %q: open local manager: %w", name, err)
	}
	defer func() { _ = windows.CloseServiceHandle(scm) }()
	key, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return nil, fmt.Errorf("Windows service %q: invalid name: %w", name, err)
	}
	h, err := windows.OpenService(scm, key, access)
	if err != nil {
		return nil, fmt.Errorf("Windows service %q: open: %w", name, err)
	}
	return &mgr.Service{Name: name, Handle: h}, nil
}

func queryConfig(s *mgr.Service) (builtins.WindowsServiceConfig, error) {
	c, err := s.Config()
	if err != nil {
		return builtins.WindowsServiceConfig{}, err
	}
	const maxField = 64 * 1024
	if len(c.DisplayName) > maxField || len(c.BinaryPathName) > maxField || len(c.ServiceStartName) > maxField || len(c.Description) > maxField || len(c.LoadOrderGroup) > maxField || len(c.Dependencies) > builtins.MaxWindowsServiceNames {
		return builtins.WindowsServiceConfig{}, errors.New("service configuration exceeds limits")
	}
	for _, dep := range c.Dependencies {
		if len(dep) > maxField {
			return builtins.WindowsServiceConfig{}, errors.New("service dependency exceeds limit")
		}
	}
	config := builtins.WindowsServiceConfig{Name: s.Name, DisplayName: c.DisplayName,
		BinaryPath: c.BinaryPathName, Account: c.ServiceStartName, Dependencies: c.Dependencies,
		StartTypeCode: c.StartType, ServiceType: c.ServiceType, ErrorControl: c.ErrorControl,
		LoadOrderGroup: c.LoadOrderGroup, TagID: c.TagId, Description: c.Description, ServiceSIDType: c.SidType}
	switch c.StartType {
	case windows.SERVICE_BOOT_START:
		config.StartMode = builtins.WindowsServiceBoot
	case windows.SERVICE_SYSTEM_START:
		config.StartMode = builtins.WindowsServiceSystem
	case windows.SERVICE_DISABLED:
		config.StartMode = builtins.WindowsServiceDisabled
	case windows.SERVICE_DEMAND_START:
		config.StartMode = builtins.WindowsServiceManual
	case windows.SERVICE_AUTO_START:
		config.StartMode = builtins.WindowsServiceAutomatic
		if c.DelayedAutoStart {
			config.StartMode = builtins.WindowsServiceAutomaticDelayed
		}
	default:
		config.StartMode = builtins.WindowsServiceStartMode(fmt.Sprintf("unknown(%d)", c.StartType))
	}
	return config, nil
}

func (Client) Config(ctx context.Context, name string) (builtins.WindowsServiceConfig, error) {
	if err := ctx.Err(); err != nil {
		return builtins.WindowsServiceConfig{}, err
	}
	s, err := open(name, windows.SERVICE_QUERY_CONFIG)
	if err != nil {
		return builtins.WindowsServiceConfig{}, err
	}
	defer s.Close()
	config, err := queryConfig(s)
	if err != nil {
		return config, fmt.Errorf("Windows service %q: query configuration: %w", name, err)
	}
	return config, nil
}

// stateName is the State reported by Status and used in diagnostics.
func stateName(state uint32) string {
	switch state {
	case windows.SERVICE_STOPPED:
		return "stopped"
	case windows.SERVICE_START_PENDING:
		return "start-pending"
	case windows.SERVICE_STOP_PENDING:
		return "stop-pending"
	case windows.SERVICE_RUNNING:
		return stateRunning
	case windows.SERVICE_CONTINUE_PENDING:
		return "continue-pending"
	case windows.SERVICE_PAUSE_PENDING:
		return "pause-pending"
	case windows.SERVICE_PAUSED:
		return "paused"
	}
	return fmt.Sprintf("unknown(%d)", state)
}

func (Client) Status(ctx context.Context, name string) (builtins.WindowsServiceStatus, error) {
	if err := ctx.Err(); err != nil {
		return builtins.WindowsServiceStatus{}, err
	}
	s, err := open(name, windows.SERVICE_QUERY_STATUS)
	if err != nil {
		return builtins.WindowsServiceStatus{}, err
	}
	defer s.Close()
	var raw windows.SERVICE_STATUS_PROCESS
	var size uint32
	if err = windows.QueryServiceStatusEx(s.Handle, windows.SC_STATUS_PROCESS_INFO, (*byte)(unsafe.Pointer(&raw)), uint32(unsafe.Sizeof(raw)), &size); err != nil {
		return builtins.WindowsServiceStatus{}, fmt.Errorf("Windows service %q: query status: %w", name, err)
	}
	return builtins.WindowsServiceStatus{Name: name, State: stateName(raw.CurrentState), StateCode: raw.CurrentState,
		ServiceType: raw.ServiceType, ControlsAccepted: raw.ControlsAccepted, ProcessID: raw.ProcessId,
		Win32ExitCode: raw.Win32ExitCode, ServiceExitCode: raw.ServiceSpecificExitCode,
		Checkpoint: raw.CheckPoint, WaitHint: raw.WaitHint, ServiceFlags: raw.ServiceFlags}, nil
}

// ActiveDependents returns only directly active dependents of an exact key.
// The fixed native buffer and result-count checks fail closed on large graphs.
func (Client) ActiveDependents(ctx context.Context, name string) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s, err := open(name, windows.SERVICE_ENUMERATE_DEPENDENTS)
	if err != nil {
		return nil, err
	}
	defer s.Close()
	buffer := make([]byte, 64*1024)
	var needed, count uint32
	if err := windows.EnumDependentServices(s.Handle, windows.SERVICE_ACTIVE,
		(*windows.ENUM_SERVICE_STATUS)(unsafe.Pointer(&buffer[0])), uint32(len(buffer)), &needed, &count); err != nil {
		return nil, fmt.Errorf("Windows service %q: list active dependents: %w", name, err)
	}
	if count > builtins.MaxWindowsServiceNames {
		return nil, fmt.Errorf("Windows service %q: too many active dependents", name)
	}
	items := unsafe.Slice((*windows.ENUM_SERVICE_STATUS)(unsafe.Pointer(&buffer[0])), count)
	result := make([]string, 0, count)
	for _, item := range items {
		key := windows.UTF16PtrToString(item.ServiceName)
		if key == "" || len(key) > 256 {
			return nil, fmt.Errorf("Windows service %q: invalid dependent name", name)
		}
		result = append(result, key)
	}
	return result, nil
}

func wait(ctx context.Context, s *mgr.Service, target svc.State, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		status, err := s.Query()
		if err != nil {
			return err
		}
		if status.State == target {
			return nil
		}
		if target == svc.Running && status.State == svc.Stopped {
			return errors.New("service stopped before reaching running state")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// isDriver classifies the service types whose start mode may be changed:
// Win32 services (own or shared process, optionally interactive) and kernel
// or file-system drivers. Any other type is refused.
func isDriver(serviceType uint32) (bool, error) {
	const win32 = uint32(windows.SERVICE_WIN32_OWN_PROCESS | windows.SERVICE_WIN32_SHARE_PROCESS)
	switch {
	case serviceType == windows.SERVICE_KERNEL_DRIVER || serviceType == windows.SERVICE_FILE_SYSTEM_DRIVER:
		return true, nil
	case serviceType&win32 != 0 && serviceType&^(win32|windows.SERVICE_INTERACTIVE_PROCESS) == 0:
		return false, nil
	default:
		return false, fmt.Errorf("unsupported service type %d for start-mode changes", serviceType)
	}
}

// checkStartModeForType refuses, before any change, start modes Windows would
// reject for this service: boot and system start are driver-only, and delayed
// automatic start applies only to Win32 services outside any load-order group.
// Refusing here avoids a partial change, because Windows applies the start type
// before it rejects the delayed flag.
func checkStartModeForType(mode builtins.WindowsServiceStartMode, driver bool, loadOrderGroup string) error {
	switch {
	case !driver && (mode == builtins.WindowsServiceBoot || mode == builtins.WindowsServiceSystem):
		return fmt.Errorf("%s start is supported only for drivers", mode)
	case driver && mode == builtins.WindowsServiceAutomaticDelayed:
		return errors.New("delayed automatic start is not supported for drivers")
	case mode == builtins.WindowsServiceAutomaticDelayed && loadOrderGroup != "":
		return fmt.Errorf("delayed automatic start is not allowed for services in a load-order group (%q)", loadOrderGroup)
	}
	return nil
}

func (Client) SetStartMode(ctx context.Context, name string, mode builtins.WindowsServiceStartMode) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var startType uint32
	switch mode {
	case builtins.WindowsServiceDisabled:
		startType = windows.SERVICE_DISABLED
	case builtins.WindowsServiceManual:
		startType = windows.SERVICE_DEMAND_START
	case builtins.WindowsServiceAutomatic, builtins.WindowsServiceAutomaticDelayed:
		startType = windows.SERVICE_AUTO_START
	case builtins.WindowsServiceBoot:
		startType = windows.SERVICE_BOOT_START
	case builtins.WindowsServiceSystem:
		startType = windows.SERVICE_SYSTEM_START
	default:
		return fmt.Errorf("Windows service %q: unsupported start mode %q", name, mode)
	}
	s, err := open(name, windows.SERVICE_QUERY_CONFIG|windows.SERVICE_CHANGE_CONFIG)
	if err != nil {
		return err
	}
	defer s.Close()
	config, err := s.Config()
	if err != nil {
		return fmt.Errorf("Windows service %q: query service type: %w", name, err)
	}
	driver, err := isDriver(config.ServiceType)
	if err != nil {
		return fmt.Errorf("Windows service %q: %w", name, err)
	}
	if err := checkStartModeForType(mode, driver, config.LoadOrderGroup); err != nil {
		return fmt.Errorf("Windows service %q: %w", name, err)
	}
	// Check cancellation immediately before each write, so a deadline that
	// passed during the reads above never changes the service.
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := windows.ChangeServiceConfig(s.Handle, windows.SERVICE_NO_CHANGE, startType, windows.SERVICE_NO_CHANGE, nil, nil, nil, nil, nil, nil, nil); err != nil {
		return fmt.Errorf("Windows service %q: change start mode: %w", name, err)
	}
	if !driver && (mode == builtins.WindowsServiceAutomatic || mode == builtins.WindowsServiceAutomaticDelayed) {
		var delay windows.SERVICE_DELAYED_AUTO_START_INFO
		if mode == builtins.WindowsServiceAutomaticDelayed {
			delay.IsDelayedAutoStartUp = 1
		}
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("Windows service %q: start type changed, but delayed-start update was cancelled: %w", name, err)
		}
		if err := windows.ChangeServiceConfig2(s.Handle, windows.SERVICE_CONFIG_DELAYED_AUTO_START_INFO, (*byte)(unsafe.Pointer(&delay))); err != nil {
			return fmt.Errorf("Windows service %q: start type changed, but delayed-start update failed: %w", name, err)
		}
	}
	return nil
}
