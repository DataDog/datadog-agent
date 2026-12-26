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
	"sort"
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
	d               *dwarf.Data
	// funcs are the STT_FUNC symbols, sorted by address.
	funcs []elf.Symbol
	pcln  *pclntab
}

// Open opens the executable of a running process at path, which may be a
// /proc/self/fd link to a descriptor the process passed. bias is its load
// bias, which the runtime reports: runtime addresses are file addresses plus
// bias.
func Open(path string, bias uint64) (_ *Binary, retErr error) {
	b, err := OpenFile(path)
	if err != nil {
		return nil, err
	}
	defer func() {
		if retErr != nil {
			_ = b.Close()
		}
	}()
	if b.f.Type != elf.ET_DYN && bias != 0 {
		return nil, fmt.Errorf("load bias %#x for a fixed-address executable", bias)
	}
	b.Bias = bias
	if b.Offsets, err = runtimeOffsets(b.d); err != nil {
		return nil, err
	}
	if a := asyncPreemptOff(b.d); a != 0 {
		b.AsyncPreemptOff = a + bias
	}
	return b, nil
}

// OpenFile opens an executable that is not running: runtime addresses are
// file addresses.
func OpenFile(path string) (*Binary, error) {
	f, err := elf.Open(path)
	if err != nil {
		return nil, err
	}
	d, err := f.DWARF()
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("no DWARF: %w", err)
	}
	b, err := newBinary(path, f, d)
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return b, nil
}

// Close closes the executable. Nothing read from it lazily (say, a
// function's code) can be read afterwards.
func (b *Binary) Close() error {
	return b.f.Close()
}

func newBinary(path string, f *elf.File, d *dwarf.Data) (*Binary, error) {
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
	return &Binary{Path: path, Arch: f.Machine, f: f, d: d, funcs: funcs, pcln: pcln}, nil
}

// File is the executable's ELF file.
func (b *Binary) File() *elf.File { return b.f }

func structMembers(d *dwarf.Data, names map[string]map[string]uint64) error {
	r := d.Reader()
	for {
		e, err := r.Next()
		if err != nil {
			return err
		}
		if e == nil {
			break
		}
		if e.Tag != dwarf.TagStructType {
			continue
		}
		name, _ := e.Val(dwarf.AttrName).(string)
		m, ok := names[name]
		if !ok || len(m) > 0 || !e.Children {
			if e.Children {
				r.SkipChildren()
			}
			continue
		}
		for {
			c, err := r.Next()
			if err != nil {
				return err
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
	}
	return nil
}

func runtimeOffsets(d *dwarf.Data) (Offsets, error) {
	want := map[string]map[string]uint64{
		"runtime.g":     {},
		"runtime.m":     {},
		"runtime.gobuf": {},
		"runtime.stack": {},
	}
	if err := structMembers(d, want); err != nil {
		return Offsets{}, err
	}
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
func asyncPreemptOff(d *dwarf.Data) uint64 {
	r := d.Reader()
	for {
		e, err := r.Next()
		if err != nil || e == nil {
			return 0
		}
		if e.Tag != dwarf.TagVariable {
			continue
		}
		if name, _ := e.Val(dwarf.AttrName).(string); name != "runtime.debug" {
			continue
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
}

// FuncAt returns the name of the function whose symbol contains the
// runtime address pc.
func (b *Binary) FuncAt(pc uint64) (string, error) {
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
	code, err := b.read(sym.Value, sym.Size)
	if err != nil {
		return nil, err
	}
	ft, err := b.pcln.funcTab(sym.Value)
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
		if s.Type == elf.SHT_PROGBITS && vaddr >= s.Addr && vaddr+size <= s.Addr+s.Size {
			buf := make([]byte, size)
			_, err := s.ReadAt(buf, int64(vaddr-s.Addr))
			return buf, err
		}
	}
	return nil, fmt.Errorf("address %#x not in any section", vaddr)
}
