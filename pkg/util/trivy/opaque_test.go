// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build trivy && (docker || containerd || crio)

package trivy

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"unicode/utf8"

	trivycache "github.com/aquasecurity/trivy/pkg/cache"
	ftypes "github.com/aquasecurity/trivy/pkg/fanal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// noOpaqueDirs is the opaqueDirsFunc of layers that mark no directory opaque.
func noOpaqueDirs(context.Context, []ftypes.LayerPath) (map[string][]string, error) {
	return nil, nil
}

// writeTarSplit writes to file the tar-split metadata of a layer whose tar
// holds names, in the format of github.com/vbatts/tar-split/tar/storage: a
// segment entry, then one file entry per name, in Name for valid UTF-8 and
// in NameRaw otherwise.
func writeTarSplit(t *testing.T, file string, names ...string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(file), 0o755))
	f, err := os.Create(file)
	require.NoError(t, err)
	zw := gzip.NewWriter(f)
	enc := json.NewEncoder(zw)
	require.NoError(t, enc.Encode(map[string]any{"type": 2, "payload": []byte("header"), "position": 0}))
	for i, name := range names {
		e := map[string]any{"type": tarSplitFile, "position": i + 1}
		if utf8.ValidString(name) {
			e["name"] = name
		} else {
			e["name_raw"] = []byte(name)
		}
		require.NoError(t, enc.Encode(e))
	}
	require.NoError(t, zw.Close())
	require.NoError(t, f.Close())
}

func TestOpaqueDir(t *testing.T) {
	for _, tc := range []struct {
		name string
		dir  string
		ok   bool
	}{
		{name: "usr/lib/python3/site-packages/.wh..wh..opq", dir: "usr/lib/python3/site-packages", ok: true},
		{name: "./etc/.wh..wh..opq", dir: "etc", ok: true},
		{name: "/opt/app/.wh..wh..opq", dir: "opt/app", ok: true},
		{name: "a/../b/.wh..wh..opq", dir: "b", ok: true},
		{name: ".wh..wh..opq"},
		{name: "./.wh..wh..opq"},
		{name: "usr/lib/.wh.removed"},
		{name: "usr/lib/file"},
		{name: ""},
	} {
		dir, ok := opaqueDir(tc.name)
		assert.Equal(t, tc.ok, ok, tc.name)
		assert.Equal(t, tc.dir, dir, tc.name)
	}
}

func TestReadTarSplitOpaqueDirs(t *testing.T) {
	file := filepath.Join(t.TempDir(), "tar-split.json.gz")
	writeTarSplit(t, file,
		"etc/",
		"etc/hosts",
		"usr/lib/python3/site-packages/.wh..wh..opq",
		"usr/lib/python3/site-packages/urllib3/__init__.py",
		"opt/\xff/.wh..wh..opq",
		"var/.wh.cache",
	)

	dirs, err := readTarSplitOpaqueDirs(file)
	require.NoError(t, err)
	assert.Equal(t, []string{"usr/lib/python3/site-packages", "opt/\xff"}, dirs)

	_, err = readTarSplitOpaqueDirs(filepath.Join(t.TempDir(), "missing.tar-split.gz"))
	assert.ErrorIs(t, err, fs.ErrNotExist)

	plain := filepath.Join(t.TempDir(), "plain")
	require.NoError(t, os.WriteFile(plain, []byte("{}"), 0o644))
	_, err = readTarSplitOpaqueDirs(plain)
	assert.ErrorContains(t, err, plain)
}

func TestOpaqueCachePutBlob(t *testing.T) {
	c := opaqueCache{Cache: trivycache.NewMemoryCache(), dirs: map[string][]string{"sha256:top": {"usr/lib/app"}}}
	ctx := t.Context()

	require.NoError(t, c.PutBlob(ctx, "top", ftypes.BlobInfo{DiffID: "sha256:top", OpaqueDirs: []string{"etc"}}))
	require.NoError(t, c.PutBlob(ctx, "base", ftypes.BlobInfo{DiffID: "sha256:base"}))

	top, err := c.GetBlob(ctx, "top")
	require.NoError(t, err)
	assert.Equal(t, []string{"etc", "usr/lib/app"}, top.OpaqueDirs)
	base, err := c.GetBlob(ctx, "base")
	require.NoError(t, err)
	assert.Empty(t, base.OpaqueDirs)
}

func TestOpaqueLayers(t *testing.T) {
	layers := []ftypes.LayerPath{{DiffID: "sha256:a"}, {DiffID: "sha256:b"}, {DiffID: "sha256:a"}, {DiffID: "sha256:b"}, {DiffID: "sha256:c"}}
	assert.Equal(t, []int{1, 2, 4}, opaqueLayers(layers))
	assert.Empty(t, opaqueLayers(layers[:1]))
	assert.Empty(t, opaqueLayers(nil))
}

func TestWalkOpaqueDirs(t *testing.T) {
	base := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(base, "a"), 0o755))
	layer := t.TempDir()
	for _, d := range []string{"a/b", "c/d/e", "f"} {
		require.NoError(t, os.MkdirAll(filepath.Join(layer, d), 0o755))
	}
	require.NoError(t, os.WriteFile(filepath.Join(layer, "f", "file"), nil, 0o644))
	opaque := map[string]bool{"a": true, "a/b": true, "c/d": true}
	var asked []string
	isOpaque := func(p string) (bool, error) {
		rel, err := filepath.Rel(layer, p)
		require.NoError(t, err)
		asked = append(asked, filepath.ToSlash(rel))
		return opaque[filepath.ToSlash(rel)], nil
	}

	layers := []ftypes.LayerPath{{DiffID: "sha256:base", Path: base}, {DiffID: "sha256:top", Path: layer}}

	dirs, err := walkOpaqueDirs(t.Context(), layers, isOpaque)
	require.NoError(t, err)
	assert.Equal(t, map[string][]string{"sha256:top": {"a", "c/d"}}, dirs)
	assert.ElementsMatch(t, []string{"a", "c", "c/d", "f"}, asked)

	failing := func(p string) (bool, error) {
		if filepath.Base(p) == "c" {
			return false, errRead
		}
		return isOpaque(p)
	}
	dirs, err = walkOpaqueDirs(t.Context(), layers, failing)
	assert.Equal(t, map[string][]string{"sha256:top": {"a", "c/d"}}, dirs)
	assert.ErrorIs(t, err, errRead)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = walkOpaqueDirs(ctx, layers, isOpaque)
	assert.ErrorIs(t, err, context.Canceled)
}

var errRead = errors.New("read error")
