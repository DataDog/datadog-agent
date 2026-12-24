// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package plan

import (
	"encoding/binary"
	"testing"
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
		false, // b: PC-relative.
		false, // ldaxr.
		false, // add: between the load and the store.
		false, // stlxr.
		false, // cbnz: PC-relative.
		true,  // mov: after the loop.
		true,  // ret.
	} {
		_, err := ARM64At(addr, code, addr+4*uint64(i))
		if (err == nil) != ok {
			t.Errorf("instruction %d: got err %v, want ok=%v", i, err, ok)
		}
	}
}
