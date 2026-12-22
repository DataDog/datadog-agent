// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package main

import (
	"bytes"
	"cmp"
	"debug/elf"
	"encoding/binary"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
)

type phtLayout int

const (
	phtSlack phtLayout = iota
	phtInterp
	phtMultiNote
	phtTightText
)

type elfSpec struct {
	class         elf.Class
	typ           elf.Type
	machine       elf.Machine
	loadAlign     uint64
	hasInterp     bool
	phtMode       phtLayout
	earlySHT      bool
	hasBSS        bool
	hasCompressed bool
	hasVerneed    bool
	verneedShared bool
	spareDynNulls int
	tailMerged    bool
	initRpath     string
	initForce     bool
	initBothRpath bool
	initSoname    string
	initNeeded    []string
}

type dynModel struct {
	rpath     string
	isRpath   bool
	soname    string
	hasSoname bool
	needed    []string
}

func (m *dynModel) apply(opts patchOptions) {
	if opts.setSoname != nil {
		m.soname, m.hasSoname = *opts.setSoname, true
	}
	for _, lib := range opts.addNeeded {
		if !slices.Contains(m.needed, lib) {
			m.needed = append(m.needed, lib)
		}
	}
	if opts.setRpath != nil {
		m.rpath = *opts.setRpath
		m.isRpath = opts.forceRpath
	}
}

func genRandomSpec(rng *rand.Rand) elfSpec {
	var s elfSpec
	if rng.IntN(3) == 0 {
		s.class = elf.ELFCLASS32
		s.machine = elf.EM_386
		aligns := []uint64{0x1000, 0x4000, 0x10000}
		s.loadAlign = aligns[rng.IntN(len(aligns))]
	} else {
		s.class = elf.ELFCLASS64
		if rng.IntN(2) == 0 {
			s.machine = elf.EM_X86_64
			aligns := []uint64{0x1000, 0x4000, 0x10000, 0x200000}
			s.loadAlign = aligns[rng.IntN(len(aligns))]
		} else {
			s.machine = elf.EM_AARCH64
			s.loadAlign = 0x10000
		}
	}

	switch rng.IntN(3) {
	case 0:
		s.typ, s.hasInterp = elf.ET_EXEC, true
	case 1:
		s.typ, s.hasInterp = elf.ET_DYN, true
	case 2:
		s.typ, s.hasInterp = elf.ET_DYN, false
	}

	modes := []phtLayout{phtSlack, phtInterp, phtMultiNote, phtTightText}
	s.phtMode = modes[rng.IntN(len(modes))]
	if s.phtMode == phtInterp && !s.hasInterp {
		s.phtMode = phtMultiNote
	}
	s.earlySHT = s.phtMode == phtSlack && rng.IntN(2) == 0
	s.hasBSS = rng.IntN(2) == 0
	s.hasCompressed = rng.IntN(2) == 0
	s.hasVerneed = rng.IntN(2) == 0
	s.spareDynNulls = rng.IntN(4)
	s.initNeeded = []string{"libc.so.6"}
	if rng.IntN(2) == 0 {
		s.initNeeded = append(s.initNeeded, "libm.so.6")
	}
	if rng.IntN(2) == 0 {
		s.initSoname = "liborig.so.1"
	}
	switch rng.IntN(5) {
	case 0:
		s.initRpath = ""
	case 1:
		s.initRpath, s.initForce = "/orig/rpath/dir", true
	case 2:
		s.initRpath, s.initForce = "/orig/runpath/long/directory", false
		s.initBothRpath = rng.IntN(2) == 0
	case 3:
		s.initRpath = "so.6"
		s.tailMerged = true
	case 4:
		s.initRpath, s.initForce = "/opt/GLIBC_2.34", true
		s.hasVerneed = true
		s.verneedShared = true
	}
	return s
}

