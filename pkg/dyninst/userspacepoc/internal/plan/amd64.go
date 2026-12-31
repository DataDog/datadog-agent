// Package plan chooses where to patch a Go function, which instructions to
// relocate, and generates the per-probe trampoline stub and patch bytes.
package plan

import (
	"encoding/binary"
	"errors"
	"fmt"

	"golang.org/x/arch/x86/x86asm"

	"github.com/DataDog/datadog-agent/pkg/dyninst/userspacepoc/internal/binfo"
)

// Plan is a patch site and the instructions displaced by the patch.
type Plan struct {
	Site uint64 // Start of the patched region (runtime address).
	Len  int    // Bytes covered by the patch.
	Orig []byte // Original bytes of the region.
	// amd64: the stack-bound CMP, copied verbatim, and the target of the
	// JLS that follows it.
	cmp       []byte
	morestack uint64
	// arm64: the displaced instruction.
	insn uint32
	// Entry probes: the instructions from the end of the patch (amd64) or
	// from the site (arm64) to the injection PC, which the stub runs before
	// the probe, and the injection PC, where the stub then jumps.
	pre    []displaced
	inject uint64
	// amd64 line probes: the displaced instructions, whether the patch is
	// an int3, and the bytes of the displaced instructions copied with
	// their lengths unchanged.
	disp     []displaced
	trap     bool
	relocLen uint64
}

// AMD64 plans an entry probe.
//
// The region is the prologue's stack-bound check, "CMPQ SP|R12,
// 16(R14); JLS morestack". The compiler marks the JLS (and everything up to
// the end of the prologue) as an async-preemption unsafe point, which the
// plan verifies against the function's PCDATA_UnsafePoint table, so no
// goroutine can be parked with a saved PC inside the region, and the region
// contains no call, so no return address points into it. The PC at the CMP
// itself (a possible preemption point, and the target of the morestack
// path's jump back to the entry) is the region start and stays valid. What
// remains is threads currently executing inside the region, which Go's stop
// of the world excludes: it stops goroutines only at safe points.
//
// The stub runs the relocated check, then copies of the instructions from
// the end of the region to inject, dyninst's injection PC (the frame setup
// and argument spills), then the probe, with the registers and stack as
// they are at inject, and then jumps to inject. A call that goes through
// morestack and restarts at the entry fires the probe once. The copied
// instructions must neither transfer control nor need more than an
// adjusted RIP-relative displacement. A fault in a copy is reported in the
// function (see PreAMD64).
func AMD64(addr uint64, code []byte, unsafe []binfo.PCRange, inject uint64) (*Plan, error) {
	insns, err := decodeAMD64(code)
	if err != nil {
		return nil, err
	}
	ci := -1
	for i := 0; i < 2 && i < len(insns); i++ {
		in := insns[i].inst
		if in.Op != x86asm.CMP {
			continue
		}
		if m, ok := in.Args[1].(x86asm.Mem); ok && m.Base == x86asm.R14 &&
			m.Disp == 16 && m.Index == 0 {
			if r, ok := in.Args[0].(x86asm.Reg); ok && (r == x86asm.RSP || r == x86asm.R12) {
				ci = i
				break
			}
		}
	}
	if ci < 0 || ci+1 >= len(insns) {
		return nil, errors.New("no stack-bound check (CMP reg, 16(R14)) at entry; " +
			"frameless, nosplit and huge-frame functions are not supported")
	}
	if ci == 1 && insns[0].inst.Op != x86asm.LEA {
		return nil, errors.New("unexpected prologue")
	}
	jls := insns[ci+1]
	if jls.inst.Op != x86asm.JBE {
		return nil, errors.New("stack-bound check not followed by JLS")
	}
	rel, ok := jls.inst.Args[0].(x86asm.Rel)
	if !ok {
		return nil, errors.New("JLS without relative target")
	}
	start := insns[ci].off
	end := jls.off + jls.inst.Len
	if end-start < 5 {
		return nil, fmt.Errorf("region is %d bytes, need 5", end-start)
	}
	morestack := addr + uint64(end) + uint64(int64(rel))
	// The only instruction boundary strictly inside the region is the JLS.
	if err := checkInteriorUnsafe([]uint64{addr + uint64(jls.off)}, unsafe); err != nil {
		return nil, err
	}

	// Reject direct branches into the region's interior. Indirect branches
	// (jump tables) are not analyzed.
	for _, in := range insns {
		for _, a := range in.inst.Args {
			r, ok := a.(x86asm.Rel)
			if !ok {
				continue
			}
			t := int64(in.off+in.inst.Len) + int64(r)
			if t > int64(start) && t < int64(end) {
				return nil, fmt.Errorf("branch at +%#x into the patch region", in.off)
			}
		}
	}
	pre, err := preAMD64(addr, code, insns, end, inject)
	if err != nil {
		return nil, err
	}
	return &Plan{
		Site:      addr + uint64(start),
		Len:       end - start,
		Orig:      append([]byte(nil), code[start:end]...),
		cmp:       append([]byte(nil), code[start:jls.off]...),
		morestack: morestack,
		pre:       pre,
		inject:    inject,
	}, nil
}

