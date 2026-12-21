// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package main

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// buildMinimalELF constructs a minimal 64-bit little-endian relocatable ELF
// with an optional named section so tests do not rely on external toolchains.
func buildMinimalELF(sectionName string, sectionData []byte) []byte {
	const (
		ehdrSize = 64
		shdrSize = 64
	)

	shstrtab := []byte{0}
	shstrtabNameOff := uint32(len(shstrtab))
	shstrtab = append(shstrtab, ".shstrtab\x00"...)
	var customNameOff uint32
	if sectionName != "" {
		customNameOff = uint32(len(shstrtab))
		shstrtab = append(shstrtab, sectionName...)
		shstrtab = append(shstrtab, 0)
	}

	numSections := uint16(2) // null + .shstrtab
	if sectionName != "" {
		numSections = 3
	}

	shstrtabOff := uint64(ehdrSize)
	customOff := shstrtabOff + uint64(len(shstrtab))
	shoff := customOff + uint64(len(sectionData))

	var buf bytes.Buffer
	// ELF64 header
	ident := [16]byte{0x7f, 'E', 'L', 'F', 2, 1, 1}
	buf.Write(ident[:])
	_ = binary.Write(&buf, binary.LittleEndian, struct {
		Type      uint16
		Machine   uint16
		Version   uint32
		Entry     uint64
		Phoff     uint64
		Shoff     uint64
		Flags     uint32
		Ehsize    uint16
		Phentsize uint16
		Phnum     uint16
		Shentsize uint16
		Shnum     uint16
		Shstrndx  uint16
	}{
		Type:      1, // ET_REL
		Machine:   247,
		Version:   1,
		Shoff:     shoff,
		Ehsize:    ehdrSize,
		Shentsize: shdrSize,
		Shnum:     numSections,
		Shstrndx:  1,
	})
	buf.Write(shstrtab)
	buf.Write(sectionData)

	type shdr64 struct {
		Name      uint32
		Type      uint32
		Flags     uint64
		Addr      uint64
		Offset    uint64
		Size      uint64
		Link      uint32
		Info      uint32
		Addralign uint64
		Entsize   uint64
	}
	// Section 0: SHT_NULL
	_ = binary.Write(&buf, binary.LittleEndian, shdr64{})
	// Section 1: .shstrtab (SHT_STRTAB = 3)
	_ = binary.Write(&buf, binary.LittleEndian, shdr64{
		Name:      shstrtabNameOff,
		Type:      3,
		Offset:    shstrtabOff,
		Size:      uint64(len(shstrtab)),
		Addralign: 1,
	})
	if sectionName != "" {
		// Section 2: custom section (SHT_PROGBITS = 1)
		_ = binary.Write(&buf, binary.LittleEndian, shdr64{
			Name:      customNameOff,
			Type:      1,
			Offset:    customOff,
			Size:      uint64(len(sectionData)),
			Addralign: 1,
		})
	}
	return buf.Bytes()
}

func writeFile(t *testing.T, dir, name string, data []byte) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
	return p
}

func TestCheckInline(t *testing.T) {
	dir := t.TempDir()
	okSrc := writeFile(t, dir, "ok.h", []byte("// inline comment\nstatic __always_inline int f(void) { return 0; }\n"))
	exemptSrc := writeFile(t, dir, "bpf_helpers.h", []byte("static inline int exempt(void) { return 0; }\n"))
	badSrc := writeFile(t, dir, "bad.c", []byte("static inline int bad(void) { return 1; }\n"))
	stamp := filepath.Join(dir, "inline.stamp")

	if err := run([]string{"--stamp", stamp, "--inline-src", okSrc, "--inline-src", exemptSrc}); err != nil {
		t.Fatalf("expected valid inline sources to pass, got: %v", err)
	}
	if _, err := os.Stat(stamp); err != nil {
		t.Fatalf("expected stamp file to be created: %v", err)
	}

	err := run([]string{"--stamp", stamp, "--inline-src", okSrc, "--inline-src", badSrc})
	if err == nil {
		t.Fatal("expected bare inline usage to fail")
	}
	if !strings.Contains(err.Error(), "bad.c:1:") {
		t.Fatalf("expected error to mention bad.c:1, got: %v", err)
	}
}

func TestCheckObjects(t *testing.T) {
	dir := t.TempDir()
	validObj := writeFile(t, dir, "valid.o", buildMinimalELF("dd_metadata", []byte("<name:test>\x00")))
	missingSecObj := writeFile(t, dir, "missing.o", buildMinimalELF(".text", []byte{0}))
	invalidMetaObj := writeFile(t, dir, "invalid.o", buildMinimalELF("dd_metadata", []byte("no-angle-brackets")))
	nonELF := writeFile(t, dir, "not_elf.o", []byte("not an elf"))
	stamp := filepath.Join(dir, "obj.stamp")

	if err := run([]string{"--stamp", stamp, "--object", validObj}); err != nil {
		t.Fatalf("expected valid ELF to pass, got: %v", err)
	}

	for _, tc := range []struct {
		name    string
		path    string
		wantSub string
	}{
		{"missing section", missingSecObj, "missing dd_metadata section"},
		{"invalid metadata", invalidMetaObj, "invalid dd_metadata section"},
		{"non-ELF", nonELF, "failed to open ELF"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := run([]string{"--stamp", stamp, "--object", tc.path})
			if err == nil {
				t.Fatalf("expected %s to fail", tc.name)
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("expected error containing %q, got: %v", tc.wantSub, err)
			}
		})
	}
}

func TestRejectsPositionalArgsAndExpandsParamFiles(t *testing.T) {
	dir := t.TempDir()
	okSrc := writeFile(t, dir, "ok.h", []byte("static __always_inline int f(void) { return 0; }\n"))
	badSrc := writeFile(t, dir, "bad.h", []byte("static inline int f(void) { return 0; }\n"))
	stamp := filepath.Join(dir, "out.stamp")

	err := run([]string{"--stamp", stamp, "stray-positional", "--inline-src", badSrc})
	if err == nil || !strings.Contains(err.Error(), "unexpected positional arguments") {
		t.Fatalf("expected unexpected positional arguments error, got: %v", err)
	}

	params := writeFile(t, dir, "args.params", []byte("--stamp\n"+stamp+"\n--inline-src\n"+okSrc+"\n"))
	if err := run([]string{"@" + params}); err != nil {
		t.Fatalf("expected param file invocation to pass, got: %v", err)
	}
}
