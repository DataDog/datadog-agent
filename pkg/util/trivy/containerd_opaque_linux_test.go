// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build trivy && containerd && linux

package trivy

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	ftypes "github.com/aquasecurity/trivy/pkg/fanal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestContainerdOpaqueDirs(t *testing.T) {
	layer := t.TempDir()
	replaced := filepath.Join(layer, "usr", "lib", "app")
	require.NoError(t, os.MkdirAll(replaced, 0o755))

	ok, err := trustedOpaque(replaced)
	require.NoError(t, err)
	assert.False(t, ok)

	capable, err := hasCapSysAdmin()
	require.NoError(t, err)
	layers := []ftypes.LayerPath{{DiffID: "sha256:top", Path: layer}}
	if !capable {
		_, err := containerdOpaqueDirs(t.Context(), layers)
		assert.ErrorIs(t, err, errOpaqueNeedsSysAdmin)
		return
	}
	err = unix.Lsetxattr(replaced, "trusted.overlay.opaque", []byte("y"), 0)
	if errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EPERM) {
		t.Skipf("%s keeps no trusted extended attribute: %v", layer, err)
	}
	require.NoError(t, err)
	dirs, err := containerdOpaqueDirs(t.Context(), layers)
	require.NoError(t, err)
	assert.Equal(t, map[string][]string{"sha256:top": {"usr/lib/app"}}, dirs)
}
