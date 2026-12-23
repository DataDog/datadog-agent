// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build !linux

// Package nvswitchproc reads NVSwitch device identity and location files from
// /proc/driver/nvidia-nvswitch without requiring NVML.
package nvswitchproc

// Switch holds the static identity and location of one NVSwitch exposed under
// /proc/driver/nvidia-nvswitch/devices/<bdf>/information.
type Switch struct {
	PCIBusID    string
	UUID        string
	BIOSVersion string
	PhysicalID  *int32
}

// Read returns nil, nil on non-Linux platforms where /proc/driver/nvidia-nvswitch does not exist.
func Read() ([]Switch, error) {
	return nil, nil
}

// ReadAt returns nil, nil on non-Linux platforms where /proc/driver/nvidia-nvswitch does not exist.
func ReadAt(string) ([]Switch, error) {
	return nil, nil
}
