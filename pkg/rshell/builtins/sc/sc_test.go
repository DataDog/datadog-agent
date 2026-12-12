// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package sc

import (
	"bytes"
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/rshell/builtins"
)

type fakeServices struct {
	calls   []string
	plan    builtins.WindowsServicePlan
	noWait  bool
	timeout time.Duration
	mode    builtins.WindowsServiceStartMode
	status  *builtins.WindowsServiceStatus
	ran     builtins.WindowsServicePlan
	config  *builtins.WindowsServiceConfig
}

func (f *fakeServices) Status(_ context.Context, name string) (builtins.WindowsServiceStatus, error) {
	f.calls = append(f.calls, "status")
	if f.status != nil {
		return *f.status, nil
	}
	return builtins.WindowsServiceStatus{Name: name, State: "running", StateCode: 4}, nil
}
func (f *fakeServices) Config(_ context.Context, name string) (builtins.WindowsServiceConfig, error) {
	f.calls = append(f.calls, "config")
	if f.config != nil {
		return *f.config, nil
	}
	return builtins.WindowsServiceConfig{Name: name, StartMode: builtins.WindowsServiceAutomatic,
		BinaryPath: `C:\WINDOWS\System32\svchost.exe -k netsvcs`, Account: `NT AUTHORITY\LocalService`}, nil
}
func (f *fakeServices) Plan(_ context.Context, name string, action builtins.WindowsServiceAction) (builtins.WindowsServicePlan, error) {
	f.calls = append(f.calls, "plan")
	if f.plan.Service != "" {
		return f.plan, nil
	}
	return builtins.WindowsServicePlan{Service: name, Action: action, Affected: []string{name}}, nil
}
func (f *fakeServices) Run(_ context.Context, plan builtins.WindowsServicePlan, noWait bool, timeout time.Duration) error {
	f.calls = append(f.calls, "run")
	f.ran = plan
	f.noWait = noWait
	f.timeout = timeout
	return nil
}
func (f *fakeServices) SetStartMode(_ context.Context, _ string, mode builtins.WindowsServiceStartMode) error {
	f.calls = append(f.calls, "set-start-mode")
	f.mode = mode
	return nil
}

