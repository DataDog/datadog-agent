// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux

package patchelf_test

import (
	"debug/buildinfo"
	"debug/elf"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bazelbuild/rules_go/go/runfiles"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func isBazelTest() bool {
	return os.Getenv("TEST_SRCDIR") != "" || os.Getenv("RUNFILES_DIR") != "" || os.Getenv("RUNFILES_MANIFEST_FILE") != ""
}

func runfilePath(t *testing.T, envVar string) string {
	t.Helper()
	rloc := os.Getenv(envVar)
	require.NotEmpty(t, rloc, "missing required env var %s", envVar)
	if filepath.IsAbs(rloc) {
		return rloc
	}
	p, err := runfiles.Rlocation(rloc)
	require.NoError(t, err, "runfiles.Rlocation(%q)", rloc)
	return p
}

func minLoadVaddr(t *testing.T, path string) uint64 {
	t.Helper()
	f, err := elf.Open(path)
	require.NoError(t, err, "open %s", path)
	defer f.Close()

	var minVaddr uint64
	found := false
	for _, p := range f.Progs {
		if p.Type == elf.PT_LOAD && (!found || p.Vaddr < minVaddr) {
			minVaddr = p.Vaddr
			found = true
		}
	}
	require.True(t, found && minVaddr > 0, "%s: expected non-zero PT_LOAD vaddr, got found=%v min=0x%x", path, found, minVaddr)
	return minVaddr
}

func verifyPatchedBinary(t *testing.T, origMin uint64, patched, wantRpath string) {
	t.Helper()

	f, err := elf.Open(patched)
	require.NoError(t, err, "open %s", patched)
	defer f.Close()

	var firstLoad, phdrProg, dynProg *elf.Prog
	for _, p := range f.Progs {
		switch p.Type {
		case elf.PT_LOAD:
			if firstLoad == nil {
				firstLoad = p
			}
			assert.GreaterOrEqualf(t, p.Vaddr, origMin, "PT_LOAD vaddr 0x%x < original min 0x%x", p.Vaddr, origMin)
			// Reject patchelf's W+X fallback of marking the R-X text LOAD writable.
			assert.NotEqualf(t, elf.PF_W|elf.PF_X, p.Flags&(elf.PF_W|elf.PF_X), "W+X PT_LOAD at 0x%x (%v)", p.Vaddr, p.Flags)
		case elf.PT_PHDR:
			phdrProg = p
		case elf.PT_DYNAMIC:
			dynProg = p
		}
	}
	require.NotNil(t, firstLoad, "missing PT_LOAD")
	// Linux kernels < 5.18 require PT_PHDR to stay in the first PT_LOAD.
	assert.Truef(t,
		phdrProg != nil && phdrProg.Vaddr >= firstLoad.Vaddr && phdrProg.Vaddr+phdrProg.Memsz <= firstLoad.Vaddr+firstLoad.Memsz,
		"PT_PHDR (%+v) is not covered by first PT_LOAD [0x%x, 0x%x)", phdrProg, firstLoad.Vaddr, firstLoad.Vaddr+firstLoad.Memsz,
	)
	require.NotNil(t, dynProg, "missing PT_DYNAMIC")
	require.NotZero(t, dynProg.Memsz, "empty PT_DYNAMIC")

	// ld.so writes DT_DEBUG into .dynamic at startup; PT_DYNAMIC's own flags
	// don't control mmap permissions, so a writable PT_LOAD must cover it (NixOS/patchelf#146).
	dynStart := dynProg.Vaddr
	dynEnd := dynProg.Vaddr + dynProg.Memsz
	writable := false
	for _, p := range f.Progs {
		if p.Type == elf.PT_LOAD && p.Flags&elf.PF_W != 0 && p.Vaddr <= dynStart && p.Vaddr+p.Memsz >= dynEnd {
			writable = true
			break
		}
	}
	assert.Truef(t, writable, "PT_DYNAMIC [0x%x, 0x%x) is not covered by a writable PT_LOAD", dynStart, dynEnd)

	vals, err := f.DynString(elf.DT_RPATH)
	require.NoError(t, err, "DynString(DT_RPATH)")
	assert.Equal(t, []string{wantRpath}, vals)

	out, err := exec.Command(patched).Output()
	if exitErr, ok := err.(*exec.ExitError); ok {
		require.NoErrorf(t, err, "execution failed (stdout: %q, stderr: %q)", string(out), string(exitErr.Stderr))
	}
	require.NoErrorf(t, err, "execution failed (stdout: %q)", string(out))
	assert.Equal(t, "ok", strings.TrimSpace(string(out)))
}

func TestLowVaddrExecPatched(t *testing.T) {
	if !isBazelTest() {
		t.Skip("requires Bazel-built ELF fixtures (run via bazel test //deps/patchelf:patchelf_test)")
	}
	origMin := minLoadVaddr(t, runfilePath(t, "ORIG_BIN"))

	t.Run("first_patch", func(t *testing.T) {
		verifyPatchedBinary(t, origMin, runfilePath(t, "PATCHED_BIN"), os.Getenv("EXPECTED_RPATH"))
	})
	t.Run("repeated_patch", func(t *testing.T) {
		verifyPatchedBinary(t, origMin, runfilePath(t, "REPATCHED_BIN"), os.Getenv("EXPECTED_LONG_RPATH"))
	})
}

func TestPureGoBuildInfoPreserved(t *testing.T) {
	if !isBazelTest() {
		t.Skip("requires Bazel-built ELF fixtures (run via bazel test //deps/patchelf:patchelf_test)")
	}
	orig := runfilePath(t, "PURE_GO_ORIG_BIN")
	patched := runfilePath(t, "PURE_GO_PATCHED_BIN")

	origInfo, err := buildinfo.ReadFile(orig)
	require.NoError(t, err, "buildinfo.ReadFile(orig)")

	origMin := minLoadVaddr(t, orig)
	verifyPatchedBinary(t, origMin, patched, os.Getenv("EXPECTED_RPATH"))

	// debug/buildinfo.ReadFile is what `go version -m` uses.
	// Sorting zero-address/zero-filesize phdrs (PT_TLS, PT_GNU_STACK)
	// before PT_LOAD triggers an integer underflow in Go's
	// elfExe.DataReader and breaks buildinfo parsing.
	patchedInfo, err := buildinfo.ReadFile(patched)
	require.NoError(t, err, "buildinfo.ReadFile(patched) failed (go version -m broken)")
	assert.Equal(t, origInfo.GoVersion, patchedInfo.GoVersion)
}
