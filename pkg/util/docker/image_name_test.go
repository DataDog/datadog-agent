// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build docker

package docker

import (
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPreferredImageName(t *testing.T) {
	const id = "sha256:3333333333333333333333333333333333333333333333333333333333333333"
	for _, tc := range []struct {
		name        string
		repoTags    []string
		repoDigests []string
		want        string
	}{
		{
			name:     "first tag in sorted order",
			repoTags: []string{"redis:7", "redis:latest", "docker.io/redis:7"},
			want:     "docker.io/redis:7",
		},
		{
			name:        "tag over digest",
			repoTags:    []string{"redis:7"},
			repoDigests: []string{"redis@sha256:4444444444444444444444444444444444444444444444444444444444444444"},
			want:        "redis:7",
		},
		{
			// The whole digests sort, as alpine2@ sorts before alpine@.
			name: "repository of the first digest",
			repoDigests: []string{
				"alpine@sha256:4444444444444444444444444444444444444444444444444444444444444444",
				"alpine2@sha256:5555555555555555555555555555555555555555555555555555555555555555",
			},
			want: "alpine2",
		},
		{
			// An image inspect on Docker 28 and later lists a digest reference
			// in both lists.
			name:        "digest reference of an inspect",
			repoTags:    []string{"busybox@" + id},
			repoDigests: []string{"busybox@" + id},
			want:        "busybox",
		},
		{
			// An image list holds one repository's digest reference, or the
			// bare digest, in RepoDigests.
			name:        "digest references of a list",
			repoTags:    []string{"mirror.local/busybox@" + id, "busybox@" + id},
			repoDigests: []string{id},
			want:        "busybox",
		},
		{
			name:        "tag that sorts after a digest reference",
			repoTags:    []string{"busybox@" + id, "registry.example.com/busybox:1.36.1"},
			repoDigests: []string{"busybox@" + id},
			want:        "registry.example.com/busybox:1.36.1",
		},
		{
			// A swarm service pins a tag and a digest. An image inspect on
			// Docker 28 and later lists the reference in both lists.
			name:        "tag and digest in one reference",
			repoTags:    []string{"localhost:5000/busybox:1.36.1@" + id},
			repoDigests: []string{"localhost:5000/busybox:1.36.1@" + id},
			want:        "localhost:5000/busybox",
		},
		{
			// An image inspect on Docker 27 and earlier lists it in RepoTags
			// alone.
			name:     "tag and digest in RepoTags alone",
			repoTags: []string{"busybox:1.36.1@" + id},
			want:     "busybox",
		},
		{
			name:        "registry port without tag",
			repoTags:    []string{"localhost:5000/busybox@" + id},
			repoDigests: []string{"localhost:5000/busybox@" + id},
			want:        "localhost:5000/busybox",
		},
		{
			// The classic image store records registry@<digest>, which sorts
			// after registry:5000/registry@<digest>.
			name:        "references sorted without their tags",
			repoTags:    []string{"registry:2@" + id, "registry:5000/registry@" + id},
			repoDigests: []string{"registry:2@" + id, "registry:5000/registry@" + id},
			want:        "registry:5000/registry",
		},
		{
			name:        "bare digest",
			repoDigests: []string{"sha256:" + strings.Repeat("4", 64)},
			want:        id,
		},
		{
			name: "ID",
			want: id,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tags := append([]string(nil), tc.repoTags...)
			digests := append([]string(nil), tc.repoDigests...)
			assert.Equal(t, tc.want, PreferredImageName(id, tc.repoTags, tc.repoDigests))
			assert.Equal(t, tags, tc.repoTags, "PreferredImageName sorted the tags of its caller")
			assert.Equal(t, digests, tc.repoDigests, "PreferredImageName sorted the digests of its caller")
		})
	}
}

func TestTagRefs(t *testing.T) {
	const ref = "busybox@sha256:73aaf090f3d85aa34ee199857f03fa3a95c8ede2ffd4cc2cdb5b94e566b11662"
	for _, tc := range []struct {
		name string
		refs []string
		want []string
	}{
		{name: "none"},
		{name: "tags", refs: []string{"busybox:1.36.1", "busybox:latest"}, want: []string{"busybox:1.36.1", "busybox:latest"}},
		{name: "name without tag", refs: []string{"localhost:5000/busybox"}, want: []string{"localhost:5000/busybox"}},
		{name: "digest reference", refs: []string{ref}},
		{name: "tag and digest reference", refs: []string{ref, "busybox:1.36.1"}, want: []string{"busybox:1.36.1"}},
		{name: "sha512 digest reference", refs: []string{"busybox@sha512:" + strings.Repeat("ab", 64)}},
		{name: "tag and digest in one reference", refs: []string{"busybox:1.36.1@sha256:" + strings.Repeat("ab", 32)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			refs := slices.Clone(tc.refs)
			got := TagRefs(tc.refs)
			if len(tc.want) == 0 {
				assert.Empty(t, got)
				return
			}
			require.Equal(t, tc.want, got)
			got[0] = "changed"
			assert.Equal(t, refs, tc.refs, "TagRefs returned the slice of its caller")
		})
	}
}

