// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2024-present Datadog, Inc.

//nolint:revive
package safeelf

import "debug/elf" //nolint:depguard

type Prog = elf.Prog
type Symbol = elf.Symbol
type SymType = elf.SymType
type SymBind = elf.SymBind
type Section = elf.Section
type SectionHeader = elf.SectionHeader
type SectionType = elf.SectionType
type SectionIndex = elf.SectionIndex
type SectionFlag = elf.SectionFlag
type Machine = elf.Machine
type Class = elf.Class
type Data = elf.Data
type Type = elf.Type
type Header64 = elf.Header64
type Section64 = elf.Section64
type Prog64 = elf.Prog64
type Sym64 = elf.Sym64

var ErrNoSymbols = elf.ErrNoSymbols

const SHF_ALLOC = elf.SHF_ALLOC
const SHF_EXECINSTR = elf.SHF_EXECINSTR

const SHT_NULL = elf.SHT_NULL
const SHT_STRTAB = elf.SHT_STRTAB
const SHT_SYMTAB = elf.SHT_SYMTAB
const SHT_DYNSYM = elf.SHT_DYNSYM
const SHT_NOTE = elf.SHT_NOTE
const SHT_REL = elf.SHT_REL
const SHT_RELA = elf.SHT_RELA //nolint:misspell
const SHT_HASH = elf.SHT_HASH
const SHT_DYNAMIC = elf.SHT_DYNAMIC
const SHT_GNU_HASH = elf.SHT_GNU_HASH
const SHT_GNU_VERDEF = elf.SHT_GNU_VERDEF
const SHT_GNU_VERNEED = elf.SHT_GNU_VERNEED
const SHT_GNU_VERSYM = elf.SHT_GNU_VERSYM

const ET_EXEC = elf.ET_EXEC
const ET_DYN = elf.ET_DYN

const PT_LOAD = elf.PT_LOAD
const PT_TLS = elf.PT_TLS
const PT_NULL = elf.PT_NULL
const PT_INTERP = elf.PT_INTERP
const PT_PHDR = elf.PT_PHDR

const EM_X86_64 = elf.EM_X86_64
const EM_AARCH64 = elf.EM_AARCH64

const Sym32Size = elf.Sym32Size
const Sym64Size = elf.Sym64Size

const ELFCLASS32 = elf.ELFCLASS32
const ELFCLASS64 = elf.ELFCLASS64

const ELFMAG = elf.ELFMAG
const ELFDATA2LSB = elf.ELFDATA2LSB
const ELFDATA2MSB = elf.ELFDATA2MSB
const EI_CLASS = elf.EI_CLASS
const EI_DATA = elf.EI_DATA
const EI_VERSION = elf.EI_VERSION
const EI_NIDENT = elf.EI_NIDENT
const EV_CURRENT = elf.EV_CURRENT

const PF_X = elf.PF_X
const PF_W = elf.PF_W
const PF_R = elf.PF_R

const STB_GLOBAL = elf.STB_GLOBAL
const STB_WEAK = elf.STB_WEAK
const STT_OBJECT = elf.STT_OBJECT
const STT_SECTION = elf.STT_SECTION
const STT_FUNC = elf.STT_FUNC
const STT_FILE = elf.STT_FILE
const SHN_UNDEF = elf.SHN_UNDEF
const SHF_WRITE = elf.SHF_WRITE
const SHT_NOBITS = elf.SHT_NOBITS
const SHT_PROGBITS = elf.SHT_PROGBITS
const SHN_ABS = elf.SHN_ABS
const SHN_COMMON = elf.SHN_COMMON
const SHN_LORESERVE = elf.SHN_LORESERVE

const SHF_COMPRESSED = elf.SHF_COMPRESSED
const SHF_MERGE = elf.SHF_MERGE
const SHF_STRINGS = elf.SHF_STRINGS

func ST_TYPE(info uint8) SymType { return elf.ST_TYPE(info) }
func ST_BIND(info uint8) SymBind { return elf.ST_BIND(info) }