// preAMD64 returns the instructions from offset end to inject, which must
// be an instruction boundary at or after end.
func preAMD64(addr uint64, code []byte, insns []amd64Insn, end int,
	inject uint64) ([]displaced, error) {
	if inject < addr+uint64(end) || inject >= addr+uint64(len(code)) {
		return nil, fmt.Errorf("injection pc %#x is not after the stack-bound "+
			"check, which ends at %#x", inject, addr+uint64(end))
	}
	var pre []displaced
	for _, in := range insns {
		pc := addr + uint64(in.off)
		if in.off < end {
			continue
		}
		if pc == inject {
			return pre, nil
		}
		if pc > inject {
			break
		}
		if transfers(in.inst) {
			return nil, fmt.Errorf("%v at +%#x, before the injection pc, "+
				"transfers control", in.inst, in.off)
		}
		d, err := relocAMD64(pc, code[in.off:], in.inst)
		if err != nil {
			return nil, err
		}
		pre = append(pre, d)
	}
	return nil, fmt.Errorf("injection pc %#x is not an instruction boundary",
		inject)
}

// PreAMD64 returns where the entry probe's stub at tramp runs its copies of
// the instructions before the injection pc, where they are in the function,
// and their length (0 if there are none, or for a line probe). The copies
// keep their lengths and order, so a fault in one, such as a nil check, is
// at the same offset as in the function: the runtime reports it there
// (DYNPOC_OP_PROBE_REMAP), and Go's handler, which turns a fault in Go code
// into a panic, sees the function's pc rather than the stub's, on which it
// would crash the process.
func (p *Plan) PreAMD64(tramp uint64) (reloc, orig, n uint64) {
	if p.IsLine() || len(p.pre) == 0 {
		return 0, 0, 0
	}
	for _, d := range p.pre {
		n += uint64(len(d.code))
	}
	// The stub starts with the stack-bound check and a JBE rel32.
	return tramp + uint64(len(p.cmp)) + 6, p.pre[0].pc, n
}

func rel32(from, to uint64) (uint32, error) {
	d := int64(to - from)
	if d != int64(int32(d)) {
		return 0, fmt.Errorf("%#x not within rel32 of %#x", to, from)
	}
	return uint32(int32(d)), nil
}

