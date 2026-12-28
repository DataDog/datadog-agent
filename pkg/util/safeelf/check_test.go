// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package safeelf

import (
	"bytes"
	"debug/elf" //nolint:depguard
	"encoding/binary"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An image describes an ELF file of empty sections, between the null section and
// the section of names, which is the last one.
type image struct {
	class    elf.Class
	data     elf.Data
	sections int
	names    string // of each section, at offset 1 of the table
	edit     func(h *elf.Header64, first, names *elf.Section64)
}

// bytes returns the file.
func (m image) bytes(t *testing.T) []byte {
	t.Helper()
	var bo binary.ByteOrder = binary.LittleEndian
	if m.data == elf.ELFDATA2MSB {
		bo = binary.BigEndian
	}
	table := "\x00" + m.names + "\x00.shstrtab\x00"
	h := elf.Header64{
		Version: uint32(elf.EV_CURRENT), Phentsize: 56, Shoff: 64, Shentsize: 64,
		Shnum: uint16(m.sections + 2), Shstrndx: uint16(m.sections + 1),
	}
	if m.class == elf.ELFCLASS32 {
		h.Phentsize, h.Shoff, h.Shentsize = 32, 52, 40
	}
	copy(h.Ident[:], elf.ELFMAG)
	h.Ident[elf.EI_CLASS], h.Ident[elf.EI_DATA], h.Ident[elf.EI_VERSION] = byte(m.class), byte(m.data), byte(elf.EV_CURRENT)
	var first elf.Section64
	if m.sections+2 >= int(elf.SHN_LORESERVE) {
		h.Shnum, h.Shstrndx = 0, uint16(elf.SHN_XINDEX)
		first.Size, first.Link = uint64(m.sections+2), uint32(m.sections+1)
	}
	names := elf.Section64{
		Name: uint32(len(m.names) + 2), Type: uint32(elf.SHT_STRTAB), Size: uint64(len(table)),
		Off: h.Shoff + uint64(m.sections+2)*uint64(h.Shentsize),
	}
	if m.edit != nil {
		m.edit(&h, &first, &names)
	}

	var b bytes.Buffer
	write := func(s elf.Section64) {
		var v any = s
		if m.class == elf.ELFCLASS32 {
			v = elf.Section32{
				Name: s.Name, Type: s.Type, Flags: uint32(s.Flags), Off: uint32(s.Off), Size: uint32(s.Size), Link: s.Link, Info: s.Info,
			}
		}
		require.NoError(t, binary.Write(&b, bo, v))
	}
	if m.class == elf.ELFCLASS32 {
		require.NoError(t, binary.Write(&b, bo, elf.Header32{
			Ident: h.Ident, Version: h.Version, Shoff: uint32(h.Shoff), Phoff: uint32(h.Phoff), Phentsize: h.Phentsize,
			Phnum: h.Phnum, Shentsize: h.Shentsize, Shnum: h.Shnum, Shstrndx: h.Shstrndx,
		}))
	} else {
		require.NoError(t, binary.Write(&b, bo, h))
	}
	write(first)
	for range m.sections {
		write(elf.Section64{Name: 1, Type: uint32(elf.SHT_NOBITS)})
	}
	write(names)
	b.WriteString(table)
	return b.Bytes()
}

// TestNewFile checks that NewFile reads what debug/elf reads, except for headers
// and section names that take far more memory than those of a linked file.
func TestNewFile(t *testing.T) {
	// 4093 of them take maxNames with the name of the section of names.
	long := strings.Repeat("a", (maxNames-len(".shstrtab"))/4093)
	for _, tt := range []struct {
		name     string
		sections int
		names    string
		edit     func(h *elf.Header64, first, names *elf.Section64)
		want     string
	}{
		{name: "linked file", sections: 30, names: ".text"},
		{name: "many sections", sections: 70_000, names: ".text._Z1fv"},
		{name: "most names", sections: 4093, names: long},
		{name: "largest table", sections: 1, names: strings.Repeat("a", maxNames-len("\x00\x00.shstrtab\x00"))},
		{name: "most sections", sections: maxHeaders/64 - 2, names: ".text"},
		{name: "names past the bound", sections: 4093, names: long + "a", want: "ELF section names too large"},
		{name: "names past the bound in many sections", sections: 70_000, names: long[:1000], want: "ELF section names too large"},
		{name: "table past the bound", sections: 1, edit: func(_ *elf.Header64, _, names *elf.Section64) {
			names.Size = maxNames + 1
		}, want: "ELF section names too large"},
		{name: "compressed table", sections: 1, edit: func(_ *elf.Header64, _, names *elf.Section64) {
			names.Flags = uint64(elf.SHF_COMPRESSED | elf.SHF_STRINGS)
		}, want: "compressed ELF section names"},
		{name: "sections past the bound", sections: 1, edit: func(h *elf.Header64, first, _ *elf.Section64) {
			h.Shnum, first.Size = 0, maxHeaders/64+1
		}, want: "ELF headers too large"},
		{name: "segments past the bound", sections: 1, edit: func(h *elf.Header64, first, _ *elf.Section64) {
			h.Phnum, first.Info = math.MaxUint16, maxHeaders/56+1
		}, want: "ELF headers too large"},
		{name: "large headers", sections: 1, edit: func(h *elf.Header64, _, _ *elf.Section64) {
			h.Phnum, h.Phentsize = 1000, math.MaxUint16
		}, want: "ELF headers too large"},
		{name: "large section headers", sections: 1000, edit: func(h *elf.Header64, _, _ *elf.Section64) {
			h.Shentsize = math.MaxUint16
		}, want: "ELF headers too large"},
		{name: "large headers beside many sections", sections: 1, edit: func(h *elf.Header64, first, _ *elf.Section64) {
			h.Phnum, h.Phentsize = 1000, math.MaxUint16
			h.Shnum, first.Size = 0, uint64(elf.SHN_LORESERVE)
		}, want: "ELF headers too large"},
		{name: "table past the bound beside many segments", sections: 1, edit: func(h *elf.Header64, first, names *elf.Section64) {
			h.Phnum, first.Info = math.MaxUint16, math.MaxUint16
			names.Size = maxNames + 1
		}, want: "ELF section names too large"},
	} {
		for _, class := range []elf.Class{elf.ELFCLASS32, elf.ELFCLASS64} {
			for _, data := range []elf.Data{elf.ELFDATA2LSB, elf.ELFDATA2MSB} {
				t.Run(fmt.Sprint(tt.name, "/", class, "/", data), func(t *testing.T) {
					b := image{class: class, data: data, sections: tt.sections, names: tt.names, edit: tt.edit}.bytes(t)
					file, err := NewFile(bytes.NewReader(b))
					if tt.want != "" {
						require.EqualError(t, err, tt.want)
						return
					}
					require.NoError(t, err)
					require.Len(t, file.Sections, tt.sections+2)
					assert.Equal(t, tt.names, file.Sections[tt.sections].Name)
					assert.Equal(t, ".shstrtab", file.Sections[tt.sections+1].Name)
				})
			}
		}
	}
}

// TestNewFileWideHeaders checks the bound on names that every other header of a
// file gives, as section headers of twice the size are read.
func TestNewFileWideHeaders(t *testing.T) {
	name := strings.Repeat("a", 100_000)
	for _, class := range []elf.Class{elf.ELFCLASS32, elf.ELFCLASS64} {
		for sections, want := range map[int]string{
			maxNames / 100_000:   "",
			maxNames/100_000 + 1: "ELF section names too large",
		} {
			t.Run(fmt.Sprint(class, "/", sections), func(t *testing.T) {
				b := image{class: class, data: elf.ELFDATA2LSB, sections: 2*sections + 1, names: name, edit: func(h *elf.Header64, _, _ *elf.Section64) {
					h.Shentsize *= 2
					h.Shnum, h.Shstrndx = uint16(sections+2), uint16(sections+1)
				}}.bytes(t)
				file, err := NewFile(bytes.NewReader(b))
				if want != "" {
					require.EqualError(t, err, want)
					return
				}
				require.NoError(t, err)
				require.Len(t, file.Sections, sections+2)
				assert.Equal(t, name, file.Sections[sections].Name)
			})
		}
	}
}

// A changingReader reads a file each of whose bytes changes after a number of
// reads.
type changingReader struct {
	*bytes.Reader
	left []int // reads of each byte before it changes
}

func (r *changingReader) ReadAt(b []byte, off int64) (int, error) {
	n, err := r.Reader.ReadAt(b, off)
	for i := range n {
		if left := &r.left[off+int64(i)]; *left > 0 {
			*left--
		} else {
			b[i] ^= 0xff
		}
	}
	return n, err
}

// TestNewFileWritten checks that the headers and the names that NewFile returns
// are those that it checked, for a file that a process writes meanwhile.
func TestNewFileWritten(t *testing.T) {
	for _, tt := range []struct {
		class      elf.Class
		first, end int // of the first section header
	}{
		{elf.ELFCLASS32, 52, 92},
		{elf.ELFCLASS64, 64, 128},
	} {
		// The sections by the length of their name. debug/elf reads a table past
		// 10 MiB in several reads.
		for length, sections := range map[int]int{5: 70_000, 6: 3, 11 << 20: 1} {
			t.Run(fmt.Sprint(tt.class, "/", length), func(t *testing.T) {
				b := image{class: tt.class, data: elf.ELFDATA2LSB, sections: sections, names: strings.Repeat("a", length)}.bytes(t)
				want, err := elf.NewFile(bytes.NewReader(b))
				require.NoError(t, err)

				left := slices.Repeat([]int{1}, len(b))
				if sections >= int(elf.SHN_LORESERVE) {
					// The first header gives the number of sections, so check
					// reads it before the table that holds it.
					for i := tt.first; i < tt.end; i++ {
						left[i]++
					}
				}
				file, err := NewFile(&changingReader{bytes.NewReader(b), left})
				require.NoError(t, err)
				assert.Equal(t, want.FileHeader, file.FileHeader)
				require.Len(t, file.Sections, len(want.Sections))
				for i, s := range want.Sections {
					require.Equal(t, s.SectionHeader, file.Sections[i].SectionHeader)
				}
				table, err := file.Section(".shstrtab").Data()
				require.NoError(t, err)
				assert.Equal(t, byte(0xff), table[0], "the sections come from the file, whose bytes have changed")
			})
		}
	}
}

// TestSnapshotOverlap checks that a byte of a file that a process writes has one
// value in all the parts that hold it.
func TestSnapshotOverlap(t *testing.T) {
	b := []byte("0123456789")
	for off := range len(b) {
		for n := range len(b) - off + 1 {
			s := &snapshot{ReaderAt: &changingReader{bytes.NewReader(b), slices.Repeat([]int{1}, len(b))}}
			_, err := s.read(3, 4)
			require.NoError(t, err)
			data, err := s.read(uint64(off), uint64(n))
			require.NoError(t, err)
			require.Equal(t, b[off:off+n], data, "%d bytes at %d", n, off)
		}
	}
}

// TestNewFileBadName checks that a name out of its table ends the search for the
// names, as it does in debug/elf.
func TestNewFileBadName(t *testing.T) {
	for name, edit := range map[string]func(_ *elf.Header64, first, names *elf.Section64){
		"out of the table": func(_ *elf.Header64, first, _ *elf.Section64) { first.Name = math.MaxUint32 },
		"without an end": func(_ *elf.Header64, first, names *elf.Section64) {
			first.Name = names.Name
			names.Size--
		},
	} {
		t.Run(name, func(t *testing.T) {
			b := image{class: elf.ELFCLASS64, data: elf.ELFDATA2LSB, sections: 6, names: strings.Repeat("a", maxNames/5), edit: edit}.bytes(t)
			_, err := NewFile(bytes.NewReader(b))
			assert.ErrorContains(t, err, "bad section name index")
		})
	}
}

// A panicReader is a file whose reads panic.
type panicReader struct{}

func (panicReader) ReadAt([]byte, int64) (int, error) { panic("read") }

// TestNewFilePanic checks that a panic is an error.
func TestNewFilePanic(t *testing.T) {
	file, err := NewFile(panicReader{})
	assert.Nil(t, file)
	assert.EqualError(t, err, "reading ELF file panicked: read")
}

// TestNewFileMalformed checks that NewFile refuses the malformed files that
// debug/elf refuses, and those alone.
func TestNewFileMalformed(t *testing.T) {
	same := func(t *testing.T, b []byte) error {
		t.Helper()
		_, want := elf.NewFile(bytes.NewReader(b))
		_, err := NewFile(bytes.NewReader(b))
		require.Equal(t, want == nil, err == nil, "%d bytes: %v, debug/elf: %v", len(b), err, want)
		require.NotContains(t, fmt.Sprint(err), "panicked", "%d bytes", len(b))
		return err
	}
	file := image{class: elf.ELFCLASS64, data: elf.ELFDATA2LSB, sections: 3, names: strings.Repeat("a", 1000)}
	whole := file.bytes(t)
	for n := range len(whole) {
		same(t, whole[:n])
	}
	header := append([]byte("#"), whole[1:64]...)
	assert.ErrorContains(t, same(t, header), "bad magic number")
	for _, tt := range []struct {
		name string
		edit func(h *elf.Header64, first, names *elf.Section64)
		want string
	}{
		{name: "no sections", edit: func(h *elf.Header64, _, _ *elf.Section64) {
			h.Shoff, h.Shnum, h.Shstrndx, h.Phoff = 0, 0, 0, math.MaxInt64
		}},
		{name: "unknown class", edit: func(h *elf.Header64, _, _ *elf.Section64) {
			h.Ident[elf.EI_CLASS] = 9
		}, want: "unknown ELF class"},
		{name: "unknown byte order", edit: func(h *elf.Header64, _, _ *elf.Section64) {
			h.Ident[elf.EI_DATA] = 9
		}, want: "unknown ELF data encoding"},
		{name: "no names", edit: func(h *elf.Header64, first, _ *elf.Section64) {
			h.Shstrndx, first.Size = 0, maxNames+1
		}},
		{name: "segment header empty", edit: func(h *elf.Header64, _, _ *elf.Section64) {
			h.Phnum, h.Phentsize = 1, 0
		}, want: "invalid ELF phentsize"},
		{name: "most segments", edit: func(h *elf.Header64, first, _ *elf.Section64) {
			h.Phnum, first.Info = math.MaxUint16, maxHeaders/uint32(h.Phentsize)
		}, want: "EOF"},
		{name: "names out of range", edit: func(h *elf.Header64, _, _ *elf.Section64) {
			h.Shstrndx = 9
		}, want: "invalid ELF shstrndx"},
		{name: "offset out of range", edit: func(h *elf.Header64, _, _ *elf.Section64) {
			h.Shoff = math.MaxUint64
		}, want: "negative offset"},
		{name: "section header empty", edit: func(h *elf.Header64, _, _ *elf.Section64) {
			h.Shentsize = 0
		}, want: "invalid ELF shentsize"},
		{name: "section header short", edit: func(h *elf.Header64, _, _ *elf.Section64) {
			h.Shentsize = 8
		}, want: "invalid ELF shentsize"},
		{name: "table out of range", edit: func(_ *elf.Header64, _, names *elf.Section64) {
			names.Off = math.MaxUint64
		}, want: "negative offset"},
		{name: "table shorter", edit: func(_ *elf.Header64, _, names *elf.Section64) {
			names.Size = 3
		}, want: "bad section name index"},
		{name: "name out of range", edit: func(_ *elf.Header64, _, names *elf.Section64) {
			names.Name = math.MaxUint32
		}, want: "bad section name index"},
		{name: "few sections in first", edit: func(h *elf.Header64, first, _ *elf.Section64) {
			h.Shnum, first.Size = 0, 5
		}, want: "invalid ELF shnum contained in sh_size"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			file.edit = tt.edit
			if err := same(t, file.bytes(t)); tt.want != "" {
				require.ErrorContains(t, err, tt.want)
			}
		})
	}
}

