// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && bpf

package symdb

import (
	"debug/dwarf"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestProcessLocationsDeref(t *testing.T) {
	for _, ptrSize := range []int{4, 8} {
		b := packagesIterator{pointerSize: ptrSize}
		block := subprogBlock{lowpc: 100, highpc: 200}
		for _, tc := range []struct {
			name      string
			expr      []byte
			available bool
		}{
			{"escaped local", []byte{0x91, 0x68, 0x06}, true},
			{"explicit piece", []byte{0x91, 0x68, 0x06, 0x93, 24}, true},
			{"incomplete", []byte{0x91, 0x68, 0x06, 0x93, 8, 0x93, 16}, false},
			{"invalid register deref", []byte{0x53, 0x06}, false},
		} {
			t.Run(fmt.Sprintf("%s/ptr%d", tc.name, ptrSize), func(t *testing.T) {
				ranges, err := b.processLocations(nil, block, 42, &dwarf.Field{
					Attr: dwarf.AttrLocation, Class: dwarf.ClassExprLoc, Val: tc.expr,
				}, 24)
				require.NoError(t, err)
				if tc.available {
					require.Len(t, ranges, 1)
					require.Equal(t, uint64(100), ranges[0][0])
					require.Equal(t, uint64(200), ranges[0][1])
				} else {
					require.Empty(t, ranges)
				}
			})
		}
	}
}
