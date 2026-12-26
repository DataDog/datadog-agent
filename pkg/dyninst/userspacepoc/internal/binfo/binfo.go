// Package binfo extracts what the agent needs from the target's executable:
// the probed function's address and code, the runtime.g/runtime.m field
// offsets used by the trampolines, and the probed function's parameters.
package binfo

import (
	"debug/dwarf"
	"debug/elf"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"slices"
	"sort"
	"strings"
)

// Offsets are byte offsets inside runtime structures.
type Offsets struct {
	GM, MG0, GSchedSP, GStackHi, GGoid, MProcid uint64
	GStackLo, MCurg, MGsignal                   uint64
}

// Func describes the probed function.
type Func struct {
	Name string
	Addr uint64 // Runtime address (bias applied).
	Code []byte // Bytes from the file.
	// UnsafePoints is the function's PCDATA_UnsafePoint table, at runtime
	// addresses.
	UnsafePoints []PCRange
	// DeferReturn is the runtime address of the function's "CALL
	// runtime.deferreturn", where a recovered panic resumes it, or 0.
	DeferReturn uint64
	// Flag is the runtime's abi.FuncFlag of the function.
	Flag uint8
}

// The bits of Func.Flag (abi.FuncFlag).
const (
	FuncFlagTopFrame = 1 << 0
	FuncFlagSPWrite  = 1 << 1
	FuncFlagAsm      = 1 << 2
)

// Binary is the target's executable.
type Binary struct {
	Path    string
	Arch    elf.Machine
	Bias    uint64
	Offsets Offsets
	// AsyncPreemptOff is the runtime address of the int32
	// runtime.debug.asyncpreemptoff (GODEBUG=asyncpreemptoff), or 0 if the
	// DWARF does not describe it.
	AsyncPreemptOff uint64
	f               *elf.File
	file            *os.File
	// funcs are the STT_FUNC symbols, sorted by address.
	funcs []elf.Symbol
	pcln  *pclntab
}

// Open opens the executable of a running process at path, which may be a
// /proc/self/fd link to a descriptor the process passed. bias is its load
// bias, which the runtime reports: runtime addresses are file addresses plus
// bias.
func Open(path string, bias uint64) (*Binary, error) {
	b, err := OpenFile(path)
	if err != nil {
		return nil, err
	}
	// Also on a panic, which the caller may recover from.
	ok := false
	defer func() {
		if !ok {
			_ = b.Close()
		}
	}()
	// The DWARF is read for the runtime's offsets only, and not kept.
	d, err := b.f.DWARF()
	if err != nil {
		return nil, fmt.Errorf("no DWARF: %w", err)
	}
	if err := b.ReadRuntime(d, bias); err != nil {
		return nil, err
	}
	ok = true
	return b, nil
}

// ReadRuntime makes an executable opened with OpenFile that of a running
// process, loaded with the given bias, reading the runtime's offsets from its
// DWARF d.
func (b *Binary) ReadRuntime(d *dwarf.Data, bias uint64) error {
	if b.f.Type != elf.ET_DYN && bias != 0 {
		return fmt.Errorf("load bias %#x for a fixed-address executable", bias)
	}
	rt, err := readRuntimeDWARF(d)
	if err != nil {
		return err
	}
	if b.Offsets, err = runtimeOffsets(rt.structs); err != nil {
		return err
	}
	b.Bias = bias
	if a := asyncPreemptOff(d, rt.debug); a != 0 {
		b.AsyncPreemptOff = a + bias
	}
	return nil
}

// OpenFile opens an executable as not running: runtime addresses are file
// addresses, and Offsets and AsyncPreemptOff are unset, until ReadRuntime. It
// reads no DWARF.
func OpenFile(path string) (*Binary, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			_ = file.Close()
		}
	}()
	st, err := file.Stat()
	if err != nil {
		return nil, err
	}
	f, err := elf.NewFile(file)
	if err != nil {
		return nil, err
	}
	if err := checkSizes(f, st.Size()); err != nil {
		return nil, err
	}
	b, err := newBinary(path, f)
	if err != nil {
		return nil, err
	}
	b.file = file
	ok = true
	return b, nil
}

