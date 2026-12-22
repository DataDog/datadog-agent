// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package main

import (
	"bytes"
	"cmp"
	"debug/elf"
	"errors"
	"fmt"
	"slices"
	"strings"
)

const ptGNUProperty elf.ProgType = 0x6474e553

var (
	dynAddrTags = map[elf.DynTag]bool{
		elf.DT_STRTAB: true, elf.DT_SYMTAB: true, elf.DT_HASH: true, elf.DT_GNU_HASH: true,
		elf.DT_RELA: true, elf.DT_REL: true, elf.DT_JMPREL: true,
		elf.DT_VERSYM: true, elf.DT_VERNEED: true, elf.DT_VERDEF: true,
	}
	dynStrTags = map[elf.DynTag]bool{
		elf.DT_NEEDED: true, elf.DT_SONAME: true, elf.DT_RPATH: true,
		elf.DT_RUNPATH: true, elf.DT_AUXILIARY: true, elf.DT_FILTER: true,
	}
)

type patchOptions struct {
	setRpath   *string
	forceRpath bool
	addNeeded  []string
	setSoname  *string
}

type placedSec struct {
	idx  int
	data []byte
	size uint64
}

func alignUp(v, align uint64) uint64 {
	if align <= 1 {
		return v
	}
	return (v + align - 1) &^ (align - 1)
}

func pageSizeFor(m elf.Machine) uint64 {
	if m == elf.EM_AARCH64 || m == elf.EM_PPC64 || m == elf.EM_PPC {
		return 0x10000
	}
	return 0x1000
}

func cstring(buf []byte, off uint64) string {
	if off >= uint64(len(buf)) {
		return ""
	}
	if end := bytes.IndexByte(buf[off:], 0); end >= 0 {
		return string(buf[off : off+uint64(end)])
	}
	return string(buf[off:])
}

func isRpathEntry(e dynEntry) bool { return e.tag == elf.DT_RPATH || e.tag == elf.DT_RUNPATH }

func rpathTag(force bool) elf.DynTag {
	if force {
		return elf.DT_RPATH
	}
	return elf.DT_RUNPATH
}

func setDynTag(entries []dynEntry, tag elf.DynTag, val uint64) []dynEntry {
	for i := range entries {
		if entries[i].tag == tag {
			entries[i].val = val
			return entries
		}
	}
	return append(entries, dynEntry{tag, val})
}

func setPhdrSpan(ph *elf.ProgHeader, off, vaddr, sz uint64) {
	ph.Off, ph.Vaddr, ph.Paddr, ph.Filesz, ph.Memsz = off, vaddr, vaddr, sz, sz
}

func containsOff(ph elf.ProgHeader, off uint64) bool { return off >= ph.Off && off < ph.Off+ph.Filesz }

func sliceSection(data []byte, s elf.SectionHeader) ([]byte, error) {
	if s.Offset > uint64(len(data)) || s.FileSize > uint64(len(data))-s.Offset {
		return nil, fmt.Errorf("section %q [0x%x+0x%x] exceeds file size 0x%x", s.Name, s.Offset, s.FileSize, len(data))
	}
	return data[s.Offset : s.Offset+s.FileSize], nil
}

