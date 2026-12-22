// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package main

import (
	"bytes"
	"debug/elf"
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// buildSyntheticELF constructs a minimal valid little-endian ELF64 or ELF32
// binary with PT_PHDR, PT_LOAD (RX), PT_LOAD (RW), PT_DYNAMIC, and sections
// .shstrtab, .text, .dynstr, .dynamic (plus optional .interp / tight PHT).
func buildSyntheticELF(t *testing.T, class elf.Class, typ elf.Type, rpath string, forceRpath bool, tightPHT bool) []byte {
	t.Helper()
	is32 := class == elf.ELFCLASS32
	ehSz, phSz, shSz, dynSz := uint64(64), uint64(56), uint64(64), uint64(16)
	if is32 {
		ehSz, phSz, shSz, dynSz = 52, 32, 40, 8
	}

	shstrtab := []byte("\x00.interp\x00.text\x00.dynstr\x00.dynamic\x00.shstrtab\x00")
	shstrOff := func(name string) uint32 {
		idx := bytes.Index(shstrtab, []byte(name+"\x00"))
		if idx < 0 {
			t.Fatalf("missing section name %q", name)
		}
		return uint32(idx)
	}

	dynstr := []byte("\x00libc.so.6\x00")
	var rpathOff uint64
	if rpath != "" {
		rpathOff = uint64(len(dynstr))
		dynstr = append(dynstr, rpath...)
		dynstr = append(dynstr, 0)
	}

	baseVaddr := uint64(0x10000)
	if typ == elf.ET_DYN {
		baseVaddr = 0
	}
	numPhdrs := uint64(4)
	if typ == elf.ET_EXEC {
		numPhdrs = 5 // includes PT_INTERP
	}
	phoff := ehSz
	phtEnd := phoff + numPhdrs*phSz

	interpData := []byte("/lib/ld-linux.so.2\x00")
	interpOff := phtEnd
	textOff := uint64(0x400)
	if tightPHT {
		textOff = phtEnd
		interpOff = 0x300
	}
	textData := make([]byte, 0x100)

	rwOff := uint64(0x1000)
	rwVaddr := baseVaddr + rwOff
	dynstrOff := rwOff
	dynstrVaddr := rwVaddr
	dynOff := alignUp(dynstrOff+uint64(len(dynstr)), 16)
	dynVaddr := rwVaddr + (dynOff - rwOff)

	entries := []dynEntry{
		{tag: elf.DT_NEEDED, val: 1},
		{tag: elf.DT_STRTAB, val: dynstrVaddr},
		{tag: elf.DT_STRSZ, val: uint64(len(dynstr))},
	}
	if rpath != "" {
		tag := elf.DT_RUNPATH
		if forceRpath {
			tag = elf.DT_RPATH
		}
		entries = append(entries, dynEntry{tag: tag, val: rpathOff})
	}
	entries = append(entries, dynEntry{tag: elf.DT_NULL, val: 0})
	dynData := encodeDynEntries(class, entries, uint64(len(entries))*dynSz)

	rwFilesz := (dynOff - rwOff) + uint64(len(dynData))
	shstrSecOff := alignUp(rwOff+rwFilesz, 8)
	shoff := alignUp(shstrSecOff+uint64(len(shstrtab)), 8)

	phdrs := []elf.ProgHeader{
		{Type: elf.PT_PHDR, Flags: elf.PF_R, Off: phoff, Vaddr: baseVaddr + phoff, Paddr: baseVaddr + phoff, Filesz: numPhdrs * phSz, Memsz: numPhdrs * phSz, Align: 8},
	}
	if typ == elf.ET_EXEC {
		phdrs = append(phdrs, elf.ProgHeader{Type: elf.PT_INTERP, Flags: elf.PF_R, Off: interpOff, Vaddr: baseVaddr + interpOff, Paddr: baseVaddr + interpOff, Filesz: uint64(len(interpData)), Memsz: uint64(len(interpData)), Align: 1})
	}
	phdrs = append(phdrs,
		elf.ProgHeader{Type: elf.PT_LOAD, Flags: elf.PF_R | elf.PF_X, Off: 0, Vaddr: baseVaddr, Paddr: baseVaddr, Filesz: textOff + uint64(len(textData)), Memsz: textOff + uint64(len(textData)), Align: 0x1000},
		elf.ProgHeader{Type: elf.PT_LOAD, Flags: elf.PF_R | elf.PF_W, Off: rwOff, Vaddr: rwVaddr, Paddr: rwVaddr, Filesz: rwFilesz, Memsz: rwFilesz, Align: 0x1000},
		elf.ProgHeader{Type: elf.PT_DYNAMIC, Flags: elf.PF_R | elf.PF_W, Off: dynOff, Vaddr: dynVaddr, Paddr: dynVaddr, Filesz: uint64(len(dynData)), Memsz: uint64(len(dynData)), Align: 8},
	)

	shdrs := []elf.SectionHeader{
		{Type: elf.SHT_NULL},
		{Type: elf.SHT_PROGBITS, Flags: elf.SHF_ALLOC, Addr: baseVaddr + interpOff, Offset: interpOff, Size: uint64(len(interpData)), Addralign: 1},
		{Type: elf.SHT_PROGBITS, Flags: elf.SHF_ALLOC | elf.SHF_EXECINSTR, Addr: baseVaddr + textOff, Offset: textOff, Size: uint64(len(textData)), Addralign: 16},
		{Type: elf.SHT_STRTAB, Flags: elf.SHF_ALLOC, Addr: dynstrVaddr, Offset: dynstrOff, Size: uint64(len(dynstr)), Addralign: 1},
		{Type: elf.SHT_DYNAMIC, Flags: elf.SHF_ALLOC | elf.SHF_WRITE, Addr: dynVaddr, Offset: dynOff, Size: uint64(len(dynData)), Link: 3, Addralign: 8, Entsize: dynSz},
		{Type: elf.SHT_STRTAB, Offset: shstrSecOff, Size: uint64(len(shstrtab)), Addralign: 1},
	}
	for i := range shdrs {
		shdrs[i].FileSize = shdrs[i].Size
	}
	nameOffs := []uint32{0, shstrOff(".interp"), shstrOff(".text"), shstrOff(".dynstr"), shstrOff(".dynamic"), shstrOff(".shstrtab")}

	var ident [elf.EI_NIDENT]byte
	copy(ident[:4], elf.ELFMAG)
	ident[elf.EI_CLASS] = byte(class)
	ident[elf.EI_DATA] = byte(elf.ELFDATA2LSB)
	ident[elf.EI_VERSION] = byte(elf.EV_CURRENT)

	var hbuf bytes.Buffer
	if is32 {
		_ = binary.Write(&hbuf, binary.LittleEndian, elf.Header32{
			Ident: ident, Type: uint16(typ), Machine: uint16(elf.EM_386), Version: 1,
			Entry: uint32(baseVaddr + textOff), Phoff: uint32(phoff), Shoff: uint32(shoff),
			Ehsize: uint16(ehSz), Phentsize: uint16(phSz), Phnum: uint16(len(phdrs)),
			Shentsize: uint16(shSz), Shnum: uint16(len(shdrs)), Shstrndx: 5,
		})
	} else {
		_ = binary.Write(&hbuf, binary.LittleEndian, elf.Header64{
			Ident: ident, Type: uint16(typ), Machine: uint16(elf.EM_X86_64), Version: 1,
			Entry: baseVaddr + textOff, Phoff: phoff, Shoff: shoff,
			Ehsize: uint16(ehSz), Phentsize: uint16(phSz), Phnum: uint16(len(phdrs)),
			Shentsize: uint16(shSz), Shnum: uint16(len(shdrs)), Shstrndx: 5,
		})
	}

	buf := make([]byte, shoff+uint64(len(shdrs))*shSz)
	copy(buf[interpOff:], interpData)
	copy(buf[textOff:], textData)
	copy(buf[dynstrOff:], dynstr)
	copy(buf[dynOff:], dynData)
	copy(buf[shstrSecOff:], shstrtab)
	copy(buf, hbuf.Bytes())
	writePhdrs(buf[phoff:], class, phdrs)
	writeShdrs(buf[shoff:], class, shdrs, nameOffs)

	// Sanity check that debug/elf parses our fixture cleanly.
	f, err := elf.NewFile(bytes.NewReader(buf))
	if err != nil {
		t.Fatalf("synthetic ELF invalid: %v", err)
	}
	f.Close()
	return buf
}

func TestInPlaceFastPath(t *testing.T) {
	for _, class := range []elf.Class{elf.ELFCLASS64, elf.ELFCLASS32} {
		orig := buildSyntheticELF(t, class, elf.ET_EXEC, "/very/long/original/rpath", false, false)
		newRpath := "/short/rpath"
		patched, err := patchELF(orig, patchOptions{setRpath: &newRpath, forceRpath: true})
		if err != nil {
			t.Fatalf("class=%v: patchELF failed: %v", class, err)
		}
		if len(patched) != len(orig) {
			t.Errorf("class=%v: expected in-place rewrite (len %d), got len %d", class, len(orig), len(patched))
		}
		f, err := elf.NewFile(bytes.NewReader(patched))
		if err != nil {
			t.Fatalf("parse patched: %v", err)
		}
		vals, err := f.DynString(elf.DT_RPATH)
		if err != nil || len(vals) != 1 || vals[0] != newRpath {
			t.Errorf("class=%v: DT_RPATH = %q (err=%v), want %q", class, vals, err, newRpath)
		}
		if rp, _ := f.DynString(elf.DT_RUNPATH); len(rp) != 0 {
			t.Errorf("class=%v: unexpected DT_RUNPATH = %q", class, rp)
		}
		f.Close()
	}
}

func TestGrowRpathAndAddNeededAndSoname(t *testing.T) {
	for _, class := range []elf.Class{elf.ELFCLASS64, elf.ELFCLASS32} {
		for _, typ := range []elf.Type{elf.ET_EXEC, elf.ET_DYN} {
			orig := buildSyntheticELF(t, class, typ, "", false, false)
			rpath := "/opt/datadog-agent/embedded/lib"
			soname := "libcustom.so.1"
			patched, err := patchELF(orig, patchOptions{
				setRpath:   &rpath,
				forceRpath: true,
				addNeeded:  []string{"libextra.so.0", "libc.so.6"},
				setSoname:  &soname,
			})
			if err != nil {
				t.Fatalf("class=%v typ=%v: patchELF failed: %v", class, typ, err)
			}
			f, err := elf.NewFile(bytes.NewReader(patched))
			if err != nil {
				t.Fatalf("parse patched: %v", err)
			}
			if vals, _ := f.DynString(elf.DT_RPATH); len(vals) != 1 || vals[0] != rpath {
				t.Errorf("DT_RPATH = %q, want %q", vals, rpath)
			}
			if vals, _ := f.DynString(elf.DT_SONAME); len(vals) != 1 || vals[0] != soname {
				t.Errorf("DT_SONAME = %q, want %q", vals, soname)
			}
			needed, _ := f.DynString(elf.DT_NEEDED)
			if len(needed) != 2 || needed[0] != "libc.so.6" || needed[1] != "libextra.so.0" {
				t.Errorf("DT_NEEDED = %q, want [libc.so.6 libextra.so.0]", needed)
			}
			for _, p := range f.Progs {
				if p.Type == elf.PT_LOAD && p.Flags&(elf.PF_W|elf.PF_X) == (elf.PF_W|elf.PF_X) {
					t.Errorf("W+X PT_LOAD created at 0x%x", p.Vaddr)
				}
			}
			f.Close()
		}
	}
}

func TestTightPHTCollision(t *testing.T) {
	rpath := "/opt/datadog-agent/embedded/lib"

	// ET_EXEC with unmovable .text immediately after PHT must fail closed.
	execBin := buildSyntheticELF(t, elf.ELFCLASS64, elf.ET_EXEC, "", false, true)
	if _, err := patchELF(execBin, patchOptions{setRpath: &rpath, forceRpath: true}); err == nil {
		t.Fatalf("expected ET_EXEC PHT collision with .text to fail closed, but it succeeded")
	}

	// ET_DYN shared library with tight PHT must relocate PHT to EOF and succeed.
	dynBin := buildSyntheticELF(t, elf.ELFCLASS64, elf.ET_DYN, "", false, true)
	patched, err := patchELF(dynBin, patchOptions{setRpath: &rpath, forceRpath: true})
	if err != nil {
		t.Fatalf("expected ET_DYN PHT relocation to succeed, got: %v", err)
	}
	f, err := elf.NewFile(bytes.NewReader(patched))
	if err != nil {
		t.Fatalf("parse patched ET_DYN: %v", err)
	}
	defer f.Close()
	if vals, _ := f.DynString(elf.DT_RPATH); len(vals) != 1 || vals[0] != rpath {
		t.Errorf("DT_RPATH = %q, want %q", vals, rpath)
	}
}

func TestRepeatedUpdatesReuseTrailingLoad(t *testing.T) {
	bin := buildSyntheticELF(t, elf.ELFCLASS64, elf.ET_EXEC, "", false, false)
	var err error
	for i := 0; i < 20; i++ {
		rpath := "/opt/datadog-agent/" + strings.Repeat("a", (i+1)*16)
		bin, err = patchELF(bin, patchOptions{setRpath: &rpath, forceRpath: true})
		if err != nil {
			t.Fatalf("iteration %d failed: %v", i, err)
		}
	}
	f, err := elf.NewFile(bytes.NewReader(bin))
	if err != nil {
		t.Fatalf("parse final: %v", err)
	}
	defer f.Close()
	loads := 0
	for _, p := range f.Progs {
		if p.Type == elf.PT_LOAD {
			loads++
		}
	}
	if loads > 3 {
		t.Errorf("expected <= 3 PT_LOADs after 20 updates, got %d", loads)
	}
}

func TestTailMergedDynstrNotOverwrittenInPlace(t *testing.T) {
	// Build a binary where DT_RPATH points to a suffix of "libc.so.6" (offset 4 -> "so.6").
	orig := buildSyntheticELF(t, elf.ELFCLASS64, elf.ET_EXEC, "placeholder", false, false)
	f, err := elf.NewFile(bytes.NewReader(orig))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	dynSec := f.Section(".dynamic")
	f.Close()

	// Point DT_RUNPATH to offset 5 ("so.6") inside "libc.so.6\x00" (offset 1).
	rawDyn := orig[dynSec.Offset : dynSec.Offset+dynSec.Size]
	entries := readDynEntries(rawDyn, elf.ELFCLASS64)
	for i := range entries {
		if entries[i].tag == elf.DT_RUNPATH {
			entries[i].val = 5 // tail of "libc.so.6"
		}
	}
	copy(orig[dynSec.Offset:], encodeDynEntries(elf.ELFCLASS64, entries, dynSec.Size))

	newRpath := "/x"
	patched, err := patchELF(orig, patchOptions{setRpath: &newRpath, forceRpath: true})
	if err != nil {
		t.Fatalf("patchELF: %v", err)
	}
	pf, err := elf.NewFile(bytes.NewReader(patched))
	if err != nil {
		t.Fatalf("parse patched: %v", err)
	}
	defer pf.Close()
	needed, _ := pf.DynString(elf.DT_NEEDED)
	if len(needed) != 1 || needed[0] != "libc.so.6" {
		t.Errorf("tail-merged DT_NEEDED corrupted: got %q, want [libc.so.6]", needed)
	}
	rpaths, _ := pf.DynString(elf.DT_RPATH)
	if len(rpaths) != 1 || rpaths[0] != newRpath {
		t.Errorf("DT_RPATH = %q, want %q", rpaths, newRpath)
	}
	_ = binary.LittleEndian // keep import if needed
}

func TestOriginRpath(t *testing.T) {
	cases := []struct {
		rpath string
		depth int
		want  string
	}{
		{"/opt/dd/lib", 0, "/opt/dd/lib"},
		{"/opt/dd/lib", 2, "/opt/dd/lib"},
		{"./", 0, "$ORIGIN"},
		{"./", 2, "$ORIGIN/../.."},
		{"./../lib", 0, "$ORIGIN/../lib"},
		{"./lib", 1, "$ORIGIN/../lib"},
		{"./lib/", 0, "$ORIGIN/lib"},
	}
	for _, tc := range cases {
		if got := originRpath(tc.rpath, tc.depth); got != tc.want {
			t.Errorf("originRpath(%q, %d) = %q, want %q", tc.rpath, tc.depth, got, tc.want)
		}
	}
}

func TestRewriteFileAndTree(t *testing.T) {
	tmp := t.TempDir()
	inDir := filepath.Join(tmp, "in")
	subDir := filepath.Join(inDir, "nested")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}

	plain := buildSyntheticELF(t, elf.ELFCLASS64, elf.ET_DYN, "", false, false)
	withRpath := buildSyntheticELF(t, elf.ELFCLASS64, elf.ET_DYN, "/old", false, false)

	plainPath := filepath.Join(inDir, "libplain.so")
	rpathPath := filepath.Join(subDir, "libwith.so.1")
	txtPath := filepath.Join(inDir, "README.txt")
	if err := os.WriteFile(plainPath, plain, 0o555); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rpathPath, withRpath, 0o555); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(txtPath, []byte("hello"), 0o444); err != nil {
		t.Fatal(err)
	}
	// Symlink to a shared library.
	if err := os.Symlink(rpathPath, filepath.Join(inDir, "liblink.so")); err != nil {
		t.Fatal(err)
	}

	// Single-file rewrite: plain (only libc.so.6) copied unchanged, withRpath rewritten.
	outPlain := filepath.Join(tmp, "out_plain.so")
	if err := rewriteFile(plainPath, "./../lib", outPlain); err != nil {
		t.Fatalf("rewriteFile(plain): %v", err)
	}
	gotPlain, _ := os.ReadFile(outPlain)
	if !bytes.Equal(gotPlain, plain) {
		t.Errorf("plain library was unexpectedly modified")
	}

	outRpath := filepath.Join(tmp, "out_rpath.so")
	if err := rewriteFile(rpathPath, "./../lib", outRpath); err != nil {
		t.Fatalf("rewriteFile(withRpath): %v", err)
	}
	f, err := elf.Open(outRpath)
	if err != nil {
		t.Fatal(err)
	}
	if vals, _ := f.DynString(elf.DT_RPATH); len(vals) != 1 || vals[0] != "$ORIGIN/../lib" {
		t.Errorf("rewriteFile DT_RPATH = %q, want [$ORIGIN/../lib]", vals)
	}
	f.Close()

	// Tree rewrite into a non-existent output dir: nested/libwith.so.1 gets depth=1 ($ORIGIN/../lib), liblink.so dereferenced and depth=0 ($ORIGIN/lib).
	outDir := filepath.Join(tmp, "out_tree")
	if err := rewriteTree(inDir, "./lib", outDir); err != nil {
		t.Fatalf("rewriteTree: %v", err)
	}

	checkRpath := func(path, want string) {
		t.Helper()
		ef, err := elf.Open(path)
		if err != nil {
			t.Fatalf("open %s: %v", path, err)
		}
		defer ef.Close()
		vals, _ := ef.DynString(elf.DT_RPATH)
		if want == "" {
			if len(vals) != 0 {
				t.Errorf("%s: got DT_RPATH=%q, want none", path, vals)
			}
			return
		}
		if len(vals) != 1 || vals[0] != want {
			t.Errorf("%s: DT_RPATH=%q, want [%s]", path, vals, want)
		}
	}
	checkRpath(filepath.Join(outDir, "libplain.so"), "")
	checkRpath(filepath.Join(outDir, "nested", "libwith.so.1"), "$ORIGIN/../lib")
	checkRpath(filepath.Join(outDir, "liblink.so"), "$ORIGIN/lib")
	if fi, err := os.Lstat(filepath.Join(outDir, "liblink.so")); err != nil || fi.Mode()&os.ModeSymlink != 0 {
		t.Errorf("expected dereferenced regular file for liblink.so, got err=%v mode=%v", err, fi.Mode())
	}
}

