// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && bpf

package loader

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/dyninst/compiler"
)

// Exercise the generated mapping used by the loader, not only the cgo input.
// A new compiler opcode missing from types_linux.go otherwise panics when a
// real probe is serialized even though compiler snapshot tests pass.
func TestStringOpcodeMappings(t *testing.T) {
	for _, tc := range []struct {
		opcode compiler.Opcode
		wire   uint8
	}{
		{compiler.OpcodeExprStringPredicate, 70},
		{compiler.OpcodeExprSubstring, 71},
		{compiler.OpcodeExprCmpDynamicString, 72},
		{compiler.OpcodeExprSaveStringLHS, 73},
	} {
		t.Run(tc.opcode.String(), func(t *testing.T) {
			require.Equal(t, tc.wire, opcodeByte(tc.opcode))
		})
	}
}
