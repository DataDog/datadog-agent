package plan

import (
	"encoding/binary"
	"errors"
	"fmt"

	"golang.org/x/arch/x86/x86asm"

	"github.com/DataDog/datadog-agent/pkg/dyninst/userspacepoc/internal/binfo"
)

// AMD64Patch says how a line probe's site may be patched on amd64.
type AMD64Patch int

const (
	// PatchAuto uses a jmp when a safe region exists at the line, and an
	// int3 otherwise.
	PatchAuto AMD64Patch = iota
	// PatchJmp only uses a jmp.
	PatchJmp
	// PatchTrap always uses an int3.
	PatchTrap
)

// ParseAMD64Patch parses "auto", "jmp" or "int3".
func ParseAMD64Patch(s string) (AMD64Patch, error) {
	switch s {
	case "auto":
		return PatchAuto, nil
	case "jmp":
		return PatchJmp, nil
	case "int3":
		return PatchTrap, nil
	}
	return 0, fmt.Errorf("unknown amd64 line patch %q (auto, jmp or int3)", s)
}

// relocKind is how a displaced instruction runs from the stub.
type relocKind int

const (
	// relocCopy: copied, with a RIP-relative displacement adjusted.
	relocCopy relocKind = iota
	// relocCallRel, relocCallReg: CALL rel32 and CALL reg, emulated by
	// pushing the original return address and jumping, so that the callee
	// returns into the function and tracebacks see a PC in it.
	relocCallRel
	relocCallReg
	// relocJmpRel: a direct JMP, re-encoded with a rel32.
	relocJmpRel
	// relocJcc: a conditional branch, re-encoded with a rel32, followed by
	// the jump back for the fall-through path.
	relocJcc
	// relocRet: RET, copied; it does not fall through.
	relocRet
)

// displaced is an instruction moved from the function into the stub.
type displaced struct {
	pc     uint64 // Original address.
	code   []byte // Original bytes.
	kind   relocKind
	target uint64 // Branch target, or the referent of a RIP-relative operand.
	ripOff int    // relocCopy: offset of the disp32 in code, or -1.
	cc     byte   // relocJcc: the condition code.
}

// amd64Insn is a decoded instruction at offset off of a function.
type amd64Insn struct {
	off  int
	inst x86asm.Inst
}

func decodeAMD64(code []byte) ([]amd64Insn, error) {
	var insns []amd64Insn
	for off := 0; off < len(code); {
		inst, err := x86asm.Decode(code[off:], 64)
		if err != nil {
			return nil, fmt.Errorf("decode at +%#x: %w", off, err)
		}
		insns = append(insns, amd64Insn{off, inst})
		off += inst.Len
	}
	return insns, nil
}

func isJcc(op x86asm.Op) bool {
	switch op {
	case x86asm.JA, x86asm.JAE, x86asm.JB, x86asm.JBE, x86asm.JE, x86asm.JG,
		x86asm.JGE, x86asm.JL, x86asm.JLE, x86asm.JNE, x86asm.JNO, x86asm.JNP,
		x86asm.JNS, x86asm.JO, x86asm.JP, x86asm.JS:
		return true
	}
	return false
}

// transfers reports whether the instruction can transfer control
// elsewhere than to the next instruction.
func transfers(in x86asm.Inst) bool {
	switch in.Op {
	case x86asm.JMP, x86asm.CALL, x86asm.RET, x86asm.JCXZ, x86asm.JECXZ,
		x86asm.JRCXZ, x86asm.LOOP, x86asm.LOOPE, x86asm.LOOPNE:
		return true
	}
	return isJcc(in.Op)
}

// relocAMD64 describes how the instruction at pc runs from a stub.
func relocAMD64(pc uint64, raw []byte, in x86asm.Inst) (displaced, error) {
	d := displaced{pc: pc, code: raw[:in.Len], ripOff: -1}
	next := pc + uint64(in.Len)
	rel := func() (uint64, bool) {
		r, ok := in.Args[0].(x86asm.Rel)
		return uint64(int64(next) + int64(r)), ok
	}
	switch {
	case in.Op == x86asm.CALL:
		if t, ok := rel(); ok {
			d.kind, d.target = relocCallRel, t
			return d, nil
		}
		// CALL reg is [REX] FF /2 with a register ModRM.
		if _, ok := in.Args[0].(x86asm.Reg); ok {
			m := len(d.code) - 1
			if d.code[m-1] != 0xff || d.code[m]&0xf8 != 0xd0 {
				return d, fmt.Errorf("unexpected encoding of %v", in)
			}
			d.kind = relocCallReg
			return d, nil
		}
		return d, fmt.Errorf("cannot relocate %v", in)
	case in.Op == x86asm.JMP:
		if t, ok := rel(); ok {
			d.kind, d.target = relocJmpRel, t
			return d, nil
		}
		return d, fmt.Errorf("cannot relocate indirect %v", in)
	case isJcc(in.Op):
		t, ok := rel()
		if !ok {
			return d, fmt.Errorf("cannot relocate %v", in)
		}
		switch c := d.code; {
		case len(c) == 2 && c[0]&0xf0 == 0x70:
			d.cc = c[0] & 0xf
		case len(c) == 6 && c[0] == 0x0f && c[1]&0xf0 == 0x80:
			d.cc = c[1] & 0xf
		default:
			return d, fmt.Errorf("unexpected encoding of %v", in)
		}
		d.kind, d.target = relocJcc, t
		return d, nil
	case in.Op == x86asm.RET:
		d.kind = relocRet
		return d, nil
	case transfers(in):
		return d, fmt.Errorf("cannot relocate %v", in)
	case in.Op == x86asm.INT || in.Op == x86asm.UD2 || in.Op == x86asm.UD1:
		// Traps report their PC, which in the stub is not in Go code.
		return d, fmt.Errorf("cannot relocate %v", in)
	}
	for _, a := range in.Args {
		if m, ok := a.(x86asm.Mem); ok && m.Base == x86asm.RIP {
			if in.PCRel != 4 {
				return d, fmt.Errorf("unexpected RIP-relative encoding of %v", in)
			}
			d.ripOff = in.PCRelOff
			disp := int32(binary.LittleEndian.Uint32(d.code[d.ripOff:]))
			d.target = uint64(int64(next) + int64(disp))
		}
	}
	return d, nil
}

