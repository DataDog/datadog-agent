// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && test

package nvswitchproc

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/util/kernel"
)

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
		PhysicalID:  new(int32(0)),
	}}, got)
}
