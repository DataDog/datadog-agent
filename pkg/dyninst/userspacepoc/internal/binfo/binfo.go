// Package binfo extracts what the agent needs from the target's executable:
// the probed function's address and code, the runtime.g/runtime.m field
// offsets used by the trampolines, and the probed function's parameters.
package binfo

import (
	"bufio"
	"debug/dwarf"
	"debug/elf"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// Offsets are byte offsets inside runtime structures.
type Offsets struct {
	GM, MG0, GSchedSP, GStackHi, GGoid, MProcid uint64
	GStackLo, MCurg                             uint64
}

// ParamKind classifies a parameter for capture.
type ParamKind int

// Supported parameter kinds.
const (
	ParamInt ParamKind = iota
	ParamString
	ParamFloat
)

// Param is one parameter of the probed function.
type Param struct {
	Name string
	Kind ParamKind
	// Regs are ABIInternal register indices: integer registers, or float
	// registers for ParamFloat.
	Regs []int
}

// Func describes the probed function.
type Func struct {
	Name   string
	Addr   uint64 // Runtime address (bias applied).
	Code   []byte // Bytes from the file.
	Params []Param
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
	f       *elf.File
	d       *dwarf.Data
	// funcs are the STT_FUNC symbols, sorted by address.
	funcs []elf.Symbol
	pcln  *pclntab
}

// Open opens /proc/<pid>/exe and computes the load bias from
// /proc/<pid>/maps.
func Open(pid int) (*Binary, error) {
	exe := fmt.Sprintf("/proc/%d/exe", pid)
	path, err := os.Readlink(exe)
	if err != nil {
		return nil, err
	}
	f, err := elf.Open(exe)
	if err != nil {
		return nil, err
	}
	d, err := f.DWARF()
	if err != nil {
		return nil, fmt.Errorf("no DWARF: %w", err)
	}
	b, err := newBinary(path, f, d)
	if err != nil {
		return nil, err
	}
	if f.Type == elf.ET_DYN {
		if b.Bias, err = loadBias(pid, path, f); err != nil {
			return nil, err
		}
	}
	if b.Offsets, err = runtimeOffsets(d); err != nil {
		return nil, err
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
		return nil, fmt.Errorf("no DWARF: %w", err)
	}
	return newBinary(path, f, d)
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

func loadBias(pid int, path string, f *elf.File) (uint64, error) {
	var minVaddr uint64 = ^uint64(0)
	for _, p := range f.Progs {
		if p.Type == elf.PT_LOAD && p.Vaddr < minVaddr {
			minVaddr = p.Vaddr
		}
	}
	mf, err := os.Open(fmt.Sprintf("/proc/%d/maps", pid))
	if err != nil {
		return 0, err
	}
	defer mf.Close()
	sc := bufio.NewScanner(mf)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 6 || filepath.Clean(fields[5]) != path {
			continue
		}
		if off, _ := strconv.ParseUint(fields[2], 16, 64); off != 0 {
			continue
		}
		start, _ := strconv.ParseUint(strings.Split(fields[0], "-")[0], 16, 64)
		return start - (minVaddr &^ 0xfff), nil
	}
	return 0, errors.New("executable mapping not found")
}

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
	return o, errors.Join(errs...)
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

// LookupFunc finds a function by symbol name and reads its parameters.
func (b *Binary) LookupFunc(name string) (*Func, error) {
	return b.lookupFunc(name, true /* withParams */)
}

// LookupFuncCode is LookupFunc without the parameters.
func (b *Binary) LookupFuncCode(name string) (*Func, error) {
	return b.lookupFunc(name, false /* withParams */)
}

func (b *Binary) lookupFunc(name string, withParams bool) (*Func, error) {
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
	return b.funcFromSym(sym, withParams)
}

// Funcs are the executable's function symbols, sorted by address.
func (b *Binary) Funcs() []elf.Symbol { return b.funcs }

// FuncCode is LookupFuncCode for a symbol from Funcs.
func (b *Binary) FuncCode(sym *elf.Symbol) (*Func, error) {
	return b.funcFromSym(sym, false /* withParams */)
}

func (b *Binary) funcFromSym(sym *elf.Symbol, withParams bool) (*Func, error) {
	name := sym.Name
	code, err := b.read(sym.Value, sym.Size)
	if err != nil {
		return nil, err
	}
	var params []Param
	if withParams {
		params, err = b.params(name)
		if err != nil {
			return nil, err
		}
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
	return &Func{Name: name, Addr: sym.Value + b.Bias, Code: code, Params: params,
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

func (b *Binary) maxRegs() (ints, floats int) {
	if b.Arch == elf.EM_AARCH64 {
		return 16, 16
	}
	return 9, 15
}

// params assigns ABIInternal registers to the function's inputs. Only
// integers, bools, pointers, strings and float64s are supported; any other
// type (float32, complex, structs other than string, arrays) is an error,
// since assigning registers past it would require the full ABI algorithm.
func (b *Binary) params(fn string) ([]Param, error) {
	r := b.d.Reader()
	for {
		e, err := r.Next()
		if err != nil {
			return nil, err
		}
		if e == nil {
			return nil, fmt.Errorf("subprogram %q not in DWARF", fn)
		}
		if e.Tag != dwarf.TagSubprogram {
			if e.Children && e.Tag != dwarf.TagCompileUnit {
				r.SkipChildren()
			}
			continue
		}
		if n, _ := e.Val(dwarf.AttrName).(string); n != fn {
			if e.Children {
				r.SkipChildren()
			}
			continue
		}
		var out []Param
		next, nextF := 0, 0
		maxInt, maxFloat := b.maxRegs()
		for {
			c, err := r.Next()
			if err != nil {
				return nil, err
			}
			if c == nil || c.Tag == 0 {
				return out, nil
			}
			if c.Children {
				r.SkipChildren()
			}
			if c.Tag != dwarf.TagFormalParameter {
				continue
			}
			if isRet, _ := c.Val(dwarf.AttrVarParam).(bool); isRet {
				continue
			}
			name, _ := c.Val(dwarf.AttrName).(string)
			toff, _ := c.Val(dwarf.AttrType).(dwarf.Offset)
			t, err := b.d.Type(toff)
			if err != nil {
				return nil, err
			}
			p := Param{Name: name}
			switch tt := t.(type) {
			case *dwarf.IntType, *dwarf.UintType, *dwarf.BoolType, *dwarf.PtrType:
				p.Kind, p.Regs = ParamInt, []int{next}
				next++
			case *dwarf.FloatType:
				if tt.ByteSize != 8 {
					return nil, fmt.Errorf("param %s: unsupported type %s", name, t)
				}
				p.Kind, p.Regs = ParamFloat, []int{nextF}
				nextF++
			case *dwarf.StructType:
				if tt.StructName != "string" {
					return nil, fmt.Errorf("param %s: unsupported type %s", name, t)
				}
				p.Kind, p.Regs = ParamString, []int{next, next + 1}
				next += 2
			default:
				return nil, fmt.Errorf("param %s: unsupported type %s", name, t)
			}
			if next > maxInt || nextF > maxFloat {
				return nil, fmt.Errorf("param %s: passed on the stack", name)
			}
			out = append(out, p)
		}
	}
}
