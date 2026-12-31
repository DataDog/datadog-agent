// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package coat

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestServiceProcessStateProcmgrManaged(t *testing.T) {
	states := []string{
		ProcessStateUnknown,
		ProcessStateCreated,
		ProcessStateStarting,
		ProcessStateRunning,
		ProcessStateStopping,
		ProcessStateStopped,
		ProcessStateCrashed,
		ProcessStateExited,
		ProcessStateFailed,
		ProcessStateInvalidConfig,
		ProcessStateSkipped,
	}

	for _, expected := range states {
		t.Run(expected, func(t *testing.T) {
			snapshot := Snapshot{
				Daemon: DaemonSnapshot{Reachable: true, Ready: true},
				Services: []ServiceSnapshot{{
					ID:                ServiceIDDDOT,
					Installed:         true,
					ProcmgrConfigured: true,
					ProcmgrState:      expected,
					ManagementMode:    ManagementModeProcmgr,
				}},
			}
			assert.Equal(t, expected, snapshot.ServiceProcessState(ServiceIDDDOT))
		})
	}
}

func TestParseProcmgrState(t *testing.T) {
	tests := []struct {
		name     string
		expected string
	}{
		{"RUNNING", ProcessStateRunning},
		{"Running", ProcessStateRunning},
		{"FAILED", ProcessStateFailed},
		{"Failed", ProcessStateFailed},
		{"SKIPPED", ProcessStateSkipped},
		{"Skipped", ProcessStateSkipped},
		{"CREATED", ProcessStateCreated},
		{"STARTING", ProcessStateStarting},
		{"STOPPING", ProcessStateStopping},
		{"STOPPED", ProcessStateStopped},
		{"CRASHED", ProcessStateCrashed},
		{"EXITED", ProcessStateExited},
		{"INVALID_CONFIG", ProcessStateInvalidConfig},
		{"InvalidConfig", ProcessStateInvalidConfig},
		{"UNKNOWN", ProcessStateUnknown},
		{"garbage", ProcessStateUnknown},
		{"", ProcessStateUnknown},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			assert.Equal(t, test.expected, parseProcmgrState(test.name))
		})
	}
}

func TestServiceProcessStateLegacySupervisors(t *testing.T) {
	for _, mode := range []ManagementMode{ManagementModeSystemd, ManagementModeWindowsService, ManagementModeS6} {
		t.Run(string(mode), func(t *testing.T) {
			snapshot := Snapshot{
				Services: []ServiceSnapshot{{
					ID:             ServiceIDDDOT,
					Installed:      true,
					ManagementMode: mode,
				}},
			}
			assert.Equal(t, ProcessStateRunning, snapshot.ServiceProcessState(ServiceIDDDOT))
		})
	}
}

func TestServiceProcessStateNotInstalled(t *testing.T) {
	snapshot := Snapshot{
		Daemon: DaemonSnapshot{Reachable: true, Ready: true},
		Services: []ServiceSnapshot{{
			ID:             ServiceIDDDOT,
			ManagementMode: ManagementModeNone,
		}},
	}
	assert.Equal(t, ProcessStateNotInstalled, snapshot.ServiceProcessState(ServiceIDDDOT))
}

func TestServiceProcessStateProcmgrUnreachable(t *testing.T) {
	snapshot := Snapshot{
		Daemon: DaemonSnapshot{},
		Services: []ServiceSnapshot{{
			ID:                ServiceIDDDOT,
			Installed:         true,
			ProcmgrConfigured: true,
			ManagementMode:    ManagementModeNone,
		}},
	}
	assert.Equal(t, ProcessStateUnknown, snapshot.ServiceProcessState(ServiceIDDDOT))
}

func TestServiceProcessStateInstalledWithoutSupervisor(t *testing.T) {
	snapshot := Snapshot{
		Daemon: DaemonSnapshot{Reachable: true, Ready: true},
		Services: []ServiceSnapshot{{
			ID:                ServiceIDDDOT,
			Installed:         true,
			ProcmgrConfigured: true,
			ManagementMode:    ManagementModeNone,
		}},
	}
	assert.Equal(t, ProcessStateStopped, snapshot.ServiceProcessState(ServiceIDDDOT))
}

