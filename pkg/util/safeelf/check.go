// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package safeelf

import (
	"bytes"
	"debug/elf" //nolint:depguard
	"encoding/binary"
	"errors"
	"io"
	"math"
)

const (
	// maxHeaders bounds the table of program headers and that of section
	// headers, which elf.NewFile reads whole. The headers of 131,072 sections
	// take 8 MiB. A 32-bit header counts as a 64-bit one, since elf.NewFile
	// builds as much for it.
	maxHeaders = 8 << 20

	// maxNames bounds the table of section names, which elf.NewFile reads whole,
	// and the names in all, which it copies.
	maxNames = 16 << 20
)

// A snapshot is a file whose parts that check read stay as it read them, so
// that elf.NewFile reads what check accepted while a process writes the file.
type snapshot struct {
	io.ReaderAt
	parts []part
}

// A part holds the bytes of a file at off.
type part struct {
	off  int64
	data []byte
}

// ReadAt reads from the first part that holds the bytes, or else from the file.
func (s *snapshot) ReadAt(b []byte, off int64) (int, error) {
	for _, p := range s.parts {
		if i := off - p.off; i >= 0 && int64(len(b)) <= int64(len(p.data))-i {
			return copy(b, p.data[i:]), nil
		}
	}
	return s.ReaderAt.ReadAt(b, off)
}

// read returns the n bytes at off and keeps them as a part. A byte that an
// earlier part holds has its value there.
func (s *snapshot) read(off, n uint64) ([]byte, error) {
	data, err := io.ReadAll(io.NewSectionReader(s.ReaderAt, int64(off), int64(n)))
	if err != nil {
		return nil, err
	}
	if uint64(len(data)) < n {
		return nil, io.ErrUnexpectedEOF
	}
	for _, p := range s.parts {
		if i := int64(off) - p.off; i >= 0 {
			copy(data, p.data[min(i, int64(len(p.data))):])
		} else {
			copy(data[min(-i, int64(len(data))):], p.data)
		}
	}
	s.parts = append(s.parts, part{int64(off), data})
	return data, nil
}

// header reads into h the header of the file.
func (s *snapshot) header(bo binary.ByteOrder, h any) error {
	b, err := s.read(0, uint64(binary.Size(h)))
	if err != nil {
		return err
	}
	_, err = binary.Decode(b, bo, h)
	return err
}

// check returns r with the headers and the section names that it read. It
// refuses a file whose headers or names are far larger than those of a linked
// file, or whose table of names is compressed.
func check(r io.ReaderAt) (*snapshot, error) {
	s := &snapshot{ReaderAt: r}
	ident, err := s.read(0, elf.EI_NIDENT)
	if err != nil {
		return nil, err
	}
	if string(ident[:len(elf.ELFMAG)]) != elf.ELFMAG {
		return s, nil
	}
	class32 := elf.Class(ident[elf.EI_CLASS]) == elf.ELFCLASS32
	var bo binary.ByteOrder = binary.LittleEndian
	if elf.Data(ident[elf.EI_DATA]) == elf.ELFDATA2MSB {
		bo = binary.BigEndian
	}

	var h elf.Header64
	sectionSize := uint64(binary.Size(elf.Section64{}))
	if class32 {
		sectionSize = uint64(binary.Size(elf.Section32{}))
		var h32 elf.Header32
		if err := s.header(bo, &h32); err != nil {
			return nil, err
		}
		h = elf.Header64{
			Shoff: uint64(h32.Shoff), Phentsize: h32.Phentsize, Phnum: h32.Phnum,
			Shentsize: h32.Shentsize, Shnum: h32.Shnum, Shstrndx: h32.Shstrndx,
		}
	} else if err := s.header(bo, &h); err != nil {
		return nil, err
	}
	section := func(b []byte) (sh elf.Section64, err error) {
		if !class32 {
			_, err = binary.Decode(b, bo, &sh)
			return sh, err
		}
		var sh32 elf.Section32
		_, err = binary.Decode(b, bo, &sh32)
		return elf.Section64{
			Flags: uint64(sh32.Flags), Off: uint64(sh32.Off), Size: uint64(sh32.Size), Link: sh32.Link, Info: sh32.Info,
		}, err
	}

	// The first section holds the numbers that do not fit in the header.
	phnum, shnum, shstrndx := uint64(h.Phnum), uint64(h.Shnum), uint64(h.Shstrndx)
	if h.Shoff != 0 && (shnum == 0 || phnum == math.MaxUint16) {
		b, err := s.read(h.Shoff, sectionSize)
		if err != nil {
			return nil, err
		}
		first, err := section(b)
		if err != nil {
			return nil, err
		}
		if shnum == 0 {
			shnum = first.Size
		}
		if phnum == math.MaxUint16 {
			phnum = uint64(first.Info)
		}
		if elf.SectionIndex(shstrndx) == elf.SHN_XINDEX {
			shstrndx = uint64(first.Link)
		}
	}
	size := uint64(h.Shentsize)
	prog64, section64 := uint64(binary.Size(elf.Prog64{})), uint64(binary.Size(elf.Section64{}))
	if phnum > maxHeaders/max(prog64, uint64(h.Phentsize)) || shnum > maxHeaders/max(section64, size) {
		return nil, errors.New("ELF headers too large")
	}
	if shstrndx == 0 || shstrndx >= shnum || size < sectionSize {
		return s, nil
	}

	headers, err := s.read(h.Shoff, shnum*size)
	if err != nil {
		return nil, err
	}
	names, err := section(headers[shstrndx*size:])
	if err != nil {
		return nil, err
	}
	if elf.SectionFlag(names.Flags)&elf.SHF_COMPRESSED != 0 {
		return nil, errors.New("compressed ELF section names")
	}
	if names.Size > maxNames {
		return nil, errors.New("ELF section names too large")
	}
	table, err := s.read(names.Off, names.Size)
	if err != nil {
		return nil, err
	}
	total := 0
	for ; len(headers) > 0; headers = headers[size:] {
		// The offset of its name begins the header of a section.
		n := -1
		if name := uint64(bo.Uint32(headers)); name < uint64(len(table)) {
			n = bytes.IndexByte(table[name:], 0)
		}
		if n < 0 {
			break // elf.NewFile refuses the file at this name
		}
		if total += n; total > maxNames {
			return nil, errors.New("ELF section names too large")
		}
	}
	return s, nil
}
