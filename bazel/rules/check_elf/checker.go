// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package main verifies ELF dynamic metadata constraints on a binary:
// maximum allowed GLIBC symbol version floor and absence of DT_RPATH/DT_RUNPATH.
package main

import (
	"debug/elf" //nolint:depguard // build-time checker kept stdlib-only; safeelf omits dynamic/verneed types
	"errors"
	"flag"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
)

const (
	glibcPrefix      = "GLIBC_"
	maxSampleSymbols = 5
)

type glibcVersion struct {
	major int
	minor int
	patch int
}

func (v glibcVersion) String() string {
	if v.patch != 0 {
		return fmt.Sprintf("%d.%d.%d", v.major, v.minor, v.patch)
	}
	return fmt.Sprintf("%d.%d", v.major, v.minor)
}

func (v glibcVersion) greaterThan(other glibcVersion) bool {
	if v.major != other.major {
		return v.major > other.major
	}
	if v.minor != other.minor {
		return v.minor > other.minor
	}
	return v.patch > other.patch
}

func parseGlibcVersion(s string) (glibcVersion, error) {
	parts := strings.Split(s, ".")
	if len(parts) < 2 || len(parts) > 3 {
		return glibcVersion{}, fmt.Errorf("invalid glibc version %q", s)
	}
	nums := make([]int, 3)
	for i, p := range parts {
		if p == "" {
			return glibcVersion{}, fmt.Errorf("invalid glibc version %q", s)
		}
		for j := range len(p) {
			if p[j] < '0' || p[j] > '9' {
				return glibcVersion{}, fmt.Errorf("invalid glibc version %q", s)
			}
		}
		n, err := strconv.Atoi(p)
		if err != nil {
			return glibcVersion{}, fmt.Errorf("invalid glibc version %q: %w", s, err)
		}
		nums[i] = n
	}
	return glibcVersion{major: nums[0], minor: nums[1], patch: nums[2]}, nil
}

type verKey struct {
	library string
	version string
}

func formatSamples(syms []string) string {
	if len(syms) == 0 {
		return ""
	}
	slices.Sort(syms)
	syms = slices.Compact(syms)
	if len(syms) > maxSampleSymbols {
		return fmt.Sprintf(" (symbols: %s, +%d more)", strings.Join(syms[:maxSampleSymbols], ", "), len(syms)-maxSampleSymbols)
	}
	return fmt.Sprintf(" (symbols: %s)", strings.Join(syms, ", "))
}

func checkGlibcVersions(verNeeds []elf.DynamicVersionNeed, maxVer glibcVersion, loadImported func() []elf.ImportedSymbol) []string {
	type violation struct {
		library string
		version string
		msg     string
	}

	var found []violation
	needSamples := false
	for _, vn := range verNeeds {
		// DynamicVersionNeeds returns empty strings on out-of-range strtab offsets
		// without returning an error; fail closed before filtering for GLIBC_.
		if vn.Name == "" {
			found = append(found, violation{msg: "malformed .gnu.version_r entry: empty library name"})
			continue
		}
		if len(vn.Needs) == 0 {
			found = append(found, violation{msg: fmt.Sprintf("malformed .gnu.version_r entry for %s: no version dependencies", vn.Name)})
			continue
		}
		for _, dep := range vn.Needs {
			if dep.Dep == "" {
				found = append(found, violation{msg: fmt.Sprintf("malformed .gnu.version_r entry for %s: empty version name", vn.Name)})
				continue
			}
			if !strings.HasPrefix(dep.Dep, glibcPrefix) {
				continue
			}
			parsed, err := parseGlibcVersion(strings.TrimPrefix(dep.Dep, glibcPrefix))
			if err != nil {
				needSamples = true
				found = append(found, violation{
					library: vn.Name,
					version: dep.Dep,
					msg:     fmt.Sprintf("disallowed glibc version %s (from %s)", dep.Dep, vn.Name),
				})
			} else if parsed.greaterThan(maxVer) {
				needSamples = true
				found = append(found, violation{
					library: vn.Name,
					version: dep.Dep,
					msg:     fmt.Sprintf("glibc version %s exceeds maximum allowed GLIBC_%s (from %s)", dep.Dep, maxVer, vn.Name),
				})
			}
		}
	}
	if len(found) == 0 {
		return nil
	}

	symsByKey := make(map[verKey][]string)
	if needSamples && loadImported != nil {
		for _, sym := range loadImported() {
			if strings.HasPrefix(sym.Version, glibcPrefix) {
				k := verKey{library: sym.Library, version: sym.Version}
				symsByKey[k] = append(symsByKey[k], sym.Name)
			}
		}
	}

	failures := make([]string, 0, len(found))
	for _, v := range found {
		msg := v.msg
		if v.version != "" {
			msg += formatSamples(symsByKey[verKey{library: v.library, version: v.version}])
		}
		failures = append(failures, msg)
	}

	slices.Sort(failures)
	return failures
}