func TestRestrictedServiceOperations(t *testing.T) {
	for _, tc := range []struct {
		name        string
		args        []string
		remediation bool
		wantCalls   []string
		wantNoWait  bool
		wantTimeout time.Duration
		wantCode    uint8
	}{
		{name: "read-only query", args: []string{"query", "Svc"}, wantCalls: []string{"status"}},
		{name: "read-only query JSON", args: []string{"query", "Svc", "--output=json"}, wantCalls: []string{"status"}},
		{name: "read-only configuration JSONL", args: []string{"qc", "Svc", "--output=jsonl"}, wantCalls: []string{"config"}},
		{name: "read-only configuration", args: []string{"qc", "Svc"}, wantCalls: []string{"config"}},
		{name: "read-only start denied", args: []string{"start", "Svc"}, wantCode: 1},
		{name: "start", args: []string{"start", "Svc"}, remediation: true, wantCalls: []string{"plan", "run", "status"}},
		{name: "immediate start", args: []string{"start", "Svc", "--no-wait"}, remediation: true, wantCalls: []string{"plan", "run", "status"}, wantNoWait: true},
		{name: "custom timeout", args: []string{"stop", "Svc", "--timeout=10s"}, remediation: true, wantCalls: []string{"plan", "run", "status"}, wantTimeout: 10 * time.Second},
		{name: "stop", args: []string{"stop", "Svc"}, remediation: true, wantCalls: []string{"plan", "run", "status"}},
		{name: "restart", args: []string{"restart", "Svc"}, remediation: true, wantCalls: []string{"plan", "run", "status"}},
		{name: "disabled", args: []string{"config", "Svc", "start=", "disabled"}, remediation: true, wantCalls: []string{"set-start-mode"}},
		{name: "manual", args: []string{"config", "Svc", "start=", "manual"}, remediation: true, wantCalls: []string{"set-start-mode"}},
		{name: "auto", args: []string{"config", "Svc", "start=", "auto"}, remediation: true, wantCalls: []string{"set-start-mode"}},
		{name: "delayed auto", args: []string{"config", "Svc", "start=", "delayed-auto"}, remediation: true, wantCalls: []string{"set-start-mode"}},
		{name: "boot", args: []string{"config", "Svc", "start=", "boot"}, remediation: true, wantCalls: []string{"set-start-mode"}},
		{name: "system", args: []string{"config", "Svc", "start=", "system"}, remediation: true, wantCalls: []string{"set-start-mode"}},
		{name: "unknown start mode", args: []string{"config", "Svc", "start=", "binpath"}, remediation: true, wantCode: 1},
		{name: "invalid output", args: []string{"query", "Svc", "--output=yaml"}, wantCode: 1},
		{name: "output on mutation refused", args: []string{"start", "Svc", "--output=json"}, remediation: true, wantCode: 1},
		{name: "read-only configuration denied", args: []string{"config", "Svc", "start=", "auto"}, wantCode: 1},
		{name: "no-wait not for configuration", args: []string{"config", "Svc", "start=", "auto", "--no-wait"}, remediation: true, wantCode: 1},
		{name: "target-only not for inspection", args: []string{"query", "Svc", "--target-only"}, wantCode: 1},
		{name: "timeout not for inspection", args: []string{"query", "Svc", "--timeout=1s"}, wantCode: 1},
		{name: "timeout with no-wait refused", args: []string{"restart", "Svc", "--no-wait", "--timeout=1s"}, remediation: true, wantCode: 1},
		{name: "timeout negative refused", args: []string{"stop", "Svc", "--timeout=-1s"}, remediation: true, wantCode: 1},
		{name: "timeout too large refused", args: []string{"stop", "Svc", "--timeout=6m"}, remediation: true, wantCode: 1},
		{name: "target-only on single service", args: []string{"stop", "Svc", "--target-only"}, remediation: true, wantCalls: []string{"plan", "run", "status"}},
		{name: "other configuration refused", args: []string{"config", "Svc", "binpath=", "cmd"}, remediation: true, wantCode: 1},
		{name: "security write refused", args: []string{"sdset", "Svc", "D:(A;;GA;;;SY)"}, remediation: true, wantCode: 1},
		{name: "remote refused", args: []string{"query", `\\host`}, remediation: true, wantCode: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out, stderr bytes.Buffer
			fake := &fakeServices{}
			call := &builtins.CallContext{Stdout: &out, Stderr: &stderr, WindowsSCM: fake, RemediationMode: tc.remediation}
			fs := &builtins.FlagSet{}
			handler := makeFlags(fs)
			require.NoError(t, fs.Parse(tc.args))
			result := handler(context.Background(), call, fs.Args())
			require.Equal(t, tc.wantCode, result.Code, stderr.String())
			require.Equal(t, tc.wantCalls, fake.calls)
			require.Equal(t, tc.wantNoWait, fake.noWait)
			if slices.Contains(fake.calls, "run") {
				wantTimeout := tc.wantTimeout
				if wantTimeout == 0 {
					wantTimeout = 30 * time.Second
				}
				require.Equal(t, wantTimeout, fake.timeout)
			}
		})
	}
}

func TestStartModeNames(t *testing.T) {
	for arg, want := range map[string]builtins.WindowsServiceStartMode{
		"disabled":     builtins.WindowsServiceDisabled,
		"demand":       builtins.WindowsServiceManual,
		"manual":       builtins.WindowsServiceManual,
		"auto":         builtins.WindowsServiceAutomatic,
		"delayed-auto": builtins.WindowsServiceAutomaticDelayed,
		"boot":         builtins.WindowsServiceBoot,
		"system":       builtins.WindowsServiceSystem,
	} {
		t.Run(arg, func(t *testing.T) {
			var out, stderr bytes.Buffer
			fake := &fakeServices{}
			fs := &builtins.FlagSet{}
			handler := makeFlags(fs)
			require.NoError(t, fs.Parse([]string{"config", "Svc", "start=", arg}))
			result := handler(context.Background(), &builtins.CallContext{Stdout: &out, Stderr: &stderr, WindowsSCM: fake, RemediationMode: true}, fs.Args())
			require.Zero(t, result.Code, stderr.String())
			require.Equal(t, want, fake.mode)
		})
	}
}