func TestDigestRefs(t *testing.T) {
	digest := "sha256:" + strings.Repeat("ab", 32)
	ref := "busybox@" + digest
	mirror := "mirror.local/busybox@" + digest
	pinned := "busybox:1.36.1@" + digest
	for _, tc := range []struct {
		name        string
		repoTags    []string
		repoDigests []string
		want        []string
	}{
		{name: "none"},
		{name: "repo digests", repoDigests: []string{mirror, ref}, want: []string{mirror, ref}},
		{name: "tags", repoTags: []string{"busybox:1.36.1", "localhost:5000/busybox"}, repoDigests: []string{ref}, want: []string{ref}},
		{name: "digest reference in both lists", repoTags: []string{ref}, repoDigests: []string{ref}, want: []string{ref}},
		{name: "same references apart", repoTags: []string{ref, mirror}, repoDigests: []string{mirror, ref}, want: []string{mirror, ref}},
		{name: "tag and digest in one reference", repoTags: []string{pinned}, repoDigests: []string{pinned}, want: []string{ref}},
		{name: "tag and digest in RepoTags alone", repoTags: []string{pinned}, want: []string{ref}},
		{name: "tag and digest beside the repo digest", repoTags: []string{"busybox:1.36.1", pinned}, repoDigests: []string{ref}, want: []string{ref}},
		{name: "repo digests first", repoTags: []string{"mirror.local/busybox:1.36.1@" + digest}, repoDigests: []string{ref}, want: []string{ref, mirror}},
		{name: "registry port", repoDigests: []string{"localhost:5000/busybox:1.36.1@" + digest}, want: []string{"localhost:5000/busybox@" + digest}},
		{name: "registry port without tag", repoDigests: []string{"localhost:5000/busybox@" + digest}, want: []string{"localhost:5000/busybox@" + digest}},
		{name: "bare digest", repoDigests: []string{digest}},
		{name: "bare digest beside a repo digest", repoDigests: []string{digest, ref}, want: []string{ref}},
		{name: "sha512 digest in RepoTags alone", repoTags: []string{"busybox:1.36.1@sha512:" + strings.Repeat("ab", 64)}, want: []string{"busybox@sha512:" + strings.Repeat("ab", 64)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			digests := slices.Clone(tc.repoDigests)
			got := DigestRefs(tc.repoTags, tc.repoDigests)
			if len(tc.want) == 0 {
				assert.Empty(t, got)
				return
			}
			require.Equal(t, tc.want, got)
			got[0] = "changed"
			assert.Equal(t, digests, tc.repoDigests, "DigestRefs returned the slice of its caller")
		})
	}
}

// TestDockerUtilImageName checks that the DockerUtil wrappers pass their lists
// to PreferredImageName in order, and that UpdateImageName caches the name.
func TestDockerUtilImageName(t *testing.T) {
	const id = "sha256:3333333333333333333333333333333333333333333333333333333333333333"
	const id2 = "sha256:4444444444444444444444444444444444444444444444444444444444444444"
	const id3 = "sha256:5555555555555555555555555555555555555555555555555555555555555555"
	const id4 = "sha256:6666666666666666666666666666666666666666666666666666666666666666"
	d := &DockerUtil{imageNameBySha: make(map[string]string)}
	assert.Equal(t, "busybox:1.36.1", d.UpdateImageName(id, []string{"busybox:1.36.1"}, []string{"busybox@" + id}))
	assert.Equal(t, "busybox:1.36.1", d.GetPreferredImageName(id, nil, nil), "cached name")
	assert.Equal(t, "busybox", d.GetPreferredImageName(id2, []string{"mirror.local/busybox@" + id2, "busybox@" + id2}, []string{id2}))
	assert.Equal(t, "alpine", d.UpdateImageName(id3, nil, []string{"alpine@" + id3}))
	assert.Equal(t, "alpine", d.GetPreferredImageName(id4, nil, []string{"alpine@" + id4}))
}