func TestCompressedSectionSizePreserved(t *testing.T) {
	// Build a synthetic ELF64 and append a SHF_COMPRESSED .debug_info section
	// whose on-disk compressed size (64 B) is much smaller than its uncompressed
	// Chdr64.Size (0x10000 B).
	base := buildSyntheticELF(t, elf.ELFCLASS64, elf.ET_EXEC, "", false, false)
	f, err := elf.NewFile(bytes.NewReader(base))
	if err != nil {
		t.Fatalf("parse base: %v", err)
	}
	meta, err := readELFMeta(f, base)
	if err != nil {
		t.Fatalf("readELFMeta: %v", err)
	}
	nameOffs, err := readShdrNameOffs(base, meta, len(f.Sections))
	if err != nil {
		t.Fatalf("readShdrNameOffs: %v", err)
	}
	shdrs := make([]elf.SectionHeader, len(f.Sections))
	for i, s := range f.Sections {
		shdrs[i] = s.SectionHeader
	}
	f.Close()

	// Append ".debug_info\x00" to .shstrtab (placed at new offset) and add the compressed section.
	shstrIdx := len(shdrs) - 1
	oldShstr := base[shdrs[shstrIdx].Offset : shdrs[shstrIdx].Offset+shdrs[shstrIdx].FileSize]
	debugNameOff := uint32(len(oldShstr))
	newShstr := append(append([]byte(nil), oldShstr...), ".debug_info\x00"...)

	const (
		compressedSz   = uint64(64)
		uncompressedSz = uint64(0x10000)
	)
	debugData := make([]byte, compressedSz)
	_, _ = binary.Encode(debugData, binary.LittleEndian, elf.Chdr64{
		Type: uint32(elf.COMPRESS_ZLIB), Size: uncompressedSz, Addralign: 1,
	})

	shstrOff := alignUp(uint64(len(base)), 8)
	debugOff := alignUp(shstrOff+uint64(len(newShstr)), 8)
	newShoff := alignUp(debugOff+compressedSz, 8)

	shdrs[shstrIdx].Offset = shstrOff
	shdrs[shstrIdx].Size = uint64(len(newShstr))
	shdrs[shstrIdx].FileSize = uint64(len(newShstr))
	shdrs = append(shdrs, elf.SectionHeader{
		Type: elf.SHT_PROGBITS, Flags: elf.SHF_COMPRESSED,
		Offset: debugOff, Size: compressedSz, FileSize: compressedSz, Addralign: 1,
	})
	nameOffs = append(nameOffs, debugNameOff)

	orig := make([]byte, newShoff+uint64(len(shdrs))*uint64(meta.shentsize))
	copy(orig, base)
	copy(orig[shstrOff:], newShstr)
	copy(orig[debugOff:], debugData)
	writeShdrs(orig[newShoff:], elf.ELFCLASS64, shdrs, nameOffs)
	var h elf.Header64
	_, _ = binary.Decode(orig, binary.LittleEndian, &h)
	h.Shoff = newShoff
	h.Shnum = uint16(len(shdrs))
	_, _ = binary.Encode(orig, binary.LittleEndian, h)

	rpath := "/opt/datadog-agent/embedded/lib"
	patched, err := patchELF(orig, patchOptions{setRpath: &rpath, forceRpath: true})
	if err != nil {
		t.Fatalf("patchELF failed: %v", err)
	}

	// Ensure maxFileEnd used compressed FileSize (64), not uncompressed Size (0x10000).
	if len(patched) > len(orig)+0x4000 {
		t.Errorf("patched binary unexpectedly bloated: orig=%d patched=%d (used uncompressed s.Size?)", len(orig), len(patched))
	}

	pf, err := elf.NewFile(bytes.NewReader(patched))
	if err != nil {
		t.Fatalf("parse patched: %v", err)
	}
	defer pf.Close()
	sec := pf.Section(".debug_info")
	if sec == nil {
		t.Fatalf("missing .debug_info section")
	}
	if sec.FileSize != compressedSz {
		t.Errorf(".debug_info sh_size (FileSize) = %d, want %d", sec.FileSize, compressedSz)
	}
	if sec.Size != uncompressedSz {
		t.Errorf(".debug_info uncompressed Size = %d, want %d", sec.Size, uncompressedSz)
	}
}

