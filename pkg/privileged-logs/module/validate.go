// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

//go:build linux

package module

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/DataDog/datadog-agent/pkg/privileged-logs/common"
)

func isAllowed(path, allowedPrefix string) bool {
	// File names ending with .log are allowed regardless of where they are
	// located in the file system.
	if strings.ToLower(filepath.Ext(path)) == ".log" {
		return true
	}

	// Files in the allowed prefix are allowed regardless of the file name.
	if !strings.HasSuffix(allowedPrefix, "/") {
		allowedPrefix = allowedPrefix + "/"
	}
	if strings.HasPrefix(path, allowedPrefix) {
		return true
	}

	// Files which have any ancestor directory named "logs" are allowed
	// regardless of the file name.
	dir := filepath.Dir(path)
	parts := strings.SplitSeq(dir, "/")
	for part := range parts {
		if strings.ToLower(part) == "logs" {
			return true
		}
	}

	return false
}

// textSampleSize is the number of bytes isTextFile reads from the start of a
// file to decide whether it is text.
const textSampleSize = 128

// isTextFile checks if the given file is a text file by reading the first
// textSampleSize bytes and checking if they are valid UTF-8.  Note that empty
// files are considered text files.
//
// When the file is longer than the sample, the sample can end partway through
// a multi-byte character (common with CJK text, where most characters are 3
// bytes).  The character that crosses the end of the sample is then read in
// full and must be valid; invalid bytes anywhere else still make the file count
// as binary.  When the whole file fits in the sample, it is validated as is:
// its last bytes really are the end of the file.
func isTextFile(file *os.File) bool {
	// Read enough bytes past the sample to complete a character that crosses
	// its end.
	buf := make([]byte, textSampleSize+utf8.UTFMax-1)
	// ReadAt ensures that the file offset is not modified.
	n, err := file.ReadAt(buf, 0)
	if err != nil && err != io.EOF {
		return false
	}
	if n <= textSampleSize {
		return utf8.Valid(buf[:n])
	}

	sample := trimIncompleteRune(buf[:textSampleSize])
	if len(sample) < textSampleSize {
		// A character starts in the sample and ends after it: it must
		// decode as one complete, valid character from the bytes read.
		// DecodeRune reports both an invalid sequence and one cut off by the
		// end of the file as (RuneError, 1).
		if r, size := utf8.DecodeRune(buf[len(sample):n]); r == utf8.RuneError && size == 1 {
			return false
		}
	}
	return utf8.Valid(sample)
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

func validateAndOpenWithPrefix(path, allowedPrefix string, toctou func()) (*os.File, error) {
	resolvedPath, err := resolveFollowPath(path)
	if err != nil {
		return nil, err
	}

	// Callback for tests to change the filesystem after we called EvalSymlinks,
	// in order to simulate a TOCTOU attack.
	if toctou != nil {
		toctou()
	}

	return validateResolvedAndOpen(resolvedPath, allowedPrefix)
}

func validateAndOpenNoFollowWithPrefix(path, allowedPrefix string) (*os.File, error) {
	resolvedPath, err := resolveNoFollowPath(path)
	if err != nil {
		return nil, err
	}
	return validateResolvedAndOpen(resolvedPath, allowedPrefix)
}

func resolveFollowPath(path string) (string, error) {
	if path == "" {
		return "", errors.New("empty file path provided")
	}

	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("relative path not allowed: %s", path)
	}

	resolvedPath, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", fmt.Errorf("failed to resolve path %s: %w", path, err)
	}
	return resolvedPath, nil
}

func resolveNoFollowPath(path string) (string, error) {
	if path == "" {
		return "", errors.New("empty file path provided")
	}

	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("relative path not allowed: %s", path)
	}

	// The caller has already canonicalized no-follow paths.
	return filepath.Clean(path), nil
}

func validateResolvedAndOpen(resolvedPath, allowedPrefix string) (*os.File, error) {
	if !isAllowed(resolvedPath, allowedPrefix) {
		return nil, fmt.Errorf("non-log file not allowed: %s", resolvedPath)
	}

	// Reject symlinks introduced after path resolution and all symlinks in
	// no-follow mode.
	file, err := common.OpenPathWithoutSymlinks(resolvedPath)
	if err != nil {
		return nil, fmt.Errorf("failed to open path %s: %w", resolvedPath, err)
	}

	fi, err := file.Stat()
	if err != nil {
		file.Close()
		// err already contains the path
		return nil, err
	}

	if !fi.Mode().IsRegular() {
		file.Close()
		return nil, fmt.Errorf("not a regular file: %s", resolvedPath)
	}

	if !isTextFile(file) {
		file.Close()
		return nil, fmt.Errorf("not a text file: %s", resolvedPath)
	}

	return file, nil
}

func validateAndOpen(path string) (*os.File, error) {
	return validateAndOpenWithPrefix(path, "/var/log/", nil)
}

func validateAndOpenNoFollow(path string) (*os.File, error) {
	return validateAndOpenNoFollowWithPrefix(path, "/var/log/")
}
