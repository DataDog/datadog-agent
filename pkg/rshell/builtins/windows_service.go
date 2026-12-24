// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package builtins

import (
	"context"
	"time"
)

// MaxWindowsServiceNames bounds the number of service names a command may
// inspect or include in a lifecycle plan.
const MaxWindowsServiceNames = 32

// WindowsServiceAction identifies the fixed Windows service operations.
// SetStartMode permits only the startup modes, not general configuration.
type WindowsServiceAction string

const (
	WindowsServiceRead         WindowsServiceAction = "read"
	WindowsServiceStart        WindowsServiceAction = "start"
	WindowsServiceStop         WindowsServiceAction = "stop"
	WindowsServiceRestart      WindowsServiceAction = "restart"
	WindowsServiceSetStartMode WindowsServiceAction = "set-start-mode"
)

// WindowsServiceStartMode is a restricted, persistent startup setting.
// Boot and System apply only to kernel and file-system drivers.
type WindowsServiceStartMode string

const (
	WindowsServiceBoot             WindowsServiceStartMode = "boot"
	WindowsServiceSystem           WindowsServiceStartMode = "system"
	WindowsServiceDisabled         WindowsServiceStartMode = "disabled"
	WindowsServiceManual           WindowsServiceStartMode = "manual"
	WindowsServiceAutomatic        WindowsServiceStartMode = "automatic"
	WindowsServiceAutomaticDelayed WindowsServiceStartMode = "automatic-delayed"
)

// WindowsServiceStatus contains only bounded status information returned by
// the local Service Control Manager for an exact named service.
type WindowsServiceStatus struct {
	Name             string `json:"name"`
	State            string `json:"state"`
	StateCode        uint32 `json:"stateCode"`
	ServiceType      uint32 `json:"serviceType"`
	ControlsAccepted uint32 `json:"controlsAccepted"`
	ProcessID        uint32 `json:"processId"`
	Win32ExitCode    uint32 `json:"win32ExitCode"`
	ServiceExitCode  uint32 `json:"serviceExitCode"`
	Checkpoint       uint32 `json:"checkpoint"`
	WaitHint         uint32 `json:"waitHint"`
	ServiceFlags     uint32 `json:"serviceFlags"`
}

// WindowsServiceConfig contains read-only launch configuration. BinaryPath
// is the service's unredacted launch command line, the same value any local
// user can read from the service's registry key.
type WindowsServiceConfig struct {
	Name           string                  `json:"name"`
	DisplayName    string                  `json:"displayName"`
	BinaryPath     string                  `json:"binaryPath"`
	Account        string                  `json:"account"`
	StartMode      WindowsServiceStartMode `json:"startMode"`
	StartTypeCode  uint32                  `json:"startTypeCode"`
	ServiceType    uint32                  `json:"serviceType"`
	ErrorControl   uint32                  `json:"errorControl"`
	LoadOrderGroup string                  `json:"loadOrderGroup"`
	TagID          uint32                  `json:"tagId"`
	Description    string                  `json:"description"`
	ServiceSIDType uint32                  `json:"serviceSidType"`
	Dependencies   []string                `json:"dependencies"`
}

// WindowsServicePlan previews the services a lifecycle operation would change
// in the current state, in the order transitions would be requested. Affected
// includes stopped prerequisites and active dependents. Run plans again while
// it executes, so dependents that restart or become active are also stopped.
// TargetOnly makes Run refuse to change any service other than Service. There
// is no per-service policy yet.
type WindowsServicePlan struct {
	Service    string
	Action     WindowsServiceAction
	Affected   []string
	StopOrder  []string
	StartOrder []string
	TargetOnly bool
}

// WindowsServices is the narrow, local service-manager capability. It must
// never expose raw handles, remote hosts, or general configuration methods.
type WindowsServices interface {
	Status(context.Context, string) (WindowsServiceStatus, error)
	Config(context.Context, string) (WindowsServiceConfig, error)
	Plan(context.Context, string, WindowsServiceAction) (WindowsServicePlan, error)
	Run(context.Context, WindowsServicePlan, bool, time.Duration) error
	SetStartMode(context.Context, string, WindowsServiceStartMode) error
}
