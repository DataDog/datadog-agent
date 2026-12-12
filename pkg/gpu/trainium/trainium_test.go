// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux

package trainium

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func addPCIDevice(t *testing.T, root, address, vendor, device string) {
	t.Helper()
	dir := filepath.Join(root, "bus", "pci", "devices", address)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "vendor"), []byte(vendor+"\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "device"), []byte(device+"\n"), 0o644))
}

func TestHasDevices(t *testing.T) {
	// The PCI functions Amazon ships on every EC2 instance, as seen on a trn2.48xlarge:
	// bridges, ENA, NVMe and the VGA device all use the Amazon vendor ID.
	amazonNonNeuron := map[string]string{
		"0000:01:00.0": "0x0200", // PCI bridge
		"0000:47:00.0": "0xec20", // ENA
		"0000:9f:00.0": "0xcd01", // NVMe SSD
		"0000:00:04.0": "0x8061", // EBS NVMe
		"0000:00:03.0": "0x1111", // VGA
	}
	for name, tc := range map[string]struct {
		device   string
		expected bool
	}{
		"trn2":            {device: "0x7364", expected: true},
		"inf2":            {device: "0x7264", expected: true},
		"trn1":            {device: "0x7164", expected: true},
		"trn3":            {device: "0x7565", expected: true},
		"only non-Neuron": {},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			for address, device := range amazonNonNeuron {
				addPCIDevice(t, root, address, "0x1d0f", device)
			}
			if tc.device != "" {
				addPCIDevice(t, root, "0000:cc:00.0", "0x1d0f", tc.device)
			}
			assert.Equal(t, tc.expected, HasDevices(root))
			if tc.expected {
				assert.NotEmpty(t, Chip(root))
			}
		})
	}
}

func TestHasDevicesIgnoresOtherVendors(t *testing.T) {
	root := t.TempDir()
	// A device ID that matches a Neuron ID under another vendor is not a Neuron device.
	addPCIDevice(t, root, "0000:00:05.0", "0x1ae0", "0x7364")
	assert.False(t, HasDevices(root))
}

func TestHasDevicesUnreadableRoot(t *testing.T) {
	assert.False(t, HasDevices(filepath.Join(t.TempDir(), "missing")))
}

func TestChip(t *testing.T) {
	for device, chip := range map[string]string{"0x7164": "trainium", "0x7264": "inferentia2", "0x7364": "trainium2", "0x7564": "trainium3", "0x7565": "trainium3"} {
		root := t.TempDir()
		addPCIDevice(t, root, "0000:01:00.0", "0x1d0f", "0x0200")
		addPCIDevice(t, root, "0000:cc:00.0", "0x1d0f", device)
		assert.Equal(t, chip, Chip(root), device)
	}
}

func TestDeviceIndex(t *testing.T) {
	for name, expected := range map[string]int{"neuron0": 0, "neuron15": 15} {
		index, ok := DeviceIndex(name)
		assert.True(t, ok, name)
		assert.Equal(t, expected, index, name)
	}
	for _, name := range []string{"neuron_soc", "platform", "neuron", "neuron1a", "current_perf_profile", "efa0"} {
		_, ok := DeviceIndex(name)
		assert.False(t, ok, name)
	}
}

func TestReadString(t *testing.T) {
	path := filepath.Join(t.TempDir(), "serial_number")
	require.NoError(t, os.WriteFile(path, []byte(" a0f8efb5f2b98020\n"), 0o644))
	s, err := ReadString(path)
	require.NoError(t, err)
	assert.Equal(t, "a0f8efb5f2b98020", s)
	_, err = ReadString(filepath.Join(t.TempDir(), "missing"))
	assert.Error(t, err)
}
