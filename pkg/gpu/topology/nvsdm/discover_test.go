// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && nvml

package nvsdm_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/gpu/safenvsdm"
	"github.com/DataDog/datadog-agent/pkg/gpu/safenvsdm/testutil"
	"github.com/DataDog/datadog-agent/pkg/gpu/topology/nvsdm"
)

type fakeCAConfig struct {
	name      string
	port      string
	state     string
	linkLayer string
	vpd       []byte
	umadName  string
}

func setupFakeIBSysfs(t *testing.T, cas []fakeCAConfig) (sysRoot, devRoot string) {
	t.Helper()
	root := t.TempDir()
	sysRoot = filepath.Join(root, "sys")
	devRoot = filepath.Join(root, "dev")

	for _, ca := range cas {
		caDir := filepath.Join(sysRoot, "class", "infiniband", ca.name)
		pDir := filepath.Join(caDir, "ports", ca.port)
		require.NoError(t, os.MkdirAll(pDir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(pDir, "state"), []byte(ca.state+"\n"), 0o644))
		if ca.linkLayer != "" {
			require.NoError(t, os.WriteFile(filepath.Join(pDir, "link_layer"), []byte(ca.linkLayer+"\n"), 0o644))
		}
		if ca.vpd != nil {
			devDir := filepath.Join(caDir, "device")
			require.NoError(t, os.MkdirAll(devDir, 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(devDir, "vpd"), ca.vpd, 0o444))
		}

		if ca.umadName != "" {
			madDir := filepath.Join(sysRoot, "class", "infiniband_mad", ca.umadName)
			require.NoError(t, os.MkdirAll(madDir, 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(madDir, "ibdev"), []byte(ca.name+"\n"), 0o644))
			require.NoError(t, os.WriteFile(filepath.Join(madDir, "port"), []byte(ca.port+"\n"), 0o644))

			devIBDir := filepath.Join(devRoot, "infiniband")
			require.NoError(t, os.MkdirAll(devIBDir, 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(devIBDir, ca.umadName), nil, 0o600))
		}
	}
	return sysRoot, devRoot
}

func TestFindManagementCA_SelectsVPDLimitedPF(t *testing.T) {
	sysRoot, devRoot := setupFakeIBSysfs(t, []fakeCAConfig{
		// Full-Capabilities PF without SW_MNG in VPD must be skipped.
		{name: "mlx5_0", port: "1", state: "4: ACTIVE", linkLayer: "InfiniBand", vpd: []byte("\x82\x0c\x00ConnectX-7\x90\x00\x00"), umadName: "umad0"},
		// Limited PF with SMDL=SW_MNG in binary VPD.
		{name: "mlx5_1", port: "1", state: "4: ACTIVE", linkLayer: "InfiniBand", vpd: []byte("\x82\x0c\x00ConnectX-7\x90SMDL\x06SW_MNG\x78"), umadName: "umad1"},
	})

	ca, err := nvsdm.FindManagementCA(nvsdm.PreFlightConfig{
		SysRoot: sysRoot,
		DevRoot: devRoot,
	})
	require.NoError(t, err)
	assert.Equal(t, "mlx5_1", ca.CAName)
	assert.Equal(t, 1, ca.Port)
	assert.Equal(t, filepath.Join(devRoot, "infiniband", "umad1"), ca.UMADPath)
}

func TestFindManagementCA_SkipsWhenNoVPDMatch(t *testing.T) {
	sysRoot, devRoot := setupFakeIBSysfs(t, []fakeCAConfig{
		{name: "mlx5_0", port: "1", state: "4: ACTIVE", linkLayer: "InfiniBand", vpd: []byte("ConnectX-7 FC PF"), umadName: "umad0"},
	})

	lib := &testutil.MockLib{}
	_, err := nvsdm.Discover(lib, nvsdm.PreFlightConfig{SysRoot: sysRoot, DevRoot: devRoot})
	require.ErrorIs(t, err, nvsdm.ErrNoManagementCA)
	assert.Empty(t, lib.DiscoverCalls, "DiscoverTopology must never be called when no Limited PF exists")
}

