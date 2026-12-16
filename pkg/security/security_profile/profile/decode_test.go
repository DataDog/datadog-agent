// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package profile

import (
	"compress/gzip"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func encodedTestProfile(t *testing.T, name string) []byte {
	t.Helper()
	p := New()
	p.Metadata.Name = name
	buf, err := p.EncodeJSON("")
	require.NoError(t, err)
	return buf.Bytes()
}

func writeGzipFile(t *testing.T, path string, content []byte) {
	t.Helper()
	f, err := os.Create(path)
	require.NoError(t, err)
	zw := gzip.NewWriter(f)
	_, err = zw.Write(content)
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	require.NoError(t, f.Close())
}

func TestDecodeGzipDoesNotWriteToDisk(t *testing.T) {
	t.Run("decompressed-path-absent", func(t *testing.T) {
		dir := t.TempDir()
		input := filepath.Join(dir, "dump.json.gz")
		writeGzipFile(t, input, encodedTestProfile(t, "gz-profile"))

		p := New()
		require.NoError(t, p.Decode(input))
		assert.Equal(t, "gz-profile", p.Metadata.Name)

		_, err := os.Lstat(filepath.Join(dir, "dump.json"))
		assert.ErrorIs(t, err, os.ErrNotExist)
	})

	t.Run("decompressed-path-is-symlink", func(t *testing.T) {
		dir := t.TempDir()
		target := filepath.Join(dir, "target")
		require.NoError(t, os.WriteFile(target, []byte("original"), 0o600))

		input := filepath.Join(dir, "dump.json.gz")
		writeGzipFile(t, input, encodedTestProfile(t, "gz-profile"))
		require.NoError(t, os.Symlink(target, filepath.Join(dir, "dump.json")))

		p := New()
		require.NoError(t, p.Decode(input))
		assert.Equal(t, "gz-profile", p.Metadata.Name)

		content, err := os.ReadFile(target)
		require.NoError(t, err)
		assert.Equal(t, "original", string(content))
	})

	t.Run("invalid-content-leaves-no-file", func(t *testing.T) {
		dir := t.TempDir()
		input := filepath.Join(dir, "dump.json.gz")
		writeGzipFile(t, input, []byte("not a profile"))

		p := New()
		assert.Error(t, p.Decode(input))

		_, err := os.Lstat(filepath.Join(dir, "dump.json"))
		assert.ErrorIs(t, err, os.ErrNotExist)
	})

	t.Run("unknown-inner-format", func(t *testing.T) {
		dir := t.TempDir()
		input := filepath.Join(dir, "dump.txt.gz")
		writeGzipFile(t, input, encodedTestProfile(t, "gz-profile"))

		p := New()
		assert.Error(t, p.Decode(input))

		_, err := os.Lstat(filepath.Join(dir, "dump.txt"))
		assert.ErrorIs(t, err, os.ErrNotExist)
	})
}

func TestDecodeUncompressed(t *testing.T) {
	dir := t.TempDir()
	input := filepath.Join(dir, "dump.json")
	require.NoError(t, os.WriteFile(input, encodedTestProfile(t, "plain-profile"), 0o600))

	p := New()
	require.NoError(t, p.Decode(input))
	assert.Equal(t, "plain-profile", p.Metadata.Name)
}
