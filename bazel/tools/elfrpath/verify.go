// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package main

import (
	"bytes"
	"cmp"
	"debug/elf"
	"fmt"
	"slices"
)

// verifyPatchedELF re-parses the patched output and enforces all hard ELF
// invariants before elfrpath writes bytes to disk (fail-closed self-check).
func verifyPatchedELF(orig, patched []byte, opts patchOptions) error {
	of, err := elf.NewFile(bytes.NewReader(orig))
	if err != nil {
		return fmt.Errorf("verify: parse orig: %w", err)
	}
	defer of.Close()
	pf, err := elf.NewFile(bytes.NewReader(patched))
	if err != nil {
		return fmt.Errorf("verify: parse patched: %w", err)
	}
	defer pf.Close()
	meta, err := readELFMeta(pf, patched)
	if err != nil {
		return fmt.Errorf("verify: readELFMeta: %w", err)
	}

	if opts.setRpath != nil {
		rpaths, _ := pf.DynString(elf.DT_RPATH)
		runpaths, _ := pf.DynString(elf.DT_RUNPATH)
		switch {
		case *opts.setRpath == "":
			if len(rpaths) != 0 || len(runpaths) != 0 {
				return fmt.Errorf("verify: expected cleared rpath, got RPATH=%q RUNPATH=%q", rpaths, runpaths)
			}
		case opts.forceRpath:
			if len(rpaths) != 1 || rpaths[0] != *opts.setRpath || len(runpaths) != 0 {
				return fmt.Errorf("verify: got RPATH=%q RUNPATH=%q, want RPATH=[%s]", rpaths, runpaths, *opts.setRpath)
			}
		default:
			if len(runpaths) != 1 || runpaths[0] != *opts.setRpath || len(rpaths) != 0 {
				return fmt.Errorf("verify: got RPATH=%q RUNPATH=%q, want RUNPATH=[%s]", rpaths, runpaths, *opts.setRpath)
			}
		}
	}
	if opts.setSoname != nil {
		if sn, _ := pf.DynString(elf.DT_SONAME); len(sn) != 1 || sn[0] != *opts.setSoname {
			return fmt.Errorf("verify: DT_SONAME=%q, want [%s]", sn, *opts.setSoname)
		}
	}
	if len(opts.addNeeded) > 0 {
		needed, _ := pf.DynString(elf.DT_NEEDED)
		for _, lib := range opts.addNeeded {
			if !slices.Contains(needed, lib) {
				return fmt.Errorf("verify: missing DT_NEEDED %q", lib)
			}
		}
	}

	if len(pf.Progs) < len(of.Progs) {
		return fmt.Errorf("verify: phdr count shrunk (%d -> %d)", len(of.Progs), len(pf.Progs))
	}
	for i, op := range of.Progs {
		if pf.Progs[i].Type != op.Type {
			return fmt.Errorf("verify: phdr[%d] reordered (%v -> %v)", i, op.Type, pf.Progs[i].Type)
		}
	}

	origMinVaddr := ^uint64(0)
	origLoadCount := 0
	for _, p := range of.Progs {
		if p.Type == elf.PT_LOAD {
			origLoadCount++
			origMinVaddr = min(origMinVaddr, p.Vaddr)
		}
	}

	fileLen := uint64(len(patched))
	var loads []*elf.Prog
	var phdrProg, dynProg *elf.Prog
	for _, p := range pf.Progs {
		switch p.Type {
		case elf.PT_LOAD:
			loads = append(loads, p)
			if p.Vaddr < origMinVaddr {
				return fmt.Errorf("verify: PT_LOAD vaddr 0x%x < orig min 0x%x", p.Vaddr, origMinVaddr)
			}
			if p.Flags&(elf.PF_W|elf.PF_X) == (elf.PF_W | elf.PF_X) {
				return fmt.Errorf("verify: W+X PT_LOAD at 0x%x", p.Vaddr)
			}
			if p.Align > 1 && p.Off%p.Align != p.Vaddr%p.Align {
				return fmt.Errorf("verify: PT_LOAD misaligned (off=0x%x vaddr=0x%x align=0x%x)", p.Off, p.Vaddr, p.Align)
			}
			if p.Memsz < p.Filesz || p.Off > fileLen || p.Filesz > fileLen-p.Off {
				return fmt.Errorf("verify: PT_LOAD bounds invalid: %+v", p.ProgHeader)
			}
		case elf.PT_PHDR:
			phdrProg = p
		case elf.PT_DYNAMIC:
			dynProg = p
		}
	}
	if len(loads) == 0 {
		return fmt.Errorf("verify: missing PT_LOAD")
	}

	type span struct{ start, end uint64 }
	vSpans := make([]span, len(loads))
	for i, l := range loads {
		vSpans[i] = span{l.Vaddr, l.Vaddr + l.Memsz}
	}
	slices.SortFunc(vSpans, func(a, b span) int { return cmp.Compare(a.start, b.start) })
	for i := 1; i < len(vSpans); i++ {
		if vSpans[i].start < vSpans[i-1].end {
			return fmt.Errorf("verify: overlapping PT_LOAD vaddrs [0x%x,0x%x) and [0x%x,0x%x)",
				vSpans[i-1].start, vSpans[i-1].end, vSpans[i].start, vSpans[i].end)
		}
	}

	phtSize := uint64(len(pf.Progs)) * uint64(meta.phentsize)
	l0 := loads[0]
	if meta.phoff < l0.Off || meta.phoff+phtSize > l0.Off+l0.Filesz {
		return fmt.Errorf("verify: PHT [0x%x,0x%x) outside LOAD 0 [0x%x,0x%x)", meta.phoff, meta.phoff+phtSize, l0.Off, l0.Off+l0.Filesz)
	}
	if phdrProg != nil && (phdrProg.Vaddr < l0.Vaddr || phdrProg.Vaddr+phdrProg.Memsz > l0.Vaddr+l0.Memsz) {
		return fmt.Errorf("verify: PT_PHDR outside LOAD 0")
	}
	if dynProg != nil && !slices.ContainsFunc(loads, func(l *elf.Prog) bool {
		return l.Flags&elf.PF_W != 0 && l.Vaddr <= dynProg.Vaddr && l.Vaddr+l.Memsz >= dynProg.Vaddr+dynProg.Memsz
	}) {
		return fmt.Errorf("verify: PT_DYNAMIC [0x%x,0x%x) not covered by writable PT_LOAD", dynProg.Vaddr, dynProg.Vaddr+dynProg.Memsz)
	}

	// Any newly appended PT_LOAD must start directly at its first SHF_ALLOC
	// section (no unsectioned leading gap that triggers GNU BFD LMA shifts).
	if len(loads) > origLoadCount {
		added := loads[len(loads)-1]
		firstSecOff := ^uint64(0)
		for _, s := range pf.Sections {
			if s.Flags&elf.SHF_ALLOC != 0 && s.Type != elf.SHT_NOBITS && s.FileSize > 0 &&
				s.Offset >= added.Off && s.Offset < added.Off+added.Filesz {
				firstSecOff = min(firstSecOff, s.Offset)
			}
		}
		if firstSecOff != added.Off {
			return fmt.Errorf("verify: appended PT_LOAD at 0x%x has unsectioned leading gap (first section at 0x%x)", added.Off, firstSecOff)
		}
	}

	// SHF_COMPRESSED sections must retain both on-disk sh_size (FileSize) and
	// uncompressed Chdr.Size (Size).
	for i, os := range of.Sections {
		if os.Flags&elf.SHF_COMPRESSED == 0 {
			continue
		}
		if i >= len(pf.Sections) || pf.Sections[i].FileSize != os.FileSize || pf.Sections[i].Size != os.Size {
			return fmt.Errorf("verify: SHF_COMPRESSED section %q size corrupted", os.Name)
		}
	}

	shtSize := uint64(len(pf.Sections)) * uint64(meta.shentsize)
	fSpans := []span{
		{meta.phoff, meta.phoff + phtSize},
		{meta.shoff, meta.shoff + shtSize},
	}
	for _, s := range pf.Sections {
		if s.Type != elf.SHT_NOBITS && s.FileSize > 0 {
			if s.Offset > fileLen || s.FileSize > fileLen-s.Offset {
				return fmt.Errorf("verify: section %q exceeds file bounds", s.Name)
			}
			fSpans = append(fSpans, span{s.Offset, s.Offset + s.FileSize})
		}
	}
	slices.SortFunc(fSpans, func(a, b span) int { return cmp.Compare(a.start, b.start) })
	for i := 1; i < len(fSpans); i++ {
		if fSpans[i].start < fSpans[i-1].end {
			return fmt.Errorf("verify: overlapping file ranges [0x%x,0x%x) and [0x%x,0x%x)",
				fSpans[i-1].start, fSpans[i-1].end, fSpans[i].start, fSpans[i].end)
		}
	}
	return nil
}
