// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && bpf

package config

import (
	"runtime"

	"github.com/DataDog/datadog-agent/pkg/util/kernel"
)

func automaticDynamicInstrumentationSupported() bool {
	version, err := kernel.HostVersion()
	// Use the same conservative floor as the dyninst kernel test suite.
	// Actual BPF feature and permission checks still happen during construction.
	return err == nil && automaticDISupportedKernel(runtime.GOARCH, version)
}

func automaticDISupportedKernel(arch string, version kernel.Version) bool {
	return (arch == "amd64" || arch == "arm64") && version >= kernel.VersionCode(5, 18, 0)
}
