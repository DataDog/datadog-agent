// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package plan

import (
	"encoding/binary"
	"testing"

	"golang.org/x/arch/arm64/arm64asm"
)

// TestARM64AtExclusive checks that no site is placed inside the LL/SC loop
// Go 1.25 emits for atomic.Int64.Add on CPUs without LSE atomics.
func TestARM64AtExclusive(t *testing.T) {
	const addr = 0x1000
	words := []uint32{
		0x14000005, // b
		0xc85ffc02, // ldaxr x2, [x0]
		0x8b010042, // add x2, x2, x1
		0xc81bfc02, // stlxr w27, x2, [x0]
		0xb5ffffbb, // cbnz x27, -3
		0xaa0203e0, // mov x0, x2
		0xd65f03c0, // ret
	}
	var code []byte
	for _, w := range words {
		code = binary.LittleEndian.AppendUint32(code, w)
	}
	for i, ok := range []bool{
		true,  // b: emulated.
		false, // ldaxr.
		false, // add: between the load and the store.
		false, // stlxr.
		true,  // cbnz: emulated, after the store.
		true,  // mov: after the loop.
		true,  // ret.
	} {
		_, err := ARM64At(addr, code, addr+4*uint64(i))
		if (err == nil) != ok {
			t.Errorf("instruction %d: got err %v, want ok=%v", i, err, ok)
		}
	}
}

// TestEmulateARM64 checks the stub words that stand for PC-relative
// instructions displaced from a line site: where each branch lands, and the
// values the literal loads give.
func TestEmulateARM64(t *testing.T) {
	const (
		pc    = 0x10_0000
		tramp = 0x20_0000
		at    = 11
		lit   = 18
	)
	// branchTo decodes w, at word i of the tail, and returns where it goes.
	branchTo := func(w uint32, i int) uint64 {
		var b [4]byte
		binary.LittleEndian.PutUint32(b[:], w)
		in, err := arm64asm.Decode(b[:])
		if err != nil {
			t.Fatalf("word %d: %v", i, err)
		}
		for _, a := range in.Args {
			if r, ok := a.(arm64asm.PCRel); ok {
				return tramp + 4*uint64(at+i) + uint64(int64(r))
			}
		}
		t.Fatalf("word %d (%s) is not PC-relative", i, arm64asm.GNUSyntax(in))
		return 0
	}
	// litOf returns the literal that the LDR at word i of the tail loads.
	litOf := func(w uint32, i int, lits []uint64) uint64 {
		idx := (branchTo(w, i) - tramp) / 4
		return lits[(int(idx)-lit)/2]
	}
	for _, tc := range []struct {
		name string
		insn uint32
		// The targets of the tail's words that branch, and the literals its
		// loads give, in order.
		branches []uint64
		loads    []uint64
	}{
		{"b +0x40", 0x14000010, []uint64{pc + 0x40}, nil},
		{"bl -0x100", 0x97ffffc0, []uint64{pc - 0x100}, []uint64{pc + 4}},
		{"b.ne +0x20", 0x54000101, []uint64{tramp + 4*(at+2), pc + 4, pc + 0x20}, nil},
		{"cbz x3, -8", 0xb4ffffc3, []uint64{tramp + 4*(at+2), pc + 4, pc - 8}, nil},
		{"tbnz w1, #3, +0x10", 0x37180081, []uint64{tramp + 4*(at+2), pc + 4, pc + 0x10}, nil},
		{"adrp x5, +2 pages", 0x90000005 | 2<<29, []uint64{pc + 4}, []uint64{pc&^0xfff + 0x2000}},
		{"adr x7, -4", 0x10ffffe7, []uint64{pc + 4}, []uint64{pc - 4}},
	} {
		words, lits, err := emulateARM64(tc.insn, pc, tramp, at, lit)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		var branches, loads []uint64
		for i, w := range words {
			switch {
			case w&0xff000000 == 0x58000000:
				loads = append(loads, litOf(w, i, lits))
			case w&0xfffffc1f == 0xd61f0000:
			default:
				branches = append(branches, branchTo(w, i))
			}
		}
		if len(branches) != len(tc.branches) || len(loads) != len(tc.loads) {
			t.Fatalf("%s: branches %#x, loads %#x; want %#x, %#x", tc.name,
				branches, loads, tc.branches, tc.loads)
		}
		for i := range branches {
			if branches[i] != tc.branches[i] {
				t.Errorf("%s: branch %d to %#x, want %#x", tc.name, i,
					branches[i], tc.branches[i])
			}
		}
		for i := range loads {
			if loads[i] != tc.loads[i] {
				t.Errorf("%s: load %d gives %#x, want %#x", tc.name, i,
					loads[i], tc.loads[i])
			}
		}
	}
}
