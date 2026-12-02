// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && bpf

package config

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/util/kernel"
)

func TestAutomaticDISupportedKernel(t *testing.T) {
	for _, arch := range []string{"amd64", "arm64", "386", "ppc64le"} {
		for _, version := range []kernel.Version{kernel.VersionCode(5, 17, 0), kernel.VersionCode(5, 18, 0), kernel.VersionCode(6, 10, 0)} {
			require.Equal(t, (arch == "amd64" || arch == "arm64") && version >= kernel.VersionCode(5, 18, 0), automaticDISupportedKernel(arch, version), "%s %s", arch, version)
		}
	}
}
