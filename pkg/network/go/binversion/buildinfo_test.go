// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package binversion

import (
	"bytes"
	"errors"
	"os"
	"runtime"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/util/safeelf"
)

func TestFindBuildInfoSkipsUnalignedMagic(t *testing.T) {
	const headerOffset = 64
	data := make([]byte, headerOffset+buildInfoSize)
	copy(data[1:], buildInfoMagic)
	copy(data[headerOffset:], buildInfoMagic)
	data[headerOffset+14] = 8
	data[headerOffset+15] = 2

	header, err := findBuildInfoWithTimeout(t, data)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(header, data[headerOffset:]) {
		t.Errorf("got %x, want header at offset %d", header, headerOffset)
	}
}

func TestFindBuildInfoRejectsUnalignedMagic(t *testing.T) {
	data := make([]byte, 1+buildInfoSize)
	copy(data[1:], buildInfoMagic)

	if _, err := findBuildInfoWithTimeout(t, data); !errors.Is(err, ErrNotGoExe) {
		t.Errorf("got error %v, want %v", err, ErrNotGoExe)
	}
}

// findBuildInfoTimeout bounds every findBuildInfo call in these tests, so
// that a regression of the alignment bug (an endless scan loop, see #60958)
// fails the test instead of hanging until the global `go test` timeout. A
// correct scan of a 64KB buffer takes microseconds.
const findBuildInfoTimeout = time.Second

// newBuildInfoBuffer returns a zeroed buffer of the given size with
// buildInfoMagic written at each of the given offsets. Offsets listed in
// validHeaders also get a pointer size and an inline-strings flag, making them
// a well-formed build info header.
func newBuildInfoBuffer(t *testing.T, size int, magicOffsets []int, validHeaders []int) []byte {
	t.Helper()
	data := make([]byte, size)
	for _, off := range magicOffsets {
		require.LessOrEqual(t, off+len(buildInfoMagic), size, "magic at offset %d does not fit", off)
		copy(data[off:], buildInfoMagic)
	}
	for _, off := range validHeaders {
		require.LessOrEqual(t, off+buildInfoSize, size, "header at offset %d does not fit", off)
		copy(data[off:], buildInfoMagic)
		data[off+14] = 8 // pointer size
		data[off+15] = 2 // inline strings
	}
	return data
}

// findBuildInfoWithTimeout runs findBuildInfo in a goroutine and fails the test
// if it does not return within findBuildInfoTimeout.
func findBuildInfoWithTimeout(t *testing.T, data []byte) ([]byte, error) {
	t.Helper()
	type result struct {
		header []byte
		err    error
	}
	done := make(chan result, 1)
	go func() {
		header, err := findBuildInfo(data)
		done <- result{header: header, err: err}
	}()

	select {
	case res := <-done:
		return res.header, res.err
	case <-time.After(findBuildInfoTimeout):
		// The goroutine keeps spinning, but the test fails instead of hanging.
		t.Fatalf("findBuildInfo did not return within %s (endless scan loop?)", findBuildInfoTimeout)
		return nil, nil
	}
}

// offsetIn returns the offset in data at which header starts.
func offsetIn(data, header []byte) int {
	return len(data) - len(header)
}

