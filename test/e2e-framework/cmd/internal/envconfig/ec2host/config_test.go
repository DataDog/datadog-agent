// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package ec2host

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDecodeDefaults(t *testing.T) {
	cfg, err := Decode([]byte("os: ubuntu-22.04\n"), "environment.ec2-host")
	require.NoError(t, err)
	assert.Equal(t, "amd64", cfg.Arch, "arch defaults to amd64")
	assert.Empty(t, cfg.InstanceType)
}

func TestDecodeValid(t *testing.T) {
	for _, tc := range []struct {
		section string
		want    Config
	}{
		{"os: ubuntu-24.04\narch: arm64\n", Config{OS: "ubuntu-24.04", Arch: "arm64"}},
		{"os: ubuntu-24.04\narch: arm64\ninstance-type: t4g.large\n", Config{OS: "ubuntu-24.04", Arch: "arm64", InstanceType: "t4g.large"}},
	} {
		cfg, err := Decode([]byte(tc.section), "environment.ec2-host")
		require.NoError(t, err, tc.section)
		assert.Equal(t, tc.want, cfg, tc.section)
	}
}

func TestDecodeRejects(t *testing.T) {
	for _, tc := range []struct {
		section string
		wantErr string
	}{
		{"", "environment.ec2-host.os"},                                // os is required
		{"os: unknown\n", "environment.ec2-host.os"},                    // unknown OS
		{"os: ubuntu-22.04\narch: riscv\n", "environment.ec2-host.arch"}, // unknown arch
		{"os: ubuntu-22.04\narch: arm64\n", "arm64 AMI"},                // 22.04 has no arm64 AMI
		{"os: ubuntu-22.04\nflavor: x\n", "environment.ec2-host"},       // unknown field
	} {
		_, err := Decode([]byte(tc.section), "environment.ec2-host")
		require.Error(t, err, tc.section)
		assert.Contains(t, err.Error(), tc.wantErr, tc.section)
	}
}
