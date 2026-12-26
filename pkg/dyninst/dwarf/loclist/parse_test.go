// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && bpf

package loclist

import (
	"encoding/hex"
	"fmt"
	"reflect"
	"testing"

	"github.com/DataDog/datadog-agent/pkg/dyninst/ir"
)

// Go 1.25+ describes heap-escaped variables with fbreg <offset>, deref.
// The final stack value is the variable's address, not its contents.
func TestParseInstructionsDeref(t *testing.T) {
	for _, ptrSize := range []uint8{4, 8} {
		for _, tc := range []struct {
			name  string
			expr  []byte
			sizes []uint32
		}{
			{"escaped local", []byte{0x91, 0x68, 0x06}, []uint32{24}},
			{"explicit piece", []byte{0x91, 0x68, 0x06, 0x93, 24}, []uint32{24}},
			{"CFA", []byte{0x9c, 0x06}, []uint32{24}},
			{"register address", []byte{0x73, 0x78, 0x06}, []uint32{24}},
			{"extended register address", []byte{0x92, 3, 0x78, 0x06}, []uint32{24}},
			{"pointer chain", []byte{0x91, 0x68, 0x06, 0x06}, []uint32{24}},
			{"composite", []byte{0x53, 0x93, 8, 0x91, 0x68, 0x06, 0x93, 8, 0x93, 8}, []uint32{8, 8, 8}},
		} {
			t.Run(fmt.Sprintf("%s/ptr%d", tc.name, ptrSize), func(t *testing.T) {
				pieces, err := ParseInstructions(tc.expr, ptrSize, 24)
				if err != nil {
					t.Fatalf("ParseInstructions(%x): %v", tc.expr, err)
				}
				if len(pieces) != len(tc.sizes) {
					t.Fatalf("got %d pieces, want %d", len(pieces), len(tc.sizes))
				}
				for i, size := range tc.sizes {
					if pieces[i].Size != size {
						t.Errorf("piece %d size: got %d, want %d", i, pieces[i].Size, size)
					}
				}
			})
		}
	}
}

func TestParseInstructionsAddrTruncated(t *testing.T) {
	_, err := ParseInstructions([]byte{0x03}, 4, 12)
	if err == nil {
		t.Fatal("expected error for truncated DW_OP_addr payload")
	}
}

func TestParseInstructionsLocationSemantics(t *testing.T) {
	for _, ptrSize := range []uint8{4, 8} {
		for _, tc := range []struct {
			name string
			expr []byte
			want []ir.Piece
		}{
			{"register value", []byte{0x53}, []ir.Piece{{Size: 8, Op: ir.Register{RegNo: 3}}}},
			{"extended register value", []byte{0x90, 3}, []ir.Piece{{Size: 8, Op: ir.Register{RegNo: 3}}}},
			{"register address", []byte{0x73, 0}, []ir.Piece{{Size: 8, Op: ir.Memory{Base: ir.Register{RegNo: 3}, PointerSize: ptrSize}}}},
			{"stack register address", []byte{0x8f, 0x78}, []ir.Piece{{Size: 8, Op: ir.Memory{Base: ir.Register{RegNo: 31, Shift: -8}, PointerSize: ptrSize}}}},
			{"escaped local", []byte{0x91, 0x68, 0x06}, []ir.Piece{{Size: 8, Op: ir.Memory{Base: ir.Cfa{CfaOffset: -24}, DereferenceCount: 1, PointerSize: ptrSize}}}},
			{"address deref", append(append([]byte{0x03}, make([]byte, ptrSize)...), 0x06), []ir.Piece{{Size: 8, Op: ir.Memory{Base: ir.Addr{}, DereferenceCount: 1, PointerSize: ptrSize}}}},
			{"pointer chain", []byte{0x9c, 0x06, 0x06}, []ir.Piece{{Size: 8, Op: ir.Memory{Base: ir.Cfa{}, DereferenceCount: 2, PointerSize: ptrSize}}}},
			{"unavailable piece", []byte{0x93, 8}, []ir.Piece{{Size: 8}}},
		} {
			t.Run(fmt.Sprintf("%s/ptr%d", tc.name, ptrSize), func(t *testing.T) {
				got, err := ParseInstructions(tc.expr, ptrSize, 8)
				if err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(tc.want, got) {
					t.Fatalf("got %#v, want %#v", got, tc.want)
				}
				// The compaction heuristic must be able to compare the new ops.
				if got[0].Op != tc.want[0].Op {
					t.Fatal("piece operations differ")
				}
			})
		}
	}
}

func TestParseInstructionsDerefMalformed(t *testing.T) {
	for _, expr := range [][]byte{
		{0x06},                         // no address
		{0x53, 0x06},                   // register location, not a stack value
		{0x90, 3, 0x06},                // extended register location
		{0x93, 8, 0x06},                // piece consumed the address
		{0x91},                         // truncated base
		{0x73, 0x80},                   // truncated register offset
		{0x91, 0, 0x06, 0x93, 0x80},    // truncated piece size
		{0x91, 0, 0x06, 0x93, 4, 0x9c}, // missing final piece in composite
		{0x91, 0, 0x06, 0x53},          // two independent locations
		{0x91, 0, 0x06, 0x9f},          // stack_value is not implemented
		{0x91, 0, 0x94, 4},             // deref_size is not DW_OP_deref
		{0x91, 0xff, 0xff, 0xff, 0xff, 0x77, 0x06}, // frame offset below MinInt32
	} {
		t.Run(hex.EncodeToString(expr), func(t *testing.T) {
			if pieces, err := ParseInstructions(expr, 8, 8); err == nil {
				t.Fatalf("accepted malformed/unsupported expression: %#v", pieces)
			}
		})
	}
	for _, ptrSize := range []uint8{0, 1, 2, 3, 16} {
		if _, err := ParseInstructions([]byte{0x91, 0, 0x06}, ptrSize, 8); err == nil {
			t.Fatalf("accepted pointer size %d", ptrSize)
		}
	}
}