func runText(t *testing.T, fake *fakeServices, remediation bool, args ...string) string {
	t.Helper()
	var out, stderr bytes.Buffer
	fs := &builtins.FlagSet{}
	handler := makeFlags(fs)
	require.NoError(t, fs.Parse(args))
	result := handler(context.Background(), &builtins.CallContext{Stdout: &out, Stderr: &stderr, WindowsSCM: fake, RemediationMode: remediation}, fs.Args())
	require.Zero(t, result.Code, stderr.String())
	require.Empty(t, stderr.String())
	return out.String()
}

// The expected text mirrors native sc.exe output (captured on Windows Server),
// without its CRLF line endings and trailing spaces. Both query verbs use the
// native queryex layout, so the process ID and flags are always shown.
func TestTextOutputMatchesNativeSC(t *testing.T) {
	running := &builtins.WindowsServiceStatus{Name: "EventLog", State: "running", StateCode: 4, ServiceType: 0x30,
		ControlsAccepted: 0x205, ProcessID: 2876}
	wantRunning := `
SERVICE_NAME: EventLog
        TYPE               : 30  WIN32
        STATE              : 4  RUNNING
                                (STOPPABLE, NOT_PAUSABLE, ACCEPTS_SHUTDOWN)
        WIN32_EXIT_CODE    : 0  (0x0)
        SERVICE_EXIT_CODE  : 0  (0x0)
        CHECKPOINT         : 0x0
        WAIT_HINT          : 0x0
        PID                : 2876
        FLAGS              :
`
	for _, verb := range []string{"query", "queryex"} {
		require.Equal(t, wantRunning, strings.ReplaceAll(runText(t, &fakeServices{status: running}, false, verb, "EventLog"), ": \n", ":\n"), verb)
	}

	// Stopped services have no accepted-controls line.
	stopped := &builtins.WindowsServiceStatus{Name: "CDPUserSvc", State: "stopped", StateCode: 1, ServiceType: 0x60,
		Win32ExitCode: 1077}
	require.Equal(t, `
SERVICE_NAME: CDPUserSvc
        TYPE               : 60  USER_SHARE_PROCESS TEMPLATE
        STATE              : 1  STOPPED
        WIN32_EXIT_CODE    : 1077  (0x435)
        SERVICE_EXIT_CODE  : 0  (0x0)
        CHECKPOINT         : 0x0
        WAIT_HINT          : 0x0
        PID                : 0
        FLAGS              :
`, strings.ReplaceAll(runText(t, &fakeServices{status: stopped}, false, "query", "CDPUserSvc"), ": \n", ":\n"))

	config := &builtins.WindowsServiceConfig{Name: "LanmanWorkstation", DisplayName: "Workstation", ServiceType: 0x20,
		StartTypeCode: 2, StartMode: builtins.WindowsServiceAutomatic, ErrorControl: 1,
		BinaryPath: `C:\WINDOWS\System32\svchost.exe -k NetworkService -p`, LoadOrderGroup: "NetworkProvider",
		Dependencies: []string{"MRxSmb20", "NSI", "Bowser"}, Account: `NT AUTHORITY\NetworkService`,
		Description: "not shown in text", ServiceSIDType: 1}
	require.Equal(t, `[SC] QueryServiceConfig SUCCESS

SERVICE_NAME: LanmanWorkstation
        TYPE               : 20  WIN32_SHARE_PROCESS
        START_TYPE         : 2   AUTO_START
        ERROR_CONTROL      : 1   NORMAL
        BINARY_PATH_NAME   : C:\WINDOWS\System32\svchost.exe -k NetworkService -p
        LOAD_ORDER_GROUP   : NetworkProvider
        TAG                : 0
        DISPLAY_NAME       : Workstation
        DEPENDENCIES       : MRxSmb20
                           : NSI
                           : Bowser
        SERVICE_START_NAME : NT AUTHORITY\NetworkService
`, runText(t, &fakeServices{config: config}, false, "qc", "LanmanWorkstation"))

	driver := &builtins.WindowsServiceConfig{Name: "Tcpip", DisplayName: "TCP/IP Protocol Driver", ServiceType: 0x1,
		StartTypeCode: 0, StartMode: builtins.WindowsServiceBoot, ErrorControl: 1,
		BinaryPath: `\SystemRoot\System32\drivers\tcpip.sys`, LoadOrderGroup: "PNP_TDI", TagID: 3}
	require.Equal(t, strings.ReplaceAll(`[SC] QueryServiceConfig SUCCESS

SERVICE_NAME: Tcpip
        TYPE               : 1  KERNEL_DRIVER
        START_TYPE         : 0   BOOT_START
        ERROR_CONTROL      : 1   NORMAL
        BINARY_PATH_NAME   : \SystemRoot\System32\drivers\tcpip.sys
        LOAD_ORDER_GROUP   : PNP_TDI
        TAG                : 3
        DISPLAY_NAME       : TCP/IP Protocol Driver
        DEPENDENCIES       :
        SERVICE_START_NAME :
`, ":\n", ": \n"), runText(t, &fakeServices{config: driver}, false, "qc", "Tcpip"))
}

