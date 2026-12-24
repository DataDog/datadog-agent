package plan

import (
	"encoding/binary"
	"fmt"

	"golang.org/x/arch/x86/x86asm"
)

// Reg names a register whose value the prologue stores.
type Reg uint32

// Registers the prologue emulation tracks; the values match the runtime's
// enum dynpoc_fx_reg.
const (
	RegFP Reg = 1 // rbp / x29.
	RegLR Reg = 2 // x30.
	// RegGPR + n is general register n (arm64, n < 29).
	RegGPR Reg = 0x100
)

// maxStores is the most stores the runtime replays (DYNPOC_MAX_FX_STORES).
const maxStores = 8

// Store is a prologue store: [entry SP + SPOff] = Reg (as of the handler
// point).
type Store struct {
	SPOff int32
	Reg   Reg
}

// Effects is what the instructions between the handler point and an
// injection PC do to the frame state, relative to the SP at the handler
// point (the function's entry SP: the stack-bound check does not move SP).
type Effects struct {
	SPDelta int32
	FPSet   bool
	FPOff   int32 // FP = entry SP + FPOff, if FPSet.
	Stores  []Store
}

// HandlerPC is the PC whose register state the handler observes: the end of
// the amd64 region (after the stack-bound check), or the displaced arm64
// instruction (also after the check).
func (p *Plan) HandlerPC(amd64 bool) uint64 {
	if amd64 {
		return p.Site + uint64(p.Len)
	}
	return p.Site
}

// PrologueAMD64 emulates the frame setup from from to to in code, which
// starts at addr. It accepts only the instructions the Go compiler emits
// there: PUSHQ BP; MOVQ SP, BP; SUBQ/ADDQ $n, SP; MOVQ BP, n(SP);
// LEAQ n(SP), BP.
func PrologueAMD64(addr uint64, code []byte, from, to uint64) (*Effects, error) {
	if from < addr || to < from || to > addr+uint64(len(code)) {
		return nil, fmt.Errorf("bad range [%#x, %#x)", from, to)
	}
	e := &Effects{}
	sp := int32(0)
	for pc := from; pc < to; {
		inst, err := x86asm.Decode(code[pc-addr:], 64)
		if err != nil {
			return nil, fmt.Errorf("decode at %#x: %w", pc, err)
		}
		bad := func() error {
			return fmt.Errorf("unsupported prologue instruction at %#x: %v", pc, inst)
		}
		switch {
		case inst.Op == x86asm.PUSH && inst.Args[0] == x86asm.RBP:
			sp -= 8
			e.Stores = append(e.Stores, Store{SPOff: sp, Reg: RegFP})
		case inst.Op == x86asm.MOV && inst.Args[0] == x86asm.RBP && inst.Args[1] == x86asm.RSP:
			e.FPSet, e.FPOff = true, sp
		case (inst.Op == x86asm.SUB || inst.Op == x86asm.ADD) && inst.Args[0] == x86asm.RSP:
			imm, ok := inst.Args[1].(x86asm.Imm)
			if !ok {
				return nil, bad()
			}
			if inst.Op == x86asm.SUB {
				sp -= int32(imm)
			} else {
				sp += int32(imm)
			}
		case inst.Op == x86asm.MOV && inst.Args[1] == x86asm.RBP:
			m, ok := inst.Args[0].(x86asm.Mem)
			if !ok || m.Base != x86asm.RSP || m.Index != 0 {
				return nil, bad()
			}
			e.Stores = append(e.Stores, Store{SPOff: sp + int32(m.Disp), Reg: RegFP})
		case inst.Op == x86asm.LEA && inst.Args[0] == x86asm.RBP:
			m, ok := inst.Args[1].(x86asm.Mem)
			if !ok || m.Base != x86asm.RSP || m.Index != 0 {
				return nil, bad()
			}
			e.FPSet, e.FPOff = true, sp+int32(m.Disp)
		default:
			return nil, bad()
		}
		pc += uint64(inst.Len)
	}
	e.SPDelta = sp
	return e, nil
}

