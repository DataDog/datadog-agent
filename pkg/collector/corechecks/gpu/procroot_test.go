// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && nvml

package gpu

// The constraint matches gpu_test.go, so the guard applies to every test of
// the package, with or without the "test" build tag.
func init() {
	// Never read the real host's GPUDirect Storage driver stats in tests: checks
	// configured without an explicit procRoot see no nvidia-fs driver.
	defaultProcRoot = func() string { return "/nonexistent-procfs-for-gpu-tests" }
}
