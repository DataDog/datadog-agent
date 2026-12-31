package plan

import (
	"encoding/binary"
	"errors"
	"fmt"

	"golang.org/x/arch/arm64/arm64asm"
)

// ARM64 plans an entry probe.
//
// The site is the single instruction after the prologue's "B.LS morestack",
// so the probe runs after the stack-bound check (a call that goes through
// morestack fires once). A 4-byte patch has no interior, so no PC or return
// address can point inside it. The stub runs copies of the instructions
// from the site to inject, dyninst's injection PC (the frame setup), then
// the probe, with the registers and stack as they are at inject, and then
// branches to inject; when inject is the site, it runs the probe first and
// the displaced instruction after it, as a line probe's stub does. The
// instructions copied before inject must not be PC-relative or branches;
// the one displaced after the probe may be (see emulateARM64). A fault in a
// copy is reported in the function (see PreARM64).
func ARM64(addr uint64, code []byte, inject uint64) (*Plan, error) {
	if len(code) < 16 {
		return nil, errors.New("function too short")
	}
	word := func(i int) uint32 { return binary.LittleEndian.Uint32(code[4*i:]) }
	first, err := arm64asm.Decode(code[0:4])
	if err != nil {
		return nil, err
	}
	if s := arm64asm.GNUSyntax(first); s != "ldr x16, [x28,#16]" {
		return nil, fmt.Errorf("no stack-bound check at entry (found %q); "+
			"frameless, nosplit and huge-frame functions are not supported", s)
	}
	bls := -1
	for i := 1; i < 6 && 4*(i+1) < len(code); i++ {
		in, err := arm64asm.Decode(code[4*i : 4*i+4])
		if err != nil {
			return nil, err
		}
		if in.Op == arm64asm.B {
			if c, ok := in.Args[0].(arm64asm.Cond); ok && c.Value == 9 /* LS */ {
				bls = i
				break
			}
		}
	}
	if bls < 0 {
		return nil, errors.New("no B.LS in prologue")
	}
	si := bls + 1
	site := addr + uint64(4*si)
	if inject < site || inject%4 != 0 || inject-addr+4 > uint64(len(code)) {
		return nil, fmt.Errorf("injection pc %#x is not an instruction at or "+
			"after the one after B.LS, at %#x", inject, site)
	}
	var pre []displaced
	for pc := site; pc < inject; pc += 4 {
		insn := code[pc-addr : pc-addr+4]
		if err := relocatableARM64(insn, false); err != nil {
			return nil, fmt.Errorf("instruction at %#x, before the injection "+
				"pc: %w", pc, err)
		}
		if in, _ := arm64asm.Decode(insn); in.Op == arm64asm.RET ||
			in.Op == arm64asm.BR {
			return nil, fmt.Errorf("%s at %#x, before the injection pc",
				arm64asm.GNUSyntax(in), pc)
		}
		pre = append(pre, displaced{pc: pc, code: insn})
	}
	if len(pre) == 0 {
		if err := relocatableARM64(code[4*si:4*si+4], true); err != nil {
			return nil, fmt.Errorf("instruction after B.LS: %w", err)
		}
	}
	return &Plan{
		Site:   site,
		Len:    4,
		Orig:   append([]byte(nil), code[4*si:4*si+4]...),
		insn:   word(si),
		pre:    pre,
		inject: inject,
	}, nil
}

// ARM64At plans a probe at pc, an instruction boundary inside the function
// at addr, for line probes. The probe runs before the instruction at pc,
// with the registers and stack as they are there, so nothing about the
// prologue matters. The instruction at pc moves into the stub, which
// emulates it if it is a PC-relative branch, call or address computation
// (see emulateARM64). It may be a load or store that faults (Go's nil
// checks are loads that fault): the runtime then reports the fault at pc
// (see DisplacedARM64).
func ARM64At(addr uint64, code []byte, pc uint64) (*Plan, error) {
	off := pc - addr
	if pc < addr || off%4 != 0 || off+4 > uint64(len(code)) {
		return nil, fmt.Errorf("%#x is not an instruction of the function at %#x", pc, addr)
	}
	insn := code[off : off+4]
	if err := relocatableARM64(insn, true); err != nil {
		return nil, fmt.Errorf("instruction at %#x: %w", pc, err)
	}
	if inExclusiveARM64(code, off) {
		return nil, fmt.Errorf("instruction at %#x is inside an exclusive "+
			"load/store sequence", pc)
	}
	return &Plan{
		Site: pc,
		Len:  4,
		Orig: append([]byte(nil), insn...),
		insn: binary.LittleEndian.Uint32(insn),
	}, nil
}

