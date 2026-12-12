// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package common

import (
	"errors"
	"io"
	"unicode/utf8"
)

// TextSampleSize is the number of bytes IsTextFile reads from the start of a
// file to decide whether it is text.
const TextSampleSize = 128

// IsTextFile reports whether the file read by r looks like a text file: its
// first TextSampleSize bytes must be valid UTF-8.  Empty files are text files.
// The error is non-nil only when the file could not be read.
//
// When the file is longer than the sample, the sample can end partway through
// a multi-byte character (common with CJK text, where most characters are 3
// bytes).  The character that crosses the end of the sample is then read in
// full and must be valid; invalid bytes anywhere else still make the file count
// as binary.  When the whole file fits in the sample, it is validated as is:
// its last bytes really are the end of the file.
//
// ReadAt is used so that the file offset is not modified.
func IsTextFile(r io.ReaderAt) (bool, error) {
	// Read enough bytes past the sample to complete a character that crosses
	// its end.
	buf := make([]byte, TextSampleSize+utf8.UTFMax-1)
	n, err := r.ReadAt(buf, 0)
	if err != nil && !errors.Is(err, io.EOF) {
		return false, err
	}
	if n <= TextSampleSize {
		return utf8.Valid(buf[:n]), nil
	}

	sample := trimIncompleteRune(buf[:TextSampleSize])
	if len(sample) < TextSampleSize {
		// A character starts in the sample and ends after it: it must
		// decode as one complete, valid character from the bytes read.
		// DecodeRune reports both an invalid sequence and one cut off by the
		// end of the file as (RuneError, 1).
		if r, size := utf8.DecodeRune(buf[len(sample):n]); r == utf8.RuneError && size == 1 {
			return false, nil
		}
	}
	return utf8.Valid(sample), nil
}

// trimIncompleteRune drops a trailing incomplete UTF-8 sequence from b, if any.
// Only the last utf8.UTFMax-1 bytes are considered: anything longer cannot be
// the start of a valid rune that was cut off.  Bytes that can never start a
// valid rune are left in place so that utf8.Valid still rejects them.
func trimIncompleteRune(b []byte) []byte {
	for i := len(b) - 1; i >= 0 && i >= len(b)-(utf8.UTFMax-1); i-- {
		if !utf8.RuneStart(b[i]) {
			// Continuation byte: keep looking for the start of the rune.
			continue
		}
		if !utf8.FullRune(b[i:]) {
			return b[:i]
		}
		return b
	}
	return b
}
