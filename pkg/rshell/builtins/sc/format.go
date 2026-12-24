// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package sc

import (
	"fmt"

	"github.com/DataDog/datadog-agent/pkg/rshell/builtins"
)

// Native SCM bit values, mirrored here so the text renderer stays free of
// platform imports. They match winsvc.h.
const (
	typeKernelDriver     = 0x1
	typeFileSystemDriver = 0x2
	typeOwnProcess       = 0x10
	typeShareProcess     = 0x20
	typeUserService      = 0x40
	typeUserInstance     = 0x80
	typeInteractive      = 0x100

	acceptStop          = 0x1
	acceptPauseContinue = 0x2
	acceptShutdown      = 0x4
	acceptPreshutdown   = 0x100

	stateStopped = 1

	flagRunsInSystemProcess = 0x1
)

// typeName renders a service type the way native sc.exe does, for example
// "WIN32_OWN_PROCESS", "KERNEL_DRIVER", "WIN32" (own|share, as reported by
// status queries), "USER_SHARE_PROCESS TEMPLATE" or
// "WIN32_OWN_PROCESS  (interactive)".
func typeName(serviceType uint32) string {
	user := serviceType&typeUserService != 0
	var name string
	switch serviceType &^ (typeUserService | typeUserInstance | typeInteractive) {
	case typeKernelDriver:
		name = "KERNEL_DRIVER"
	case typeFileSystemDriver:
		name = "FILE_SYSTEM_DRIVER"
	case typeOwnProcess:
		name = "WIN32_OWN_PROCESS"
		if user {
			name = "USER_OWN_PROCESS"
		}
	case typeShareProcess:
		name = "WIN32_SHARE_PROCESS"
		if user {
			name = "USER_SHARE_PROCESS"
		}
	case typeOwnProcess | typeShareProcess:
		name = "WIN32"
		if user {
			name = "USER"
		}
	default:
		return "UNKNOWN"
	}
	if user {
		if serviceType&typeUserInstance != 0 {
			name += " INSTANCE"
		} else {
			name += " TEMPLATE"
		}
	}
	if serviceType&typeInteractive != 0 {
		name += "  (interactive)"
	}
	return name
}

func stateName(state uint32) string {
	switch state {
	case 1:
		return "STOPPED"
	case 2:
		return "START_PENDING"
	case 3:
		return "STOP_PENDING"
	case 4:
		return "RUNNING"
	case 5:
		return "CONTINUE_PENDING"
	case 6:
		return "PAUSE_PENDING"
	case 7:
		return "PAUSED"
	}
	return "UNKNOWN"
}

// controlsLine renders the accepted-controls summary native sc.exe prints
// under STATE for every service that is not stopped.
func controlsLine(controls uint32) string {
	stop, pause, shutdown := "NOT_STOPPABLE", "NOT_PAUSABLE", "IGNORES_SHUTDOWN"
	if controls&acceptStop != 0 {
		stop = "STOPPABLE"
	}
	if controls&acceptPauseContinue != 0 {
		pause = "PAUSABLE"
	}
	if controls&acceptShutdown != 0 {
		shutdown = "ACCEPTS_SHUTDOWN"
	} else if controls&acceptPreshutdown != 0 {
		shutdown = "ACCEPTS_PRESHUTDOWN"
	}
	return fmt.Sprintf("(%s, %s, %s)", stop, pause, shutdown)
}

func startTypeName(config builtins.WindowsServiceConfig) string {
	switch config.StartTypeCode {
	case 0:
		return "BOOT_START"
	case 1:
		return "SYSTEM_START"
	case 2:
		if config.StartMode == builtins.WindowsServiceAutomaticDelayed {
			return "AUTO_START  (DELAYED)"
		}
		return "AUTO_START"
	case 3:
		return "DEMAND_START"
	case 4:
		return "DISABLED"
	}
	return "UNKNOWN"
}

func errorControlName(code uint32) string {
	switch code {
	case 0:
		return "IGNORE"
	case 1:
		return "NORMAL"
	case 2:
		return "SEVERE"
	case 3:
		return "CRITICAL"
	}
	return "UNKNOWN"
}

// printStatus renders status in the native `sc queryex` layout for both
// `query` and `queryex`, so the process ID and flags are always shown.
// Service-controlled strings are escaped.
func printStatus(call *builtins.CallContext, name string, status builtins.WindowsServiceStatus) {
	call.Outf("\nSERVICE_NAME: %s\n", safe(name))
	call.Outf("        TYPE               : %x  %s\n", status.ServiceType, typeName(status.ServiceType))
	call.Outf("        STATE              : %d  %s\n", status.StateCode, stateName(status.StateCode))
	if status.StateCode != stateStopped {
		call.Outf("                                %s\n", controlsLine(status.ControlsAccepted))
	}
	call.Outf("        WIN32_EXIT_CODE    : %d  (0x%x)\n", status.Win32ExitCode, status.Win32ExitCode)
	call.Outf("        SERVICE_EXIT_CODE  : %d  (0x%x)\n", status.ServiceExitCode, status.ServiceExitCode)
	call.Outf("        CHECKPOINT         : 0x%x\n", status.Checkpoint)
	call.Outf("        WAIT_HINT          : 0x%x\n", status.WaitHint)
	flags := ""
	if status.ServiceFlags&flagRunsInSystemProcess != 0 {
		flags = "RUNS_IN_SYSTEM_PROCESS"
	}
	call.Outf("        PID                : %d\n", status.ProcessID)
	call.Outf("        FLAGS              : %s\n", flags)
}

// printConfig renders `sc qc` output. The description and service SID type
// are not part of native qc output; they remain available as JSON.
func printConfig(call *builtins.CallContext, name string, config builtins.WindowsServiceConfig) {
	call.Outf("[SC] QueryServiceConfig SUCCESS\n\nSERVICE_NAME: %s\n", safe(name))
	call.Outf("        TYPE               : %x  %s\n", config.ServiceType, typeName(config.ServiceType))
	call.Outf("        START_TYPE         : %d   %s\n", config.StartTypeCode, startTypeName(config))
	call.Outf("        ERROR_CONTROL      : %d   %s\n", config.ErrorControl, errorControlName(config.ErrorControl))
	call.Outf("        BINARY_PATH_NAME   : %s\n", safe(config.BinaryPath))
	call.Outf("        LOAD_ORDER_GROUP   : %s\n", safe(config.LoadOrderGroup))
	call.Outf("        TAG                : %d\n", config.TagID)
	call.Outf("        DISPLAY_NAME       : %s\n", safe(config.DisplayName))
	if len(config.Dependencies) == 0 {
		call.Out("        DEPENDENCIES       : \n")
	}
	for i, dependency := range config.Dependencies {
		label := "        DEPENDENCIES       : "
		if i > 0 {
			label = "                           : "
		}
		call.Outf("%s%s\n", label, safe(dependency))
	}
	call.Outf("        SERVICE_START_NAME : %s\n", safe(config.Account))
}