func buildRandomELF(t *testing.T, rng *rand.Rand, sp elfSpec) ([]byte, dynModel) {
	t.Helper()
	is32 := sp.class == elf.ELFCLASS32
	ehSz, phSz, shSz, dynSz := uint64(64), uint64(56), uint64(64), uint64(16)
	if is32 {
		ehSz, phSz, shSz, dynSz = 52, 32, 40, 8
	}

	shstrtab := []byte("\x00.interp\x00.note.a\x00.note.b\x00.text\x00.dynstr\x00.dynamic\x00.dynsym\x00.gnu.version\x00.gnu.version_r\x00.bss\x00.debug_info\x00.shstrtab\x00")
	shstrOff := func(name string) uint32 {
		idx := bytes.Index(shstrtab, []byte(name+"\x00"))
		if idx < 0 {
			t.Fatalf("missing section name %q", name)
		}
		return uint32(idx)
	}

	dynstr := []byte{0}
	addStr := func(str string) uint64 {
		off := uint64(len(dynstr))
		dynstr = append(append(dynstr, str...), 0)
		return off
	}
	var neededOffs []uint64
	for _, lib := range sp.initNeeded {
		neededOffs = append(neededOffs, addStr(lib))
	}
	var sonameOff uint64
	if sp.initSoname != "" {
		sonameOff = addStr(sp.initSoname)
	}
	var rpathOff, verOff uint64
	if sp.tailMerged {
		// Point into suffix "so.6" of "libc.so.6" (at offset 1 + 5 = 6).
		rpathOff = neededOffs[0] + 5
	} else if sp.initRpath != "" {
		rpathOff = addStr(sp.initRpath)
	}
	if sp.hasVerneed {
		if sp.verneedShared {
			// Share "GLIBC_2.34" suffix of "/opt/GLIBC_2.34" (offset + 5).
			verOff = rpathOff + 5
		} else {
			verOff = addStr("GLIBC_2.34")
		}
	}

	baseVaddr := max(uint64(0x10000), sp.loadAlign)
	if sp.typ == elf.ET_DYN {
		baseVaddr = 0
	}
	// Count PHDRs: PT_PHDR, [PT_INTERP], [PT_NOTE], PT_LOAD(RX), PT_LOAD(RW), PT_DYNAMIC.
	numPhdrs := uint64(4)
	if sp.hasInterp {
		numPhdrs++
	}
	if sp.phtMode == phtMultiNote {
		numPhdrs++
	}
	phoff := ehSz
	phtEnd := phoff + numPhdrs*phSz

	interpData := []byte("/lib/ld-linux.so.2\x00")
	noteAData := []byte("NOTE_A_PAYLOAD__")
	noteBData := []byte("NOTE_B_PAYLOAD_12345")
	textData := make([]byte, 0x80)
	for i := range textData {
		textData[i] = byte(0x90 + (i % 7))
	}

	var interpOff, noteAOff, noteBOff, textOff, earlyShoff uint64
	switch sp.phtMode {
	case phtSlack:
		if sp.earlySHT {
			earlyShoff = alignUp(phtEnd, 8)
			textOff = alignUp(earlyShoff+15*shSz, 16)
		} else {
			textOff = alignUp(phtEnd+0x200, 16)
		}
		interpOff = textOff - 0x40
	case phtInterp:
		interpOff = phtEnd
		textOff = alignUp(interpOff+uint64(len(interpData))+0x100, 16)
	case phtMultiNote:
		noteAOff = alignUp(phtEnd, 4)
		noteBOff = alignUp(noteAOff+uint64(len(noteAData)), 4)
		interpOff = alignUp(noteBOff+uint64(len(noteBData))+0x80, 1)
		textOff = alignUp(interpOff+uint64(len(interpData))+0x40, 16)
	case phtTightText:
		textOff = alignUp(phtEnd, 16)
		interpOff = alignUp(textOff+uint64(len(textData)), 1)
	}
	rxFilesz := max(textOff+uint64(len(textData)), interpOff+uint64(len(interpData)))

	rwOff := alignUp(rxFilesz, 0x1000)
	rwVaddr := alignUp(baseVaddr+rxFilesz, sp.loadAlign) + (rwOff % sp.loadAlign)
	dynstrOff := rwOff
	dynstrVaddr := rwVaddr
	dynOff := alignUp(dynstrOff+uint64(len(dynstr)), 16)
	dynVaddr := rwVaddr + (dynOff - rwOff)

	var entries []dynEntry
	for _, off := range neededOffs {
		entries = append(entries, dynEntry{elf.DT_NEEDED, off})
	}
	if sp.initSoname != "" {
		entries = append(entries, dynEntry{elf.DT_SONAME, sonameOff})
	}
	entries = append(entries,
		dynEntry{elf.DT_STRTAB, dynstrVaddr},
		dynEntry{elf.DT_STRSZ, uint64(len(dynstr))},
	)
	if sp.initRpath != "" {
		if sp.initBothRpath {
			entries = append(entries, dynEntry{elf.DT_RPATH, rpathOff}, dynEntry{elf.DT_RUNPATH, rpathOff})
		} else {
			entries = append(entries, dynEntry{rpathTag(sp.initForce), rpathOff})
		}
	}
	dynTotalBytes := uint64(len(entries)+1+sp.spareDynNulls) * dynSz
	dynData := encodeDynEntries(sp.class, entries, dynTotalBytes)

	rwFilesz := (dynOff - rwOff) + uint64(len(dynData))
	rwMemsz := rwFilesz
	if sp.hasBSS {
		rwMemsz += 0x200
	}

	curEnd := rwOff + rwFilesz
	var dynsymOff, versymOff, verneedOff uint64
	var dynsymData, versymData, verneedData []byte
	if sp.hasVerneed {
		symEntSz := uint64(24)
		if is32 {
			symEntSz = 16
		}
		dynsymData = make([]byte, symEntSz)
		versymData = make([]byte, 2)
		verneedData = make([]byte, 32)
		binary.LittleEndian.PutUint16(verneedData[0:2], 1)
		binary.LittleEndian.PutUint16(verneedData[2:4], 1)
		binary.LittleEndian.PutUint32(verneedData[4:8], uint32(neededOffs[0]))
		binary.LittleEndian.PutUint32(verneedData[8:12], 16)
		binary.LittleEndian.PutUint16(verneedData[22:24], 2)
		binary.LittleEndian.PutUint32(verneedData[24:28], uint32(verOff))

		dynsymOff = alignUp(curEnd, 8)
		versymOff = alignUp(dynsymOff+uint64(len(dynsymData)), 2)
		verneedOff = alignUp(versymOff+uint64(len(versymData)), 4)
		curEnd = verneedOff + uint64(len(verneedData))
	}
	var debugOff uint64
	var debugData []byte
	if sp.hasCompressed {
		debugOff = alignUp(curEnd, 8)
		debugData = make([]byte, 64)
		if is32 {
			_, _ = binary.Encode(debugData, binary.LittleEndian, elf.Chdr32{Type: uint32(elf.COMPRESS_ZLIB), Size: 0x8000, Addralign: 1})
		} else {
			_, _ = binary.Encode(debugData, binary.LittleEndian, elf.Chdr64{Type: uint32(elf.COMPRESS_ZLIB), Size: 0x8000, Addralign: 1})
		}
		curEnd = debugOff + uint64(len(debugData))
	}
	shstrSecOff := alignUp(curEnd, 8)
	curEnd = shstrSecOff + uint64(len(shstrtab))

	phdrs := []elf.ProgHeader{
		{Type: elf.PT_PHDR, Flags: elf.PF_R, Off: phoff, Vaddr: baseVaddr + phoff, Paddr: baseVaddr + phoff, Filesz: numPhdrs * phSz, Memsz: numPhdrs * phSz, Align: 8},
	}
	if sp.hasInterp {
		phdrs = append(phdrs, elf.ProgHeader{Type: elf.PT_INTERP, Flags: elf.PF_R, Off: interpOff, Vaddr: baseVaddr + interpOff, Paddr: baseVaddr + interpOff, Filesz: uint64(len(interpData)), Memsz: uint64(len(interpData)), Align: 1})
	}
	if sp.phtMode == phtMultiNote {
		noteSz := (noteBOff + uint64(len(noteBData))) - noteAOff
		phdrs = append(phdrs, elf.ProgHeader{Type: elf.PT_NOTE, Flags: elf.PF_R, Off: noteAOff, Vaddr: baseVaddr + noteAOff, Paddr: baseVaddr + noteAOff, Filesz: noteSz, Memsz: noteSz, Align: 4})
	}
	phdrs = append(phdrs,
		elf.ProgHeader{Type: elf.PT_LOAD, Flags: elf.PF_R | elf.PF_X, Off: 0, Vaddr: baseVaddr, Paddr: baseVaddr, Filesz: rxFilesz, Memsz: rxFilesz, Align: sp.loadAlign},
		elf.ProgHeader{Type: elf.PT_LOAD, Flags: elf.PF_R | elf.PF_W, Off: rwOff, Vaddr: rwVaddr, Paddr: rwVaddr, Filesz: rwFilesz, Memsz: rwMemsz, Align: sp.loadAlign},
		elf.ProgHeader{Type: elf.PT_DYNAMIC, Flags: elf.PF_R | elf.PF_W, Off: dynOff, Vaddr: dynVaddr, Paddr: dynVaddr, Filesz: uint64(len(dynData)), Memsz: uint64(len(dynData)), Align: 8},
	)

	type secItem struct {
		hdr  elf.SectionHeader
		name uint32
	}
	secs := []secItem{{hdr: elf.SectionHeader{Type: elf.SHT_NULL}}}
	if sp.hasInterp {
		secs = append(secs, secItem{elf.SectionHeader{Type: elf.SHT_PROGBITS, Flags: elf.SHF_ALLOC, Addr: baseVaddr + interpOff, Offset: interpOff, Size: uint64(len(interpData)), FileSize: uint64(len(interpData)), Addralign: 1}, shstrOff(".interp")})
	}
	if sp.phtMode == phtMultiNote {
		nA := secItem{elf.SectionHeader{Type: elf.SHT_NOTE, Flags: elf.SHF_ALLOC, Addr: baseVaddr + noteAOff, Offset: noteAOff, Size: uint64(len(noteAData)), FileSize: uint64(len(noteAData)), Addralign: 4}, shstrOff(".note.a")}
		nB := secItem{elf.SectionHeader{Type: elf.SHT_NOTE, Flags: elf.SHF_ALLOC, Addr: baseVaddr + noteBOff, Offset: noteBOff, Size: uint64(len(noteBData)), FileSize: uint64(len(noteBData)), Addralign: 4}, shstrOff(".note.b")}
		// Deliberately reverse section header order half the time to exercise offset sorting.
		if rng.IntN(2) == 0 {
			secs = append(secs, nB, nA)
		} else {
			secs = append(secs, nA, nB)
		}
	}
	secs = append(secs, secItem{elf.SectionHeader{Type: elf.SHT_PROGBITS, Flags: elf.SHF_ALLOC | elf.SHF_EXECINSTR, Addr: baseVaddr + textOff, Offset: textOff, Size: uint64(len(textData)), FileSize: uint64(len(textData)), Addralign: 16}, shstrOff(".text")})
	dynstrSecIdx := uint32(len(secs))
	secs = append(secs,
		secItem{elf.SectionHeader{Type: elf.SHT_STRTAB, Flags: elf.SHF_ALLOC, Addr: dynstrVaddr, Offset: dynstrOff, Size: uint64(len(dynstr)), FileSize: uint64(len(dynstr)), Addralign: 1}, shstrOff(".dynstr")},
		secItem{elf.SectionHeader{Type: elf.SHT_DYNAMIC, Flags: elf.SHF_ALLOC | elf.SHF_WRITE, Addr: dynVaddr, Offset: dynOff, Size: uint64(len(dynData)), FileSize: uint64(len(dynData)), Link: dynstrSecIdx, Addralign: 8, Entsize: dynSz}, shstrOff(".dynamic")},
	)
	if sp.hasVerneed {
		symEntSz := uint64(24)
		if is32 {
			symEntSz = 16
		}
		dynsymIdx := uint32(len(secs))
		secs = append(secs,
			secItem{elf.SectionHeader{Type: elf.SHT_DYNSYM, Offset: dynsymOff, Size: uint64(len(dynsymData)), FileSize: uint64(len(dynsymData)), Link: dynstrSecIdx, Info: 1, Addralign: 8, Entsize: symEntSz}, shstrOff(".dynsym")},
			secItem{elf.SectionHeader{Type: elf.SHT_GNU_VERSYM, Offset: versymOff, Size: uint64(len(versymData)), FileSize: uint64(len(versymData)), Link: dynsymIdx, Addralign: 2, Entsize: 2}, shstrOff(".gnu.version")},
			secItem{elf.SectionHeader{Type: elf.SHT_GNU_VERNEED, Offset: verneedOff, Size: uint64(len(verneedData)), FileSize: uint64(len(verneedData)), Link: dynstrSecIdx, Info: 1, Addralign: 4}, shstrOff(".gnu.version_r")},
		)
	}
	if sp.hasBSS {
		secs = append(secs, secItem{elf.SectionHeader{Type: elf.SHT_NOBITS, Flags: elf.SHF_ALLOC | elf.SHF_WRITE, Addr: rwVaddr + rwFilesz, Offset: rwOff + rwFilesz, Size: 0x200, FileSize: 0, Addralign: 8}, shstrOff(".bss")})
	}
	if sp.hasCompressed {
		secs = append(secs, secItem{elf.SectionHeader{Type: elf.SHT_PROGBITS, Flags: elf.SHF_COMPRESSED, Offset: debugOff, Size: uint64(len(debugData)), FileSize: uint64(len(debugData)), Addralign: 8}, shstrOff(".debug_info")})
	}
	shstrndx := uint16(len(secs))
	secs = append(secs, secItem{elf.SectionHeader{Type: elf.SHT_STRTAB, Offset: shstrSecOff, Size: uint64(len(shstrtab)), FileSize: uint64(len(shstrtab)), Addralign: 1}, shstrOff(".shstrtab")})

	shdrs := make([]elf.SectionHeader, len(secs))
	nameOffs := make([]uint32, len(secs))
	for i, it := range secs {
		shdrs[i], nameOffs[i] = it.hdr, it.name
	}

	shoff := alignUp(curEnd, 8)
	totalLen := shoff + uint64(len(shdrs))*shSz
	if sp.earlySHT {
		shoff = earlyShoff
		totalLen = curEnd
	}

	var ident [elf.EI_NIDENT]byte
	copy(ident[:4], elf.ELFMAG)
	ident[elf.EI_CLASS] = byte(sp.class)
	ident[elf.EI_DATA] = byte(elf.ELFDATA2LSB)
	ident[elf.EI_VERSION] = byte(elf.EV_CURRENT)

	buf := make([]byte, totalLen)
	if sp.hasInterp {
		copy(buf[interpOff:], interpData)
	}
	if sp.phtMode == phtMultiNote {
		copy(buf[noteAOff:], noteAData)
		copy(buf[noteBOff:], noteBData)
	}
	copy(buf[textOff:], textData)
	copy(buf[dynstrOff:], dynstr)
	copy(buf[dynOff:], dynData)
	if sp.hasVerneed {
		copy(buf[dynsymOff:], dynsymData)
		copy(buf[versymOff:], versymData)
		copy(buf[verneedOff:], verneedData)
	}
	if sp.hasCompressed {
		copy(buf[debugOff:], debugData)
	}
	copy(buf[shstrSecOff:], shstrtab)

	if is32 {
		_, _ = binary.Encode(buf, binary.LittleEndian, elf.Header32{
			Ident: ident, Type: uint16(sp.typ), Machine: uint16(sp.machine), Version: 1,
			Entry: uint32(baseVaddr + textOff), Phoff: uint32(phoff), Shoff: uint32(shoff),
			Ehsize: uint16(ehSz), Phentsize: uint16(phSz), Phnum: uint16(len(phdrs)),
			Shentsize: uint16(shSz), Shnum: uint16(len(shdrs)), Shstrndx: shstrndx,
		})
	} else {
		_, _ = binary.Encode(buf, binary.LittleEndian, elf.Header64{
			Ident: ident, Type: uint16(sp.typ), Machine: uint16(sp.machine), Version: 1,
			Entry: baseVaddr + textOff, Phoff: phoff, Shoff: shoff,
			Ehsize: uint16(ehSz), Phentsize: uint16(phSz), Phnum: uint16(len(phdrs)),
			Shentsize: uint16(shSz), Shnum: uint16(len(shdrs)), Shstrndx: shstrndx,
		})
	}
	writePhdrs(buf[phoff:], sp.class, phdrs)
	writeShdrs(buf[shoff:], sp.class, shdrs, nameOffs)

	f, err := elf.NewFile(bytes.NewReader(buf))
	if err != nil {
		t.Fatalf("generated invalid synthetic ELF (spec=%+v): %v", sp, err)
	}
	f.Close()

	model := dynModel{
		rpath:     sp.initRpath,
		isRpath:   sp.initForce,
		soname:    sp.initSoname,
		hasSoname: sp.initSoname != "",
		needed:    slices.Clone(sp.initNeeded),
	}
	return buf, model
}