func checkELF(path string, maxGlibc *glibcVersion, forbidRpath bool) ([]string, error) {
	f, err := elf.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var failures []string

	if maxGlibc != nil {
		var verNeeds []elf.DynamicVersionNeed
		verneedSec := f.SectionByType(elf.SHT_GNU_VERNEED)
		// DynamicVersionNeeds returns a non-sentinel error when no GNU version
		// sections exist (e.g. static or musl binaries); parse whenever either
		// section is present so malformed tables still fail closed.
		if verneedSec != nil || f.SectionByType(elf.SHT_GNU_VERSYM) != nil {
			if verneedSec != nil && verneedSec.Size == 0 {
				return nil, errors.New("malformed .gnu.version_r section: section is empty")
			}
			verNeeds, err = f.DynamicVersionNeeds()
			if err != nil {
				return nil, fmt.Errorf("reading dynamic version needs: %w", err)
			}
			if verneedSec != nil && len(verNeeds) == 0 {
				return nil, errors.New("malformed .gnu.version_r section: no version needs parsed")
			}
		}

		loadImported := func() []elf.ImportedSymbol {
			syms, err := f.ImportedSymbols()
			if err != nil {
				return nil
			}
			return syms
		}
		failures = append(failures, checkGlibcVersions(verNeeds, *maxGlibc, loadImported)...)
	}

	if forbidRpath {
		for _, tag := range []elf.DynTag{elf.DT_RPATH, elf.DT_RUNPATH} {
			// Use DynValue for presence: DynString silently drops tags whose .dynstr offset is invalid.
			raw, err := f.DynValue(tag)
			if err != nil {
				return nil, fmt.Errorf("reading %s: %w", tag, err)
			}
			if len(raw) == 0 {
				continue
			}
			if vals, err := f.DynString(tag); err == nil && len(vals) > 0 {
				failures = append(failures, fmt.Sprintf("forbidden %s present: %q", tag, vals))
			} else {
				failures = append(failures, fmt.Sprintf("forbidden %s present (unresolvable string offsets: %v)", tag, raw))
			}
		}
	}

	return failures, nil
}

func run(args []string) error {
	var binary, output, maxGlibcStr string
	var forbidRpath bool

	fs := flag.NewFlagSet("check_elf", flag.ContinueOnError)
	fs.StringVar(&binary, "binary", "", "Path to the ELF binary to inspect.")
	fs.StringVar(&output, "output", "", "Marker file written on success.")
	fs.StringVar(&maxGlibcStr, "max-glibc", "", "Maximum allowed GLIBC version (e.g. 2.17).")
	fs.BoolVar(&forbidRpath, "forbid-rpath", false, "Fail if DT_RPATH or DT_RUNPATH is present.")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("unexpected positional arguments: %v", fs.Args())
	}
	if binary == "" || output == "" {
		return errors.New("--binary and --output are required")
	}
	if maxGlibcStr == "" && !forbidRpath {
		return errors.New("at least one of --max-glibc or --forbid-rpath must be set")
	}

	var maxGlibc *glibcVersion
	if maxGlibcStr != "" {
		v, err := parseGlibcVersion(maxGlibcStr)
		if err != nil {
			return fmt.Errorf("--max-glibc: %w", err)
		}
		maxGlibc = &v
	}

	failures, err := checkELF(binary, maxGlibc, forbidRpath)
	if err != nil {
		return fmt.Errorf("check_elf failed for %s: %w", binary, err)
	}
	if len(failures) > 0 {
		return fmt.Errorf("check_elf failed for %s:\n%s", binary, strings.Join(failures, "\n"))
	}
	return os.WriteFile(output, []byte("PASS\n"), 0o644)
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
