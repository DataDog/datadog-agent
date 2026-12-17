// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build !linux || !nvml

// Package safenvsdm provides a safe wrapper around NVIDIA's NVSDM library.
// On non-Linux or non-NVML builds it is an empty stub so that core-agent
// packages remain free of NVSDM dependencies.
package safenvsdm