func TestFindManagementCA_FailsWhenUMADCannotOpen(t *testing.T) {
	sysRoot, devRoot := setupFakeIBSysfs(t, []fakeCAConfig{
		{name: "mlx5_0", port: "1", state: "4: ACTIVE", linkLayer: "InfiniBand", vpd: []byte("SMDL\x06SW_MNG"), umadName: "umad0"},
	})

	lib := &testutil.MockLib{}
	_, err := nvsdm.Discover(lib, nvsdm.PreFlightConfig{
		SysRoot: sysRoot,
		DevRoot: devRoot,
		OpenUMAD: func(string) error {
			return os.ErrPermission
		},
	})
	require.ErrorIs(t, err, os.ErrPermission)
	assert.Empty(t, lib.DiscoverCalls)
}

func TestDiscover_SwitchAndGPUAndSwitchLinksAndGUIDNormalization(t *testing.T) {
	swA := &testutil.MockDevice{
		Type:            safenvsdm.DevTypeSwitch,
		GUID:            0x006d6603002f6800, // leading zeros must be preserved
		FirmwareVersion: safenvsdm.VersionInfo{Major: 1, Minor: 2, Patch: 3},
	}
	swB := &testutil.MockDevice{
		Type:     safenvsdm.DevTypeSwitch,
		GUID:     0x3c6d6603002f6801,
		PortsErr: errors.New("partial port read error"),
	}
	gpu0 := &testutil.MockDevice{
		Type: safenvsdm.DevTypeGPU,
		GUID: 0x0000123456789abc,
	}

	swMgmtPort := &testutil.MockPort{Num: safenvsdm.ManagementPortNumber}
	swPort12 := &testutil.MockPort{Num: 12}
	gpuPort0 := &testutil.MockPort{Num: 0}
	testutil.ConnectPorts(swPort12, gpuPort0)

	swPort73 := &testutil.MockPort{Num: 73}
	swBPort73 := &testutil.MockPort{Num: 73}
	testutil.ConnectPorts(swPort73, swBPort73)

	swA.Ports = []*testutil.MockPort{swMgmtPort, swPort73, swPort12}
	gpu0.Ports = []*testutil.MockPort{gpuPort0}
	swB.Ports = []*testutil.MockPort{swBPort73}

	lib := &testutil.MockLib{
		Devices: []*testutil.MockDevice{swB, gpu0, swA},
	}

	topo, err := nvsdm.DiscoverWithCA(lib, "mlx5_0", 1)
	require.NoError(t, err)
	require.Len(t, topo.Switches, 2)

	assert.Equal(t, "0x006d6603002f6800", topo.Switches[0].GUID)
	assert.Equal(t, "1.2.3", topo.Switches[0].FirmwareVersion)
	assert.Empty(t, topo.Switches[0].Error)
	require.Len(t, topo.Switches[0].Links, 2)
	assert.Equal(t, nvsdm.Link{
		LocalPort:        12,
		RemoteType:       "gpu",
		RemoteDeviceGUID: "0x0000123456789abc",
		RemotePort:       0,
	}, topo.Switches[0].Links[0])
	assert.Equal(t, nvsdm.Link{
		LocalPort:        73,
		RemoteType:       "switch",
		RemoteDeviceGUID: "0x3c6d6603002f6801",
		RemotePort:       73,
	}, topo.Switches[0].Links[1])

	assert.Equal(t, "0x3c6d6603002f6801", topo.Switches[1].GUID)
	assert.Contains(t, topo.Switches[1].Error, "partial port read error")
}

func TestDiscover_ObservedErrorCodes13And15(t *testing.T) {
	for _, tc := range []struct {
		name string
		code safenvsdm.Return
		msg  string
	}{
		{name: "umad init error 13", code: safenvsdm.ErrorUMADInit, msg: "UMAD Init Error"},
		{name: "mad library error 15", code: safenvsdm.ErrorMADLibCall, msg: "MAD Library Call Error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lib := &testutil.MockLib{
				DiscoverErr: &safenvsdm.NVSDMError{Op: "nvsdmDiscoverTopology", Code: tc.code, Msg: tc.msg},
			}
			_, err := nvsdm.DiscoverWithCA(lib, "mlx5_0", 1)
			require.Error(t, err)
			assert.True(t, errors.Is(err, &safenvsdm.NVSDMError{Code: tc.code}))
		})
	}
}

func TestNormalizeGUID(t *testing.T) {
	got, err := nvsdm.NormalizeGUID("3C6D6603002F6800")
	require.NoError(t, err)
	assert.Equal(t, "0x3c6d6603002f6800", got)

	got, err = nvsdm.NormalizeGUID("0x2f6800")
	require.NoError(t, err)
	assert.Equal(t, "0x00000000002f6800", got)
}
