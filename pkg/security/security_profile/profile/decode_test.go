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

	adproto "github.com/DataDog/agent-payload/v5/cws/dumpsv1"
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

func TestDecodeSecDumpPreservesSelectorAndTags(t *testing.T) {
	src := newProfileWithSelector(t)
	src.Metadata.Name = "secdump-roundtrip"
	src.Metadata.ContainerID = "0123456789abcdef"
	src.EnsureVersion("1.2.3", []string{"image_name:nginx", "image_tag:1.2.3", "short_image:nginx"}, 4)

	for _, ext := range []string{".protobuf", ".json"} {
		t.Run(ext, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "dump"+ext)
			var raw []byte
			if ext == ".protobuf" {
				buf, err := src.EncodeSecDumpProtobuf()
				require.NoError(t, err)
				raw = buf.Bytes()
			} else {
				buf, err := src.EncodeJSON("")
				require.NoError(t, err)
				raw = buf.Bytes()
			}
			require.NoError(t, os.WriteFile(path, raw, 0o600))

			decoded := New()
			require.NoError(t, decoded.Decode(path))
			selector := decoded.GetWorkloadSelector()
			require.NotNil(t, selector)
			assert.Equal(t, "nginx", selector.Image)
			assert.Equal(t, "1.2.3", selector.Tag)
			assert.Equal(t, "nginx", decoded.ShortImage())
			assert.ElementsMatch(t, []string{"image_name:nginx", "image_tag:1.2.3", "short_image:nginx"}, decoded.GetDumpTags())
		})
	}
}

func TestDecodeMultiVersionSecDumpEmptyTreeAndCGroup(t *testing.T) {
	t.Run("multi-version container SecDump with empty tree preserves versions and tags", func(t *testing.T) {
		p := New()
		ad := &adproto.SecDump{
			Metadata: &adproto.Metadata{
				Name:        "empty-multi",
				ContainerId: "0123456789abcdef",
			},
			Tags: []string{
				"image_name:nginx",
				"short_image:nginx",
				"image_tag:1.0",
				"image_tag:2.0",
			},
		}
		secDumpProtoToProfile(p, ad)

		selector := p.GetWorkloadSelector()
		require.NotNil(t, selector)
		assert.Equal(t, "nginx", selector.Image)
		assert.Equal(t, "*", selector.Tag)
		assert.Equal(t, "nginx", p.ShortImage())
		assert.ElementsMatch(t, []string{"1.0", "2.0"}, p.GetVersions())
		assert.ElementsMatch(t, []string{"image_name:nginx", "short_image:nginx", "image_tag:1.0", "image_tag:2.0"}, p.GetDumpTags())
	})

	t.Run("multi-version SecDump with partial tree preserves tree-less versions", func(t *testing.T) {
		p := New()
		ad := &adproto.SecDump{
			Metadata: &adproto.Metadata{
				Name:        "partial-multi",
				ContainerId: "0123456789abcdef",
			},
			Tags: []string{
				"image_name:redis",
				"short_image:redis",
				"image_tag:7.2",
				"image_tag:7.4",
			},
			Tree: []*adproto.ProcessActivityNode{
				{
					NodeBase: &adproto.NodeBase{
						Seen: map[string]*adproto.ImageTagTimes{
							"7.2": {FirstSeen: 100, LastSeen: 200},
						},
					},
					Process: &adproto.ProcessInfo{Pid: 1, Comm: "redis-server", File: &adproto.FileInfo{Path: "/usr/bin/redis-server"}},
				},
			},
		}
		secDumpProtoToProfile(p, ad)

		assert.ElementsMatch(t, []string{"7.2", "7.4"}, p.GetVersions())
		selector := p.GetWorkloadSelector()
		require.NotNil(t, selector)
		assert.Equal(t, "*", selector.Tag)
	})

	t.Run("multi-version cgroup SecDump uses wildcard selector tag", func(t *testing.T) {
		p := New()
		ad := &adproto.SecDump{
			Metadata: &adproto.Metadata{
				Name:     "cgroup-multi",
				CgroupId: "system.slice/my.service",
			},
			Tags: []string{
				"service:my-service",
				"version:1.0",
			},
			Tree: []*adproto.ProcessActivityNode{
				{
					NodeBase: &adproto.NodeBase{
						Seen: map[string]*adproto.ImageTagTimes{
							"1.0": {FirstSeen: 100, LastSeen: 200},
							"2.0": {FirstSeen: 300, LastSeen: 400},
						},
					},
					Process: &adproto.ProcessInfo{Pid: 1, Comm: "my-service", File: &adproto.FileInfo{Path: "/usr/bin/my-service"}},
				},
			},
		}
		secDumpProtoToProfile(p, ad)

		selector := p.GetWorkloadSelector()
		require.NotNil(t, selector)
		assert.Equal(t, "my-service", selector.Image)
		assert.Equal(t, "*", selector.Tag)
		assert.ElementsMatch(t, []string{"1.0", "2.0"}, p.GetVersions())
		v1Tags, ok := p.GetVersionContextTags("1.0")
		require.True(t, ok)
		assert.ElementsMatch(t, []string{"service:my-service", "version:1.0"}, v1Tags)
		v2Tags, ok := p.GetVersionContextTags("2.0")
		require.True(t, ok)
		assert.ElementsMatch(t, []string{"service:my-service", "version:2.0"}, v2Tags)
	})

	t.Run("multi-version empty-tree cgroup SecDump preserves versions and tags", func(t *testing.T) {
		p := New()
		ad := &adproto.SecDump{
			Metadata: &adproto.Metadata{
				Name:     "cgroup-empty-multi",
				CgroupId: "system.slice/my.service",
			},
			Tags: []string{
				"service:my-service",
				"version:1.0",
				"version:2.0",
			},
		}
		secDumpProtoToProfile(p, ad)

		selector := p.GetWorkloadSelector()
		require.NotNil(t, selector)
		assert.Equal(t, "my-service", selector.Image)
		assert.Equal(t, "*", selector.Tag)
		assert.ElementsMatch(t, []string{"1.0", "2.0"}, p.GetVersions())
	})
}
