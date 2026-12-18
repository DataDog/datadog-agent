// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && nvml

package nvsdm

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// ErrNoManagementCA is returned when no active InfiniBand Limited PF port
// (VPD containing "SW_MNG") is found.
var ErrNoManagementCA = errors.New("no Limited PF InfiniBand port (VPD SW_MNG) found")

// ManagementCA identifies the InfiniBand CA and port selected for NVSDM.
type ManagementCA struct {
	CAName   string
	Port     int
	UMADPath string
}

// PreFlightConfig configures passive management CA discovery and umad pre-check.
type PreFlightConfig struct {
	SysRoot  string
	DevRoot  string
	OpenUMAD func(path string) error
}

func defaultOpenUMAD(path string) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	return f.Close()
}

// FindManagementCA passively selects the NVLink management CA from sysfs and
// verifies that its umad device can be opened.
//
// Selection rules (per NVIDIA Fabric Manager User Guide §1.6.4, §2.9):
//   - Only consider CAs whose PCI VPD (/sys/class/infiniband/<ca>/device/vpd)
//     contains "SW_MNG" (Limited PF). Full-Capabilities PFs must never be opened.
//   - Consider only Active InfiniBand ports (state starts with "4:" or equals "ACTIVE").
//   - Deterministic lexicographical order by (caName, port).
//   - Pre-check that the matching /dev/infiniband/umadN device opens O_RDWR.
func FindManagementCA(cfg PreFlightConfig) (ManagementCA, error) {
	sysRoot := cfg.SysRoot
	if sysRoot == "" {
		sysRoot = "/sys"
	}
	devRoot := cfg.DevRoot
	if devRoot == "" {
		devRoot = "/dev"
	}
	openUMAD := cfg.OpenUMAD
	if openUMAD == nil {
		openUMAD = defaultOpenUMAD
	}

	ibDir := filepath.Join(sysRoot, "class", "infiniband")
	caEntries, err := os.ReadDir(ibDir)
	if err != nil {
		return ManagementCA{}, fmt.Errorf("read %s: %w", ibDir, err)
	}

	type candidate struct {
		caName string
		port   int
	}

	var matched []candidate

	for _, caEntry := range caEntries {
		caName := caEntry.Name()
		if !isLimitedPF(filepath.Join(ibDir, caName, "device", "vpd")) {
			continue
		}
		portsDir := filepath.Join(ibDir, caName, "ports")
		portEntries, err := os.ReadDir(portsDir)
		if err != nil {
			continue
		}
		for _, portEntry := range portEntries {
			portNum, err := strconv.Atoi(portEntry.Name())
			if err != nil || portNum <= 0 {
				continue
			}
			portPath := filepath.Join(portsDir, portEntry.Name())
			if !isPortActive(portPath) {
				continue
			}
			if ll, ok := readTrimmed(filepath.Join(portPath, "link_layer")); ok && ll != "" && !strings.EqualFold(ll, "InfiniBand") {
				continue
			}
			matched = append(matched, candidate{
				caName: caName,
				port:   portNum,
			})
		}
	}

	if len(matched) == 0 {
		return ManagementCA{}, ErrNoManagementCA
	}

	sort.Slice(matched, func(i, j int) bool {
		if matched[i].caName != matched[j].caName {
			return matched[i].caName < matched[j].caName
		}
		return matched[i].port < matched[j].port
	})

	chosen := matched[0]
	umadPath, err := findUMADDevice(sysRoot, devRoot, chosen.caName, chosen.port)
	if err != nil {
		return ManagementCA{}, err
	}
	if err := openUMAD(umadPath); err != nil {
		return ManagementCA{}, fmt.Errorf("open umad device %s for %s:%d: %w", umadPath, chosen.caName, chosen.port, err)
	}

	return ManagementCA{
		CAName:   chosen.caName,
		Port:     chosen.port,
		UMADPath: umadPath,
	}, nil
}

func isLimitedPF(vpdPath string) bool {
	b, err := os.ReadFile(vpdPath)
	if err != nil {
		return false
	}
	return bytes.Contains(b, []byte("SW_MNG"))
}

func findUMADDevice(sysRoot, devRoot, caName string, portNum int) (string, error) {
	madDir := filepath.Join(sysRoot, "class", "infiniband_mad")
	entries, err := os.ReadDir(madDir)
	if err != nil {
		return "", fmt.Errorf("read %s: %w", madDir, err)
	}
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, "umad") {
			continue
		}
		devPath := filepath.Join(madDir, name)
		ibdev, ok := readTrimmed(filepath.Join(devPath, "ibdev"))
		if !ok || ibdev != caName {
			continue
		}
		p, err := readUint(filepath.Join(devPath, "port"))
		if err != nil || int(p) != portNum {
			continue
		}
		return filepath.Join(devRoot, "infiniband", name), nil
	}
	return "", fmt.Errorf("no umad device found in %s for %s:%d", madDir, caName, portNum)
}

func isPortActive(portPath string) bool {
	state, ok := readTrimmed(filepath.Join(portPath, "state"))
	if !ok {
		return false
	}
	return strings.HasPrefix(state, "4:") || strings.EqualFold(state, "ACTIVE")
}

func readTrimmed(path string) (string, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", false
	}
	return strings.TrimSpace(string(b)), true
}

func readUint(path string) (uint64, error) {
	s, ok := readTrimmed(path)
	if !ok {
		return 0, fmt.Errorf("cannot read %s", path)
	}
	return strconv.ParseUint(s, 0, 64)
}