// assertELFInvariants is the formal postcondition oracle checked after every mutation.
func assertELFInvariants(t *testing.T, ctx string, orig, patched []byte, want dynModel, checkRpath bool) {
	t.Helper()
	of, err := elf.NewFile(bytes.NewReader(orig))
	if err != nil {
		t.Fatalf("%s: parse orig: %v", ctx, err)
	}
	defer of.Close()
	pf, err := elf.NewFile(bytes.NewReader(patched))
	if err != nil {
		t.Fatalf("%s: parse patched: %v", ctx, err)
	}
	defer pf.Close()
	meta, err := readELFMeta(pf, patched)
	if err != nil {
		t.Fatalf("%s: readELFMeta: %v", ctx, err)
	}

	// 1. Semantic dynamic table postconditions.
	if checkRpath {
		rpaths, _ := pf.DynString(elf.DT_RPATH)
		runpaths, _ := pf.DynString(elf.DT_RUNPATH)
		if want.rpath == "" {
			if len(rpaths) != 0 || len(runpaths) != 0 {
				t.Fatalf("%s: expected empty rpath, got RPATH=%q RUNPATH=%q", ctx, rpaths, runpaths)
			}
		} else if want.isRpath {
			if len(rpaths) != 1 || rpaths[0] != want.rpath || len(runpaths) != 0 {
				t.Fatalf("%s: got RPATH=%q RUNPATH=%q, want RPATH=[%s]", ctx, rpaths, runpaths, want.rpath)
			}
		} else {
			if len(runpaths) != 1 || runpaths[0] != want.rpath || len(rpaths) != 0 {
				t.Fatalf("%s: got RPATH=%q RUNPATH=%q, want RUNPATH=[%s]", ctx, rpaths, runpaths, want.rpath)
			}
		}
	}
	needed, _ := pf.DynString(elf.DT_NEEDED)
	if !slices.Equal(needed, want.needed) {
		t.Fatalf("%s: DT_NEEDED=%q, want %q", ctx, needed, want.needed)
	}
	if want.hasSoname {
		if sn, _ := pf.DynString(elf.DT_SONAME); len(sn) != 1 || sn[0] != want.soname {
			t.Fatalf("%s: DT_SONAME=%q, want [%s]", ctx, sn, want.soname)
		}
	}
	if origNeeds, err := of.DynamicVersionNeeds(); err == nil {
		gotNeeds, err := pf.DynamicVersionNeeds()
		if err != nil {
			t.Fatalf("%s: DynamicVersionNeeds failed after patch: %v", ctx, err)
		}
		if len(gotNeeds) != len(origNeeds) {
			t.Fatalf("%s: DynamicVersionNeeds count=%d, want %d", ctx, len(gotNeeds), len(origNeeds))
		}
		for i := range origNeeds {
			if gotNeeds[i].Name != origNeeds[i].Name || !slices.Equal(gotNeeds[i].Needs, origNeeds[i].Needs) {
				t.Fatalf("%s: DynamicVersionNeeds[%d] corrupted: got %+v, want %+v", ctx, i, gotNeeds[i], origNeeds[i])
			}
		}
	}

	// 2. Unrelated sections (including SHF_COMPRESSED FileSize & raw bytes) preserved.
	for _, name := range []string{".text", ".debug_info", ".interp", ".note.a", ".note.b"} {
		os := of.Section(name)
		if os == nil {
			continue
		}
		ps := pf.Section(name)
		if ps == nil {
			t.Fatalf("%s: lost section %s", ctx, name)
		}
		if ps.FileSize != os.FileSize || ps.Size != os.Size {
			t.Fatalf("%s: section %s size changed: got (FileSize=%d, Size=%d), want (%d, %d)",
				ctx, name, ps.FileSize, ps.Size, os.FileSize, os.Size)
		}
		if !bytes.Equal(orig[os.Offset:os.Offset+os.FileSize], patched[ps.Offset:ps.Offset+ps.FileSize]) {
			t.Fatalf("%s: section %s bytes corrupted", ctx, name)
		}
	}

	// 3. PHDR order preserved, min PT_LOAD vaddr never lowered, zero W+X.
	if len(pf.Progs) < len(of.Progs) {
		t.Fatalf("%s: phdrs shrunk from %d to %d", ctx, len(of.Progs), len(pf.Progs))
	}
	for i, op := range of.Progs {
		if pf.Progs[i].Type != op.Type {
			t.Fatalf("%s: phdr[%d] type reordered: got %v, want %v", ctx, i, pf.Progs[i].Type, op.Type)
		}
	}

	origMinVaddr := ^uint64(0)
	for _, p := range of.Progs {
		if p.Type == elf.PT_LOAD {
			origMinVaddr = min(origMinVaddr, p.Vaddr)
		}
	}

	var loads []*elf.Prog
	var phdrProg, dynProg *elf.Prog
	for _, p := range pf.Progs {
		switch p.Type {
		case elf.PT_LOAD:
			loads = append(loads, p)
			if p.Vaddr < origMinVaddr {
				t.Fatalf("%s: PT_LOAD vaddr 0x%x < orig min 0x%x", ctx, p.Vaddr, origMinVaddr)
			}
			if p.Flags&(elf.PF_W|elf.PF_X) == (elf.PF_W | elf.PF_X) {
				t.Fatalf("%s: W+X PT_LOAD at 0x%x", ctx, p.Vaddr)
			}
			if p.Align > 1 && p.Off%p.Align != p.Vaddr%p.Align {
				t.Fatalf("%s: PT_LOAD misaligned: off=0x%x vaddr=0x%x align=0x%x", ctx, p.Off, p.Vaddr, p.Align)
			}
			if p.Memsz < p.Filesz || p.Off+p.Filesz > uint64(len(patched)) {
				t.Fatalf("%s: invalid PT_LOAD bounds: %+v (file len=%d)", ctx, p.ProgHeader, len(patched))
			}
		case elf.PT_PHDR:
			phdrProg = p
		case elf.PT_DYNAMIC:
			dynProg = p
		}
	}

	// 4. Pairwise disjoint PT_LOAD virtual address intervals.
	type iv struct {
		start, end uint64
		label      string
	}
	var vIvs []iv
	for i, l := range loads {
		vIvs = append(vIvs, iv{l.Vaddr, l.Vaddr + l.Memsz, fmt.Sprintf("LOAD[%d]", i)})
	}
	slices.SortFunc(vIvs, func(a, b iv) int { return cmp.Compare(a.start, b.start) })
	for i := 1; i < len(vIvs); i++ {
		if vIvs[i].start < vIvs[i-1].end {
			t.Fatalf("%s: overlapping PT_LOADs: %s [0x%x,0x%x) vs %s [0x%x,0x%x)",
				ctx, vIvs[i-1].label, vIvs[i-1].start, vIvs[i-1].end, vIvs[i].label, vIvs[i].start, vIvs[i].end)
		}
	}

	// 5. PT_PHDR consistency, ET_EXEC PT_PHDR inside LOAD 0, PT_DYNAMIC in writable PT_LOAD,
	// and PT_INTERP/PT_NOTE covered by a PT_LOAD with matching vaddr/off delta.
	phtSize := uint64(len(pf.Progs)) * uint64(meta.phentsize)
	if phdrProg != nil && (phdrProg.Off != meta.phoff || phdrProg.Filesz != phtSize || phdrProg.Memsz != phtSize) {
		t.Fatalf("%s: PT_PHDR %+v disagrees with e_phoff=0x%x phtSize=0x%x", ctx, phdrProg.ProgHeader, meta.phoff, phtSize)
	}
	if pf.Type == elf.ET_EXEC {
		l0 := loads[0]
		if phdrProg == nil || phdrProg.Vaddr < l0.Vaddr || phdrProg.Vaddr+phdrProg.Memsz > l0.Vaddr+l0.Memsz {
			t.Fatalf("%s: ET_EXEC PT_PHDR outside LOAD 0", ctx)
		}
	}
	if dynProg == nil {
		t.Fatalf("%s: missing PT_DYNAMIC", ctx)
	}
	if !slices.ContainsFunc(loads, func(l *elf.Prog) bool {
		return l.Flags&elf.PF_W != 0 && l.Vaddr <= dynProg.Vaddr && l.Vaddr+l.Memsz >= dynProg.Vaddr+dynProg.Memsz
	}) {
		t.Fatalf("%s: PT_DYNAMIC [0x%x,0x%x) not in writable PT_LOAD", ctx, dynProg.Vaddr, dynProg.Vaddr+dynProg.Memsz)
	}
	for _, p := range pf.Progs {
		if p.Type != elf.PT_INTERP && p.Type != elf.PT_NOTE {
			continue
		}
		covered := slices.ContainsFunc(loads, func(l *elf.Prog) bool {
			return p.Off >= l.Off && p.Off+p.Filesz <= l.Off+l.Filesz &&
				p.Vaddr >= l.Vaddr && p.Vaddr+p.Memsz <= l.Vaddr+l.Memsz &&
				p.Vaddr-l.Vaddr == p.Off-l.Off
		})
		if !covered {
			t.Fatalf("%s: %v [off=0x%x,vaddr=0x%x,sz=0x%x] not consistently covered by any PT_LOAD",
				ctx, p.Type, p.Off, p.Vaddr, p.Filesz)
		}
	}

	// 6. Every SHF_ALLOC non-NOBITS section covered by a PT_LOAD with matching vaddr/off delta.
	for _, s := range pf.Sections {
		if s.Flags&elf.SHF_ALLOC == 0 || s.Type == elf.SHT_NOBITS || s.FileSize == 0 {
			continue
		}
		covered := slices.ContainsFunc(loads, func(l *elf.Prog) bool {
			return s.Offset >= l.Off && s.Offset+s.FileSize <= l.Off+l.Filesz &&
				s.Addr >= l.Vaddr && s.Addr+s.FileSize <= l.Vaddr+l.Memsz &&
				s.Addr-l.Vaddr == s.Offset-l.Off
		})
		if !covered {
			t.Fatalf("%s: SHF_ALLOC section %q [off=0x%x,addr=0x%x,sz=0x%x] not consistently covered by any PT_LOAD",
				ctx, s.Name, s.Offset, s.Addr, s.FileSize)
		}
	}

	// 7. File-range disjointness across all non-NOBITS sections, PHT, and SHT.
	shtSize := uint64(len(pf.Sections)) * uint64(meta.shentsize)
	fIvs := []iv{
		{meta.phoff, meta.phoff + phtSize, "PHT"},
		{meta.shoff, meta.shoff + shtSize, "SHT"},
	}
	for _, s := range pf.Sections {
		if s.Type != elf.SHT_NOBITS && s.FileSize > 0 {
			fIvs = append(fIvs, iv{s.Offset, s.Offset + s.FileSize, s.Name})
		}
	}
	for _, r := range fIvs {
		if r.end > uint64(len(patched)) {
			t.Fatalf("%s: %s [0x%x,0x%x) exceeds file size 0x%x", ctx, r.label, r.start, r.end, len(patched))
		}
	}
	slices.SortFunc(fIvs, func(a, b iv) int { return cmp.Compare(a.start, b.start) })
	for i := 1; i < len(fIvs); i++ {
		if fIvs[i].start < fIvs[i-1].end {
			t.Fatalf("%s: file overlap: %s [0x%x,0x%x) vs %s [0x%x,0x%x)",
				ctx, fIvs[i-1].label, fIvs[i-1].start, fIvs[i-1].end, fIvs[i].label, fIvs[i].start, fIvs[i].end)
		}
	}
}

