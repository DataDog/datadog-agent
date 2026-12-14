// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build !linux && !darwin && !windows

package config

import (
	"errors"

	"github.com/DataDog/datadog-agent/pkg/config/model"
)

func getDefaultConfigDir() string {
	return ""
}

// ValidateSocketAddress is not supported on this platform
func ValidateSocketAddress(_ string) error {
	return errors.New("system-probe unsupported")
}

// eBPFMapPreallocationSupported returns false on non bpf systems.
func eBPFMapPreallocationSupported() bool {
	return false
}

// ProcessEventDataStreamSupported returns true if process event data stream is supported
func ProcessEventDataStreamSupported() bool {
	return false
}

// DirectSendSupported returns true if sending data CNM/USM directly from system-probe is supported
func DirectSendSupported() bool {
	return false
}

// RedisMonitoringSupported returns false on unsupported platforms
func RedisMonitoringSupported() bool {
	return false
}

// HTTP2MonitoringSupported returns false on unsupported platforms
func HTTP2MonitoringSupported() bool {
	return false
}

func allowPrebuiltEbpfFallback(_ model.Config) {
}
