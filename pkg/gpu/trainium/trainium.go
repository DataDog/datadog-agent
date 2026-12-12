// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux

// Package trainium detects AWS Neuron devices (Trainium and Inferentia2), and holds the
// sysfs helpers that the trainium check and the system-probe datastore reader share. It
// only reads sysfs, so that host tags can use it without linking NVML or device access
// into every binary.
package trainium

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// pciVendorAmazon is the PCI vendor ID of Amazon. It also covers ENA, EBS and NVMe
// controllers and PCI bridges, so Neuron devices are matched by device ID too.
const pciVendorAmazon = "0x1d0f"

// neuronDevices maps the PCI device IDs of Neuron devices, from the aws-neuron-driver
// sources (neuron_device.h), to their chip. Inferentia (inf1, 0x7064-0x7067) is not
// listed: current drivers do not support it.
var neuronDevices = map[string]string{
	"0x7164": "trainium",    // trn1, trn1n
	"0x7264": "inferentia2", // inf2
	"0x7364": "trainium2",   // trn2, trn2u
	"0x7564": "trainium3",   // trn3
	"0x7565": "trainium3",   // trn3
}

// HasDevices reports whether the PCI devices under sysRoot include a Neuron device.
// sysfs that cannot be read counts as no device.
func HasDevices(sysRoot string) bool {
	return Chip(sysRoot) != ""
}

// Chip returns the chip of the first Neuron device under sysRoot ("trainium",
// "inferentia2", "trainium2" or "trainium3"), or "" when there is none. All the
// Neuron devices of an EC2 instance are the same chip.
func Chip(sysRoot string) string {
	pciDir := filepath.Join(sysRoot, "bus", "pci", "devices")
	entries, err := os.ReadDir(pciDir)
	if err != nil {
		return ""
	}
	for _, entry := range entries {
		dir := filepath.Join(pciDir, entry.Name())
		if readPCIID(filepath.Join(dir, "vendor")) != pciVendorAmazon {
			continue
		}
		if chip, ok := neuronDevices[readPCIID(filepath.Join(dir, "device"))]; ok {
			return chip
		}
	}
	return ""
}

// readPCIID returns a PCI ID file such as "0x1d0f\n" as "0x1d0f", or "" on error.
func readPCIID(path string) string {
	id, err := ReadString(path)
	if err != nil {
		return ""
	}
	return strings.ToLower(id)
}

// deviceDirRegex matches the device directories of /sys/class/neuron_device.
var deviceDirRegex = regexp.MustCompile(`^neuron[0-9]+$`)

// DeviceIndex returns the host device index of an entry of /sys/class/neuron_device,
// N of neuronN, and false for the entries that are not devices (neuron_soc, platform,
// efa and plain files).
func DeviceIndex(name string) (int, bool) {
	if !deviceDirRegex.MatchString(name) {
		return 0, false
	}
	index, err := strconv.Atoi(strings.TrimPrefix(name, "neuron"))
	return index, err == nil
}

// ReadString returns the content of a sysfs or procfs file, without the surrounding
// whitespace.
func ReadString(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(data)), nil
}

// ProcID identifies a process across reads: a pid, and the start time of the process
// so that a reused pid is a different process.
type ProcID struct {
	PID   int
	Start uint64 // Start is the start time of the process, in clock ticks after boot
}