// StubAMD64 generates the per-probe stub at address tramp. See
// runtime/tramp_amd64.S for the frame it builds. An entry probe's stub runs
// the relocated stack-bound check before the probe; a line probe's runs the
// displaced instructions after it.
func (p *Plan) StubAMD64(tramp, common uint64, probeID uint32) ([]byte, error) {
	var b []byte
	pc := func() uint64 { return tramp + uint64(len(b)) }
	put32 := func(v uint32) { b = binary.LittleEndian.AppendUint32(b, v) }

	if !p.IsLine() {
		b = append(b, p.cmp...)
		b = append(b, 0x0f, 0x86) // jbe rel32
		r, err := rel32(pc()+4, p.morestack)
		if err != nil {
			return nil, err
		}
		put32(r)
		for _, d := range p.pre {
			at := len(b)
			b = append(b, d.code...)
			if d.ripOff >= 0 {
				r, err := rel32(pc(), d.target)
				if err != nil {
					return nil, err
				}
				binary.LittleEndian.PutUint32(b[at+d.ripOff:], r)
			}
		}
	}
	b = append(b, 0x9c)       // pushfq
	b = append(b, 0x41, 0x54) // push r12
	b = append(b, 0x41, 0x55) // push r13
	b = append(b, 0x68)       // push imm32
	put32(probeID)
	b = append(b, 0x4c, 0x8d, 0x2d) // lea r13, [rip+resume]
	leaFix := len(b)
	put32(0)
	b = append(b, 0x41, 0x55) // push r13
	b = append(b, 0xff, 0x25) // jmp [rip+commonPtr]
	jmpFix := len(b)
	put32(0)
	resume := len(b)
	b = append(b, 0x48, 0x8d, 0x64, 0x24, 0x08) // lea rsp, [rsp+8]
	b = append(b, 0x41, 0x5d)                   // pop r13
	b = append(b, 0x41, 0x5c)                   // pop r12
	b = append(b, 0x9d)                         // popfq
	var retFix []int
	if p.IsLine() {
		if len(b) != stubDisplacedAMD64 {
			return nil, fmt.Errorf("displaced instructions at stub offset %d, "+
				"want %d", len(b), stubDisplacedAMD64)
		}
		var err error
		if b, retFix, err = p.emitDisplacedAMD64(b, tramp); err != nil {
			return nil, err
		}
	} else {
		b = append(b, 0xe9) // jmp rel32
		r, err := rel32(pc()+4, p.inject)
		if err != nil {
			return nil, err
		}
		put32(r)
	}
	for len(b)%8 != 0 {
		b = append(b, 0xcc)
	}
	commonPtr := len(b)
	b = binary.LittleEndian.AppendUint64(b, common)
	if len(retFix) > 0 {
		retLit := len(b)
		b = binary.LittleEndian.AppendUint64(b, p.returnAddrAMD64())
		for _, f := range retFix {
			binary.LittleEndian.PutUint32(b[f:], uint32(int32(retLit-(f+4))))
		}
	}

	binary.LittleEndian.PutUint32(b[leaFix:], uint32(int32(resume-(leaFix+4))))
	binary.LittleEndian.PutUint32(b[jmpFix:], uint32(int32(commonPtr-(jmpFix+4))))
	return b, nil
}

// PatchAMD64 returns the bytes written over the region: a jmp to the
// trampoline, padded with int3, or a lone int3 for a trap site.
func (p *Plan) PatchAMD64(tramp uint64) ([]byte, error) {
	if p.trap {
		return []byte{0xcc}, nil
	}
	r, err := rel32(p.Site+5, tramp)
	if err != nil {
		return nil, err
	}
	b := []byte{0xe9}
	b = binary.LittleEndian.AppendUint32(b, r)
	for len(b) < p.Len {
		b = append(b, 0xcc)
	}
	return b, nil
}

// checkInteriorUnsafe verifies that none of pcs, the instruction boundaries
// strictly inside a patch region, is an async-preemption point: such a PC
// could be the saved PC of a parked goroutine, which the stop-the-world check
// cannot see. Only instruction boundaries matter, since a saved PC is always
// one; the PCDATA range of the region's first instruction, a preemption
// point, covers that instruction's other bytes. RestartAtEntry is acceptable
// because preemption there resumes at the function entry.
func checkInteriorUnsafe(pcs []uint64, ups []binfo.PCRange) error {
	for _, pc := range pcs {
		v := int32(binfo.UnsafePointSafe)
		for _, r := range ups {
			if pc >= r.Start && pc < r.End {
				v = r.Value
				break
			}
		}
		if v != binfo.UnsafePointUnsafe && v != binfo.UnsafePointRestartAtEntry {
			return fmt.Errorf("pc %#x inside the patch region is an async "+
				"preemption point (PCDATA_UnsafePoint %d)", pc, v)
		}
	}
	return nil
}
