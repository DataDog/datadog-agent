package binfo

import (
	"debug/elf"
	"encoding/binary"
	"errors"
	"fmt"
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

// unsafePoints decodes the PCDATA_UnsafePoint table of the function at file
// address vaddr from .gopclntab (Go 1.20+ layout). Addresses in the result
// are file addresses. A function without the table is all safe.
func unsafePoints(f *elf.File, vaddr uint64) ([]PCRange, error) {
	sec := f.Section(".gopclntab")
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
	quantum := uint64(tab[6])
	nfunc := int(le.Uint64(tab[8:]))
	textStart := le.Uint64(tab[24:])
	pctab := le.Uint64(tab[56:])
	pcln := le.Uint64(tab[64:])
	if textStart == 0 {
		// With external linking the field is filled in by a relocation, so
		// take the address from the runtime.text symbol instead.
		syms, err := f.Symbols()
		if err != nil {
			return nil, err
		}
		for _, s := range syms {
			if s.Name == "runtime.text" {
				textStart = s.Value
				break
			}
		}
		if textStart == 0 {
			return nil, errors.New("pclntab textStart unknown")
		}
	}
	if vaddr < textStart {
		return nil, errors.New("address below text start")
	}
	off := uint32(vaddr - textStart)

	// functab: nfunc+1 pairs of (entryoff, funcoff), sorted by entryoff.
	ft := tab[pcln:]
	lo, hi := 0, nfunc
	for lo < hi {
		m := (lo + hi) / 2
		if le.Uint32(ft[8*m:]) <= off {
			lo = m + 1
		} else {
			hi = m
		}
	}
	i := lo - 1
	if i < 0 || le.Uint32(ft[8*i:]) != off {
		return nil, fmt.Errorf("no function starting at %#x", vaddr)
	}
	fn := ft[le.Uint32(ft[8*i+4:]):]
	// _func: entryOff, nameOff, args, deferreturn, pcsp, pcfile, pcln,
	// npcdata, cuOffset, startLine (4 bytes each), funcID, flag, pad,
	// nfuncdata (1 byte each), then npcdata uint32 offsets into pctab.
	npcdata := le.Uint32(fn[28:])
	if npcdata <= pcdataUnsafePoint {
		return []PCRange{{vaddr, ^uint64(0), UnsafePointSafe}}, nil
	}
	tabOff := le.Uint32(fn[44+4*pcdataUnsafePoint:])
	if tabOff == 0 {
		return []PCRange{{vaddr, ^uint64(0), UnsafePointSafe}}, nil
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
			return out, nil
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
		out = append(out, PCRange{pc, next, val})
		pc = next
	}
}
