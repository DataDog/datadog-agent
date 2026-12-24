// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package plan

import (
	"encoding/binary"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestPrologueARM64LargeFrame checks the prologue of a function whose frame is
// too large for STP's pre-index offset, as Go 1.26 emits it: the new SP is
// computed in a scratch register, which also addresses the frame record.
func TestPrologueARM64LargeFrame(t *testing.T) {
	words := []uint32{
		0xd10603f4, // SUB $384, RSP, R20
		0xa93ffa9d, // STP (R29, R30), -8(R20)
		0x9100029f, // MOVD R20, RSP
		0xd10023fd, // SUB $8, RSP, R29
	}
	code := make([]byte, 4*len(words))
	for i, w := range words {
		binary.LittleEndian.PutUint32(code[4*i:], w)
	}
	const addr = 0x1000
	e, err := PrologueARM64(addr, code, addr, addr+uint64(len(code)))
	require.NoError(t, err)
	require.Equal(t, &Effects{
		SPDelta: -384,
		FPSet:   true,
		FPOff:   -392,
		Stores:  []Store{{SPOff: -392, Reg: RegFP}, {SPOff: -384, Reg: RegLR}},
	}, e)
}

// TestPrologueARM64Spills checks a method value wrapper's prologue, which
// spills its argument registers to the caller's frame before the inlined
// method's first line.
func TestPrologueARM64Spills(t *testing.T) {
	words := []uint32{
		0xf81c0ffe, // MOVD.W R30, -64(RSP)
		0xf81f83fd, // MOVD R29, -8(RSP)
		0xd10023fd, // SUB $8, RSP, R29
		0xf9002be1, // MOVD R1, 80(RSP)
		0xf90027e0, // MOVD R0, 72(RSP)
	}
	code := make([]byte, 4*len(words))
	for i, w := range words {
		binary.LittleEndian.PutUint32(code[4*i:], w)
	}
	const addr = 0x1000
	e, err := PrologueARM64(addr, code, addr, addr+uint64(len(code)))
	require.NoError(t, err)
	require.Equal(t, &Effects{
		SPDelta: -64,
		FPSet:   true,
		FPOff:   -72,
		Stores: []Store{
			{SPOff: -64, Reg: RegLR},
			{SPOff: -72, Reg: RegFP},
			{SPOff: 16, Reg: RegGPR + 1},
			{SPOff: 8, Reg: RegGPR + 0},
		},
	}, e)
}