func TestTypeAndControlNames(t *testing.T) {
	for serviceType, want := range map[uint32]string{
		0x1: "KERNEL_DRIVER", 0x2: "FILE_SYSTEM_DRIVER", 0x10: "WIN32_OWN_PROCESS", 0x20: "WIN32_SHARE_PROCESS",
		0x30: "WIN32", 0x110: "WIN32_OWN_PROCESS  (interactive)", 0x50: "USER_OWN_PROCESS TEMPLATE",
		0xe0: "USER_SHARE_PROCESS INSTANCE", 0x8: "UNKNOWN",
	} {
		require.Equal(t, want, typeName(serviceType), "type %#x", serviceType)
	}
	require.Equal(t, "(NOT_STOPPABLE, NOT_PAUSABLE, IGNORES_SHUTDOWN)", controlsLine(0))
	require.Equal(t, "(STOPPABLE, PAUSABLE, ACCEPTS_SHUTDOWN)", controlsLine(0x7))
	require.Equal(t, "(STOPPABLE, NOT_PAUSABLE, ACCEPTS_PRESHUTDOWN)", controlsLine(0x101))
	require.Equal(t, "AUTO_START  (DELAYED)", startTypeName(builtins.WindowsServiceConfig{StartTypeCode: 2, StartMode: builtins.WindowsServiceAutomaticDelayed}))
	require.Equal(t, "SYSTEM_START", startTypeName(builtins.WindowsServiceConfig{StartTypeCode: 1}))
	require.Equal(t, "DISABLED", startTypeName(builtins.WindowsServiceConfig{StartTypeCode: 4}))
}

func TestMutationOutputMatchesNativeSC(t *testing.T) {
	require.Equal(t, "[SC] ChangeServiceConfig SUCCESS\n", runText(t, &fakeServices{}, true, "config", "Svc", "start=", "demand"))

	// Lifecycle commands report the final status, including the process ID.
	started := &builtins.WindowsServiceStatus{Name: "Svc", State: "running", StateCode: 4, ServiceType: 0x10, ControlsAccepted: 0x1, ProcessID: 42}
	out := runText(t, &fakeServices{status: started}, true, "start", "Svc")
	require.Contains(t, out, "        STATE              : 4  RUNNING\n")
	require.Contains(t, out, "        PID                : 42\n")
	stoppedStatus := &builtins.WindowsServiceStatus{Name: "Svc", State: "stopped", StateCode: 1, ServiceType: 0x10}
	out = runText(t, &fakeServices{status: stoppedStatus}, true, "stop", "Svc")
	require.Contains(t, out, "        STATE              : 1  STOPPED\n")
	require.Contains(t, out, "        PID                : 0\n")
}