// Check refuses the executable at path as OpenFile does, for a reader of
// the file other than this package (one that extracts its symbols, say).
func Check(path string) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	st, err := file.Stat()
	if err != nil {
		return err
	}
	f, err := elf.NewFile(file)
	if err != nil {
		return err
	}
	return checkSizes(f, st.Size())
}

// The limits on what the agent reads from an executable, which is the
// target's: a section's size is what the agent allocates to read it, and the
// file's size bounds nothing, as the file may be sparse. MaxDWARF is the most
// DWARF, decompressed, and MaxDWARFRatio the most a compressed section may
// grow when decompressed. MaxTables is the most the symbol table, its
// strings and the pclntab may hold in all, which the agent reads onto its
// heap, and MaxFuncSize the largest function whose code it reads.
var (
	MaxDWARF      uint64 = 4 << 30
	MaxDWARFRatio uint64 = 32
	MaxTables     uint64 = 2 << 30
	MaxFuncSize   uint64 = 64 << 20
)

// checkSizes refuses an executable that would make the agent read past the
// limits above or past the end of the file, or that has a symbol table or
// pclntab with no bytes in the file or compressed (the parser reads them as
// stored).
func checkSizes(f *elf.File, fileSize int64) error {
	var dwarfSize uint64
	for _, s := range f.Sections {
		if s.Type == elf.SHT_NOBITS || s.Type == elf.SHT_NULL {
			continue
		}
		if s.Offset > uint64(fileSize) || s.FileSize > uint64(fileSize)-s.Offset {
			return fmt.Errorf("section %s is past the end of the file", s.Name)
		}
		zdebug := strings.HasPrefix(s.Name, ".zdebug_")
		if strings.HasPrefix(s.Name, ".debug_") || zdebug {
			size := s.Size
			if zdebug {
				// The size is in the section's own header ("ZLIB" and a
				// big-endian size), which debug/elf reads only when it
				// opens the section.
				var h [12]byte
				if _, err := s.ReadAt(h[:], 0); err == nil && string(h[:4]) == "ZLIB" {
					size = binary.BigEndian.Uint64(h[4:])
				}
			}
			compressed := zdebug || s.Flags&elf.SHF_COMPRESSED != 0
			if compressed && size/MaxDWARFRatio > s.FileSize {
				return fmt.Errorf("section %s decompresses from %d bytes to %d",
					s.Name, s.FileSize, size)
			}
			if size > MaxDWARF-dwarfSize {
				return fmt.Errorf("more than %d bytes of DWARF", MaxDWARF)
			}
			dwarfSize += size
		}
	}
	var tables []*elf.Section
	for _, n := range []string{".gopclntab", ".data.rel.ro.gopclntab"} {
		if s := f.Section(n); s != nil {
			tables = append(tables, s)
		}
	}
	for _, s := range f.Sections {
		if s.Type == elf.SHT_SYMTAB {
			tables = append(tables, s)
			if int(s.Link) < len(f.Sections) {
				tables = append(tables, f.Sections[s.Link])
			}
		}
	}
	var tablesSize uint64
	for _, s := range tables {
		if s.Type == elf.SHT_NOBITS {
			return fmt.Errorf("section %s has no bytes in the file", s.Name)
		}
		if s.Flags&elf.SHF_COMPRESSED != 0 {
			return fmt.Errorf("section %s is compressed", s.Name)
		}
		if s.Size > MaxTables-tablesSize {
			return fmt.Errorf("more than %d bytes of symbols and pclntab", MaxTables)
		}
		tablesSize += s.Size
	}
	return nil
}

// Close closes the executable. Nothing read from it lazily (say, a
// function's code) can be read afterwards.
func (b *Binary) Close() error {
	return errors.Join(b.f.Close(), b.file.Close())
}

