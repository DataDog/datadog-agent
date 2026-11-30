// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package main embeds the runtime.mbuckets VMA into a non-ALLOC .dd_mbuckets
// ELF section so stripped Linux system-probe binaries retain the symbol address.
package main

import (
	"debug/elf" //nolint:depguard // pure stdlib build tool; operates on trusted linker output
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
)

const (
	mbucketsSection = ".dd_mbuckets"
	mbucketsSymbol  = "runtime.mbuckets"
)

func extractMbucketsVMA(inputPath string) (uint64, error) {
	f, err := elf.Open(inputPath)
	if err != nil {
		return 0, fmt.Errorf("open ELF %s: %w", inputPath, err)
	}
	defer f.Close()

	if f.Data != elf.ELFDATA2LSB {
		return 0, fmt.Errorf("%s: expected little-endian ELF (ELFDATA2LSB), got %v", inputPath, f.Data)
	}
	if f.Type != elf.ET_EXEC && f.Type != elf.ET_DYN {
		return 0, fmt.Errorf("%s: expected ET_EXEC or ET_DYN ELF, got %v", inputPath, f.Type)
	}

	syms, err := f.Symbols()
	if err != nil {
		if errors.Is(err, elf.ErrNoSymbols) {
			return 0, fmt.Errorf("%s: missing .symtab (binary must be unstripped before embedding %s)", inputPath, mbucketsSection)
		}
		return 0, fmt.Errorf("read symbols from %s: %w", inputPath, err)
	}

	var found bool
	var vma uint64
	for _, s := range syms {
		if s.Name != mbucketsSymbol || s.Section == elf.SHN_UNDEF {
			continue
		}
		if s.Value == 0 {
			return 0, fmt.Errorf("%s: symbol %s has zero VMA", inputPath, mbucketsSymbol)
		}
		if s.Section >= elf.SHN_LORESERVE || int(s.Section) >= len(f.Sections) {
			return 0, fmt.Errorf("%s: symbol %s has no allocated section (index %v)", inputPath, mbucketsSymbol, s.Section)
		}
		section := f.Sections[s.Section]
		if section.Flags&elf.SHF_ALLOC == 0 {
			return 0, fmt.Errorf("%s: symbol %s is in non-allocated section %s", inputPath, mbucketsSymbol, section.Name)
		}
		if s.Value < section.Addr || s.Value-section.Addr >= section.Size {
			return 0, fmt.Errorf("%s: symbol %s VMA %#x is outside section %s", inputPath, mbucketsSymbol, s.Value, section.Name)
		}
		if found && s.Value != vma {
			return 0, fmt.Errorf("%s: conflicting VMAs for %s: %#x vs %#x", inputPath, mbucketsSymbol, vma, s.Value)
		}
		found = true
		vma = s.Value
	}

	if !found {
		return 0, fmt.Errorf("%s: defined symbol %s not found in .symtab", inputPath, mbucketsSymbol)
	}
	return vma, nil
}

func embedMbuckets(inputPath, outputPath, objcopyPath string) error {
	if inputPath == "" || outputPath == "" || objcopyPath == "" {
		return errors.New("--input, --output, and --objcopy are required")
	}

	vma, err := extractMbucketsVMA(inputPath)
	if err != nil {
		return err
	}

	tmpFile, err := os.CreateTemp("", "dd_mbuckets_*.bin")
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}
	tmpPath := tmpFile.Name()
	defer os.Remove(tmpPath)

	var payload [8]byte
	binary.LittleEndian.PutUint64(payload[:], vma)
	if _, err := tmpFile.Write(payload[:]); err != nil {
		tmpFile.Close()
		return fmt.Errorf("write %s payload: %w", mbucketsSection, err)
	}
	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("close temp file: %w", err)
	}

	if err := os.MkdirAll(filepath.Dir(outputPath), 0o755); err != nil {
		return fmt.Errorf("create output dir for %s: %w", outputPath, err)
	}

	cmd := exec.Command(
		objcopyPath,
		"--remove-section", mbucketsSection,
		"--add-section", mbucketsSection+"="+tmpPath,
		"--set-section-flags", mbucketsSection+"=readonly",
		inputPath,
		outputPath,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		_ = os.Remove(outputPath)
		return fmt.Errorf("objcopy failed (%s): %w\n%s", objcopyPath, err, string(out))
	}

	if err := os.Chmod(outputPath, 0o755); err != nil {
		return fmt.Errorf("chmod %s: %w", outputPath, err)
	}
	return nil
}

func run(args []string) error {
	var inputPath, outputPath, objcopyPath string
	fs := flag.NewFlagSet("dd_mbuckets_embedder", flag.ContinueOnError)
	fs.StringVar(&inputPath, "input", "", "Path to unstripped input ELF binary.")
	fs.StringVar(&outputPath, "output", "", "Path to output ELF binary.")
	fs.StringVar(&objcopyPath, "objcopy", "", "Path to objcopy executable.")
	if err := fs.Parse(args); err != nil {
		return err
	}
	return embedMbuckets(inputPath, outputPath, objcopyPath)
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
