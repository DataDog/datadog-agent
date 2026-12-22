// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package main

import (
	"debug/elf"
	"encoding/binary"
	"fmt"
)

type elfMeta struct {
	class                elf.Class
	typ                  elf.Type
	machine              elf.Machine
	phoff, shoff         uint64
	phentsize, shentsize uint16
}

type dynEntry struct {
	tag elf.DynTag
	val uint64
}

func (m elfMeta) dynEntSize() uint64 {
	if m.class == elf.ELFCLASS32 {
		return 8
	}
	return 16
}

func readELFMeta(f *elf.File, data []byte) (elfMeta, error) {
	m := elfMeta{class: f.Class, typ: f.Type, machine: f.Machine}
	switch f.Class {
	case elf.ELFCLASS64:
		var h elf.Header64
		if _, err := binary.Decode(data, binary.LittleEndian, &h); err != nil {
			return m, err
		}
		m.phoff, m.shoff, m.phentsize, m.shentsize = h.Phoff, h.Shoff, h.Phentsize, h.Shentsize
	case elf.ELFCLASS32:
		var h elf.Header32
		if _, err := binary.Decode(data, binary.LittleEndian, &h); err != nil {
			return m, err
		}
		m.phoff, m.shoff, m.phentsize, m.shentsize = uint64(h.Phoff), uint64(h.Shoff), h.Phentsize, h.Shentsize
	default:
		return m, fmt.Errorf("unsupported ELF class: %v", f.Class)
	}
	return m, nil
}

func updateELFHeader(dst []byte, class elf.Class, phoff, shoff uint64, phnum uint16) {
	if class == elf.ELFCLASS32 {
		var h elf.Header32
		_, _ = binary.Decode(dst, binary.LittleEndian, &h)
		h.Phoff, h.Shoff, h.Phnum = uint32(phoff), uint32(shoff), phnum
		_, _ = binary.Encode(dst, binary.LittleEndian, h)
		return
	}
	var h elf.Header64
	_, _ = binary.Decode(dst, binary.LittleEndian, &h)
	h.Phoff, h.Shoff, h.Phnum = phoff, shoff, phnum
	_, _ = binary.Encode(dst, binary.LittleEndian, h)
}

func writePhdrs(dst []byte, class elf.Class, phdrs []elf.ProgHeader) {
	for _, p := range phdrs {
		var v any = elf.Prog64{Type: uint32(p.Type), Flags: uint32(p.Flags), Off: p.Off, Vaddr: p.Vaddr, Paddr: p.Paddr, Filesz: p.Filesz, Memsz: p.Memsz, Align: p.Align}
		if class == elf.ELFCLASS32 {
			v = elf.Prog32{Type: uint32(p.Type), Off: uint32(p.Off), Vaddr: uint32(p.Vaddr), Paddr: uint32(p.Paddr), Filesz: uint32(p.Filesz), Memsz: uint32(p.Memsz), Flags: uint32(p.Flags), Align: uint32(p.Align)}
		}
		n, _ := binary.Encode(dst, binary.LittleEndian, v)
		dst = dst[n:]
	}
}

func writeShdrs(dst []byte, class elf.Class, shdrs []elf.SectionHeader, nameOffs []uint32) {
	for i, s := range shdrs {
		sz := s.FileSize
		if s.Type == elf.SHT_NOBITS {
			sz = s.Size
		}
		var v any = elf.Section64{Name: nameOffs[i], Type: uint32(s.Type), Flags: uint64(s.Flags), Addr: s.Addr, Off: s.Offset, Size: sz, Link: s.Link, Info: s.Info, Addralign: s.Addralign, Entsize: s.Entsize}
		if class == elf.ELFCLASS32 {
			v = elf.Section32{Name: nameOffs[i], Type: uint32(s.Type), Flags: uint32(s.Flags), Addr: uint32(s.Addr), Off: uint32(s.Offset), Size: uint32(sz), Link: s.Link, Info: s.Info, Addralign: uint32(s.Addralign), Entsize: uint32(s.Entsize)}
		}
		n, _ := binary.Encode(dst, binary.LittleEndian, v)
		dst = dst[n:]
	}
}

func readShdrNameOffs(data []byte, m elfMeta, count int) ([]uint32, error) {
	if m.shoff > uint64(len(data)) || uint64(count)*uint64(m.shentsize) > uint64(len(data))-m.shoff {
		return nil, fmt.Errorf("section header table [0x%x+%d*%d] exceeds file size 0x%x", m.shoff, count, m.shentsize, len(data))
	}
	offs := make([]uint32, count)
	for i := range offs {
		pos := m.shoff + uint64(i)*uint64(m.shentsize)
		if uint64(len(data))-pos < 4 {
			return nil, fmt.Errorf("section header %d out of bounds", i)
		}
		offs[i] = binary.LittleEndian.Uint32(data[pos : pos+4])
	}
	return offs, nil
}

func readDynEntries(raw []byte, class elf.Class) []dynEntry {
	var entries []dynEntry
	for len(raw) > 0 {
		var (
			n   int
			err error
			e   dynEntry
		)
		if class == elf.ELFCLASS32 {
			var d elf.Dyn32
			n, err = binary.Decode(raw, binary.LittleEndian, &d)
			e = dynEntry{elf.DynTag(d.Tag), uint64(d.Val)}
		} else {
			var d elf.Dyn64
			n, err = binary.Decode(raw, binary.LittleEndian, &d)
			e = dynEntry{elf.DynTag(d.Tag), d.Val}
		}
		if err != nil || e.tag == elf.DT_NULL {
			break
		}
		entries, raw = append(entries, e), raw[n:]
	}
	return entries
}

func encodeDynEntries(class elf.Class, entries []dynEntry, totalBytes uint64) []byte {
	out := make([]byte, totalBytes)
	dst := out
	for _, e := range entries {
		var v any = elf.Dyn64{Tag: int64(e.tag), Val: e.val}
		if class == elf.ELFCLASS32 {
			v = elf.Dyn32{Tag: int32(e.tag), Val: uint32(e.val)}
		}
		n, _ := binary.Encode(dst, binary.LittleEndian, v)
		dst = dst[n:]
	}
	return out
}
