// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package main

import (
	"io/fs"
	"os"
	"path/filepath"
)

// RawProcCapture records /proc trees relevant to GPU/NVSwitch topology.
type RawProcCapture struct {
	Files map[string]string `json:"files,omitempty"` // path relative to procRoot (e.g. "driver/nvidia-nvswitch/devices/0000:05:00.0") -> content
}

var procPathsList = []string{
	"/proc/driver/nvidia-nvswitch/**",
	"/proc/driver/nvidia/gpus/**/information",
}

func captureProc(procRoot string) (RawProcCapture, []SkippedPath) {
	out := RawProcCapture{
		Files: make(map[string]string),
	}
	var skipped []SkippedPath

	targets := []string{
		filepath.Join(procRoot, "driver", "nvidia-nvswitch"),
		filepath.Join(procRoot, "driver", "nvidia", "gpus"),
	}

	for _, root := range targets {
		if _, err := os.Stat(root); err != nil {
			skipped = append(skipped, SkippedPath{Path: root, Reason: err.Error()})
			continue
		}
		_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				skipped = append(skipped, SkippedPath{Path: path, Reason: walkErr.Error()})
				return nil
			}
			if d.IsDir() {
				return nil
			}
			data, err := os.ReadFile(path)
			if err != nil {
				skipped = append(skipped, SkippedPath{Path: path, Reason: err.Error()})
				return nil
			}
			rel, err := filepath.Rel(procRoot, path)
			if err != nil {
				return nil
			}
			out.Files[filepath.ToSlash(rel)] = string(data)
			return nil
		})
	}

	return out, skipped
}
