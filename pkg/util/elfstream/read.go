// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package elfstream

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"

	"github.com/DataDog/datadog-agent/pkg/util/safeelf"
)

// readByteOrder checks the identification bytes, which precede any
// byte-order-dependent field.
func readByteOrder(input io.ReaderAt) (binary.ByteOrder, error) {
	var identification [safeelf.EI_NIDENT]byte
	if err := readFull(input, identification[:], 0); err != nil {
		return nil, fmt.Errorf("read ELF identification: %w", err)
	}
	if string(identification[:4]) != safeelf.ELFMAG {
		return nil, errors.New("not an ELF file")
	}
	switch safeelf.Class(identification[safeelf.EI_CLASS]) {
	case safeelf.ELFCLASS64:
	case safeelf.ELFCLASS32:
		return nil, unsupported("32-bit ELF")
	default:
		return nil, errors.New("invalid ELF class")
	}
	// EV_CURRENT is the only version ELF defines.
	if identification[safeelf.EI_VERSION] != byte(safeelf.EV_CURRENT) {
		return nil, errors.New("invalid ELF identification version")
	}
	switch safeelf.Data(identification[safeelf.EI_DATA]) {
	case safeelf.ELFDATA2LSB:
		return binary.LittleEndian, nil
	case safeelf.ELFDATA2MSB:
		return binary.BigEndian, nil
	default:
		return nil, errors.New("invalid ELF byte order")
	}
}

// readELF64 reads the ELF header and the section and program header tables.
// Every read is bounded by size, so truncated tables fail as read errors.
func readELF64(ctx context.Context, input io.ReaderAt, inputSize int64) (*ELFStream, error) {
	s := &ELFStream{input: io.NewSectionReader(input, 0, inputSize)}
	if err := s.readHeader(); err != nil {
		return nil, err
	}
	if err := s.readSections(ctx, inputSize); err != nil {
		return nil, err
	}
	hdr := &s.elfHeader
	s.programHeaders = make([]safeelf.Prog64, hdr.Phnum)
	if len(s.programHeaders) != 0 {
		if err := readTable(s.input, s.byteOrder, hdr.Phoff, s.programHeaders); err != nil {
			return nil, fmt.Errorf("read program headers: %w", err)
		}
	}
	return s, nil
}

func (s *ELFStream) readHeader() error {
	byteOrder, err := readByteOrder(s.input)
	if err != nil {
		return err
	}
	s.byteOrder = byteOrder
	if err := readTable(s.input, byteOrder, 0, &s.elfHeader); err != nil {
		return fmt.Errorf("read ELF header: %w", err)
	}

	hdr := &s.elfHeader
	if hdr.Version != uint32(safeelf.EV_CURRENT) {
		return fmt.Errorf("invalid ELF version %d", hdr.Version)
	}
	// Only linked executables and shared objects have the address layout this
	// writer preserves; relocatable objects are not supported.
	if safeelf.Type(hdr.Type) != safeelf.ET_EXEC && safeelf.Type(hdr.Type) != safeelf.ET_DYN {
		return unsupported("ELF type %d", hdr.Type)
	}
	// Tables are decoded with fixed ELF64 record sizes: smaller records can't
	// hold the ELF64 fields; larger ones are valid but not handled.
	if hdr.Ehsize < ehdrSize || hdr.Shentsize < shdrSize || (hdr.Phnum != 0 && hdr.Phentsize < phdrSize) {
		return errors.New("ELF header entry sizes are too small")
	}
	if hdr.Ehsize != ehdrSize || hdr.Shentsize != shdrSize || (hdr.Phnum != 0 && hdr.Phentsize != phdrSize) {
		return unsupported("ELF header entry sizes")
	}
	// Extended section/program numbering is not implemented.
	if hdr.Shnum == 0 || hdr.Shnum >= uint16(safeelf.SHN_LORESERVE) || hdr.Phnum == math.MaxUint16 {
		return unsupported("missing or extended section/program numbering")
	}
	if hdr.Shstrndx == 0 || hdr.Shstrndx >= hdr.Shnum {
		return errors.New("invalid ELF section name table index")
	}
	return nil
}