func TestStatusFailureAfterMutationIsWarning(t *testing.T) {
	var out, stderr bytes.Buffer
	fs := &builtins.FlagSet{}
	handler := makeFlags(fs)
	require.NoError(t, fs.Parse([]string{"stop", "Svc"}))
	fake := &fakeServices{status: &builtins.WindowsServiceStatus{Name: "Other"}}
	result := handler(context.Background(), &builtins.CallContext{Stdout: &out, Stderr: &stderr, WindowsSCM: fake, RemediationMode: true}, fs.Args())
	require.Zero(t, result.Code)
	require.Contains(t, stderr.String(), "stop completed, but its status could not be read")
	require.Empty(t, out.String())
}

func TestHelpDescribesCommand(t *testing.T) {
	var out, stderr bytes.Buffer
	fs := &builtins.FlagSet{}
	handler := makeFlags(fs)
	require.NoError(t, fs.Parse([]string{"--help"}))
	require.Zero(t, handler(context.Background(), &builtins.CallContext{Stdout: &out, Stderr: &stderr}, fs.Args()).Code)
	require.Contains(t, out.String(), "Usage: sc ")
	require.Contains(t, out.String(), "Inspect and manage local Windows services and drivers")
	require.Empty(t, stderr.String())
}

func TestJSONInspection(t *testing.T) {
	for _, args := range [][]string{{"queryex", "Svc", "--output=json"}, {"qc", "Svc", "--output=jsonl"}} {
		var out, stderr bytes.Buffer
		fs := &builtins.FlagSet{}
		handler := makeFlags(fs)
		require.NoError(t, fs.Parse(args))
		result := handler(context.Background(), &builtins.CallContext{Stdout: &out, Stderr: &stderr, WindowsSCM: &fakeServices{}}, fs.Args())
		require.Zero(t, result.Code, stderr.String())
		var payload map[string]any
		require.NoError(t, json.Unmarshal(out.Bytes(), &payload))
		require.Equal(t, "Svc", payload["name"])
		if args[0] == "qc" {
			require.Equal(t, "automatic", payload["startMode"])
		} else {
			require.Equal(t, "running", payload["state"])
		}
	}
}

func TestTargetOnlyRefusesRelatedServiceBeforeEffects(t *testing.T) {
	var out, stderr bytes.Buffer
	fake := &fakeServices{plan: builtins.WindowsServicePlan{Service: "Svc", Action: builtins.WindowsServiceStop, Affected: []string{"Svc", "Other"}}}
	call := &builtins.CallContext{Stdout: &out, Stderr: &stderr, WindowsSCM: fake, RemediationMode: true}
	fs := &builtins.FlagSet{}
	handler := makeFlags(fs)
	require.NoError(t, fs.Parse([]string{"stop", "Svc", "--target-only"}))
	require.Equal(t, uint8(1), handler(context.Background(), call, fs.Args()).Code)
	require.Equal(t, []string{"plan"}, fake.calls)
	require.Contains(t, stderr.String(), "--target-only refuses")
}

func TestPlanRejectsWrongActionBeforeEffects(t *testing.T) {
	var out, stderr bytes.Buffer
	fake := &fakeServices{plan: builtins.WindowsServicePlan{Service: "Svc", Action: builtins.WindowsServiceStart, Affected: []string{"Svc"}}}
	call := &builtins.CallContext{Stdout: &out, Stderr: &stderr, WindowsSCM: fake, RemediationMode: true}
	fs := &builtins.FlagSet{}
	handler := makeFlags(fs)
	require.NoError(t, fs.Parse([]string{"stop", "Svc"}))
	require.Equal(t, uint8(1), handler(context.Background(), call, fs.Args()).Code)
	require.Equal(t, []string{"plan"}, fake.calls)
}

func TestTargetOnlyIsPassedToRun(t *testing.T) {
	for _, targetOnly := range []bool{false, true} {
		args := []string{"stop", "Svc"}
		if targetOnly {
			args = append(args, "--target-only")
		}
		fake := &fakeServices{}
		runText(t, fake, true, args...)
		require.Equal(t, targetOnly, fake.ran.TargetOnly)
	}
}