func canOverwriteDynstr(f *elf.File, dynstr []byte, entries []dynEntry, off uint64, oldLen, selfIdx int) bool {
	if off == 0 || off >= uint64(len(dynstr)) || dynstr[off-1] != 0 {
		return false
	}
	end := off + uint64(oldLen)
	for i, e := range entries {
		if i != selfIdx && dynStrTags[e.tag] && e.val >= off && e.val <= end {
			return false
		}
	}
	oldStr := string(dynstr[off:end])
	hasSuffix := func(s string) bool { return s != "" && strings.HasSuffix(oldStr, s) }

	syms, err := f.DynamicSymbols()
	if err != nil && !errors.Is(err, elf.ErrNoSymbols) {
		return false
	}
	for _, s := range syms {
		if hasSuffix(s.Name) || hasSuffix(s.Version) || hasSuffix(s.Library) {
			return false
		}
	}
	if vers, err := f.DynamicVersions(); err != nil {
		if !errors.Is(err, elf.ErrNoSymbols) || f.SectionByType(elf.SHT_GNU_VERDEF) != nil {
			return false
		}
	} else {
		for _, v := range vers {
			if hasSuffix(v.Name) || slices.ContainsFunc(v.Deps, hasSuffix) {
				return false
			}
		}
	}
	if needs, err := f.DynamicVersionNeeds(); err != nil {
		if !errors.Is(err, elf.ErrNoSymbols) || f.SectionByType(elf.SHT_GNU_VERNEED) != nil {
			return false
		}
	} else {
		for _, n := range needs {
			if hasSuffix(n.Name) || slices.ContainsFunc(n.Needs, func(d elf.DynamicVersionDep) bool { return hasSuffix(d.Dep) }) {
				return false
			}
		}
	}
	return true
}

func patchELF(data []byte, opts patchOptions) ([]byte, error) {
	out, err := patchELFInner(data, opts)
	if err != nil {
		return nil, err
	}
	if err := verifyPatchedELF(data, out, opts); err != nil {
		return nil, err
	}
	return out, nil
}

