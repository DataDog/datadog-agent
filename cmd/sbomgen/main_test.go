// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && trivy && containerd && docker && crio

package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUnmarshalImageMetadataFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "meta.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"ID":"sha256:3333","Name":"alpine"}`), 0o644))

	imageMeta, err := unmarshalImageMetadata("@" + path)
	require.NoError(t, err)
	assert.Equal(t, "sha256:3333", imageMeta.ID)
	assert.Equal(t, "alpine", imageMeta.Name)
}