// AMD64At plans a line probe at pc, an instruction boundary of fn. The
// probe runs before the instruction at pc, with the registers and stack as
// they are there; the instructions the patch displaces then run from the
// stub.
//
// The patch is a 5-byte jmp when that is safe. It replaces the
// instructions that start in the 5 bytes at pc, which form the region, and
// the region's interior (its instruction boundaries other than pc) must be
// a PC that no thread can be at when the patch is written and no goroutine
// can come back to afterwards:
//
//   - a thread executing in the region: the stop-the-world checks every
//     thread's PC against the region and retries;
//   - a goroutine parked by async preemption: every interior boundary must
//     be an async-preemption unsafe point (PCDATA_UnsafePoint);
//   - a return address: no instruction but the last may be a CALL;
//   - a jump: no direct branch of the function may target the interior,
//     and the function may have no indirect jump (jump tables), whose
//     targets are not read; a recovered panic resumes the function at its
//     deferreturn call, which must not be in the interior either.
//
// Only the last instruction of the region may transfer control. PC-relative
// instructions are relocated: RIP-relative displacements are adjusted (the
// stub is within ±2GB of pc), branches are re-encoded with a rel32 and
// calls are emulated with the original return address.
//
// When there is no safe jmp region, the patch is a 1-byte int3 at pc (unless
// mode is PatchJmp): it has no interior, so only the instruction at pc is
// displaced, and the runtime's SIGTRAP handler sends the thread to the stub.
func AMD64At(fn *binfo.Func, pc uint64, mode AMD64Patch) (*Plan, error) {
	addr, code := fn.Addr, fn.Code
	if pc < addr || pc >= addr+uint64(len(code)) {
		return nil, fmt.Errorf("%#x is not in the function at %#x", pc, addr)
	}
	insns, err := decodeAMD64(code)
	if err != nil {
		return nil, err
	}
	idx := -1
	for i, in := range insns {
		if addr+uint64(in.off) == pc {
			idx = i
			break
		}
	}
	if idx < 0 {
		return nil, fmt.Errorf("%#x is not an instruction boundary", pc)
	}
	var jmpErr error
	if mode != PatchTrap {
		p, err := amd64JmpRegion(fn, insns, idx)
		if err == nil {
			return p, nil
		}
		jmpErr = fmt.Errorf("no jmp region at %#x: %w", pc, err)
		if mode == PatchJmp {
			return nil, jmpErr
		}
	}
	in := insns[idx]
	d, err := relocAMD64(pc, code[in.off:], in.inst)
	if err != nil {
		return nil, errors.Join(jmpErr, fmt.Errorf("no int3 site at %#x: %w", pc, err))
	}
	return newLinePlanAMD64(pc, 1, true /* trap */, []displaced{d}), nil
}

