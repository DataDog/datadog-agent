// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package common

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// padTo returns ASCII filler of length n followed by suffix.
func padTo(n int, suffix string) []byte {
	return []byte(strings.Repeat("a", n) + suffix)
}

func TestIsTextFile(t *testing.T) {
	// "ログ収集: " is 3+3+3+3+1+1 = 14 bytes; repeated, byte 128 falls inside
	// a 3-byte character, which is the reported failure mode.
	japanese := []byte(strings.Repeat("ログ収集: ", 20) + "\n")
	require.False(t, utf8.Valid(japanese[:TextSampleSize]),
		"fixture must cut a character at the sample boundary")

	// gzip header followed by high bytes, like a compressed rotated log.
	binary := []byte{0x1f, 0x8b, 0x08, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x03}
	for i := 0; i < 500; i++ {
		binary = append(binary, byte(255-i%256))
	}

	tests := []struct {
		name    string
		content []byte
		isText  bool
	}{
		// A valid multi-byte character split by the end of the sample.
		{"2-byte rune cut after 1 byte", padTo(TextSampleSize-1, "é more text"), true},
		{"3-byte rune cut after 1 byte", padTo(TextSampleSize-1, "あ more text"), true},
		{"3-byte rune cut after 2 bytes", padTo(TextSampleSize-2, "あ more text"), true},
		{"4-byte rune cut after 1 byte", padTo(TextSampleSize-1, "😀 more text"), true},
		{"4-byte rune cut after 2 bytes", padTo(TextSampleSize-2, "😀 more text"), true},
		{"4-byte rune cut after 3 bytes", padTo(TextSampleSize-3, "😀 more text"), true},
		{"multi-byte rune ending exactly at the sample end", padTo(TextSampleSize-3, "あ more text"), true},
		{"japanese text", japanese, true},

		// Invalid bytes must still be rejected, including near the sample end.
		{"invalid byte in the middle", padTo(60, "\xff"+strings.Repeat("a", 100)), false},
		{"invalid lead byte as last sample byte", padTo(TextSampleSize-1, "\xff more text"), false},
		{"stray continuation byte as last sample byte", padTo(TextSampleSize-1, "\x80 more text"), false},
		{"lead byte followed by ASCII at sample end", padTo(TextSampleSize-2, "\xe3a more text"), false},
		{"overlong lead byte at sample end", padTo(TextSampleSize-2, "\xf0\x80 more text"), false},
		// The character crossing the sample end must be valid past it too.
		{"2-byte lead at sample end, ASCII after it", padTo(TextSampleSize-1, "\xc3A more text"), false},
		{"3-byte lead at sample end, ASCII after it", padTo(TextSampleSize-1, "\xe3A more text"), false},
		{"3-byte rune cut at sample end, ASCII as its last byte", padTo(TextSampleSize-2, "\xe3\x81A more text"), false},
		{"4-byte rune cut at sample end, bad continuation after it", padTo(TextSampleSize-1, "\xf0\x9f\x98A more text"), false},
		{"file ending one byte past the sample, mid 3-byte character", padTo(TextSampleSize-1, "\xe3\x81"), false},
		{"file ending two bytes past the sample, mid 4-byte character", padTo(TextSampleSize-1, "\xf0\x9f\x98"), false},
		{"file ending right after a character crossing the sample end", padTo(TextSampleSize-1, "あ"), true},
		{"binary", binary, false},

		// Files shorter than the sample.
		{"empty file", []byte{}, true},
		{"short text file", []byte("short log line\n"), true},
		{"short japanese file", []byte("ログ収集\n"), true},
		{"short file with invalid byte", []byte("abc\xffdef"), false},
		// A partial character at the real end of the file is invalid UTF-8,
		// not a sample cut.
		{"short file ending mid-character", []byte("abc\xc3"), false},
		{"short file ending mid 3-byte character", []byte("ログ\xe3\x81"), false},
		{"file of exactly sample size ending mid-character", padTo(TextSampleSize-1, "\xc3"), false},
		{"file one byte longer than sample, cut mid-character", padTo(TextSampleSize-1, "é"), true},
	}

	dir := t.TempDir()
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(dir, strings.Repeat("f", i+1)+".log")
			require.NoError(t, os.WriteFile(path, tt.content, 0644))
			f, err := os.Open(path)
			require.NoError(t, err)
			defer f.Close()

			isText, err := IsTextFile(f)
			require.NoError(t, err)
			assert.Equal(t, tt.isText, isText)

			// The check must not move the file offset.
			off, err := f.Seek(0, 1)
			require.NoError(t, err)
			assert.Zero(t, off)
		})
	}
}

func TestTrimIncompleteRune(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"empty", "", ""},
		{"ascii", "abc", "abc"},
		{"complete 3-byte rune", "aあ", "aあ"},
		{"partial 2-byte rune", "a\xc3", "a"},
		{"partial 3-byte rune, 2 bytes", "a\xe3\x81", "a"},
		{"partial 4-byte rune, 3 bytes", "a\xf0\x9f\x98", "a"},
		{"only a partial rune", "\xe3\x81", ""},
		{"invalid lead byte kept", "a\xff", "a\xff"},
		{"stray continuation bytes kept", "a\x80\x80\x80", "a\x80\x80\x80"},
		{"overlong sequence kept", "a\xf0\x80", "a\xf0\x80"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, []byte(tt.want), trimIncompleteRune([]byte(tt.in)))
		})
	}
}

type failingReaderAt struct{}

func (failingReaderAt) ReadAt([]byte, int64) (int, error) {
	return 0, os.ErrPermission
}

func TestIsTextFileReadError(t *testing.T) {
	isText, err := IsTextFile(failingReaderAt{})
	assert.ErrorIs(t, err, os.ErrPermission)
	assert.False(t, isText)
}
