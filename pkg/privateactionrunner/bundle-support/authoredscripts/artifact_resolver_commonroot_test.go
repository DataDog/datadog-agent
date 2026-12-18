// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux

package authoredscripts

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/util/defaultpaths"
)

func TestDefaultArtifactStoreRoot(t *testing.T) {
	t.Run("without common root uses the user cache", func(t *testing.T) {
		defaultpaths.SetCommonRootForTest(t, "")
		cacheHome := t.TempDir()
		t.Setenv("XDG_CACHE_HOME", cacheHome)

		root, err := defaultArtifactStoreRoot()
		require.NoError(t, err)
		assert.Equal(t, filepath.Join(cacheHome, "datadog-agent", "dd-authored-script"), root)
	})

	t.Run("with common root uses the run directory", func(t *testing.T) {
		defaultpaths.SetCommonRootForTest(t, "/opt/datadog-agent")
		t.Setenv("XDG_CACHE_HOME", t.TempDir())

		root, err := defaultArtifactStoreRoot()
		require.NoError(t, err)
		assert.Equal(t, "/opt/datadog-agent/run/dd-authored-script", root)
	})
}
