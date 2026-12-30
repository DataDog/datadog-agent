// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build windows

package config

import (
	"testing"

	"github.com/stretchr/testify/require"

	schemanoopimpl "github.com/DataDog/datadog-agent/comp/core/schema/noop-impl"
	"github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/system-probe/config/types"
)

func TestVDISessionsModuleRequiresBothKeys(t *testing.T) {
	for _, tc := range []struct {
		name     string
		sessions bool
		dcv      bool
	}{
		{name: "default"},
		{name: "sessions only", sessions: true},
		{name: "DCV only", dcv: true},
		{name: "both", sessions: true, dcv: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			coreConfig := mock.New(t)
			systemProbe := mock.NewSystemProbe(t)
			require.False(t, coreConfig.GetBool("vdi_sessions.dcv.enabled"))
			if tc.sessions {
				coreConfig.SetInTest("vdi_sessions.enabled", true)
			}
			if tc.dcv {
				coreConfig.SetInTest("vdi_sessions.dcv.enabled", true)
			}
			cfg, err := New(t.TempDir(), "", &schemanoopimpl.SchemaNoop{})
			require.NoError(t, err)
			want := tc.sessions && tc.dcv
			require.Equal(t, want, cfg.ModuleIsEnabled(types.VDISessionsModule))
			require.Equal(t, want, systemProbe.GetBool("system_probe_config.enabled"))
			require.False(t, cfg.ModuleIsEnabled(types.NetworkTracerModule))
		})
	}
}
