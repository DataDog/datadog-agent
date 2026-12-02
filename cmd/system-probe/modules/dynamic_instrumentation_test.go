// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && bpf

package modules

import (
	"testing"

	"github.com/stretchr/testify/require"

	coreconfig "github.com/DataDog/datadog-agent/comp/core/config"
	ipcnone "github.com/DataDog/datadog-agent/comp/core/ipc/impl-none"
	ipcmock "github.com/DataDog/datadog-agent/comp/core/ipc/mock"
	sysprobeconfigmock "github.com/DataDog/datadog-agent/comp/core/sysprobeconfig/mock"
	"github.com/DataDog/datadog-agent/pkg/system-probe/api/module"
	"github.com/DataDog/datadog-agent/pkg/system-probe/config/types"
)

func TestAutomaticDIUnavailableAgent(t *testing.T) {
	for _, reason := range []string{"IPC disabled", "IPC absent", "IPC without credentials", "RC disabled"} {
		t.Run(reason, func(t *testing.T) {
			deps := module.FactoryDependencies{
				CoreConfig:     coreconfig.NewMockWithOverrides(t, map[string]interface{}{"remote_configuration.enabled": reason != "RC disabled"}),
				SysprobeConfig: sysprobeconfigmock.NewMockWithOverrides(t, map[string]interface{}{"system_probe_config.core_agent_ipc.enabled": reason != "IPC disabled"}),
				Ipc:            ipcmock.New(t),
			}
			if reason == "IPC absent" {
				deps.Ipc = nil
			}
			if reason == "IPC without credentials" {
				deps.Ipc = ipcnone.NewNoopIPC().Comp
			}
			m, err := DynamicInstrumentation.Fn(&types.Config{DynamicInstrumentationAutoEnabled: true}, deps)
			require.Error(t, err)
			require.Nil(t, m)
			if reason == "RC disabled" {
				require.ErrorContains(t, err, "remote_configuration.enabled")
			} else {
				require.ErrorContains(t, err, "authenticated core-Agent IPC")
			}
		})
	}
}

// The stream connection belongs to the module, not the process: it must be
// released on shutdown as well as on failed module construction.
func TestDIModuleClosesClient(t *testing.T) {
	closed := false
	m := &dynamicInstrumentationModule{
		Module:      &closeOnlyDIModule{},
		closeClient: func() error { closed = true; return nil },
	}
	m.Close()
	require.True(t, closed)
}

type closeOnlyDIModule struct{ module.Module }

func (*closeOnlyDIModule) Close() {}