func amd64JmpRegion(fn *binfo.Func, insns []amd64Insn, idx int) (*Plan, error) {
	addr, code := fn.Addr, fn.Code
	start := insns[idx].off
	end := idx
	for end < len(insns) && insns[end].off-start < 5 {
		end++
	}
	if insns[end-1].off+insns[end-1].inst.Len-start < 5 {
		return nil, errors.New("fewer than 5 bytes to the end of the function")
	}
	region := insns[idx:end]
	n := region[len(region)-1].off + region[len(region)-1].inst.Len - start
	var interior []uint64
	for _, in := range region[1:] {
		interior = append(interior, addr+uint64(in.off))
	}
	for _, in := range region[:len(region)-1] {
		if transfers(in.inst) {
			return nil, fmt.Errorf("%v at +%#x transfers control before the "+
				"end of the %d-byte region", in.inst, in.off, n)
		}
	}
	if err := checkInteriorUnsafe(interior, fn.UnsafePoints); err != nil {
		return nil, err
	}
	inside := func(t uint64) bool { return t > addr+uint64(start) && t < addr+uint64(start+n) }
	for _, in := range insns {
		if in.inst.Op == x86asm.JMP {
			if _, ok := in.inst.Args[0].(x86asm.Rel); !ok {
				return nil, fmt.Errorf("the function has an indirect jump "+
					"(%v at +%#x), whose targets are not known", in.inst, in.off)
			}
		}
		if !transfers(in.inst) {
			continue
		}
		if r, ok := in.inst.Args[0].(x86asm.Rel); ok {
			t := addr + uint64(in.off+in.inst.Len) + uint64(int64(r))
			if inside(t) {
				return nil, fmt.Errorf("branch at +%#x into the region", in.off)
			}
		}
	}
	if fn.DeferReturn != 0 && inside(fn.DeferReturn) {
		return nil, errors.New("a recovered panic resumes inside the region " +
			"(deferreturn call)")
	}
	var ds []displaced
	for _, in := range region {
		d, err := relocAMD64(addr+uint64(in.off), code[in.off:], in.inst)
		if err != nil {
			return nil, err
		}
		ds = append(ds, d)
	}
	return newLinePlanAMD64(addr+uint64(start), n, false /* trap */, ds), nil
}

func newLinePlanAMD64(site uint64, n int, trap bool, ds []displaced) *Plan {
	p := &Plan{Site: site, Len: n, trap: trap, disp: ds}
	for _, d := range ds {
		p.Orig = append(p.Orig, d.code...)
	}
	p.Orig = p.Orig[:n]
	// The fault remapping covers the instructions copied with their
	// lengths unchanged, which come first.
	for _, d := range ds {
		if d.kind != relocCopy && d.kind != relocRet {
			break
		}
		p.relocLen += uint64(len(d.code))
	}
	return p
}

// IsLine reports whether p is a line probe's plan, whose stub runs the
// displaced instructions after the probe.
func (p *Plan) IsLine() bool { return p.disp != nil }

// Trap reports whether the patch is an int3, which the runtime's SIGTRAP
// handler turns into a jump to the stub.
func (p *Plan) Trap() bool { return p.trap }

// stubDisplacedAMD64 is the offset of the displaced instructions in a line
// probe's stub.
const stubDisplacedAMD64 = 35

// DisplacedAMD64 returns the address, in the stub at tramp, and the length
// of the displaced instructions that keep their lengths and their original
// order. When one faults, the runtime reports the fault at the matching
// original PC.
func (p *Plan) DisplacedAMD64(tramp uint64) (uint64, uint64) {
	return tramp + stubDisplacedAMD64, p.relocLen
}

// emitDisplacedAMD64 appends the displaced instructions, and the jump back
// to the function if the last one falls through, to the stub b at tramp. It
// returns the offsets in b of the disp32 fields that address the original
// return address, which the caller points at its literal.
func (p *Plan) emitDisplacedAMD64(b []byte, tramp uint64) ([]byte, []int, error) {
	var retFix []int
	pc := func() uint64 { return tramp + uint64(len(b)) }
	jmp := func(op []byte, to uint64) error {
		b = append(b, op...)
		r, err := rel32(pc()+4, to)
		if err != nil {
			return err
		}
		b = binary.LittleEndian.AppendUint32(b, r)
		return nil
	}
	pushRet := func() {
		b = append(b, 0xff, 0x35) // push qword [rip+ret]
		retFix = append(retFix, len(b))
		b = binary.LittleEndian.AppendUint32(b, 0)
	}
	var next uint64
	fallsThrough := true
	for _, d := range p.disp {
		next = d.pc + uint64(len(d.code))
		var err error
		switch d.kind {
		case relocCopy:
			at := len(b)
			b = append(b, d.code...)
			if d.ripOff >= 0 {
				r, err := rel32(pc(), d.target)
				if err != nil {
					return nil, nil, err
				}
				binary.LittleEndian.PutUint32(b[at+d.ripOff:], r)
			}
		case relocRet:
			b = append(b, d.code...)
			fallsThrough = false
		case relocCallRel:
			pushRet()
			err = jmp([]byte{0xe9}, d.target)
			fallsThrough = false
		case relocCallReg:
			pushRet()
			// The same encoding with ModRM.reg 4 (JMP) instead of 2 (CALL).
			c := append([]byte(nil), d.code...)
			c[len(c)-1] ^= 0x30
			b = append(b, c...)
			fallsThrough = false
		case relocJmpRel:
			err = jmp([]byte{0xe9}, d.target)
			fallsThrough = false
		case relocJcc:
			err = jmp([]byte{0x0f, 0x80 | d.cc}, d.target)
		}
		if err != nil {
			return nil, nil, err
		}
	}
	if fallsThrough {
		if err := jmp([]byte{0xe9}, next); err != nil {
			return nil, nil, err
		}
	}
	return b, retFix, nil
}

// returnAddrAMD64 is where a displaced CALL returns to: the instruction
// after it in the function.
func (p *Plan) returnAddrAMD64() uint64 {
	d := p.disp[len(p.disp)-1]
	return d.pc + uint64(len(d.code))
}
