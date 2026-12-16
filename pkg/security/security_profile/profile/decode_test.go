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
	"time"

	adprotov1 "github.com/DataDog/agent-payload/v5/cws/dumpsv1"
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

// A version persisted before the versions used the wall clock holds a monotonic first and last seen, while its nodes
// already hold wall clock times: the v2 rebuilds both from its nodes on load, the v1 keeps them.
func TestDecodeRebuildsMonotonicVersionSeen(t *testing.T) {
	const monotonic = uint64(5 * 3600 * 1e9) // 5 hours after the boot
	at := func(minutes int) uint64 {
		return uint64(time.Date(2026, 1, 1, 0, minutes, 0, 0, time.UTC).UnixNano())
	}
	seen := func(tag string, first, last uint64) *adprotov1.NodeBase {
		return &adprotov1.NodeBase{Seen: map[string]*adprotov1.ImageTagTimes{tag: {FirstSeen: first, LastSeen: last}}}
	}
	process := func(path string) *adprotov1.ProcessInfo {
		return &adprotov1.ProcessInfo{File: &adprotov1.FileInfo{Path: path}}
	}
	// "old" is seen by a root process (t2-t3), its child (t1-t5) and a mount (t4-t4): its header becomes t1-t5
	input := &adprotov1.SecurityProfile{
		ProfileContexts: map[string]*adprotov1.ProfileContext{
			"old":   {FirstSeen: monotonic, LastSeen: monotonic},
			"empty": {FirstSeen: monotonic, LastSeen: monotonic},
			"mixed": {FirstSeen: at(10), LastSeen: monotonic},
			"new":   {FirstSeen: at(20), LastSeen: at(30)},
		},
		Tree: []*adprotov1.ProcessActivityNode{{
			Process:  process("/bin/root"),
			NodeBase: seen("old", at(2), at(3)),
			Children: []*adprotov1.ProcessActivityNode{{
				Process:  process("/bin/child"),
				NodeBase: seen("old", at(1), at(5)),
			}},
		}},
		Mounts: []*adprotov1.MountNode{
			{NodeBase: seen("old", at(4), at(4)), MountPoint: "/data"},
			{NodeBase: seen("mixed", at(11), at(12)), MountPoint: "/var"},
		},
	}

	v2 := New(WithObservedRollups())
	protoToSecurityProfile(v2, input)
	assert.Equal(t, at(1), v2.versionContexts["old"].FirstSeenNano, "the first seen is the earliest of the nodes")
	assert.Equal(t, at(5), v2.versionContexts["old"].LastSeenNano, "the last seen is the latest of the nodes")
	assert.Zero(t, v2.versionContexts["empty"].FirstSeenNano, "a version without nodes is reset")
	assert.Zero(t, v2.versionContexts["empty"].LastSeenNano, "a version without nodes is reset")
	assert.Equal(t, at(11), v2.versionContexts["mixed"].FirstSeenNano, "a monotonic last seen rebuilds both")
	assert.Equal(t, at(12), v2.versionContexts["mixed"].LastSeenNano, "a monotonic last seen rebuilds both")
	assert.Equal(t, at(20), v2.versionContexts["new"].FirstSeenNano, "a wall clock version is kept")
	assert.Equal(t, at(30), v2.versionContexts["new"].LastSeenNano, "a wall clock version is kept")

	v1 := New()
	protoToSecurityProfile(v1, input)
	assert.Equal(t, monotonic, v1.versionContexts["old"].FirstSeenNano, "the v1 keeps its monotonic first seen")
	assert.Equal(t, monotonic, v1.versionContexts["old"].LastSeenNano, "the v1 keeps its monotonic last seen")
}