// inExclusiveARM64 reports whether the instruction at off follows a
// load-exclusive whose store-exclusive has not run yet: the compiler inlines
// such loops for atomics, and a probe inside one clears the exclusive
// monitor on every iteration.
func inExclusiveARM64(code []byte, off uint64) bool {
	// The loops the compiler emits have at most two instructions between
	// the load and the store; the architecture only promises progress for
	// loops much shorter than this.
	const window = 16
	for n, o := 0, int64(off)-4; n < window && o >= 0; n, o = n+1, o-4 {
		in, err := arm64asm.Decode(code[o : o+4])
		if err != nil {
			// The decoder does not know every instruction (LSE atomics, for
			// one): keep looking past it.
			continue
		}
		switch in.Op {
		case arm64asm.LDXR, arm64asm.LDXRB, arm64asm.LDXRH, arm64asm.LDXP,
			arm64asm.LDAXR, arm64asm.LDAXRB, arm64asm.LDAXRH, arm64asm.LDAXP:
			return true
		case arm64asm.STXR, arm64asm.STXRB, arm64asm.STXRH, arm64asm.STXP,
			arm64asm.STLXR, arm64asm.STLXRB, arm64asm.STLXRH, arm64asm.STLXP,
			arm64asm.CLREX, arm64asm.RET, arm64asm.B, arm64asm.BR:
			return false
		}
	}
	return false
}

// PreARM64 is PreAMD64 for arm64, whose stub starts with the copies.
func (p *Plan) PreARM64(tramp uint64) (reloc, orig, n uint64) {
	if len(p.pre) == 0 {
		return 0, 0, 0
	}
	return tramp, p.pre[0].pc, 4 * uint64(len(p.pre))
}

// relocatableARM64 reports whether the instruction can run in a stub: as
// it is, or, with emulate, also emulated (see emulateARM64).
func relocatableARM64(insn []byte, emulate bool) error {
	in, err := arm64asm.Decode(insn)
	if err != nil {
		return err
	}
	if emulate {
		if k, _ := emulatedARM64(binary.LittleEndian.Uint32(insn)); k != emuNone {
			return nil
		}
	}
	for _, a := range in.Args {
		if _, ok := a.(arm64asm.PCRel); ok {
			return fmt.Errorf("%s is PC-relative", arm64asm.GNUSyntax(in))
		}
	}
	switch in.Op {
	case arm64asm.B, arm64asm.BL, arm64asm.BLR,
		arm64asm.CBZ, arm64asm.CBNZ, arm64asm.TBZ, arm64asm.TBNZ,
		arm64asm.ADR, arm64asm.ADRP:
		// BLR is position-independent, but the return address it leaves
		// would be in the stub, where the Go runtime cannot unwind.
		return fmt.Errorf("cannot relocate %s", arm64asm.GNUSyntax(in))
	case arm64asm.LDXR, arm64asm.LDXRB, arm64asm.LDXRH, arm64asm.LDXP,
		arm64asm.LDAXR, arm64asm.LDAXRB, arm64asm.LDAXRH, arm64asm.LDAXP,
		arm64asm.STXR, arm64asm.STXRB, arm64asm.STXRH, arm64asm.STXP,
		arm64asm.STLXR, arm64asm.STLXRB, arm64asm.STLXRH, arm64asm.STLXP,
		arm64asm.CLREX:
		// A probe between a load-exclusive and its store-exclusive clears
		// the monitor every time, and the loop never ends.
		return fmt.Errorf("%s is part of an exclusive sequence",
			arm64asm.GNUSyntax(in))
	case arm64asm.BRK, arm64asm.HLT, arm64asm.SVC, arm64asm.HVC,
		arm64asm.SMC, arm64asm.ERET, arm64asm.DCPS1, arm64asm.WFE,
		arm64asm.WFI:
		// Traps and system calls report the PC of the stub.
		return fmt.Errorf("cannot relocate %s", arm64asm.GNUSyntax(in))
	}
	// RET and BR jump to a register, wherever they run.
	return nil
}

// The PC-relative instructions a stub emulates after the probe, instead of
// running a copy.
const (
	emuNone = iota
	emuB    // B: a branch from the stub.
	emuBL   // BL: x30 set to the site + 4, then a branch from the stub.
	emuBLR  // BLR xn (n != 30): x30 set to the site + 4, then BR xn.
	emuCond // B.cond, CBZ, CBNZ, TBZ, TBNZ: retargeted to a branch pair.
	emuAddr // ADR, ADRP: the address loaded from a literal.
)