func TestTruncatedSectionsReturnError(t *testing.T) {
	orig := buildSyntheticELF(t, elf.ELFCLASS64, elf.ET_EXEC, "/orig", false, false)
	f, err := elf.NewFile(bytes.NewReader(orig))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	meta, err := readELFMeta(f, orig)
	if err != nil {
		t.Fatalf("readELFMeta: %v", err)
	}
	nameOffs, err := readShdrNameOffs(orig, meta, len(f.Sections))
	if err != nil {
		t.Fatalf("readShdrNameOffs: %v", err)
	}
	origShdrs := make([]elf.SectionHeader, len(f.Sections))
	for i, s := range f.Sections {
		origShdrs[i] = s.SectionHeader
	}
	f.Close()

	rpath := "/new"
	for _, secName := range []string{".dynamic", ".dynstr"} {
		for _, badSize := range []uint64{uint64(len(orig)) + 0x1000, ^uint64(0) - 8} {
			corrupt := append([]byte(nil), orig...)
			shdrs := append([]elf.SectionHeader(nil), origShdrs...)
			for i := range shdrs {
				if shdrs[i].Name == secName {
					shdrs[i].Size = badSize
					shdrs[i].FileSize = badSize
				}
			}
			writeShdrs(corrupt[meta.shoff:], elf.ELFCLASS64, shdrs, nameOffs)
			if _, err := patchELF(corrupt, patchOptions{setRpath: &rpath}); err == nil {
				t.Errorf("expected error for truncated %s (size=0x%x), got nil", secName, badSize)
			}
		}
	}
}