// TestOpen checks that Open reads the executable of the test as debug/elf does,
// and that Close closes it.
func TestOpen(t *testing.T) {
	exe, err := os.Executable()
	require.NoError(t, err)
	want, err := elf.Open(exe)
	if err != nil {
		t.Skipf("the executable is no ELF file: %v", err)
	}
	defer want.Close()
	file, err := Open(exe)
	require.NoError(t, err)
	require.Len(t, file.Sections, len(want.Sections))
	for i, s := range want.Sections {
		assert.Equal(t, s.SectionHeader, file.Sections[i].SectionHeader)
	}
	require.NoError(t, file.Close())
	_, err = file.Section(".text").Data()
	assert.ErrorIs(t, err, os.ErrClosed)
	assert.NoError(t, file.Close())

	file, err = Open(exe)
	require.NoError(t, err)
	require.NoError(t, file.closer.Close())
	assert.ErrorIs(t, file.Close(), os.ErrClosed)
}

// TestOpenRefused checks that Open closes the file that it refuses.
func TestOpenRefused(t *testing.T) {
	path := filepath.Join(t.TempDir(), "file")
	_, err := Open(path)
	assert.ErrorIs(t, err, os.ErrNotExist)

	b := image{class: elf.ELFCLASS64, data: elf.ELFDATA2LSB, sections: 1, edit: func(_ *elf.Header64, _, names *elf.Section64) {
		names.Size = maxNames + 1
	}}.bytes(t)
	require.NoError(t, os.WriteFile(path, b, 0o644))
	// A garbage collection would close the file.
	defer debug.SetGCPercent(debug.SetGCPercent(-1))
	_, err = Open(path)
	assert.EqualError(t, err, "ELF section names too large")
	links, err := filepath.Glob("/proc/self/fd/*")
	require.NoError(t, err)
	for _, link := range links {
		name, _ := os.Readlink(link)
		assert.NotEqual(t, path, name, "Open left the file open")
	}
}