// emulatedARM64 classifies insn: the kind of emulation it gets and, for
// branches and address computations, its signed offset field decoded (in
// bytes; for ADRP, in pages of 4KB).
func emulatedARM64(insn uint32) (int, int64) {
	sext := func(v uint32, bits uint) int64 {
		return int64(int32(v<<(32-bits)) >> (32 - bits))
	}
	switch {
	case insn&0xfc000000 == 0x14000000:
		return emuB, 4 * sext(insn&0x3ffffff, 26)
	case insn&0xfc000000 == 0x94000000:
		return emuBL, 4 * sext(insn&0x3ffffff, 26)
	case insn&0xfffffc1f == 0xd63f0000 && (insn>>5)&31 != 30:
		return emuBLR, 0
	case insn&0xff000010 == 0x54000000, insn&0x7e000000 == 0x34000000:
		// B.cond, CBZ, CBNZ: imm19 at bits 23:5.
		return emuCond, 4 * sext((insn>>5)&0x7ffff, 19)
	case insn&0x7e000000 == 0x36000000:
		// TBZ, TBNZ: imm14 at bits 18:5.
		return emuCond, 4 * sext((insn>>5)&0x3fff, 14)
	case insn&0x1f000000 == 0x10000000:
		// ADR (bit 31 clear), ADRP (set): immhi at 23:5, immlo at 30:29.
		return emuAddr, sext((insn>>5)&0x7ffff<<2|(insn>>29)&3, 21)
	}
	return emuNone, 0
}

// retargetARM64 returns the conditional branch insn with its target at
// words (4-byte units) after it.
func retargetARM64(insn uint32, words uint32) uint32 {
	if insn&0x7e000000 == 0x36000000 {
		return insn&^(0x3fff<<5) | (words&0x3fff)<<5
	}
	return insn&^(0x7ffff<<5) | (words&0x7ffff)<<5
}

// emulateARM64 returns the stub words that stand for insn, displaced from
// pc, at index at of a stub at tramp (at most stubTailARM64 of them), ending
// in a branch back to pc + 4 or to insn's target, and the 8-byte literals
// they load, from index lit on. The emulations leave the registers and
// memory as insn would, and keep return addresses in the function:
//   - B: B target.
//   - BL: LDR x30, =pc+4; B target, or, out of the stub's B range, LDR x16,
//     =target; BR x16 (x16 is free at a call: Go never allocates it, and
//     the linker's veneers clobber it). The callee returns to pc + 4,
//     where the Go runtime unwinds as if the call had run in place.
//   - BLR xn: LDR x30, =pc+4; BR xn.
//   - B.cond, CBZ, CBNZ, TBZ, TBNZ: the same test, branching 8 bytes ahead;
//     B pc+4; B target.
//   - ADR, ADRP xd: LDR xd, =address; B pc+4.
//
// Any other instruction is copied, followed by B pc+4.
func emulateARM64(insn uint32, pc, tramp uint64, at, lit int) (
	words []uint32, lits []uint64, err error) {
	kind, off := emulatedARM64(insn)
	addr := func() uint64 { return tramp + 4*uint64(at+len(words)) }
	ldr := func(rt uint32, v uint64) {
		idx := lit + 2*len(lits)
		words = append(words, 0x58000000|uint32(idx-(at+len(words)))<<5|rt)
		lits = append(lits, v)
	}
	b := func(to uint64) {
		w, e := branch26(addr(), to)
		if e != nil && err == nil {
			err = e
		}
		words = append(words, w)
	}
	target := pc + uint64(off)
	switch kind {
	case emuB:
		b(target)
	case emuBL:
		ldr(30, pc+4)
		if _, e := branch26(addr(), target); e == nil {
			b(target)
		} else {
			ldr(16, target)
			words = append(words, 0xd61f0000|16<<5) // br x16
		}
	case emuBLR:
		ldr(30, pc+4)
		words = append(words, 0xd61f0000|insn&(31<<5)) // br xn
	case emuCond:
		words = append(words, retargetARM64(insn, 2))
		b(pc + 4)
		b(target)
	case emuAddr:
		v := target
		if insn&0x80000000 != 0 {
			v = pc&^0xfff + uint64(off)<<12
		}
		ldr(insn&31, v)
		b(pc + 4)
	default:
		words = append(words, insn)
		b(pc + 4)
	}
	return words, lits, err
}

