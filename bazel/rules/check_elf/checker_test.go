// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package main

import (
	"bytes"
	"debug/elf" //nolint:depguard // build-time checker kept stdlib-only; safeelf omits ELF header/dynamic types
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRunFailClosed(t *testing.T) {
	dir := t.TempDir()
	nonELF := filepath.Join(dir, "not_elf")
	if err := os.WriteFile(nonELF, []byte("not an elf binary"), 0o644); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "out.status")

	cases := []struct {
		args    []string
		wantErr string
	}{
		{[]string{"--output", out, "--forbid-rpath"}, "--binary and --output are required"},
		{[]string{"--binary", nonELF, "--forbid-rpath"}, "--binary and --output are required"},
		{[]string{"--binary", nonELF, "--output", out}, "at least one of --max-glibc or --forbid-rpath"},
		{[]string{"--binary", nonELF, "--output", out, "--max-glibc", "2.x"}, "invalid glibc version"},
		{[]string{"--binary", nonELF, "--output", out, "--forbid-rpath"}, "bad magic number"},
	}
	for _, tc := range cases {
		err := run(tc.args)
		if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
			t.Errorf("run(%v) = %v, want error containing %q", tc.args, err, tc.wantErr)
		}
	}
	if err := run([]string{"--binary", filepath.Join(dir, "missing"), "--output", out, "--forbid-rpath"}); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("missing binary: got %v, want os.ErrNotExist", err)
	}
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Fatalf("output marker %s was written on failure", out)
	}
}

func TestCheckGlibcVersions(t *testing.T) {
	maxVer, err := parseGlibcVersion("2.17")
	if err != nil {
		t.Fatal(err)
	}

	okNeeds := []elf.DynamicVersionNeed{{
		Name: "libc.so.6",
		Needs: []elf.DynamicVersionDep{
			{Dep: "GLIBC_2.2.5"},
			{Dep: "GLIBC_2.17"},
			{Dep: "GLIBCXX_3.4"},
		},
	}}
	loadCalled := false
	if got := checkGlibcVersions(okNeeds, maxVer, func() []elf.ImportedSymbol {
		loadCalled = true
		return nil
	}); len(got) != 0 || loadCalled {
		t.Fatalf("valid versions: got failures=%v loadCalled=%v, want none/false", got, loadCalled)
	}

	badNeeds := []elf.DynamicVersionNeed{
		{Name: "", Needs: []elf.DynamicVersionDep{{Dep: "GLIBC_2.2.5"}}},
		{Name: "libempty.so", Needs: nil},
		{
			Name: "libc.so.6",
			Needs: []elf.DynamicVersionDep{
				{Dep: ""},
				{Dep: "GLIBC_2.18"},
				{Dep: "GLIBC_2.17.1"},
				{Dep: "GLIBC_2.34"},
				{Dep: "GLIBC_3.0"},
				{Dep: "GLIBC_PRIVATE"},
			},
		},
	}
	imported := []elf.ImportedSymbol{{Name: "getrandom", Library: "libc.so.6", Version: "GLIBC_2.34"}}
	got := checkGlibcVersions(badNeeds, maxVer, func() []elf.ImportedSymbol { return imported })
	joined := strings.Join(got, "\n")
	wantSubstrings := []string{
		"empty library name",
		"for libempty.so: no version dependencies",
		"for libc.so.6: empty version name",
		"GLIBC_2.18 exceeds maximum allowed GLIBC_2.17",
		"GLIBC_2.17.1 exceeds maximum allowed GLIBC_2.17",
		"GLIBC_2.34 exceeds maximum allowed GLIBC_2.17 (from libc.so.6) (symbols: getrandom)",
		"GLIBC_3.0 exceeds maximum allowed GLIBC_2.17",
		"disallowed glibc version GLIBC_PRIVATE (from libc.so.6)",
	}
	if len(got) != len(wantSubstrings) {
		t.Fatalf("want %d failures, got %d:\n%s", len(wantSubstrings), len(got), joined)
	}
	for _, want := range wantSubstrings {
		if !strings.Contains(joined, want) {
			t.Errorf("missing expected diagnostic %q in:\n%s", want, joined)
		}
	}
}

func writeDynamicELF(t *testing.T, entries ...elf.Dyn64) string {
	t.Helper()
	shstr := []byte("\x00.shstrtab\x00.dynstr\x00.dynamic\x00")
	dynstr := []byte("\x00/opt/datadog-agent/embedded/lib\x00")
	var dyn bytes.Buffer
	for _, e := range append(entries, elf.Dyn64{Tag: int64(elf.DT_NULL)}) {
		_ = binary.Write(&dyn, binary.LittleEndian, e)
	}

	var buf bytes.Buffer
	hdrSize := uint64(binary.Size(elf.Header64{}))
	dynstrOff := hdrSize + uint64(len(shstr))
	dynOff := dynstrOff + uint64(len(dynstr))
	_ = binary.Write(&buf, binary.LittleEndian, elf.Header64{
		Ident:     [16]byte{0x7f, 'E', 'L', 'F', byte(elf.ELFCLASS64), byte(elf.ELFDATA2LSB), byte(elf.EV_CURRENT)},
		Type:      uint16(elf.ET_DYN),
		Machine:   uint16(elf.EM_X86_64),
		Version:   uint32(elf.EV_CURRENT),
		Shoff:     dynOff + uint64(dyn.Len()),
		Ehsize:    uint16(hdrSize),
		Shentsize: uint16(binary.Size(elf.Section64{})),
		Shnum:     4,
		Shstrndx:  1,
	})
	buf.Write(shstr)
	buf.Write(dynstr)
	buf.Write(dyn.Bytes())
	for _, sec := range []elf.Section64{
		{},
		{Name: 1, Type: uint32(elf.SHT_STRTAB), Off: hdrSize, Size: uint64(len(shstr))},
		{Name: 11, Type: uint32(elf.SHT_STRTAB), Off: dynstrOff, Size: uint64(len(dynstr))},
		{Name: 19, Type: uint32(elf.SHT_DYNAMIC), Link: 2, Off: dynOff, Size: uint64(dyn.Len()), Entsize: 16},
	} {
		_ = binary.Write(&buf, binary.LittleEndian, sec)
	}

	path := filepath.Join(t.TempDir(), "test.elf")
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestCheckELFForbidRpath(t *testing.T) {
	if failures, err := checkELF(writeDynamicELF(t), nil, true); err != nil || len(failures) != 0 {
		t.Fatalf("clean ELF: got (%v, %v), want no failures", failures, err)
	}

	for _, tc := range []struct {
		tag  elf.DynTag
		off  uint64
		want string
	}{
		{elf.DT_RPATH, 1, "forbidden DT_RPATH present: [\"/opt/datadog-agent/embedded/lib\"]"},
		{elf.DT_RUNPATH, 1, "forbidden DT_RUNPATH present: [\"/opt/datadog-agent/embedded/lib\"]"},
		{elf.DT_RPATH, 0xffff, "forbidden DT_RPATH present (unresolvable string offsets: [65535])"},
	} {
		failures, err := checkELF(writeDynamicELF(t, elf.Dyn64{Tag: int64(tc.tag), Val: tc.off}), nil, true)
		if err != nil || len(failures) != 1 || failures[0] != tc.want {
			t.Fatalf("%s (off=%d): got (%v, %v), want [%q]", tc.tag, tc.off, failures, err, tc.want)
		}
	}
}
