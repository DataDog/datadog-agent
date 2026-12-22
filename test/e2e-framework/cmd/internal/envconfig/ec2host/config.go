// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package ec2host defines the EC2 input contract shared by the CLI and the
// Pulumi executor. Keep this package data-only: never import a Pulumi scenario
// here.
package ec2host

import (
	"fmt"
	"slices"

	"github.com/DataDog/datadog-agent/test/e2e-framework/cmd/internal/envconfig/internal/strict"
)

// Config describes the host, not the provisioned connection or the agent.
type Config struct {
	// OS is the operating system to provision.
	OS string `yaml:"os"`
	// Arch is the VM CPU architecture.
	Arch string `yaml:"arch"`
	// InstanceType overrides the framework's default EC2 instance type; it must
	// match the architecture.
	InstanceType string `yaml:"instance-type"`
}

// OSes lists the OS values the executor knows an AMI mapping for. The executor
// rejects any value outside this list (see its osDescriptor), so the CLI and
// the executor cannot drift apart silently.
var OSes = []string{"ubuntu-22.04", "ubuntu-24.04"}

// Archs lists the supported CPU architectures.
var Archs = []string{"amd64", "arm64"}

// Default returns the EC2 defaults applied when the section is silent.
func Default() Config { return Config{Arch: "amd64"} }

// Decode strict-decodes the ec2-host section over the defaults, anchored at
// path, and applies the semantic rules shared with the executor.
func Decode(section []byte, path string) (Config, error) {
	cfg := Default()
	if err := strict.Decode(section, path, &cfg); err != nil {
		return Config{}, err
	}
	if !slices.Contains(OSes, cfg.OS) {
		return Config{}, fmt.Errorf("%s.os: %q is not supported (supported: %s)", path, cfg.OS, joinQuoted(OSes))
	}
	if !slices.Contains(Archs, cfg.Arch) {
		return Config{}, fmt.Errorf("%s.arch: %q is not supported (supported: %s)", path, cfg.Arch, joinQuoted(Archs))
	}
	// ubuntu-22.04 has no arm64 AMI in the platform table (see
	// test/e2e-framework/AGENTS.md, "Choosing the host OS at run time").
	if cfg.OS == "ubuntu-22.04" && cfg.Arch == "arm64" {
		return Config{}, fmt.Errorf("%s: ubuntu-22.04 has no arm64 AMI (use ubuntu-24.04 for arm64)", path)
	}
	return cfg, nil
}

func joinQuoted(values []string) string {
	out := ""
	for i, v := range values {
		if i > 0 {
			out += ", "
		}
		out += fmt.Sprintf("%q", v)
	}
	return out
}