func TestServiceProcessStateUnknownService(t *testing.T) {
	snapshot := Snapshot{
		Services: []ServiceSnapshot{{ID: ServiceIDDDOT, ManagementMode: ManagementModeProcmgr}},
	}
	assert.Equal(t, ProcessStateUnknown, snapshot.ServiceProcessState("not-a-service"))
}

func TestCollectServiceProcessStateRunning(t *testing.T) {
	root := setupDDOTInstallFixture(t)

	collector := NewCollectorWithClient(root, &mockClient{
		daemon: DaemonSnapshot{Reachable: true, Ready: true, RunningProcesses: 1},
		processes: map[string]ProcessSnapshot{
			"datadog-agent-ddot": {Name: "datadog-agent-ddot", State: ProcessStateRunning},
		},
	})

	snapshot := collector.Collect(t.Context())

	assert.Equal(t, ProcessStateRunning, snapshot.ServiceProcessState(ServiceIDDDOT))
}

func TestCollectServiceProcessStateDaemonUnreachable(t *testing.T) {
	root := setupDDOTInstallFixture(t)

	collector := NewCollectorWithClient(root, &mockClient{connectErr: os.ErrNotExist})

	snapshot := collector.Collect(t.Context())

	assert.Equal(t, ProcessStateUnknown, snapshot.ServiceProcessState(ServiceIDDDOT))
}

func TestCollectServiceProcessStateNotInstalled(t *testing.T) {
	collector := NewCollectorWithClient(t.TempDir(), &mockClient{
		daemon: DaemonSnapshot{Reachable: true, Ready: true},
	})

	snapshot := collector.Collect(t.Context())

	assert.Equal(t, ProcessStateNotInstalled, snapshot.ServiceProcessState(ServiceIDDDOT))
}

func TestProcmgrProcessStatesCoverReportedStates(t *testing.T) {
	assert.ElementsMatch(t, []string{
		ProcessStateUnknown,
		ProcessStateCreated,
		ProcessStateStarting,
		ProcessStateRunning,
		ProcessStateStopping,
		ProcessStateStopped,
		ProcessStateCrashed,
		ProcessStateExited,
		ProcessStateFailed,
		ProcessStateInvalidConfig,
		ProcessStateSkipped,
	}, procmgrProcessStates)
	assert.NotContains(t, procmgrProcessStates, ProcessStateNotInstalled)
}

func TestProcmgrStateIsActiveOnlyForReportedState(t *testing.T) {
	service := ServiceSnapshot{
		ID:             ServiceIDDDOT,
		ManagementMode: ManagementModeProcmgr,
		ProcmgrState:   ProcessStateCrashed,
	}

	assert.True(t, procmgrStateIsActive(service, ProcessStateCrashed))
	for _, state := range procmgrProcessStates {
		if state == ProcessStateCrashed {
			continue
		}
		assert.False(t, procmgrStateIsActive(service, state),
			"only the reported state should be set, got %s", state)
	}
}

func TestProcmgrStateIsActiveClearsWhenNotSupervised(t *testing.T) {
	modes := []ManagementMode{ManagementModeNone, ManagementModeSystemd, ManagementModeWindowsService, ManagementModeS6}

	for _, mode := range modes {
		t.Run(string(mode), func(t *testing.T) {
			service := ServiceSnapshot{
				ID:             ServiceIDDDOT,
				ManagementMode: mode,
				ProcmgrState:   ProcessStateRunning,
			}

			for _, state := range procmgrProcessStates {
				assert.False(t, procmgrStateIsActive(service, state),
					"state series must clear when procmgr does not supervise the service")
			}
		})
	}
}

func TestServiceSupervisorsExcludeNone(t *testing.T) {
	assert.ElementsMatch(t, []string{
		string(ManagementModeProcmgr),
		string(ManagementModeSystemd),
		string(ManagementModeWindowsService),
		string(ManagementModeS6),
	}, serviceSupervisors)
	assert.NotContains(t, serviceSupervisors, string(ManagementModeNone))
}