func newBinary(path string, f *elf.File) (*Binary, error) {
	syms, err := f.Symbols()
	if err != nil {
		return nil, err
	}
	pcln, err := loadPclntab(f, syms)
	if err != nil {
		return nil, err
	}
	var funcs []elf.Symbol
	for _, s := range syms {
		if elf.ST_TYPE(s.Info) == elf.STT_FUNC {
			funcs = append(funcs, s)
		}
	}
	sort.Slice(funcs, func(i, j int) bool { return funcs[i].Value < funcs[j].Value })
	return &Binary{Path: path, Arch: f.Machine, f: f, funcs: funcs, pcln: pcln}, nil
}

// File is the executable's ELF file.
func (b *Binary) File() *elf.File { return b.f }

// runtimeStructs are the runtime's structs whose members Offsets needs.
var runtimeStructs = []string{
	"runtime.g", "runtime.m", "runtime.gobuf", "runtime.stack",
}

// runtimeDWARF is what Open reads from the DWARF: the members' offsets of
// runtimeStructs, and the entry of the variable runtime.debug (nil if the
// DWARF has none).
type runtimeDWARF struct {
	structs map[string]map[string]uint64
	debug   *dwarf.Entry
}

func (rt *runtimeDWARF) complete() bool {
	return len(rt.structs) == len(runtimeStructs) && rt.debug != nil
}

// readRuntimeDWARF finds the runtime's structs and runtime.debug. The Go
// linker puts them in the compile units of package runtime, so it reads
// those units only, and stops once it found everything: other units are
// most of the DWARF of a large program. If something is missing, which
// another layout of the DWARF could cause, it reads every unit.
func readRuntimeDWARF(d *dwarf.Data) (runtimeDWARF, error) {
	rt, err := scanRuntimeDWARF(d, true /* runtimeOnly */)
	if err != nil || rt.complete() {
		return rt, err
	}
	return scanRuntimeDWARF(d, false /* runtimeOnly */)
}

func scanRuntimeDWARF(d *dwarf.Data, runtimeOnly bool) (runtimeDWARF, error) {
	rt := runtimeDWARF{structs: map[string]map[string]uint64{}}
	r := d.Reader()
	for !rt.complete() {
		e, err := r.Next()
		if err != nil {
			return rt, err
		}
		if e == nil {
			break
		}
		name, _ := e.Val(dwarf.AttrName).(string)
		switch {
		case e.Tag == dwarf.TagCompileUnit:
			if runtimeOnly && name != "runtime" {
				r.SkipChildren()
			}
			continue
		case e.Tag == dwarf.TagVariable && name == "runtime.debug":
			rt.debug = e
		case e.Tag == dwarf.TagStructType && e.Children &&
			slices.Contains(runtimeStructs, name) && rt.structs[name] == nil:
			m := map[string]uint64{}
			for {
				c, err := r.Next()
				if err != nil {
					return rt, err
				}
				if c == nil || c.Tag == 0 {
					break
				}
				if c.Tag == dwarf.TagMember {
					mn, _ := c.Val(dwarf.AttrName).(string)
					off, _ := c.Val(dwarf.AttrDataMemberLoc).(int64)
					m[mn] = uint64(off)
				}
				if c.Children {
					r.SkipChildren()
				}
			}
			rt.structs[name] = m
			continue
		}
		if e.Children {
			r.SkipChildren()
		}
	}
	return rt, nil
}

func runtimeOffsets(want map[string]map[string]uint64) (Offsets, error) {
	get := func(s, f string) (uint64, error) {
		v, ok := want[s][f]
		if !ok {
			return 0, fmt.Errorf("%s.%s not found in DWARF", s, f)
		}
		return v, nil
	}
	var o Offsets
	var errs []error
	must := func(s, f string) uint64 {
		v, err := get(s, f)
		errs = append(errs, err)
		return v
	}
	o.GM = must("runtime.g", "m")
	o.MG0 = must("runtime.m", "g0")
	o.GSchedSP = must("runtime.g", "sched") + must("runtime.gobuf", "sp")
	o.GStackHi = must("runtime.g", "stack") + must("runtime.stack", "hi")
	o.GGoid = must("runtime.g", "goid")
	o.MProcid = must("runtime.m", "procid")
	o.GStackLo = must("runtime.g", "stack") + must("runtime.stack", "lo")
	o.MCurg = must("runtime.m", "curg")
	o.MGsignal = must("runtime.m", "gsignal")
	return o, errors.Join(errs...)
}