func TestVerneedSuffixNotOverwrittenInPlace(t *testing.T) {
	// RPATH "/opt/GLIBC_2.34" shares its "GLIBC_2.34" suffix with a SHT_GNU_VERNEED entry.
	orig := buildSyntheticELF(t, elf.ELFCLASS64, elf.ET_EXEC, "/opt/GLIBC_2.34", false, false)
	f, err := elf.NewFile(bytes.NewReader(orig))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	meta, err := readELFMeta(f, orig)
	if err != nil {
		t.Fatalf("readELFMeta: %v", err)
	}
	nameOffs, err := readShdrNameOffs(orig, meta, len(f.Sections))
	if err != nil {
		t.Fatalf("readShdrNameOffs: %v", err)
	}
	shdrs := make([]elf.SectionHeader, len(f.Sections))
	for i, s := range f.Sections {
		shdrs[i] = s.SectionHeader
	}
	dynstrSec := f.Section(".dynstr")
	dynstrBytes := orig[dynstrSec.Offset : dynstrSec.Offset+dynstrSec.FileSize]
	f.Close()

	libcOff := uint32(bytes.Index(dynstrBytes, []byte("libc.so.6\x00")))
	verOff := uint32(bytes.Index(dynstrBytes, []byte("GLIBC_2.34\x00")))
	if libcOff == 0 || verOff == 0 {
		t.Fatalf("missing expected strings in .dynstr")
	}

	// Build a minimal SHT_GNU_VERNEED section (1 Verneed + 1 Vernaux = 32 bytes).
	verneed := make([]byte, 32)
	binary.LittleEndian.PutUint16(verneed[0:2], 1)       // vn_version = 1
	binary.LittleEndian.PutUint16(verneed[2:4], 1)       // vn_cnt = 1
	binary.LittleEndian.PutUint32(verneed[4:8], libcOff) // vn_file = "libc.so.6"
	binary.LittleEndian.PutUint32(verneed[8:12], 16)     // vn_aux = 16
	binary.LittleEndian.PutUint32(verneed[12:16], 0)     // vn_next = 0
	binary.LittleEndian.PutUint32(verneed[16:20], 0)     // vna_hash
	binary.LittleEndian.PutUint16(verneed[20:22], 0)     // vna_flags
	binary.LittleEndian.PutUint16(verneed[22:24], 2)     // vna_other
	binary.LittleEndian.PutUint32(verneed[24:28], verOff) // vna_name = "GLIBC_2.34"
	binary.LittleEndian.PutUint32(verneed[28:32], 0)     // vna_next = 0

	// Append minimal SHT_DYNSYM (1 null sym), SHT_GNU_VERSYM (1 uint16), and SHT_GNU_VERNEED.
	dynsym := make([]byte, 24)
	versym := make([]byte, 2)
	dynsymOff := alignUp(uint64(len(orig)), 8)
	versymOff := alignUp(dynsymOff+uint64(len(dynsym)), 2)
	verneedOff := alignUp(versymOff+uint64(len(versym)), 4)
	newShoff := alignUp(verneedOff+uint64(len(verneed)), 8)
	dynstrIdx := uint32(3) // .dynstr in buildSyntheticELF
	dynsymIdx := uint32(len(shdrs))
	shdrs = append(shdrs,
		elf.SectionHeader{
			Type: elf.SHT_DYNSYM, Offset: dynsymOff, Size: uint64(len(dynsym)), FileSize: uint64(len(dynsym)),
			Link: dynstrIdx, Info: 1, Addralign: 8, Entsize: 24,
		},
		elf.SectionHeader{
			Type: elf.SHT_GNU_VERSYM, Offset: versymOff, Size: uint64(len(versym)), FileSize: uint64(len(versym)),
			Link: dynsymIdx, Addralign: 2, Entsize: 2,
		},
		elf.SectionHeader{
			Type: elf.SHT_GNU_VERNEED, Offset: verneedOff, Size: uint64(len(verneed)), FileSize: uint64(len(verneed)),
			Link: dynstrIdx, Info: 1, Addralign: 4,
		},
	)
	nameOffs = append(nameOffs, 0, 0, 0)

	withVer := make([]byte, newShoff+uint64(len(shdrs))*uint64(meta.shentsize))
	copy(withVer, orig)
	copy(withVer[dynsymOff:], dynsym)
	copy(withVer[versymOff:], versym)
	copy(withVer[verneedOff:], verneed)
	writeShdrs(withVer[newShoff:], elf.ELFCLASS64, shdrs, nameOffs)
	var h elf.Header64
	_, _ = binary.Decode(withVer, binary.LittleEndian, &h)
	h.Shoff = newShoff
	h.Shnum = uint16(len(shdrs))
	_, _ = binary.Encode(withVer, binary.LittleEndian, h)

	shortRpath := "/x"
	patched, err := patchELF(withVer, patchOptions{setRpath: &shortRpath, forceRpath: true})
	if err != nil {
		t.Fatalf("patchELF: %v", err)
	}
	pf, err := elf.NewFile(bytes.NewReader(patched))
	if err != nil {
		t.Fatalf("parse patched: %v", err)
	}
	defer pf.Close()

	needs, err := pf.DynamicVersionNeeds()
	if err != nil || len(needs) != 1 || len(needs[0].Needs) != 1 || needs[0].Needs[0].Dep != "GLIBC_2.34" {
		t.Fatalf("verneed corrupted: needs=%+v err=%v", needs, err)
	}
	if vals, _ := pf.DynString(elf.DT_RPATH); len(vals) != 1 || vals[0] != shortRpath {
		t.Errorf("DT_RPATH = %q, want [%s]", vals, shortRpath)
	}
}
