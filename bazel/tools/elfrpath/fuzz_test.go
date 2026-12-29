// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package main

import (
	"debug/elf"
	"encoding/binary"
	"math/rand/v2"
	"testing"
)

// FuzzPatchELFRaw verifies that arbitrary/corrupt byte sequences never cause
// patchELF or needsRpath to panic.
func FuzzPatchELFRaw(f *testing.F) {
	rng := rand.New(rand.NewPCG(0xf022, 0x1234))
	for i := 0; i < 8; i++ {
		sp := genRandomSpec(rng)
		t := &testing.T{}
		buf, _ := buildRandomELF(t, rng, sp)
		f.Add(buf, "/opt/datadog-agent/embedded/lib", true)
	}
	f.Fuzz(func(t *testing.T, data []byte, rpath string, force bool) {
		_, _ = needsRpath(data)
		_, _ = patchELF(data, patchOptions{setRpath: &rpath, forceRpath: force})
	})
}

// FuzzPatchELFStructured uses the fuzz seed to drive the random ELF generator
// and mutation sequence, checking all invariants via assertELFInvariants.
func FuzzPatchELFStructured(f *testing.F) {
	f.Add(uint64(1), uint64(2))
	f.Add(uint64(0x5eed2026), uint64(0xcafe))
	f.Fuzz(func(t *testing.T, s1, s2 uint64) {
		rng := rand.New(rand.NewPCG(s1, s2))
		sp := genRandomSpec(rng)
		orig, model := buildRandomELF(t, rng, sp)
		cur := orig
		steps := 1 + rng.IntN(6)
		rpathSet := !sp.initBothRpath && !sp.tailMerged
		for step := 0; step < steps; step++ {
			opts := genRandomOpts(rng, step)
			next, err := patchELF(cur, opts)
			if err != nil {
				if sp.phtMode == phtTightText {
					return
				}
				t.Fatalf("seed=(0x%x,0x%x) step=%d spec=%+v: unexpected error: %v", s1, s2, step, sp, err)
			}
			if opts.setRpath != nil {
				rpathSet = true
			}
			model.apply(opts)
			assertELFInvariants(t, "fuzz", orig, next, model, rpathSet)
			cur = next
		}
		_ = elf.ET_EXEC
		_ = binary.LittleEndian
	})
}
