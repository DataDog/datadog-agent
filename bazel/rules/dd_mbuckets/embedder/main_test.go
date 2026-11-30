// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package main

import (
	"bytes"
	"debug/elf" //nolint:depguard // pure stdlib test for embedder
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	syntheticDataAddr = 0x5000
	syntheticDataSize = 0x100
)

type symSpec struct {
	name  string
	value uint64
	shndx uint16
}

// buildSyntheticELF64 constructs a minimal valid ELF64 file in memory for unit
// testing extractMbucketsVMA without relying on host compiler/objcopy tools.
func buildSyntheticELF64(t *testing.T, endian binary.ByteOrder, eiData byte, eType uint16, includeSymtab bool, syms []symSpec) []byte {
	t.Helper()

	var buf bytes.Buffer
	write := func(data any) {
		t.Helper()
		if err := binary.Write(&buf, endian, data); err != nil {
			t.Fatalf("encode synthetic ELF: %v", err)
		}
	}
	align8 := func(off uint64) uint64 { return (off + 7) &^ 7 }

	shstrtab := "\x00.bss\x00.shstrtab\x00"
	if includeSymtab {
		shstrtab += ".symtab\x00.strtab\x00"
	}
	shstrtabOff := uint64(binary.Size(elf.Header64{}))
	sections := []elf.Section64{
		{},
		{Name: 1, Type: uint32(elf.SHT_NOBITS), Flags: uint64(elf.SHF_ALLOC | elf.SHF_WRITE), Addr: syntheticDataAddr, Off: shstrtabOff, Size: syntheticDataSize, Addralign: 8},
		{Name: 6, Type: uint32(elf.SHT_STRTAB), Off: shstrtabOff, Size: uint64(len(shstrtab)), Addralign: 1},
	}

	end := shstrtabOff + uint64(len(shstrtab))
	var symtabOff uint64
	var symtab []elf.Sym64
	strtab := []byte{0}
	if includeSymtab {
		symtab = make([]elf.Sym64, 1, len(syms)+1) // Start with the null symbol.
		for _, s := range syms {
			symtab = append(symtab, elf.Sym64{
				Name: uint32(len(strtab)), Info: byte(elf.STT_OBJECT), Shndx: s.shndx, Value: s.value, Size: 8,
			})
			strtab = append(append(strtab, s.name...), 0)
		}
		symtabOff = align8(end)
		symtabSize := uint64(len(symtab) * elf.Sym64Size)
		strtabOff := symtabOff + symtabSize
		sections = append(sections,
			elf.Section64{Name: 16, Type: uint32(elf.SHT_SYMTAB), Off: symtabOff, Size: symtabSize, Link: 4, Info: 1, Addralign: 8, Entsize: elf.Sym64Size},
			elf.Section64{Name: 24, Type: uint32(elf.SHT_STRTAB), Off: strtabOff, Size: uint64(len(strtab)), Addralign: 1},
		)
		end = strtabOff + uint64(len(strtab))
	}

	shoff := align8(end)
	write(elf.Header64{
		Ident:     [elf.EI_NIDENT]byte{0x7f, 'E', 'L', 'F', byte(elf.ELFCLASS64), eiData, byte(elf.EV_CURRENT)},
		Type:      eType,
		Machine:   uint16(elf.EM_X86_64),
		Version:   uint32(elf.EV_CURRENT),
		Shoff:     shoff,
		Ehsize:    uint16(shstrtabOff),
		Shentsize: uint16(binary.Size(elf.Section64{})),
		Shnum:     uint16(len(sections)),
		Shstrndx:  2, // .shstrtab
	})
	buf.WriteString(shstrtab)
	if includeSymtab {
		buf.Write(make([]byte, int(symtabOff)-buf.Len()))
		write(symtab)
		buf.Write(strtab)
	}
	buf.Write(make([]byte, int(shoff)-buf.Len()))
	write(sections)
	return buf.Bytes()
}

func writeTempELF(t *testing.T, data []byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "test.elf")
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
	return p
}