func TestServiceRunningUnder(t *testing.T) {
	tests := []struct {
		name       string
		mode       ManagementMode
		state      string
		wantActive string // empty means all supervisors are 0
	}{
		{
			name:       "procmgr running",
			mode:       ManagementModeProcmgr,
			state:      ProcessStateRunning,
			wantActive: string(ManagementModeProcmgr),
		},
		{
			name:  "procmgr stopped",
			mode:  ManagementModeProcmgr,
			state: ProcessStateStopped,
		},
		{
			name:  "procmgr failed",
			mode:  ManagementModeProcmgr,
			state: ProcessStateFailed,
		},
		{
			name:  "procmgr crashed",
			mode:  ManagementModeProcmgr,
			state: ProcessStateCrashed,
		},
		{
			name:       "systemd",
			mode:       ManagementModeSystemd,
			state:      ProcessStateUnknown,
			wantActive: string(ManagementModeSystemd),
		},
		{
			name:       "windows_service",
			mode:       ManagementModeWindowsService,
			state:      ProcessStateUnknown,
			wantActive: string(ManagementModeWindowsService),
		},
		{
			name:       "s6",
			mode:       ManagementModeS6,
			state:      ProcessStateUnknown,
			wantActive: string(ManagementModeS6),
		},
		{
			name:  "none",
			mode:  ManagementModeNone,
			state: ProcessStateUnknown,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			service := ServiceSnapshot{
				ID:             ServiceIDDDOT,
				ManagementMode: test.mode,
				ProcmgrState:   test.state,
			}

			var active []string
			for _, supervisor := range serviceSupervisors {
				if serviceRunningUnder(service, supervisor) {
					active = append(active, supervisor)
				}
			}

			if test.wantActive == "" {
				assert.Empty(t, active, "no supervisor should be up")
				return
			}
			assert.Equal(t, []string{test.wantActive}, active,
				"exactly one exclusive supervisor should be up")
		})
	}
}

func TestServiceRunningUnderRejectsUnknownSupervisor(t *testing.T) {
	service := ServiceSnapshot{
		ID:             ServiceIDDDOT,
		ManagementMode: ManagementModeProcmgr,
		ProcmgrState:   ProcessStateRunning,
	}
	assert.False(t, serviceRunningUnder(service, string(ManagementModeNone)))
	assert.False(t, serviceRunningUnder(service, "garbage"))
}

func TestServiceProcessStateInvalidConfigWithoutProcmgrManagement(t *testing.T) {
	snapshot := Snapshot{
		Daemon: DaemonSnapshot{Reachable: true, Ready: true},
		Services: []ServiceSnapshot{{
			ID:                ServiceIDDDOT,
			Installed:         true,
			ProcmgrConfigured: true,
			ProcmgrState:      ProcessStateInvalidConfig,
			ManagementMode:    ManagementModeNone,
		}},
	}
	assert.Equal(t, ProcessStateInvalidConfig, snapshot.ServiceProcessState(ServiceIDDDOT))
}

func TestServiceProcessStateLegacyWinsOverInvalidConfig(t *testing.T) {
	for _, mode := range []ManagementMode{ManagementModeSystemd, ManagementModeWindowsService, ManagementModeS6} {
		t.Run(string(mode), func(t *testing.T) {
			snapshot := Snapshot{
				Daemon: DaemonSnapshot{Reachable: true, Ready: true},
				Services: []ServiceSnapshot{{
					ID:                ServiceIDDDOT,
					Installed:         true,
					ProcmgrConfigured: true,
					ProcmgrState:      ProcessStateInvalidConfig,
					ManagementMode:    mode,
				}},
			}
			assert.Equal(t, ProcessStateRunning, snapshot.ServiceProcessState(ServiceIDDDOT))
		})
	}
}

func TestProcmgrStateIsActiveInvalidConfigWithoutProcmgrManagement(t *testing.T) {
	service := ServiceSnapshot{
		ID:             ServiceIDDDOT,
		ManagementMode: ManagementModeNone,
		ProcmgrState:   ProcessStateInvalidConfig,
	}

	assert.True(t, procmgrStateIsActive(service, ProcessStateInvalidConfig))
	for _, state := range procmgrProcessStates {
		if state == ProcessStateInvalidConfig {
			continue
		}
		assert.False(t, procmgrStateIsActive(service, state), state)
	}
}
