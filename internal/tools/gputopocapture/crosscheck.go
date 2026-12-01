// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package main

import (
	"os"
	"os/exec"
	"path/filepath"
)

type crosscheckCmd struct {
	filename string
	bin      string
	args     []string
}

var crosscheckCommands = []crosscheckCmd{
	{filename: "nvidia-smi-nvlink-R.txt", bin: "nvidia-smi", args: []string{"nvlink", "-R"}},
	{filename: "nvidia-smi-topo-m.txt", bin: "nvidia-smi", args: []string{"topo", "-m"}},
	{filename: "ibv_devinfo-v.txt", bin: "ibv_devinfo", args: []string{"-v"}},
}

func captureCrosscheck(outDir string) []SkippedPath {
	var skipped []SkippedPath
	for _, cmd := range crosscheckCommands {
		bin, err := exec.LookPath(cmd.bin)
		if err != nil {
			skipped = append(skipped, SkippedPath{
				Path:   cmd.bin + " " + joinArgs(cmd.args),
				Reason: "not found in PATH: " + err.Error(),
			})
			continue
		}
		output, err := exec.Command(bin, cmd.args...).CombinedOutput()
		if err != nil {
			skipped = append(skipped, SkippedPath{
				Path:   cmd.bin + " " + joinArgs(cmd.args),
				Reason: "command failed: " + err.Error(),
			})
			// Still write partial output if any was produced.
			if len(output) == 0 {
				continue
			}
		}
		if err := os.WriteFile(filepath.Join(outDir, cmd.filename), output, 0o644); err != nil {
			skipped = append(skipped, SkippedPath{
				Path:   filepath.Join(outDir, cmd.filename),
				Reason: "write failed: " + err.Error(),
			})
		}
	}
	return skipped
}

func joinArgs(args []string) string {
	if len(args) == 0 {
		return ""
	}
	out := args[0]
	for _, a := range args[1:] {
		out += " " + a
	}
	return out
}
