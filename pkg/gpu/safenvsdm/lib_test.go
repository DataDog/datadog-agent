// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && nvml

package safenvsdm_test

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/gpu/safenvsdm"
	"github.com/DataDog/datadog-agent/pkg/gpu/safenvsdm/testutil"
)

func TestNewLibMissingLibrary(t *testing.T) {
	_, err := safenvsdm.NewLib(safenvsdm.WithLibPath("/nonexistent/libnvsdm.so.1"))
	require.Error(t, err)
	assert.ErrorIs(t, err, safenvsdm.ErrLibraryLoad)
}

func TestNVSDMErrorMatching(t *testing.T) {
	umadErr := &safenvsdm.NVSDMError{Op: "nvsdmDiscoverTopology", Code: safenvsdm.ErrorUMADInit, Msg: "UMAD Init Error"}
	assert.True(t, errors.Is(umadErr, &safenvsdm.NVSDMError{Code: safenvsdm.ErrorUMADInit}))
	assert.False(t, errors.Is(umadErr, &safenvsdm.NVSDMError{Code: safenvsdm.ErrorMADLibCall}))
	assert.Contains(t, umadErr.Error(), "NVSDM_ERROR_UMAD_INIT")
	assert.Contains(t, umadErr.Error(), "code 13")

	madErr := &safenvsdm.NVSDMError{Op: "nvsdmDiscoverTopology", Code: safenvsdm.ErrorMADLibCall, Msg: "MAD Library Call Error"}
	assert.True(t, errors.Is(madErr, &safenvsdm.NVSDMError{Code: safenvsdm.ErrorMADLibCall}))
	assert.Contains(t, madErr.Error(), "code 15")
}

func TestMockLibDegradesMissingNonCriticalSymbol(t *testing.T) {
	lib := &testutil.MockLib{
		MissingSymbols: map[string]bool{
			"nvsdmDeviceGetFirmwareVersion": true,
		},
		Devices: []*testutil.MockDevice{
			{
				Type: safenvsdm.DevTypeSwitch,
				GUID: 0x3c6d6603002f6800,
			},
		},
	}

	require.NoError(t, lib.Initialize())
	require.NoError(t, lib.DiscoverTopology("mlx5_0", 1))
	devs, err := lib.GetAllDevices()
	require.NoError(t, err)
	require.Len(t, devs, 1)

	_, err = devs[0].GetFirmwareVersion()
	assert.ErrorIs(t, err, safenvsdm.ErrSymbolNotAvailable)
}

func TestMockLibRejectsEmptyCA(t *testing.T) {
	lib := &testutil.MockLib{}
	require.NoError(t, lib.Initialize())

	err := lib.DiscoverTopology("", 1)
	require.Error(t, err)
	assert.True(t, errors.Is(err, &safenvsdm.NVSDMError{Code: safenvsdm.ErrorInvalidArg}))
}

func TestDefaultLibPaths(t *testing.T) {
	t.Setenv("HOST_ROOT", "/custom-host")
	paths := safenvsdm.DefaultLibPaths()
	assert.Contains(t, paths, "libnvsdm.so.1")
	assert.Contains(t, paths, "/custom-host/usr/lib/x86_64-linux-gnu/libnvsdm.so.1")
	assert.Contains(t, paths, "/custom-host/run/nvidia/driver/usr/lib/x86_64-linux-gnu/libnvsdm.so.1")
	assert.Contains(t, paths, "/custom-host/run/nvidia/driver/usr/lib/aarch64-linux-gnu/libnvsdm.so.1")
}
