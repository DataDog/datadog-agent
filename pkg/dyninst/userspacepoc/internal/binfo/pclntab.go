package binfo

import (
	"debug/elf"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"runtime"
)

// PCDATA_UnsafePoint values (internal/abi).
const (
	UnsafePointSafe           = -1
	UnsafePointUnsafe         = -2
	UnsafePointRestart1       = -3
	UnsafePointRestart2       = -4
	UnsafePointRestartAtEntry = -5
)

// PCRange is a run of PCs [Start, End) with one PCDATA value.
type PCRange struct {
	Start, End uint64
	Value      int32
}

const pcdataUnsafePoint = 0

// funcTab is what .gopclntab says about one function.
type funcTab struct {
	// unsafePoints is the PCDATA_UnsafePoint table, at file addresses. A
	// function without the table is all safe.
	unsafePoints []PCRange
	// deferReturn is the file address of the function's "CALL
	// runtime.deferreturn", where a recovered panic resumes the function,
	// or 0 if it has none.
	deferReturn uint64
	// flag is the _func field of the same name (abi.FuncFlag).
	flag uint8
}

// pclntab is a binary's .gopclntab (Go 1.20+ layout, 64-bit).
type pclntab struct {
	tab                []byte
	quantum, textStart uint64
	nfunc              int
	pctab, pcln        uint64
}

func loadPclntab(f *elf.File, syms []elf.Symbol) (*pclntab, error) {
	sec := f.Section(".gopclntab")
	if sec == nil {
		// Linkers before Go 1.26 name it so in PIE executables.
		sec = f.Section(".data.rel.ro.gopclntab")
	}
	if sec == nil {
		return nil, errors.New("no .gopclntab section")
	}
	tab, err := sec.Data()
	if err != nil {
		return nil, err
	}
	le := binary.LittleEndian
	if len(tab) < 72 || le.Uint32(tab) != 0xfffffff1 || tab[7] != 8 {
		return nil, errors.New("unsupported pclntab (need Go 1.20+, 64-bit)")
	}
	t := &pclntab{
		tab:       tab,
		quantum:   uint64(tab[6]),
		nfunc:     int(le.Uint64(tab[8:])),
		textStart: le.Uint64(tab[24:]),
		pctab:     le.Uint64(tab[56:]),
		pcln:      le.Uint64(tab[64:]),
	}
	if t.textStart == 0 {
		// With external linking the field is filled in by a relocation, so
		// take the address from the runtime.text symbol instead.
		for _, s := range syms {
			if s.Name == "runtime.text" {
				t.textStart = s.Value
				break
			}
		}
		if t.textStart == 0 {
			return nil, errors.New("pclntab textStart unknown")
		}
	}
	return t, nil
}

// funcTab reads the table of the function at file address vaddr, of size
// bytes. The table is the target's: an offset in it that points past its
// end is an error.
func (t *pclntab) funcTab(vaddr, size uint64) (_ *funcTab, retErr error) {
	defer func() {
		if r := recover(); r != nil {
			if _, ok := r.(runtime.Error); !ok {
				panic(r)
			}
			retErr = fmt.Errorf("malformed pclntab: %v", r)
		}
	}()
	le := binary.LittleEndian
	tab, quantum, textStart, nfunc := t.tab, t.quantum, t.textStart, t.nfunc
	pctab, pcln := t.pctab, t.pcln
	if vaddr < textStart || vaddr-textStart > math.MaxUint32 {
		return nil, fmt.Errorf("%#x is not within 4 GiB above the text start", vaddr)
	}
	off := uint32(vaddr - textStart)

	// functab: nfunc+1 pairs of (entryoff, funcoff), sorted by entryoff.
	ftab := tab[pcln:]
	lo, hi := 0, nfunc
	for lo < hi {
		m := (lo + hi) / 2
		if le.Uint32(ftab[8*m:]) <= off {
			lo = m + 1
		} else {
			hi = m
		}
	}
	i := lo - 1
	if i < 0 || le.Uint32(ftab[8*i:]) != off {
		return nil, fmt.Errorf("no function starting at %#x", vaddr)
	}
	fn := ftab[le.Uint32(ftab[8*i+4:]):]
	// _func: entryOff, nameOff, args, deferreturn, pcsp, pcfile, pcln,
	// npcdata, cuOffset, startLine (4 bytes each), funcID, flag, pad,
	// nfuncdata (1 byte each), then npcdata uint32 offsets into pctab.
	ft := &funcTab{flag: fn[41]}
	if dr := le.Uint32(fn[12:]); dr != 0 {
		ft.deferReturn = vaddr + uint64(dr)
	}
	allSafe := []PCRange{{vaddr, ^uint64(0), UnsafePointSafe}}
	npcdata := le.Uint32(fn[28:])
	if npcdata <= pcdataUnsafePoint {
		ft.unsafePoints = allSafe
		return ft, nil
	}
	tabOff := le.Uint32(fn[44+4*pcdataUnsafePoint:])
	if tabOff == 0 {
		ft.unsafePoints = allSafe
		return ft, nil
	}
	p := tab[pctab+uint64(tabOff):]
	var out []PCRange
	pc, val := vaddr, int32(-1)
	for first := true; ; first = false {
		uv, n := binary.Uvarint(p)
		if n <= 0 {
			return nil, errors.New("bad pcvalue table")
		}
		p = p[n:]
		if uv == 0 && !first {
			ft.unsafePoints = out
			return ft, nil
		}
		if uv&1 != 0 {
			val += int32(^(uv >> 1))
		} else {
			val += int32(uv >> 1)
		}
		pd, n := binary.Uvarint(p)
		if n <= 0 {
			return nil, errors.New("bad pcvalue table")
		}
		p = p[n:]
		next := pc + pd*quantum
		// A table has a range per change of value, which takes code: one
		// with more ranges than the function has bytes is corrupt, and the
		// table is the target's.
		if uint64(len(out)) > size {
			return nil, errors.New("pcvalue table longer than its function")
		}
		out = append(out, PCRange{pc, next, val})
		pc = next
	}
}
