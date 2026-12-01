// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestWritePathsReport(t *testing.T) {
	var buf bytes.Buffer
	writePathsReport(&buf)
	out := buf.String()
	for _, want := range []string{
		"nvml.Init()",
		"/sys/bus/pci/devices",
		"/sys/class/infiniband",
		"/proc/driver/nvidia-nvswitch",
		"nvidia-smi nvlink -R",
		"nvidia-smi topo -m",
		"ibv_devinfo -v",
	} {
		if !bytes.Contains([]byte(out), []byte(want)) {
			t.Fatalf("expected paths report to contain %q, got:\n%s", want, out)
		}
	}
}

func TestCaptureSysfsAndProc(t *testing.T) {
	sysRoot := t.TempDir()
	pciDev := filepath.Join(sysRoot, "devices", "pci0000:00", "0000:00:01.0", "0000:01:00.0")
	if err := os.MkdirAll(pciDev, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pciDev, "numa_node"), []byte("0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(sysRoot, "bus", "pci", "devices"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../../../devices/pci0000:00/0000:00:01.0/0000:01:00.0", filepath.Join(sysRoot, "bus", "pci", "devices", "0000:01:00.0")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(sysRoot, "devices", "system", "node"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sysRoot, "devices", "system", "node", "online"), []byte("0-1\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	sysCap, _ := captureSysfs(sysRoot)
	if got := sysCap.PCISymlinks["0000:01:00.0"]; got != "../../../devices/pci0000:00/0000:00:01.0/0000:01:00.0" {
		t.Fatalf("unexpected PCI symlink: %q", got)
	}
	if got := sysCap.PCIFiles["0000:01:00.0"]["numa_node"]; got != "0\n" {
		t.Fatalf("unexpected numa_node: %q", got)
	}
	if sysCap.NodeOnline != "0-1\n" {
		t.Fatalf("unexpected node online: %q", sysCap.NodeOnline)
	}

	procRoot := t.TempDir()
	swDir := filepath.Join(procRoot, "driver", "nvidia-nvswitch", "devices")
	if err := os.MkdirAll(swDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(swDir, "0000:05:00.0"), []byte("UUID: SWX-1234\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	procCap, _ := captureProc(procRoot)
	if got := procCap.Files["driver/nvidia-nvswitch/devices/0000:05:00.0"]; got != "UUID: SWX-1234\n" {
		t.Fatalf("unexpected proc file: %q", got)
	}
}
