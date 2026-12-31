// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && bpf

package irgen

import (
	"encoding/binary"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/dyninst/ir"
)

func TestDisassembleArm64TailCall(t *testing.T) {
	const (
		ldp    = 0xa9400001 // ldp x1, x0, [x0]
		ldr    = 0xf9406821 // ldr x1, [x1, #208]
		ret    = 0xd65f03c0 // ret
		retX1  = 0xd65f0020 // ret x1
		udf    = 0x00000000 // udf #0
		addr   = 0x1000
		retOff = 8
	)
	encode := func(insts ...uint32) []byte {
		body := make([]byte, 4*len(insts))
		for i, inst := range insts {
			binary.LittleEndian.PutUint32(body[4*i:], inst)
		}
		return body
	}
	disassemble := func(body []byte) []ir.InjectionPoint {
		points, issue := disassembleArm64Function(
			addr, addr /* injectionPC */, true /* frameless */, body,
			true, /* collectReturnLocations */
		)
		require.Zero(t, issue)
		return points
	}

	// The wrapper of a promoted method calls the embedded value's method
	// with a RET through x1: a tail call, not a return.
	require.Empty(t, disassemble(encode(ldp, ldr, retX1, udf)))
	require.Equal(t, []ir.InjectionPoint{{PC: addr + retOff, Frameless: true}},
		disassemble(encode(ldp, ldr, ret, udf)))
}