func genRandomOpts(rng *rand.Rand, step int) patchOptions {
	var opts patchOptions
	switch rng.IntN(5) {
	case 0: // short or empty rpath
		s := ""
		if rng.IntN(3) != 0 {
			s = fmt.Sprintf("/r/%d", step)
		}
		opts.setRpath = &s
		opts.forceRpath = rng.IntN(2) == 0
	case 1: // growing rpath
		s := fmt.Sprintf("/opt/datadog/%02d/%s", step, strings.Repeat("x", (step+1)*12))
		opts.setRpath = &s
		opts.forceRpath = rng.IntN(2) == 0
	case 2: // add-needed
		opts.addNeeded = []string{fmt.Sprintf("libgen%d.so.%d", rng.IntN(4), step%2)}
	case 3: // set-soname
		sn := fmt.Sprintf("libsoname_%02d_%s.so", step, strings.Repeat("s", step*4))
		opts.setSoname = &sn
	case 4: // combined
		s := fmt.Sprintf("/combined/%02d/%s", step, strings.Repeat("c", step*8))
		opts.setRpath = &s
		opts.forceRpath = rng.IntN(2) == 0
		opts.addNeeded = []string{fmt.Sprintf("libcombo%d.so", step%3)}
	}
	return opts
}

func TestPropertyRandomELFSequences(t *testing.T) {
	const seed uint64 = 0x5eed2026
	rng := rand.New(rand.NewPCG(seed, 0xcafe))

	for trial := 0; trial < 500; trial++ {
		sp := genRandomSpec(rng)
		orig, model := buildRandomELF(t, rng, sp)
		cur := orig
		origLoads := 2 // RX + RW

		steps := 1 + rng.IntN(12)
		rpathSet := !sp.initBothRpath && !sp.tailMerged
		for step := 0; step < steps; step++ {
			opts := genRandomOpts(rng, step)
			ctx := fmt.Sprintf("seed=0x%x trial=%d step=%d spec=%+v opts=%+v", seed, trial, step, sp, opts)

			next, err := patchELF(cur, opts)
			if err != nil {
				// Only ET_EXEC with unmovable .text right after PHT should ever fail closed.
				if sp.typ == elf.ET_EXEC && sp.phtMode == phtTightText {
					break
				}
				t.Fatalf("%s: unexpected patchELF error: %v", ctx, err)
			}
			if opts.setRpath != nil {
				rpathSet = true
			}
			model.apply(opts)
			assertELFInvariants(t, ctx, orig, next, model, rpathSet)
			cur = next
		}

		// Bounded PT_LOAD growth across the entire sequence.
		pf, err := elf.NewFile(bytes.NewReader(cur))
		if err != nil {
			t.Fatalf("trial=%d: parse final: %v", trial, err)
		}
		finalLoads := 0
		for _, p := range pf.Progs {
			if p.Type == elf.PT_LOAD {
				finalLoads++
			}
		}
		pf.Close()
		if finalLoads > origLoads+1 {
			t.Fatalf("trial=%d (spec=%+v): PT_LOAD count grew from %d to %d (want <= %d)",
				trial, sp, origLoads, finalLoads, origLoads+1)
		}

		// Idempotence: re-applying the current non-empty rpath hits in-place fast path
		// (unless the rpath shares bytes with a verneed/symbol string).
		if rpathSet && model.rpath != "" && !(sp.verneedShared && strings.HasSuffix(model.rpath, "GLIBC_2.34")) {
			same := model.rpath
			idem, err := patchELF(cur, patchOptions{setRpath: &same, forceRpath: model.isRpath})
			if err != nil {
				t.Fatalf("trial=%d: idempotent --set-rpath failed: %v", trial, err)
			}
			if len(idem) != len(cur) {
				t.Errorf("trial=%d: idempotent --set-rpath did not use in-place fast path (len %d -> %d)", trial, len(cur), len(idem))
			}
			assertELFInvariants(t, fmt.Sprintf("trial=%d idempotent", trial), orig, idem, model, true)
		}
	}
}