// readSections reads every section header and name, including for sections
// whose bytes will be omitted: output keeps every slot so indices stay valid.
func (s *ELFStream) readSections(ctx context.Context, inputSize int64) error {
	hdr := &s.elfHeader
	sectionHeaders := make([]safeelf.Section64, hdr.Shnum)
	if err := readTable(s.input, s.byteOrder, hdr.Shoff, sectionHeaders); err != nil {
		return fmt.Errorf("read section headers: %w", err)
	}
	// Slot zero must be the reserved null section. Without extended numbering,
	// rejected above, its other fields are meaningless; post-link tools can leave
	// stale values there, so write it zeroed.
	if safeelf.SectionType(sectionHeaders[0].Type) != safeelf.SHT_NULL {
		return errors.New("invalid ELF null section")
	}
	sectionHeaders[0] = safeelf.Section64{}
	nameTableHeader := sectionHeaders[hdr.Shstrndx]
	if safeelf.SectionType(nameTableHeader.Type) != safeelf.SHT_STRTAB || nameTableHeader.Flags&uint64(safeelf.SHF_COMPRESSED) != 0 || nameTableHeader.Size == 0 {
		return errors.New("invalid ELF section name table")
	}
	// Bound the allocation before reading the table.
	if !withinInput(nameTableHeader.Off, nameTableHeader.Size, inputSize) {
		return fmt.Errorf("read section name table: %w", io.ErrUnexpectedEOF)
	}
	if nameTableHeader.Size > maxSectionNames {
		return unsupported("section name table of %d bytes exceeds %d", nameTableHeader.Size, maxSectionNames)
	}
	nameTable := make([]byte, int(nameTableHeader.Size))
	if err := readFull(s.input, nameTable, nameTableHeader.Off); err != nil {
		return fmt.Errorf("read section name table: %w", err)
	}
	if nameTable[0] != 0 {
		return errors.New("invalid ELF section name table")
	}
	nameTableText := string(nameTable)
	s.inputSectionNames = nameTable
	s.sections = make([]outputSection, len(sectionHeaders))
	for i, sectionHeader := range sectionHeaders {
		if err := ctx.Err(); err != nil {
			return err
		}
		if uint64(sectionHeader.Name) >= uint64(len(nameTable)) {
			return fmt.Errorf("invalid section %d name", i)
		}
		// Scan at most maxSectionNameLen+1 bytes, even when sections share a long name.
		name := nameTableText[int(sectionHeader.Name):]
		name = name[:min(len(name), maxSectionNameLen+1)]
		nameLen := strings.IndexByte(name, 0)
		if nameLen < 0 && len(name) > maxSectionNameLen {
			return unsupported("section %d name exceeds %d bytes", i, maxSectionNameLen)
		}
		if nameLen < 0 {
			return fmt.Errorf("invalid section %d name", i)
		}
		name = name[:nameLen]
		s.sections[i] = outputSection{header: sectionHeader, name: name, inputOffset: sectionHeader.Off}
	}
	return nil
}

// checkRetainedSections validates the sections Write will copy, after
// replacements: links name an input section, alignment is a power of two, bytes
// are inside the input, and compressed sections hold a compression header.
// Metadata of omitted sections is deliberately not checked.
func (s *ELFStream) checkRetainedSections(inputSize int64) error {
	for i := range s.sections {
		sec := &s.sections[i]
		if sec.typ() == safeelf.SHT_NOBITS {
			continue
		}
		// Links must target input slots; replacement sections have none.
		if sec.header.Link >= uint32(s.elfHeader.Shnum) {
			return fmt.Errorf("invalid retained section %d link", i)
		}
		// Layout rounds offsets with (pos+a-1) &^ (a-1), which needs a power of
		// two; the ELF spec requires it too. 0 and 1 mean no alignment.
		if align := sec.header.Addralign; align != 0 && align&(align-1) != 0 {
			return fmt.Errorf("invalid retained section %d alignment", i)
		}
		// Fail on a known truncation before the upload starts.
		if sec.inputSize != 0 && !withinInput(sec.inputOffset, sec.inputSize, inputSize) {
			return fmt.Errorf("section %d is outside the input", i)
		}
		// Compressed contents are copied as is; only the header must fit.
		compressed := sec.header.Flags&uint64(safeelf.SHF_COMPRESSED) != 0
		if compressed && sec.header.Size < chdrSize {
			return fmt.Errorf("invalid compression header in section %d", i)
		}
		// Symbol tables are arrays of 24-byte entries starting with the null
		// symbol, and Info (the first global) is within the table.
		if isSymbolTable(sec.typ()) && !compressed && !validSymbolTable(sec.header) {
			return fmt.Errorf("invalid symbol table %d layout", i)
		}
	}
	return nil
}

func validSymbolTable(header safeelf.Section64) bool {
	return header.Entsize == symSize && header.Size >= symSize && header.Size%symSize == 0 &&
		uint64(header.Info) <= header.Size/symSize
}

// readFull reads len(p) bytes at off. A full read is success even with io.EOF;
// a short one is io.ErrUnexpectedEOF.
func readFull(input io.ReaderAt, p []byte, off uint64) error {
	_, err := io.ReadFull(io.NewSectionReader(input, int64(off), int64(len(p))), p)
	if errors.Is(err, io.EOF) {
		return io.ErrUnexpectedEOF
	}
	return err
}

// readTable decodes data at off, failing like readFull.
func readTable(input io.ReaderAt, byteOrder binary.ByteOrder, off uint64, data any) error {
	err := binary.Read(io.NewSectionReader(input, int64(off), int64(binary.Size(data))), byteOrder, data)
	if errors.Is(err, io.EOF) {
		return io.ErrUnexpectedEOF
	}
	return err
}

func withinInput(offset, length uint64, inputSize int64) bool {
	return inputSize >= 0 && offset <= uint64(inputSize) && length <= uint64(inputSize)-offset
}
