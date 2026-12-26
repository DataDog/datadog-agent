// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && bpf

package object_test

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/dyninst/object"
	"github.com/DataDog/datadog-agent/pkg/dyninst/testprogs"
	"github.com/DataDog/datadog-agent/pkg/util/safeelf"
)

// TestSectionPastEndOfFile checks that a section whose file range extends
// past the end of the file is rejected when the file is opened. Mmapping such
// a section succeeds, but touching its pages past the end of the file raises
// SIGBUS, which crashes the process.
func TestSectionPastEndOfFile(t *testing.T) {
	cfgs := testprogs.MustGetCommonConfigs(t)
	binaryPath := testprogs.MustGetBinary(t, "simple", cfgs[0])
	patched := patchSectionHeader(t, binaryPath, ".gopclntab",
		func(fileSize int64, offset, size *uint64) {
			// Make the section end several pages past the end of the file.
			*size = uint64(fileSize) - *offset + 16<<10
		})

	for _, tc := range []struct {
		name string
		open func(string) (object.File, error)
	}{
		{"mmapping", func(p string) (object.File, error) {
			return object.OpenMMappingElfFile(p)
		}},
		{"with-dwarf", func(p string) (object.File, error) {
			return object.OpenElfFileWithDwarf(p)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, err := tc.open(patched)
			if err == nil {
				defer f.Close()
				sd, err := f.SectionData(f.Section(".gopclntab"))
				require.NoError(t, err)
				defer sd.Close()
				t.Fatalf(
					"opening a file with a section past EOF succeeded; "+
						"reading the section faulted: %v",
					readFaults(sd.Data()),
				)
			}
			require.ErrorContains(t, err, "extends past the end of the file")
		})
	}
}

// TestCompressionRatioLimit checks that a compressed section whose header
// claims an implausibly large decompressed size is rejected before it is
// decompressed.
func TestCompressionRatioLimit(t *testing.T) {
	cfgs := testprogs.MustGetCommonConfigs(t)
	binaryPath := testprogs.MustGetBinary(t, "simple", cfgs[0])
	data, err := os.ReadFile(binaryPath)
	require.NoError(t, err)
	ef, err := safeelf.NewFile(bytesReaderAt(data))
	require.NoError(t, err)
	s := ef.Section(".debug_info")
	require.NotNil(t, s)
	require.NotZero(t, s.Flags&safeelf.SHF_COMPRESSED)
	// The ch_size field of an Elf64_Chdr is at offset 8.
	binary.LittleEndian.PutUint64(data[s.Offset+8:], 100*s.FileSize)
	patched := filepath.Join(t.TempDir(), "patched")
	require.NoError(t, os.WriteFile(patched, data, 0o600))

	_, err = object.OpenElfFileWithDwarf(patched)
	require.ErrorContains(t, err, "compression ratio")
}

// readFaults reads every byte of data, the way a consumer of a section would,
// and reports whether doing so faulted. The fault is turned into a panic and
// recovered so that it fails the test instead of crashing the test binary.
func readFaults(data []byte) (faulted bool) {
	defer debug.SetPanicOnFault(debug.SetPanicOnFault(true))
	defer func() {
		if r := recover(); r != nil {
			faulted = true
		}
	}()
	var sum byte
	for _, b := range data {
		sum += b
	}
	readSink = sum
	return false
}

// readSink keeps the compiler from eliding the reads in readFaults.
var readSink byte

type bytesReaderAt []byte

func (b bytesReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if off >= int64(len(b)) {
		return 0, os.ErrInvalid
	}
	n := copy(p, b[off:])
	if n < len(p) {
		return n, os.ErrInvalid
	}
	return n, nil
}

// patchSectionHeader copies the ELF64 little-endian file at path, rewrites the
// offset and size of the named section's header with patch, and returns the
// path of the copy.
func patchSectionHeader(
	t *testing.T,
	path string,
	section string,
	patch func(fileSize int64, offset, size *uint64),
) string {
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	ef, err := safeelf.NewFile(bytesReaderAt(data))
	require.NoError(t, err)
	require.Equal(t, safeelf.ELFCLASS64, ef.Class)
	require.Equal(t, binary.LittleEndian, ef.ByteOrder)
	idx := slices.IndexFunc(ef.Sections, func(s *safeelf.Section) bool {
		return s.Name == section
	})
	require.NotEqual(t, -1, idx, "section %s not found", section)

	shoff := binary.LittleEndian.Uint64(data[0x28:])
	shentsize := uint64(binary.LittleEndian.Uint16(data[0x3a:]))
	sh := data[shoff+uint64(idx)*shentsize:]
	// sh_offset and sh_size of an Elf64_Shdr are at offsets 0x18 and 0x20.
	offset := binary.LittleEndian.Uint64(sh[0x18:])
	size := binary.LittleEndian.Uint64(sh[0x20:])
	patch(int64(len(data)), &offset, &size)
	binary.LittleEndian.PutUint64(sh[0x18:], offset)
	binary.LittleEndian.PutUint64(sh[0x20:], size)

	patched := filepath.Join(t.TempDir(), "patched")
	require.NoError(t, os.WriteFile(patched, data, 0o600))
	return patched
}
