// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package nvswitchproc

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/util/kernel"
)

func writeProcFile(t *testing.T, root, relPath, content string) {
	t.Helper()
	full := filepath.Join(root, relPath)
	require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
	require.NoError(t, os.WriteFile(full, []byte(content), 0o644))
}

func int32Ptr(v int32) *int32 { return &v }

func TestReadAtPlatforms(t *testing.T) {
	tests := []struct {
		name    string
		setup   func(t *testing.T, root string)
		want    []Switch
		wantErr string
	}{
		{
			name:  "absent nvidia-nvswitch directory (B200/NVL72/L4/vGPU)",
			setup: func(_ *testing.T, _ string) {},
			want:  nil,
		},
		{
			name: "empty devices directory",
			setup: func(t *testing.T, root string) {
				require.NoError(t, os.MkdirAll(filepath.Join(root, relativeDevicesDir), 0o755))
			},
			want: nil,
		},
		{
			name: "hgx h100 (p5)",
			setup: func(t *testing.T, root string) {
				// Write out of order to verify sorting by PCIBusID.
				writeProcFile(t, root, "driver/nvidia-nvswitch/devices/0000:D2:00.0/information",
					"BIOS Version: 96.10.6d.00.01\nUUID: SWX-30936E9C-B8CD-A986-AED2-6AAD9BE67715\nPhysical location ID: 0003\n")
				writeProcFile(t, root, "driver/nvidia-nvswitch/devices/0000:cf:00.0/information",
					"BIOS Version: 96.10.6d.00.01\nUUID: SWX-179F3529-BB47-9286-9084-5EFCD1CD5E00\nPhysical location ID: 0000\n")
				writeProcFile(t, root, "driver/nvidia-nvswitch/devices/0000:d0:00.0/information",
					"BIOS Version: 96.10.6d.00.01\nUUID: SWX-BB65237F-7D01-C545-06B8-C78A6C366DD2\nPhysical location ID: 0001\n")
				writeProcFile(t, root, "driver/nvidia-nvswitch/devices/0000:d1:00.0/information",
					"BIOS Version: 96.10.6d.00.01\nUUID: SWX-95693B77-8B75-774B-3BFF-4DE174A00EC5\nPhysical location ID: 0002\n")
				// Non-directory entry should be ignored.
				writeProcFile(t, root, "driver/nvidia-nvswitch/devices/README", "ignored\n")
			},
			want: []Switch{
				{PCIBusID: "0000:cf:00.0", UUID: "SWX-179F3529-BB47-9286-9084-5EFCD1CD5E00", BIOSVersion: "96.10.6d.00.01", PhysicalID: int32Ptr(0)},
				{PCIBusID: "0000:d0:00.0", UUID: "SWX-BB65237F-7D01-C545-06B8-C78A6C366DD2", BIOSVersion: "96.10.6d.00.01", PhysicalID: int32Ptr(1)},
				{PCIBusID: "0000:d1:00.0", UUID: "SWX-95693B77-8B75-774B-3BFF-4DE174A00EC5", BIOSVersion: "96.10.6d.00.01", PhysicalID: int32Ptr(2)},
				{PCIBusID: "0000:d2:00.0", UUID: "SWX-30936E9C-B8CD-A986-AED2-6AAD9BE67715", BIOSVersion: "96.10.6d.00.01", PhysicalID: int32Ptr(3)},
			},
		},
		{
			name: "hgx a100 (p4d)",
			setup: func(t *testing.T, root string) {
				writeProcFile(t, root, "driver/nvidia-nvswitch/devices/0000:80:1a.0/information",
					"BIOS Version: 92.10.18.00.01\nUUID: SWX-41E2FC1E-79BD-74C1-1ED6-F83D65460D2D\nPhysical location ID: 0008\n")
				writeProcFile(t, root, "driver/nvidia-nvswitch/devices/0000:80:1b.0/information",
					"BIOS Version: 92.10.18.00.01\nUUID: SWX-879E5B30-E0D8-3DF0-C1A8-23640572D501\nPhysical location ID: 0009\n")
				writeProcFile(t, root, "driver/nvidia-nvswitch/devices/0000:80:1c.0/information",
					"BIOS Version: 92.10.18.00.01\nUUID: SWX-50EC9B42-6D1C-D841-AADB-8CA620D36598\nPhysical location ID: 000a\n")
			},
			want: []Switch{
				{PCIBusID: "0000:80:1a.0", UUID: "SWX-41E2FC1E-79BD-74C1-1ED6-F83D65460D2D", BIOSVersion: "92.10.18.00.01", PhysicalID: int32Ptr(8)},
				{PCIBusID: "0000:80:1b.0", UUID: "SWX-879E5B30-E0D8-3DF0-C1A8-23640572D501", BIOSVersion: "92.10.18.00.01", PhysicalID: int32Ptr(9)},
				{PCIBusID: "0000:80:1c.0", UUID: "SWX-50EC9B42-6D1C-D841-AADB-8CA620D36598", BIOSVersion: "92.10.18.00.01", PhysicalID: int32Ptr(10)},
			},
		},
		{
			name: "invalid physical location ID ffffffff omitted",
			setup: func(t *testing.T, root string) {
				writeProcFile(t, root, "driver/nvidia-nvswitch/devices/0000:cf:00.0/information",
					"BIOS Version: 96.10.6d.00.01\nUUID: SWX-179F3529-BB47-9286-9084-5EFCD1CD5E00\nPhysical location ID: ffffffff\n")
			},
			want: []Switch{
				{PCIBusID: "0000:cf:00.0", UUID: "SWX-179F3529-BB47-9286-9084-5EFCD1CD5E00", BIOSVersion: "96.10.6d.00.01", PhysicalID: nil},
			},
		},
		{
			name: "missing information file",
			setup: func(t *testing.T, root string) {
				require.NoError(t, os.MkdirAll(filepath.Join(root, "driver/nvidia-nvswitch/devices/0000:cf:00.0"), 0o755))
			},
			wantErr: "information",
		},
		{
			name: "malformed information missing UUID",
			setup: func(t *testing.T, root string) {
				writeProcFile(t, root, "driver/nvidia-nvswitch/devices/0000:cf:00.0/information",
					"BIOS Version: 96.10.6d.00.01\nPhysical location ID: 0000\n")
			},
			wantErr: "missing UUID",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			tc.setup(t, root)
			got, err := ReadAt(root)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestReadAtUnreadableInformation(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses file mode 0000")
	}
	root := t.TempDir()
	infoPath := filepath.Join(root, "driver/nvidia-nvswitch/devices/0000:cf:00.0/information")
	writeProcFile(t, root, "driver/nvidia-nvswitch/devices/0000:cf:00.0/information",
		"BIOS Version: 96.10.6d.00.01\nUUID: SWX-179F3529-BB47-9286-9084-5EFCD1CD5E00\nPhysical location ID: 0000\n")
	require.NoError(t, os.Chmod(infoPath, 0o000))
	t.Cleanup(func() { _ = os.Chmod(infoPath, 0o644) })

	_, err := ReadAt(root)
	require.Error(t, err)
}

func TestReadUsesFakeProcFS(t *testing.T) {
	root := t.TempDir()
	writeProcFile(t, root, "driver/nvidia-nvswitch/devices/0000:cf:00.0/information",
		"BIOS Version: 96.10.6d.00.01\nUUID: SWX-179F3529-BB47-9286-9084-5EFCD1CD5E00\nPhysical location ID: 0000\n")
	t.Cleanup(kernel.ResetProcSysRootCachesForTest)
	kernel.WithFakeProcFS(t, root)
	kernel.ResetProcSysRootCachesForTest()

	got, err := Read()
	require.NoError(t, err)
	require.Equal(t, []Switch{{
		PCIBusID:    "0000:cf:00.0",
		UUID:        "SWX-179F3529-BB47-9286-9084-5EFCD1CD5E00",
		BIOSVersion: "96.10.6d.00.01",
		PhysicalID:  int32Ptr(0),
	}}, got)
}