func TestFindBuildInfoAlignment(t *testing.T) {
	tests := []struct {
		name string
		// size of the scanned buffer; 0 means 128 bytes past the last
		// offset (or an empty buffer when there are no offsets).
		size int
		// unaligned (or otherwise ignored) magic occurrences.
		magicOffsets []int
		// well-formed headers.
		validHeaders []int
		// expected offset of the returned header, or -1 for ErrNotGoExe.
		wantOffset int
	}{
		// (a) aligned header found directly.
		{name: "aligned at 0", validHeaders: []int{0}, wantOffset: 0},
		{name: "aligned at 16", validHeaders: []int{16}, wantOffset: 16},
		{name: "aligned at 32", validHeaders: []int{32}, wantOffset: 32},
		{name: "first aligned header wins", validHeaders: []int{16, 64}, wantOffset: 16},

		// (b) unaligned first match with i%32 in 1..15. The old rounding
		// expression `&^buildInfoAlign` did not advance the slice for these
		// offsets and looped forever.
		{name: "unaligned 1 then aligned 16", magicOffsets: []int{1}, validHeaders: []int{16}, wantOffset: 16},
		{name: "unaligned 1 then aligned 64", magicOffsets: []int{1}, validHeaders: []int{64}, wantOffset: 64},
		{name: "unaligned 8 then aligned 64", magicOffsets: []int{8}, validHeaders: []int{64}, wantOffset: 64},
		{name: "unaligned 15 then aligned 32", magicOffsets: []int{15}, validHeaders: []int{32}, wantOffset: 32},
		{name: "unaligned 33 then aligned 64", magicOffsets: []int{33}, validHeaders: []int{64}, wantOffset: 64},
		{name: "unaligned 47 then aligned 64", magicOffsets: []int{47}, validHeaders: []int{64}, wantOffset: 64},

		// (c) unaligned first match with i%32 in 18..31. The old expression
		// skipped ahead to a misaligned position and missed the valid header.
		{name: "unaligned 18 then aligned 32", magicOffsets: []int{18}, validHeaders: []int{32}, wantOffset: 32},
		{name: "unaligned 18 then aligned 64", magicOffsets: []int{18}, validHeaders: []int{64}, wantOffset: 64},
		{name: "unaligned 24 then aligned 64", magicOffsets: []int{24}, validHeaders: []int{64}, wantOffset: 64},
		{name: "unaligned 31 then aligned 64", magicOffsets: []int{31}, validHeaders: []int{64}, wantOffset: 64},
		{name: "unaligned 50 then aligned 96", magicOffsets: []int{50}, validHeaders: []int{96}, wantOffset: 96},

		// Several unaligned matches before the aligned one.
		{name: "many unaligned then aligned", magicOffsets: []int{1, 17, 34, 51, 70}, validHeaders: []int{96}, wantOffset: 96},

		// (d) no usable header.
		{name: "empty buffer", wantOffset: -1},
		{name: "no magic", size: 4096, wantOffset: -1},
		{name: "only unaligned 1", magicOffsets: []int{1}, wantOffset: -1},
		{name: "only unaligned 18", magicOffsets: []int{18}, wantOffset: -1},
		{name: "only unaligned, many", magicOffsets: []int{1, 17, 18, 33, 50, 100, 1000}, wantOffset: -1},
		{name: "aligned magic too close to the end", size: 64 + buildInfoSize - 1, magicOffsets: []int{64}, wantOffset: -1},
		{name: "unaligned then truncated aligned header", size: 64 + buildInfoSize - 1, magicOffsets: []int{1, 64}, wantOffset: -1},
		{name: "aligned header exactly at the end", size: 64 + buildInfoSize, magicOffsets: []int{1}, validHeaders: []int{64}, wantOffset: 64},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			size := tt.size
			if size == 0 {
				for _, off := range append(append([]int{}, tt.magicOffsets...), tt.validHeaders...) {
					size = max(size, off+128)
				}
			}
			data := newBuildInfoBuffer(t, size, tt.magicOffsets, tt.validHeaders)

			header, err := findBuildInfoWithTimeout(t, data)
			if tt.wantOffset < 0 {
				require.ErrorIs(t, err, ErrNotGoExe)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantOffset, offsetIn(data, header))
		})
	}
}

// TestFindBuildInfoOffsetSweep mirrors the layout ReadElfBuildInfo scans: a
// 64KB buffer with a stray magic at every offset in 0..63 and, when that
// offset is unaligned, a valid aligned header further into the buffer.
func TestFindBuildInfoOffsetSweep(t *testing.T) {
	const validHeaderOffset = 4096
	for off := 0; off < 64; off++ {
		t.Run(strconv.Itoa(off), func(t *testing.T) {
			var data []byte
			wantOffset := off
			if off%buildInfoAlign == 0 {
				data = newBuildInfoBuffer(t, maxSizeToRead, nil, []int{off})
			} else {
				data = newBuildInfoBuffer(t, maxSizeToRead, []int{off}, []int{validHeaderOffset})
				wantOffset = validHeaderOffset
			}

			header, err := findBuildInfoWithTimeout(t, data)
			require.NoError(t, err)
			assert.Equal(t, wantOffset, offsetIn(data, header))
		})
	}
}

// TestReadElfBuildInfoSelf checks ReadElfBuildInfo end to end against the
// running test binary, which is a real Go executable.
func TestReadElfBuildInfoSelf(t *testing.T) {
	exe, err := os.Executable()
	require.NoError(t, err)
	elfFile, err := safeelf.Open(exe)
	if err != nil {
		t.Skipf("test binary is not an ELF file: %v", err)
	}
	defer elfFile.Close()

	vers, err := ReadElfBuildInfo(elfFile)
	require.NoError(t, err)
	assert.Equal(t, runtime.Version(), vers)
}