func patchELFInner(data []byte, opts patchOptions) ([]byte, error) {
	f, err := elf.NewFile(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if f.Data != elf.ELFDATA2LSB {
		return nil, fmt.Errorf("only little-endian ELF is supported")
	}
	if len(f.Sections) == 0 {
		return nil, fmt.Errorf("ELF file has no section headers")
	}
	meta, err := readELFMeta(f, data)
	if err != nil {
		return nil, err
	}
	nameOffs, err := readShdrNameOffs(data, meta, len(f.Sections))
	if err != nil {
		return nil, err
	}

	phdrs := make([]elf.ProgHeader, len(f.Progs))
	for i, p := range f.Progs {
		phdrs[i] = p.ProgHeader
	}
	shdrs := make([]elf.SectionHeader, len(f.Sections))
	for i, s := range f.Sections {
		shdrs[i] = s.SectionHeader
	}

	dynIdx := slices.IndexFunc(shdrs, func(s elf.SectionHeader) bool { return s.Type == elf.SHT_DYNAMIC })
	if dynIdx < 0 {
		return nil, fmt.Errorf("ELF file has no .dynamic section")
	}
	dynstrIdx := int(shdrs[dynIdx].Link)
	if dynstrIdx <= 0 || dynstrIdx >= len(shdrs) {
		return nil, fmt.Errorf("invalid .dynamic sh_link %d", dynstrIdx)
	}

	dynSec, dynstrSec := shdrs[dynIdx], shdrs[dynstrIdx]
	rawDyn, err := sliceSection(data, dynSec)
	if err != nil {
		return nil, err
	}
	dynstr, err := sliceSection(data, dynstrSec)
	if err != nil {
		return nil, err
	}
	entries := readDynEntries(rawDyn, meta.class)

	// In-place fast path when an existing DT_RPATH/DT_RUNPATH slot fits safely.
	if opts.setRpath != nil && *opts.setRpath != "" && len(opts.addNeeded) == 0 && opts.setSoname == nil &&
		uint64(len(entries)+1)*meta.dynEntSize() <= dynSec.FileSize {
		if idx := slices.IndexFunc(entries, isRpathEntry); idx >= 0 {
			newRpath, oldStr := *opts.setRpath, cstring(dynstr, entries[idx].val)
			if len(newRpath) <= len(oldStr) && canOverwriteDynstr(f, dynstr, entries, entries[idx].val, len(oldStr), idx) {
				out := append([]byte(nil), data...)
				off := dynstrSec.Offset + entries[idx].val
				copy(out[off:], newRpath)
				clear(out[off+uint64(len(newRpath)) : off+uint64(len(oldStr))])
				entries[idx].tag = rpathTag(opts.forceRpath)
				entries = append(entries[:idx+1], slices.DeleteFunc(entries[idx+1:], isRpathEntry)...)
				copy(out[dynSec.Offset:], encodeDynEntries(meta.class, entries, dynSec.FileSize))
				return out, nil
			}
		}
	}

	// General mutation path.
	newDynstr := append([]byte(nil), dynstr...)
	if len(newDynstr) == 0 || newDynstr[len(newDynstr)-1] != 0 {
		newDynstr = append(newDynstr, 0)
	}
	appendStr := func(s string) uint64 {
		off := uint64(len(newDynstr))
		newDynstr = append(append(newDynstr, s...), 0)
		return off
	}
	if opts.setSoname != nil {
		entries = setDynTag(entries, elf.DT_SONAME, appendStr(*opts.setSoname))
	}
	if len(opts.addNeeded) > 0 {
		existing := map[string]bool{}
		for _, e := range entries {
			if e.tag == elf.DT_NEEDED {
				existing[cstring(dynstr, e.val)] = true
			}
		}
		for _, lib := range opts.addNeeded {
			if !existing[lib] {
				existing[lib] = true
				entries = append(entries, dynEntry{elf.DT_NEEDED, appendStr(lib)})
			}
		}
	}
	if opts.setRpath != nil {
		entries = slices.DeleteFunc(entries, isRpathEntry)
		if *opts.setRpath != "" {
			entries = append(entries, dynEntry{rpathTag(opts.forceRpath), appendStr(*opts.setRpath)})
		}
	}

	var toPlace []placedSec
	if uint64(len(newDynstr)) > dynstrSec.FileSize {
		toPlace = append(toPlace, placedSec{dynstrIdx, newDynstr, uint64(len(newDynstr))})
	}
	if dynNeed := uint64(len(entries)+1) * meta.dynEntSize(); dynNeed > dynSec.FileSize {
		toPlace = append(toPlace, placedSec{dynIdx, nil, dynNeed})
	}
	if len(toPlace) == 0 {
		out := append([]byte(nil), data...)
		copy(out[dynSec.Offset:], encodeDynEntries(meta.class, entries, dynSec.FileSize))
		return out, nil
	}
	return placeAtEOF(data, meta, phdrs, shdrs, nameOffs, entries, dynIdx, dynstrIdx, toPlace)
}

func placeAtEOF(
	data []byte, meta elfMeta, phdrs []elf.ProgHeader, shdrs []elf.SectionHeader,
	nameOffs []uint32, entries []dynEntry, dynIdx, dynstrIdx int, toPlace []placedSec,
) ([]byte, error) {
	fileLen := uint64(len(data))
	if meta.phoff > fileLen || uint64(len(phdrs))*uint64(meta.phentsize) > fileLen-meta.phoff {
		return nil, fmt.Errorf("program header table [0x%x+%d*%d] exceeds file size 0x%x", meta.phoff, len(phdrs), meta.phentsize, fileLen)
	}
	pageSz := pageSizeFor(meta.machine)
	firstLoad, lastLoad := -1, -1
	var maxVaddrEnd, maxFileEnd uint64
	hasInterp := false
	for i, p := range phdrs {
		hasInterp = hasInterp || p.Type == elf.PT_INTERP
		if p.Type != elf.PT_LOAD {
			continue
		}
		if p.Off > fileLen || p.Filesz > fileLen-p.Off || p.Memsz > ^uint64(0)-p.Vaddr {
			return nil, fmt.Errorf("PT_LOAD[%d] bounds out of range", i)
		}
		if firstLoad < 0 {
			firstLoad = i
		}
		if p.Vaddr+p.Memsz >= maxVaddrEnd {
			maxVaddrEnd, lastLoad = p.Vaddr+p.Memsz, i
		}
		if p.Align > pageSz && p.Align&(p.Align-1) == 0 {
			pageSz = min(p.Align, 0x200000)
		}
		maxFileEnd = max(maxFileEnd, p.Off+p.Filesz)
	}
	if firstLoad < 0 {
		return nil, fmt.Errorf("ELF file has no PT_LOAD segments")
	}
	for _, s := range shdrs {
		if s.Type != elf.SHT_NOBITS && s.FileSize > 0 {
			if s.Offset > fileLen || s.FileSize > fileLen-s.Offset {
				return nil, fmt.Errorf("section %q [0x%x+0x%x] exceeds file size 0x%x", s.Name, s.Offset, s.FileSize, fileLen)
			}
			maxFileEnd = max(maxFileEnd, s.Offset+s.FileSize)
		}
	}

	last := phdrs[lastLoad]
	canExpand := last.Flags == (elf.PF_R|elf.PF_W) && last.Memsz == last.Filesz && last.Off+last.Filesz >= maxFileEnd

	var baseOff, baseVaddr, newPhtSize, newPhoff, newPhVaddr uint64
	var relocatePHT bool
	if canExpand {
		baseOff = alignUp(last.Off+last.Filesz, 16)
		baseVaddr = last.Vaddr + (baseOff - last.Off)
	} else {
		newPhtSize = uint64(len(phdrs)+1) * uint64(meta.phentsize)
		extras, reloc, err := resolvePHTGrowth(data, meta, phdrs, shdrs, firstLoad, newPhtSize, hasInterp, toPlace)
		if err != nil {
			return nil, err
		}
		toPlace, relocatePHT = append(toPlace, extras...), reloc
		baseOff = alignUp(maxFileEnd, 0x1000)
		baseVaddr = alignUp(maxVaddrEnd, pageSz) + (baseOff % pageSz)
	}

	curOff, curVaddr := baseOff, baseVaddr
	if relocatePHT {
		newPhoff, newPhVaddr = curOff, curVaddr
		step := alignUp(newPhtSize, 16)
		curOff, curVaddr = curOff+step, curVaddr+step
	}

	origPhdrs := slices.Clone(phdrs)
	seenNote := map[int]bool{}
	for _, p := range toPlace {
		s := &shdrs[p.idx]
		oldOff, oldAddr := s.Offset, s.Addr
		pad := alignUp(curOff, min(max(s.Addralign, 1), pageSz)) - curOff
		curOff, curVaddr = curOff+pad, curVaddr+pad
		s.Offset, s.Addr, s.Size, s.FileSize = curOff, curVaddr, p.size, p.size

		if p.idx == dynstrIdx {
			entries = setDynTag(entries, elf.DT_STRTAB, curVaddr)
			entries = setDynTag(entries, elf.DT_STRSZ, p.size)
		} else if oldAddr != 0 {
			for j := range entries {
				if dynAddrTags[entries[j].tag] && entries[j].val == oldAddr {
					entries[j].val = curVaddr
				}
			}
		}
		for j, oph := range origPhdrs {
			if (p.idx == dynIdx && oph.Type == elf.PT_DYNAMIC) || (oph.Type == elf.PT_INTERP && oph.Off == oldOff) {
				setPhdrSpan(&phdrs[j], curOff, curVaddr, p.size)
			} else if (oph.Type == elf.PT_NOTE || oph.Type == ptGNUProperty) && containsOff(oph, oldOff) {
				if !seenNote[j] {
					seenNote[j] = true
					setPhdrSpan(&phdrs[j], curOff, curVaddr, p.size)
				} else {
					sz := curOff + p.size - phdrs[j].Off
					phdrs[j].Filesz, phdrs[j].Memsz = sz, sz
				}
			}
		}
		curOff, curVaddr = curOff+p.size, curVaddr+p.size
	}

	if canExpand {
		phdrs[lastLoad].Filesz, phdrs[lastLoad].Memsz = curOff-phdrs[lastLoad].Off, curVaddr-phdrs[lastLoad].Vaddr
	} else {
		phdrs = append(phdrs, elf.ProgHeader{
			Type: elf.PT_LOAD, Flags: elf.PF_R | elf.PF_W,
			Off: baseOff, Vaddr: baseVaddr, Paddr: baseVaddr,
			Filesz: curOff - baseOff, Memsz: curVaddr - baseVaddr, Align: pageSz,
		})
		if relocatePHT {
			meta.phoff = newPhoff
		}
		for i := range phdrs {
			if phdrs[i].Type == elf.PT_PHDR {
				if relocatePHT {
					setPhdrSpan(&phdrs[i], newPhoff, newPhVaddr, newPhtSize)
				} else {
					phdrs[i].Filesz, phdrs[i].Memsz = newPhtSize, newPhtSize
				}
			}
		}
	}

	shoff := alignUp(curOff, 8)
	out := make([]byte, shoff+uint64(len(shdrs))*uint64(meta.shentsize))
	copy(out, data)
	for _, p := range toPlace {
		if p.idx != dynIdx {
			copy(out[shdrs[p.idx].Offset:], p.data)
		}
	}
	copy(out[shdrs[dynIdx].Offset:], encodeDynEntries(meta.class, entries, shdrs[dynIdx].Size))
	writePhdrs(out[meta.phoff:], meta.class, phdrs)
	writeShdrs(out[shoff:], meta.class, shdrs, nameOffs)
	updateELFHeader(out, meta.class, meta.phoff, shoff, uint16(len(phdrs)))
	return out, nil
}

func resolvePHTGrowth(
	data []byte, meta elfMeta, phdrs []elf.ProgHeader, shdrs []elf.SectionHeader,
	firstLoad int, newPhtSize uint64, hasInterp bool, existing []placedSec,
) ([]placedSec, bool, error) {
	phtStart, phtEnd := meta.phoff, meta.phoff+newPhtSize
	if load0 := phdrs[firstLoad]; phtEnd > load0.Off+load0.Filesz {
		if meta.typ == elf.ET_EXEC {
			return nil, false, fmt.Errorf("growing PHT to 0x%x exceeds LOAD 0 end 0x%x in ET_EXEC", phtEnd, load0.Off+load0.Filesz)
		}
		return nil, true, nil
	}

	overlap := map[int]bool{}
	for i, s := range shdrs {
		if s.Type != elf.SHT_NOBITS && s.FileSize > 0 && s.Offset < phtEnd && s.Offset+s.FileSize > phtStart {
			overlap[i] = true
		}
	}
	if len(overlap) == 0 {
		return nil, false, nil
	}
	if meta.typ == elf.ET_DYN && !hasInterp {
		return nil, true, nil
	}

	for _, ph := range phdrs {
		if ph.Type != elf.PT_NOTE && ph.Type != ptGNUProperty {
			continue
		}
		for i := range overlap {
			if containsOff(ph, shdrs[i].Offset) {
				for j, s := range shdrs {
					if s.Type != elf.SHT_NOBITS && s.FileSize > 0 && containsOff(ph, s.Offset) {
						overlap[j] = true
					}
				}
				break
			}
		}
	}

	var extras []placedSec
	for i, s := range shdrs {
		if !overlap[i] {
			continue
		}
		if s.Type == elf.SHT_PROGBITS && s.Name != ".interp" {
			if meta.typ == elf.ET_EXEC {
				return nil, false, fmt.Errorf("growing PHT collides with unmovable section %q in ET_EXEC", s.Name)
			}
			return nil, true, nil
		}
		if !slices.ContainsFunc(existing, func(p placedSec) bool { return p.idx == i }) {
			secData, err := sliceSection(data, s)
			if err != nil {
				return nil, false, err
			}
			extras = append(extras, placedSec{i, secData, s.FileSize})
		}
	}
	slices.SortFunc(extras, func(a, b placedSec) int {
		return cmp.Compare(shdrs[a.idx].Offset, shdrs[b.idx].Offset)
	})
	return extras, false, nil
}