// PrologueARM64 is PrologueAMD64 for arm64. It accepts:
// STR Xn, [SP, #n]! / [SP, #n] / STUR; STP X29, X30, [SP, #n]!;
// SUB SP, SP, #n; SUB X29, SP, #n; ADD X29, SP, #n; and the large-frame
// sequence SUB Xt, SP, #n; STP X29, X30, [Xt, #m]; MOV SP, Xt.
func PrologueARM64(addr uint64, code []byte, from, to uint64) (*Effects, error) {
	if from < addr || to < from || to > addr+uint64(len(code)) || (to-from)%4 != 0 {
		return nil, fmt.Errorf("bad range [%#x, %#x)", from, to)
	}
	e := &Effects{}
	sp := int32(0)
	// tmp has the scratch registers that hold an address relative to the
	// entry SP, as the large-frame prologue computes the new SP in one.
	tmp := map[uint32]int32{}
	reg := func(r uint32) (Reg, bool) {
		if _, written := tmp[r]; written {
			return 0, false // The store is of a value the handler lacks.
		}
		switch {
		case r == 29:
			return RegFP, true
		case r == 30:
			return RegLR, true
		case r < 29: // Spills of argument registers, say.
			return RegGPR + Reg(r), true
		}
		return 0, false // XZR.
	}
	simm := func(v uint32, bits uint) int32 {
		return int32(v<<(32-bits)) >> (32 - bits)
	}
	for pc := from; pc < to; pc += 4 {
		w := binary.LittleEndian.Uint32(code[pc-addr:])
		rt, rn := w&31, (w>>5)&31
		bad := fmt.Errorf("unsupported prologue instruction at %#x: %08x", pc, w)
		switch {
		case w&0xffe00c00 == 0xf8000c00 && rn == 31: // STR (imm), pre-index.
			r, ok := reg(rt)
			if !ok {
				return nil, bad
			}
			sp += simm((w>>12)&0x1ff, 9)
			e.Stores = append(e.Stores, Store{SPOff: sp, Reg: r})
		case w&0xffe00c00 == 0xf8000000 && rn == 31: // STUR.
			r, ok := reg(rt)
			if !ok {
				return nil, bad
			}
			e.Stores = append(e.Stores, Store{SPOff: sp + simm((w>>12)&0x1ff, 9), Reg: r})
		case w&0xffc00000 == 0xf9000000 && rn == 31: // STR (imm), unsigned offset.
			r, ok := reg(rt)
			if !ok {
				return nil, bad
			}
			e.Stores = append(e.Stores, Store{SPOff: sp + int32((w>>10)&0xfff)*8, Reg: r})
		case w&0xffc00000 == 0xa9800000 && rn == 31: // STP, pre-index.
			r1, ok1 := reg(rt)
			r2, ok2 := reg((w >> 10) & 31)
			if !ok1 || !ok2 {
				return nil, bad
			}
			sp += simm((w>>15)&0x7f, 7) * 8
			e.Stores = append(e.Stores, Store{SPOff: sp, Reg: r1}, Store{SPOff: sp + 8, Reg: r2})
		case w&0xffc00000 == 0xa9000000: // STP, signed offset.
			base, okb := sp, rn == 31
			if !okb {
				base, okb = tmp[rn]
			}
			r1, ok1 := reg(rt)
			r2, ok2 := reg((w >> 10) & 31)
			if !okb || !ok1 || !ok2 {
				return nil, bad
			}
			off := base + simm((w>>15)&0x7f, 7)*8
			e.Stores = append(e.Stores, Store{SPOff: off, Reg: r1}, Store{SPOff: off + 8, Reg: r2})
		case w&0x7f800000 == 0x51000000 || w&0x7f800000 == 0x11000000: // SUB/ADD (imm).
			if w>>31 == 0 || w&0x20000000 != 0 { // 32-bit or flag-setting.
				return nil, bad
			}
			src, ok := sp, rn == 31
			if !ok {
				src, ok = tmp[rn]
			}
			if !ok {
				return nil, bad
			}
			imm := int32((w >> 10) & 0xfff)
			if (w>>22)&1 == 1 {
				imm <<= 12
			}
			if w&0x40000000 != 0 {
				imm = -imm
			}
			switch rt { // Rd.
			case 31:
				sp = src + imm
			case 29:
				e.FPSet, e.FPOff = true, src+imm
			case 30, 28, 18: // LR, g and the platform register.
				return nil, bad
			default:
				tmp[rt] = src + imm
			}
		default:
			return nil, bad
		}
	}
	if len(e.Stores) > maxStores {
		return nil, fmt.Errorf("prologue has %d stores", len(e.Stores))
	}
	e.SPDelta = sp
	return e, nil
}
