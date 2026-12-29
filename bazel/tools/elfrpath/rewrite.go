// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package main

import (
	"bytes"
	"debug/elf"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// glibc and GCC runtime libraries always found in the default search path.
var systemLibRe = regexp.MustCompile(`^((libc|libm|libdl|libpthread|librt|libutil|libgcc_s)\.so\.[0-9]+|libstdc\+\+\.so\.[0-9]+|ld-linux.*)$`)

func originRpath(rpath string, depth int) string {
	if !strings.HasPrefix(rpath, "./") {
		return rpath
	}
	rel := strings.TrimSuffix(strings.Repeat("../", depth)+strings.TrimPrefix(rpath, "./"), "/")
	if rel == "" {
		return "$ORIGIN"
	}
	return "$ORIGIN/" + rel
}

func isSharedLib(name string) bool {
	return strings.HasSuffix(name, ".so") || strings.Contains(name, ".so.")
}

func needsRpath(data []byte) (bool, error) {
	f, err := elf.NewFile(bytes.NewReader(data))
	if err != nil {
		return false, err
	}
	defer f.Close()

	if !slices.ContainsFunc(f.Progs, func(p *elf.Prog) bool { return p.Type == elf.PT_DYNAMIC }) {
		return false, nil
	}
	if r1, _ := f.DynString(elf.DT_RPATH); len(r1) > 0 {
		return true, nil
	}
	if r2, _ := f.DynString(elf.DT_RUNPATH); len(r2) > 0 {
		return true, nil
	}
	needed, err := f.DynString(elf.DT_NEEDED)
	if err != nil {
		return false, err
	}
	if slices.ContainsFunc(needed, func(lib string) bool { return !systemLibRe.MatchString(lib) }) {
		return true, nil
	}
	syms, err := f.DynamicSymbols()
	if err != nil && !errors.Is(err, elf.ErrNoSymbols) {
		return false, err
	}
	return slices.ContainsFunc(syms, func(s elf.Symbol) bool {
		return s.Section == elf.SHN_UNDEF && (s.Name == "dlopen" || s.Name == "dlmopen")
	}), nil
}

func rewriteFile(inPath, rpath, outPath string) error {
	fi, err := os.Stat(inPath)
	if err != nil {
		return err
	}
	return copyOrPatchFile(inPath, outPath, rpath, 0, fi.Mode().Perm(), true)
}

func rewriteTree(inDir, rpath, outDir string) error {
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return err
	}
	return copyAndRewriteDir(inDir, outDir, rpath, 0)
}

func copyAndRewriteDir(srcDir, dstDir, rpath string, depth int) error {
	entries, err := os.ReadDir(srcDir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		src, dst := filepath.Join(srcDir, e.Name()), filepath.Join(dstDir, e.Name())
		fi, err := os.Stat(src)
		if err != nil {
			return err
		}
		if fi.IsDir() {
			if err := os.MkdirAll(dst, fi.Mode().Perm()|0o700); err != nil {
				return err
			}
			if err := copyAndRewriteDir(src, dst, rpath, depth+1); err != nil {
				return err
			}
			continue
		}
		if err := copyOrPatchFile(src, dst, rpath, depth, fi.Mode().Perm()|0o200, isSharedLib(e.Name())); err != nil {
			return err
		}
	}
	return nil
}

func copyOrPatchFile(src, dst, rpath string, depth int, perm os.FileMode, checkELF bool) error {
	data, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	if checkELF {
		need, err := needsRpath(data)
		if err != nil {
			return err
		}
		if need {
			resolved := originRpath(rpath, depth)
			if data, err = patchELF(data, patchOptions{setRpath: &resolved, forceRpath: true}); err != nil {
				return err
			}
		}
	}
	return writeFileAtomic(dst, data, perm)
}
