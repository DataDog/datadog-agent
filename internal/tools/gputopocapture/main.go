// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
)

func main() {
	var (
		outDir     string
		platform   string
		printPaths bool
		maxLinks   int
		sysRoot    string
		procRoot   string
	)
	flag.StringVar(&outDir, "out", "", "output directory for the capture bundle (required unless --print-paths)")
	flag.StringVar(&platform, "platform", "", "optional platform name (e.g. hgx-b200, gb200-nvl72) recorded in manifest.json")
	flag.BoolVar(&printPaths, "print-paths", false, "list every path and NVML call that would be made, then exit")
	flag.IntVar(&maxLinks, "max-links", 64, "maximum NVLink index to probe per device")
	flag.StringVar(&sysRoot, "sys-root", "/sys", "sysfs root path")
	flag.StringVar(&procRoot, "proc-root", "/proc", "procfs root path")
	flag.Parse()

	if printPaths {
		writePathsReport(os.Stdout)
		return
	}

	if maxLinks < 0 {
		fmt.Fprintf(os.Stderr, "gputopocapture: --max-links must be non-negative (got %d)\n", maxLinks)
		os.Exit(2)
	}

	if maxLinks <= 0 {
		fmt.Fprintf(os.Stderr, "gputopocapture: --max-links must be >= 1, got %d\n", maxLinks)
		os.Exit(1)
	}
	if outDir == "" {
		outDir = "gputopocapture-" + time.Now().UTC().Format("20060102-150405")
	}

	if err := runCapture(outDir, platform, sysRoot, procRoot, maxLinks); err != nil {
		fmt.Fprintf(os.Stderr, "gputopocapture: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("Capture written to %s\n", outDir)
}

func writePathsReport(w io.Writer) {
	fmt.Fprintln(w, "NVML calls:")
	for _, c := range nvmlCallsList {
		fmt.Fprintf(w, "  - %s\n", c)
	}
	fmt.Fprintln(w, "\nSysfs paths:")
	for _, p := range sysfsPathsList {
		fmt.Fprintf(w, "  - %s\n", p)
	}
	fmt.Fprintln(w, "\nProcfs paths:")
	for _, p := range procPathsList {
		fmt.Fprintf(w, "  - %s\n", p)
	}
	fmt.Fprintln(w, "\nCross-check commands (human reference only):")
	for _, c := range crosscheckCommands {
		fmt.Fprintf(w, "  - %s %s\n", c.bin, joinArgs(c.args))
	}
}

func runCapture(outDir, platform, sysRoot, procRoot string, maxLinks int) error {
	rawDir := filepath.Join(outDir, "raw")
	crosscheckDir := filepath.Join(rawDir, "crosscheck")
	if err := os.MkdirAll(crosscheckDir, 0o755); err != nil {
		return fmt.Errorf("create output dirs: %w", err)
	}

	manifest := newManifest()
	manifest.Platform = platform

	nvmlCap, nvmlErr := captureNVML(maxLinks)
	if nvmlErr != nil {
		manifest.SkippedPaths = append(manifest.SkippedPaths, SkippedPath{
			Path:   "nvml",
			Reason: nvmlErr.Error(),
		})
	} else {
		manifest.DriverVersion = nvmlCap.DriverVersion.Value
		manifest.NVMLVersion = nvmlCap.NVMLVersion.Value
	}
	if err := writeJSON(filepath.Join(rawDir, "nvml.json"), nvmlCap); err != nil {
		return err
	}

	sysfsCap, sysSkipped := captureSysfs(sysRoot)
	manifest.SkippedPaths = append(manifest.SkippedPaths, sysSkipped...)
	if err := writeJSON(filepath.Join(rawDir, "sysfs.json"), sysfsCap); err != nil {
		return err
	}

	procCap, procSkipped := captureProc(procRoot)
	manifest.SkippedPaths = append(manifest.SkippedPaths, procSkipped...)
	if err := writeJSON(filepath.Join(rawDir, "proc.json"), procCap); err != nil {
		return err
	}

	manifest.FabricManagerVersion = detectPackageVersion([][]string{
		{"nv-fabricmanager", "--version"},
		{"dpkg-query", "-W", "-f=${Version}", "nvidia-fabricmanager"},
		{"rpm", "-q", "--qf", "%{VERSION}-%{RELEASE}", "nvidia-fabricmanager"},
	})
	manifest.OFEDVersion = detectPackageVersion([][]string{
		{"ofed_info", "-s"},
	})

	ccSkipped := captureCrosscheck(crosscheckDir)
	manifest.SkippedPaths = append(manifest.SkippedPaths, ccSkipped...)

	return writeJSON(filepath.Join(outDir, "manifest.json"), manifest)
}

func writeJSON(path string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal %s: %w", path, err)
	}
	if err := os.WriteFile(path, append(data, '\n'), 0o644); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	return nil
}
