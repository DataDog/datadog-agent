// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package main

import (
	"os/exec"
	"runtime"
	"runtime/debug"
	"strings"
	"time"
)

// gitSHA can be overridden at build time via -ldflags "-X main.gitSHA=...".
var gitSHA string

// SkippedPath records a path or command that was skipped during capture and why.
type SkippedPath struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

// Manifest describes the captured host environment and tool provenance.
type Manifest struct {
	SchemaVersion        int           `json:"schema_version"`
	Platform             string        `json:"platform,omitempty"`
	GitSHA               string        `json:"git_sha,omitempty"`
	CapturedAt           string        `json:"captured_at"`
	Arch                 string        `json:"arch"`
	OS                   string        `json:"os"`
	DriverVersion        string        `json:"driver_version,omitempty"`
	NVMLVersion          string        `json:"nvml_version,omitempty"`
	FabricManagerVersion string        `json:"fabric_manager_version,omitempty"`
	OFEDVersion          string        `json:"ofed_version,omitempty"`
	SkippedPaths         []SkippedPath `json:"skipped_paths,omitempty"`
}

func newManifest() Manifest {
	return Manifest{
		SchemaVersion: 1,
		GitSHA:        resolveGitSHA(),
		CapturedAt:    time.Now().UTC().Format(time.RFC3339),
		Arch:          runtime.GOARCH,
		OS:            runtime.GOOS,
	}
}

func resolveGitSHA() string {
	if gitSHA != "" {
		return gitSHA
	}
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, s := range info.Settings {
			if s.Key == "vcs.revision" && s.Value != "" {
				return s.Value
			}
		}
	}
	return "unknown"
}

func detectPackageVersion(cmds [][]string) string {
	for _, args := range cmds {
		bin, err := exec.LookPath(args[0])
		if err != nil {
			continue
		}
		out, err := exec.Command(bin, args[1:]...).Output()
		if err == nil {
			if v := strings.TrimSpace(string(out)); v != "" {
				return v
			}
		}
	}
	return ""
}