func TestPropertyCorruptELFNeverPanics(t *testing.T) {
	const seed uint64 = 0xbad0e1f
	rng := rand.New(rand.NewPCG(seed, 0xdead))
	base64 := buildSyntheticELF(t, elf.ELFCLASS64, elf.ET_EXEC, "/orig/rpath", false, false)
	base32 := buildSyntheticELF(t, elf.ELFCLASS32, elf.ET_DYN, "/orig/rpath", true, false)

	for trial := 0; trial < 500; trial++ {
		base := base64
		if trial%2 == 1 {
			base = base32
		}
		buf := append([]byte(nil), base...)
		switch rng.IntN(4) {
		case 0: // arbitrary truncation
			buf = buf[:rng.IntN(len(buf))]
		case 1: // random byte flips in headers/tables
			for k := 0; k < 1+rng.IntN(8); k++ {
				pos := rng.IntN(len(buf))
				buf[pos] = byte(rng.IntN(256))
			}
		case 2: // extreme uint64/uint32 values in header/shdr/phdr fields
			extremes := []uint64{0, 1, 0xffffffff, 0xfffffffffffffff0, ^uint64(0)}
			val := extremes[rng.IntN(len(extremes))]
			if len(buf) >= 8 {
				pos := rng.IntN(len(buf) - 7)
				binary.LittleEndian.PutUint64(buf[pos:pos+8], val)
			}
		case 3: // truncate to random length after corrupting header fields
			if len(buf) >= 64 {
				pos := rng.IntN(len(buf) - 7)
				binary.LittleEndian.PutUint64(buf[pos:pos+8], uint64(len(buf))+0x10000)
			}
			buf = buf[:rng.IntN(len(buf))]
		}

		func() {
			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("trial=%d panicked on corrupt ELF (len=%d): %v", trial, len(buf), r)
				}
			}()
			_, _ = needsRpath(buf)
			opts := genRandomOpts(rng, trial%5)
			_, _ = patchELF(buf, opts)
		}()
	}
}
