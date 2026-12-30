// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build docker

package docker

import (
	"testing"

	"github.com/stretchr/testify/assert"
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
			name: "ID",
			want: id,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tags := append([]string(nil), tc.repoTags...)
			digests := append([]string(nil), tc.repoDigests...)
			assert.Equal(t, tc.want, preferredImageName(id, tc.repoTags, tc.repoDigests))
			assert.Equal(t, tags, tc.repoTags, "preferredImageName sorted the tags of its caller")
			assert.Equal(t, digests, tc.repoDigests, "preferredImageName sorted the digests of its caller")
		})
	}
}
