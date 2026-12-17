// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && nvml

// Package nvsdm discovers NVSwitch topology through NVSDM and maps it into
// plain structs independent of the generic-resource publication layer.
package nvsdm

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// Topology is the result of a single NVSDM discovery pass.
type Topology struct {
	CAName   string
	CAPort   int
	Switches []Switch
}

// Switch describes one NVSwitch ASIC discovered via NVSDM.
type Switch struct {
	GUID            string
	FirmwareVersion string
	PCIBusID        string
	Links           []Link
	Error           string
}

// Link describes one active NVLink port on an NVSwitch.
type Link struct {
	LocalPort        uint32
	RemoteType       string
	RemoteDeviceGUID string
	RemotePort       uint32
}

// FormatGUID formats a 64-bit NVSDM GUID as a lowercase 0x-prefixed 16-hex-digit
// string, preserving leading zeros to match the canonical nvidia-smi form.
func FormatGUID(guid uint64) string {
	return fmt.Sprintf("0x%016x", guid)
}

// NormalizeGUID parses a hex GUID string (with or without 0x prefix, and with
// or without stripped leading zeros) and returns the canonical 0x<16 hex> form.
func NormalizeGUID(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(strings.TrimPrefix(s, "0x"), "0X")
	if s == "" {
		return "", errors.New("empty GUID")
	}
	v, err := strconv.ParseUint(s, 16, 64)
	if err != nil {
		return "", fmt.Errorf("invalid GUID %q: %w", raw, err)
	}
	return FormatGUID(v), nil
}