func TestExtractMbucketsVMA(t *testing.T) {
	tests := []struct {
		name      string
		data      []byte
		wantVMA   uint64
		wantErrIn string
	}{
		{
			name: "valid ET_EXEC",
			data: buildSyntheticELF64(t, binary.LittleEndian, byte(elf.ELFDATA2LSB), uint16(elf.ET_EXEC), true, []symSpec{
				{name: "runtime.other", value: syntheticDataAddr, shndx: 1},
				{name: mbucketsSymbol, value: syntheticDataAddr + 8, shndx: 1},
			}),
			wantVMA: syntheticDataAddr + 8,
		},
		{
			name: "valid ET_DYN ignoring SHN_UNDEF",
			data: buildSyntheticELF64(t, binary.LittleEndian, byte(elf.ELFDATA2LSB), uint16(elf.ET_DYN), true, []symSpec{
				{name: mbucketsSymbol, value: 0, shndx: uint16(elf.SHN_UNDEF)},
				{name: mbucketsSymbol, value: syntheticDataAddr, shndx: 1},
			}),
			wantVMA: syntheticDataAddr,
		},
		{
			name: "duplicate identical VMA allowed",
			data: buildSyntheticELF64(t, binary.LittleEndian, byte(elf.ELFDATA2LSB), uint16(elf.ET_EXEC), true, []symSpec{
				{name: mbucketsSymbol, value: syntheticDataAddr, shndx: 1},
				{name: mbucketsSymbol, value: syntheticDataAddr, shndx: 1},
			}),
			wantVMA: syntheticDataAddr,
		},
		{
			name: "conflicting VMAs fail",
			data: buildSyntheticELF64(t, binary.LittleEndian, byte(elf.ELFDATA2LSB), uint16(elf.ET_EXEC), true, []symSpec{
				{name: mbucketsSymbol, value: syntheticDataAddr, shndx: 1},
				{name: mbucketsSymbol, value: syntheticDataAddr + 8, shndx: 1},
			}),
			wantErrIn: "conflicting VMAs",
		},
		{
			name: "zero VMA fails",
			data: buildSyntheticELF64(t, binary.LittleEndian, byte(elf.ELFDATA2LSB), uint16(elf.ET_EXEC), true, []symSpec{
				{name: mbucketsSymbol, value: 0, shndx: 1},
			}),
			wantErrIn: "zero VMA",
		},
		{
			name: "absolute symbol fails",
			data: buildSyntheticELF64(t, binary.LittleEndian, byte(elf.ELFDATA2LSB), uint16(elf.ET_EXEC), true, []symSpec{
				{name: mbucketsSymbol, value: syntheticDataAddr, shndx: uint16(elf.SHN_ABS)},
			}),
			wantErrIn: "has no allocated section",
		},
		{
			name: "non-allocated section fails",
			data: buildSyntheticELF64(t, binary.LittleEndian, byte(elf.ELFDATA2LSB), uint16(elf.ET_EXEC), true, []symSpec{
				{name: mbucketsSymbol, value: syntheticDataAddr, shndx: 2},
			}),
			wantErrIn: "non-allocated section",
		},
		{
			name: "VMA at end of section fails",
			data: buildSyntheticELF64(t, binary.LittleEndian, byte(elf.ELFDATA2LSB), uint16(elf.ET_EXEC), true, []symSpec{
				{name: mbucketsSymbol, value: syntheticDataAddr + syntheticDataSize, shndx: 1},
			}),
			wantErrIn: "outside section",
		},
		{
			name: "missing symbol fails",
			data: buildSyntheticELF64(t, binary.LittleEndian, byte(elf.ELFDATA2LSB), uint16(elf.ET_EXEC), true, []symSpec{
				{name: "runtime.main", value: 0x1000, shndx: 1},
			}),
			wantErrIn: "not found",
		},
		{
			name:      "missing symtab fails",
			data:      buildSyntheticELF64(t, binary.LittleEndian, byte(elf.ELFDATA2LSB), uint16(elf.ET_EXEC), false, nil),
			wantErrIn: "missing .symtab",
		},
		{
			name:      "big endian ELF fails",
			data:      buildSyntheticELF64(t, binary.BigEndian, byte(elf.ELFDATA2MSB), uint16(elf.ET_EXEC), true, nil),
			wantErrIn: "ELFDATA2LSB",
		},
		{
			name:      "relocatable ELF fails",
			data:      buildSyntheticELF64(t, binary.LittleEndian, byte(elf.ELFDATA2LSB), uint16(elf.ET_REL), true, nil),
			wantErrIn: "ET_EXEC or ET_DYN",
		},
		{
			name:      "non-ELF fails",
			data:      []byte("not an elf binary"),
			wantErrIn: "open ELF",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := writeTempELF(t, tc.data)
			vma, err := extractMbucketsVMA(p)
			if tc.wantErrIn != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErrIn) {
					t.Fatalf("expected error containing %q, got %v", tc.wantErrIn, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if vma != tc.wantVMA {
				t.Fatalf("got %#x, want %#x", vma, tc.wantVMA)
			}
		})
	}
}

func TestRunRequiresFlags(t *testing.T) {
	if err := run([]string{"--input", "a", "--output", "b"}); err == nil {
		t.Fatal("expected error when --objcopy is missing")
	}
}

func TestEmbedMbucketsMakesOutputExecutable(t *testing.T) {
	dir := t.TempDir()
	inPath := writeTempELF(t, buildSyntheticELF64(t, binary.LittleEndian, byte(elf.ELFDATA2LSB), uint16(elf.ET_EXEC), true, []symSpec{
		{name: mbucketsSymbol, value: syntheticDataAddr, shndx: 1},
	}))
	outPath := filepath.Join(dir, "sub", "out.bin")

	// The stub creates a non-executable file at objcopy's final argument.
	mockObjcopy := filepath.Join(dir, "mock-objcopy")
	stub := "#!/bin/sh\nfor out; do :; done\n: > \"$out\"\n"
	if err := os.WriteFile(mockObjcopy, []byte(stub), 0o755); err != nil {
		t.Fatalf("write mock objcopy: %v", err)
	}

	if err := embedMbuckets(inPath, outPath, mockObjcopy); err != nil {
		t.Fatalf("embedMbuckets: %v", err)
	}

	info, err := os.Stat(outPath)
	if err != nil {
		t.Fatalf("stat output: %v", err)
	}
	if info.Mode().Perm()&0o111 == 0 {
		t.Fatalf("expected executable output mode, got %v", info.Mode().Perm())
	}
}