// stubTailARM64 is the most words emulateARM64 returns.
const stubTailARM64 = 4

// stubDisplacedARM64 is the index of the displaced instruction in a stub
// without a prefix.
const stubDisplacedARM64 = 11

// DisplacedARM64 returns the address of the instruction displaced from the
// site in the stub at tramp, and whether the stub runs one after the probe
// (an entry probe's stub that runs the prologue first has none). When it
// faults, the runtime changes the faulting PC to the site before the Go
// runtime's handler sees it.
func (p *Plan) DisplacedARM64(tramp uint64) (uint64, bool) {
	return tramp + 4*stubDisplacedARM64, len(p.pre) == 0
}

func branch26(from, to uint64) (uint32, error) {
	d := int64(to - from)
	if d%4 != 0 || d < -(1<<27) || d >= 1<<27 {
		return 0, fmt.Errorf("%#x not within B range of %#x", to, from)
	}
	return 0x14000000 | uint32(d/4)&0x3ffffff, nil
}

// StubARM64 generates the per-probe stub at address tramp. See
// runtime/tramp_arm64.S for the frame it builds.
//
// The stub moves SP down by 64 bytes and leaves the 16 bytes just below the
// original SP untouched: Go keeps the saved frame pointer at -8(SP), below
// the stack pointer, and reloads it in the epilogue.
func (p *Plan) StubARM64(tramp, common uint64, probeID uint32) ([]byte, error) {
	if probeID >= 1<<16 {
		return nil, errors.New("probe id too large")
	}
	const (
		sp  = 31
		x15 = 15
		x16 = 16
		x17 = 17
	)
	str := func(rt, imm uint32) uint32 { return 0xf9000000 | (imm/8)<<10 | sp<<5 | rt }
	ldr := func(rt, imm uint32) uint32 { return 0xf9400000 | (imm/8)<<10 | sp<<5 | rt }
	var words []uint32
	for _, d := range p.pre {
		words = append(words, binary.LittleEndian.Uint32(d.code))
	}
	base := len(words)
	words = append(words,
		0xa9800000|0x78<<15|x17<<10|sp<<5|x16, // stp x16, x17, [sp, #-64]!
		str(x15, 16),                 // str x15, [sp, #16]
		0xd2800000|probeID<<5|x16,    // movz x16, #id
		str(x16, 32),                 // str x16, [sp, #32]
		0,                            // adr x17, resume (fixed below)
		str(x17, 40),                 // str x17, [sp, #40]
		0,                            // ldr x16, commonLit (fixed below)
		0xd61f0000|x16<<5,            // br x16
		0xa9400000|x17<<10|sp<<5|x16, // resume: ldp x16, x17, [sp]
		ldr(x15, 16),                 // ldr x15, [sp, #16]
		0x91000000|64<<10|sp<<5|sp,   // add sp, sp, #64
	)
	// The tail: with a prefix, a branch back to inject; without, the
	// displaced instruction (at stubDisplacedARM64) or its emulation, which
	// branches back itself. The literals follow, 8-byte aligned: common's,
	// then the emulation's.
	at := len(words)
	lit := at + stubTailARM64
	if lit%2 != 0 {
		lit++
	}
	lits := []uint64{common}
	if len(p.pre) == 0 {
		tw, el, err := emulateARM64(p.insn, p.Site, tramp, at, lit+2)
		if err != nil {
			return nil, err
		}
		words = append(words, tw...)
		lits = append(lits, el...)
	} else {
		b, err := branch26(tramp+uint64(at)*4, p.inject)
		if err != nil {
			return nil, err
		}
		words = append(words, b)
	}
	for len(words) < lit {
		words = append(words, 0xd503201f) // nop (aligns the literals)
	}
	resume := base + 8
	adrOff := uint32((resume - (base + 4)) * 4)
	words[base+4] = 0x10000000 | (adrOff&3)<<29 | (adrOff>>2)<<5 | x17
	words[base+6] = 0x58000000 | uint32(lit-(base+6))<<5 | x16
	var out []byte
	for _, w := range words {
		out = binary.LittleEndian.AppendUint32(out, w)
	}
	for _, l := range lits {
		out = binary.LittleEndian.AppendUint64(out, l)
	}
	return out, nil
}

// PatchARM64 returns the B to the trampoline that replaces the displaced
// instruction.
func (p *Plan) PatchARM64(tramp uint64) ([]byte, error) {
	b, err := branch26(p.Site, tramp)
	if err != nil {
		return nil, err
	}
	return binary.LittleEndian.AppendUint32(nil, b), nil
}