// asyncPreemptOff returns the file address of runtime.debug.asyncpreemptoff,
// from the DWARF entry of the variable runtime.debug, or 0.
func asyncPreemptOff(d *dwarf.Data, e *dwarf.Entry) uint64 {
	if e == nil {
		return 0
	}
	// Go describes a global's location as DW_OP_addr and its address.
	loc, _ := e.Val(dwarf.AttrLocation).([]byte)
	toff, ok := e.Val(dwarf.AttrType).(dwarf.Offset)
	if len(loc) != 9 || loc[0] != 0x03 || !ok {
		return 0
	}
	t, err := d.Type(toff)
	if err != nil {
		return 0
	}
	st, ok := t.(*dwarf.StructType)
	if !ok {
		return 0
	}
	for _, f := range st.Field {
		if f.Name == "asyncpreemptoff" && f.Type.Size() == 4 {
			return binary.LittleEndian.Uint64(loc[1:]) + uint64(f.ByteOffset)
		}
	}
	return 0
}

// FuncAt returns the name of the function whose symbol contains the
// runtime address pc.
func (b *Binary) FuncAt(pc uint64) (string, error) {
	if pc < b.Bias {
		return "", fmt.Errorf("%#x is below the load bias %#x", pc, b.Bias)
	}
	v := pc - b.Bias
	last := sort.Search(len(b.funcs), func(i int) bool { return b.funcs[i].Value > v }) - 1
	for i := last; i >= 0 && b.funcs[i].Value == b.funcs[last].Value; i-- {
		if v < b.funcs[i].Value+b.funcs[i].Size {
			return b.funcs[i].Name, nil
		}
	}
	return "", fmt.Errorf("no function contains %#x", pc)
}

// LookupFuncCode finds a function by symbol name.
func (b *Binary) LookupFuncCode(name string) (*Func, error) {
	var sym *elf.Symbol
	for i := range b.funcs {
		if b.funcs[i].Name == name {
			sym = &b.funcs[i]
			break
		}
	}
	if sym == nil {
		return nil, fmt.Errorf("symbol %q not found", name)
	}
	return b.funcFromSym(sym)
}

// Funcs are the executable's function symbols, sorted by address.
func (b *Binary) Funcs() []elf.Symbol { return b.funcs }

// FuncCode is LookupFuncCode for a symbol from Funcs.
func (b *Binary) FuncCode(sym *elf.Symbol) (*Func, error) {
	return b.funcFromSym(sym)
}

func (b *Binary) funcFromSym(sym *elf.Symbol) (*Func, error) {
	name := sym.Name
	if sym.Size > MaxFuncSize {
		return nil, fmt.Errorf("function %s is %d bytes, more than %d",
			name, sym.Size, MaxFuncSize)
	}
	code, err := b.read(sym.Value, sym.Size)
	if err != nil {
		return nil, err
	}
	ft, err := b.pcln.funcTab(sym.Value, sym.Size)
	if err != nil {
		return nil, fmt.Errorf("pclntab: %w", err)
	}
	ups := ft.unsafePoints
	var deferReturn uint64
	if ft.deferReturn != 0 {
		deferReturn = ft.deferReturn + b.Bias
	}
	for i := range ups {
		ups[i].Start += b.Bias
		if ups[i].End != ^uint64(0) {
			ups[i].End += b.Bias
		}
	}
	return &Func{Name: name, Addr: sym.Value + b.Bias, Code: code,
		UnsafePoints: ups, DeferReturn: deferReturn, Flag: ft.flag}, nil
}

func (b *Binary) read(vaddr, size uint64) ([]byte, error) {
	for _, s := range b.f.Sections {
		if s.Type == elf.SHT_PROGBITS && vaddr >= s.Addr && size <= s.Size &&
			vaddr-s.Addr <= s.Size-size {
			buf := make([]byte, size)
			_, err := s.ReadAt(buf, int64(vaddr-s.Addr))
			return buf, err
		}
	}
	return nil, fmt.Errorf("address %#x not in any section", vaddr)
}
