// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package main

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// RawSysfsCapture records sysfs symlink targets and file contents.
type RawSysfsCapture struct {
	PCISymlinks map[string]string            `json:"pci_symlinks,omitempty"` // BDF -> os.Readlink target
	PCIFiles    map[string]map[string]string `json:"pci_files,omitempty"`    // BDF -> attr -> content
	NodeOnline  string                       `json:"node_online,omitempty"`
	IBSymlinks  map[string]string            `json:"ib_symlinks,omitempty"` // rel path under /sys/class/infiniband -> os.Readlink target
	IBFiles     map[string]string            `json:"ib_files,omitempty"`    // rel path under /sys/class/infiniband -> content
}

var pciDeviceAttrs = []string{
	"numa_node",
	"vendor",
	"device",
	"class",
	"subsystem_vendor",
	"subsystem_device",
	"sriov_numvfs",
	"sriov_totalvfs",
	"local_cpulist",
}

var sysfsPathsList = []string{
	"/sys/bus/pci/devices/* (os.Readlink + numa_node, vendor, device, class, subsystem_vendor, subsystem_device, sriov_numvfs, sriov_totalvfs, local_cpulist)",
	"/sys/devices/system/node/online",
	"/sys/class/infiniband/** (device symlink + readable attributes, skipping root-only/secret files)",
}

func captureSysfs(sysRoot string) (RawSysfsCapture, []SkippedPath) {
	out := RawSysfsCapture{
		PCISymlinks: make(map[string]string),
		PCIFiles:    make(map[string]map[string]string),
		IBSymlinks:  make(map[string]string),
		IBFiles:     make(map[string]string),
	}
	var skipped []SkippedPath

	nodeOnlinePath := filepath.Join(sysRoot, "devices", "system", "node", "online")
	if data, err := os.ReadFile(nodeOnlinePath); err == nil {
		out.NodeOnline = string(data)
	} else {
		skipped = append(skipped, SkippedPath{Path: nodeOnlinePath, Reason: err.Error()})
	}

	pciBusDir := filepath.Join(sysRoot, "bus", "pci", "devices")
	entries, err := os.ReadDir(pciBusDir)
	if err != nil {
		skipped = append(skipped, SkippedPath{Path: pciBusDir, Reason: err.Error()})
	} else {
		sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
		for _, entry := range entries {
			bdf := entry.Name()
			linkPath := filepath.Join(pciBusDir, bdf)
			target, err := os.Readlink(linkPath)
			if err != nil {
				skipped = append(skipped, SkippedPath{Path: linkPath, Reason: err.Error()})
				continue
			}
			out.PCISymlinks[bdf] = target

			attrs := make(map[string]string)
			for _, attr := range pciDeviceAttrs {
				attrPath := filepath.Join(linkPath, attr)
				data, err := os.ReadFile(attrPath)
				if err != nil {
					if !errors.Is(err, os.ErrNotExist) {
						skipped = append(skipped, SkippedPath{Path: attrPath, Reason: err.Error()})
					}
					continue
				}
				attrs[attr] = string(data)
			}
			if len(attrs) > 0 {
				out.PCIFiles[bdf] = attrs
			}
		}
	}

	ibClassDir := filepath.Join(sysRoot, "class", "infiniband")
	ibEntries, err := os.ReadDir(ibClassDir)
	if err != nil {
		skipped = append(skipped, SkippedPath{Path: ibClassDir, Reason: err.Error()})
	} else {
		sort.Slice(ibEntries, func(i, j int) bool { return ibEntries[i].Name() < ibEntries[j].Name() })
		for _, devEntry := range ibEntries {
			devName := devEntry.Name()
			devRoot := filepath.Join(ibClassDir, devName)

			// Capture the device symlink (e.g. ../../../0000:1a:00.0)
			devLink := filepath.Join(devRoot, "device")
			if target, err := os.Readlink(devLink); err == nil {
				out.IBSymlinks[filepath.ToSlash(filepath.Join(devName, "device"))] = target
			} else if !errors.Is(err, os.ErrNotExist) {
				skipped = append(skipped, SkippedPath{Path: devLink, Reason: err.Error()})
			}

			// Walk the IB device directory (resolving the top-level symlink into /sys/devices/...).
			resolvedDev, err := filepath.EvalSymlinks(devRoot)
			if err != nil {
				skipped = append(skipped, SkippedPath{Path: devRoot, Reason: err.Error()})
				continue
			}
			_ = filepath.WalkDir(resolvedDev, func(path string, d fs.DirEntry, walkErr error) error {
				if walkErr != nil {
					skipped = append(skipped, SkippedPath{Path: path, Reason: walkErr.Error()})
					return nil
				}
				rel, err := filepath.Rel(resolvedDev, path)
				if err != nil || rel == "." {
					return nil
				}
				slashRel := filepath.ToSlash(filepath.Join(devName, rel))
				if d.IsDir() {
					// Avoid recursing into huge kernel subsystems like power/, subsystem/, device/.
					base := d.Name()
					if base == "device" || base == "subsystem" || base == "power" || base == "statistics" || base == "hw_counters" {
						return filepath.SkipDir
					}
					return nil
				}
				if d.Type()&os.ModeSymlink != 0 {
					if target, err := os.Readlink(path); err == nil {
						out.IBSymlinks[slashRel] = target
					} else {
						skipped = append(skipped, SkippedPath{Path: path, Reason: err.Error()})
					}
					return nil
				}
				// Skip known huge or binary/credential sysfs entries if any.
				if strings.HasPrefix(d.Name(), "uevent") {
					return nil
				}
				data, err := os.ReadFile(path)
				if err != nil {
					skipped = append(skipped, SkippedPath{Path: path, Reason: err.Error()})
					return nil
				}
				out.IBFiles[slashRel] = string(data)
				return nil
			})
		}
	}

	return out, skipped
}
