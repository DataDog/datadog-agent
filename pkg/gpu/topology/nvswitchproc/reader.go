// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux

// Package nvswitchproc reads NVSwitch device identity and location files from
// /proc/driver/nvidia-nvswitch without requiring NVML.
package nvswitchproc

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/DataDog/datadog-agent/pkg/util/kernel"
)

const relativeDevicesDir = "driver/nvidia-nvswitch/devices"

// Switch holds the static identity and location of one NVSwitch exposed under
// /proc/driver/nvidia-nvswitch/devices/<bdf>/information.
type Switch struct {
	PCIBusID    string
	UUID        string
	BIOSVersion string
	PhysicalID  *int32
}

// Read reads all NVSwitches under kernel.ProcFSRoot().
func Read() ([]Switch, error) {
	return ReadAt(kernel.ProcFSRoot())
}

// ReadAt reads all NVSwitches under procRoot/driver/nvidia-nvswitch/devices.
// When that directory does not exist (for example on platforms without
// node-visible NVSwitches), it returns nil, nil. Entries whose information file
// has no UUID (for example R570 drivers before UUID was exposed) are skipped.
func ReadAt(procRoot string) ([]Switch, error) {
	devicesDir := filepath.Join(procRoot, relativeDevicesDir)
	entries, err := os.ReadDir(devicesDir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read %s: %w", devicesDir, err)
	}

	var switches []Switch
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		infoPath := filepath.Join(devicesDir, entry.Name(), "information")
		data, err := os.ReadFile(infoPath)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", infoPath, err)
		}
		sw, ok, err := parseInformation(strings.ToLower(entry.Name()), string(data))
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", infoPath, err)
		}
		if !ok {
			continue
		}
		switches = append(switches, sw)
	}

	slices.SortFunc(switches, func(a, b Switch) int {
		return cmp.Compare(a.PCIBusID, b.PCIBusID)
	})
	return switches, nil
}

func parseInformation(pciBusID, content string) (Switch, bool, error) {
	sw := Switch{PCIBusID: pciBusID}
	for line := range strings.SplitSeq(content, "\n") {
		key, val, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		val = strings.TrimSpace(val)
		switch key {
		case "BIOS Version":
			sw.BIOSVersion = val
		case "UUID":
			sw.UUID = val
		case "Physical location ID":
			if val != "" {
				parsed, err := strconv.ParseUint(val, 16, 32)
				if err != nil {
					return Switch{}, false, fmt.Errorf("invalid Physical location ID %q: %w", val, err)
				}
				// NVSWITCH_INVALID_PHYS_ID (0xffffffff) means location unknown; omit it.
				if parsed != 0xffffffff && parsed <= 0x7fffffff {
					id := int32(parsed)
					sw.PhysicalID = &id
				}
			}
		}
	}
	if sw.UUID == "" {
		return Switch{}, false, nil
	}
	return sw, true, nil
}
