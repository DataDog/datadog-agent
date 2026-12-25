// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && bpf

package decode

import (
	"encoding/binary"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestIterateTruncatedSwissMapGroup checks that a group the capture cut short
// yields the entries it holds whole.
func TestIterateTruncatedSwissMapGroup(t *testing.T) {
	// A group of 8 slots of an 8-byte key and an 8-byte value after an
	// 8-byte control word, with slots 0 to 2 full.
	s := &goSwissMapHeaderType{
		ctrlOffset:          0,
		ctrlSize:            8,
		slotsOffset:         8,
		slotsSize:           8 * 16,
		slotsArrayEntrySize: 16,
		keyFieldOffset:      0,
		keyTypeSize:         8,
		valueFieldOffset:    8,
		valueTypeSize:       8,
	}
	group := make([]byte, 8+8*16)
	ctrl := uint64(0x8080808080000000)
	binary.LittleEndian.PutUint64(group, ctrl)
	for i := range 3 {
		binary.LittleEndian.PutUint64(group[8+16*i:], uint64(100+i))
	}
	keys := func(data []byte) []uint64 {
		var got []uint64
		_, err := iterateSwissMapGroup(s, data, unlimitedItems,
			func(key, _ []byte, _ int) (bool, error) {
				got = append(got, binary.LittleEndian.Uint64(key))
				return true, nil
			})
		require.NoError(t, err)
		return got
	}
	require.Equal(t, []uint64{100, 101, 102}, keys(group))
	// Cut in the middle of slot 1.
	require.Equal(t, []uint64{100}, keys(group[:8+16+4]))
	// Cut in the control word.
	require.Empty(t, keys(group[:4]))
}
