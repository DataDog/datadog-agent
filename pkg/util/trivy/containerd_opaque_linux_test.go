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
	base := t.TempDir()
	layer := t.TempDir()
	replaced := filepath.Join(layer, "usr", "lib", "app")
	require.NoError(t, os.MkdirAll(replaced, 0o755))

	ok, err := xattrOpaque(trustedOpaqueXattr)(replaced)
	require.NoError(t, err)
	assert.False(t, ok)

	capable, err := hasCapSysAdmin()
	require.NoError(t, err)
	layers := []ftypes.LayerPath{{DiffID: "sha256:base", Path: base}, {DiffID: "sha256:top", Path: layer}}
	if !capable {
		_, err := containerdOpaqueDirs(t.Context(), layers)
		assert.ErrorIs(t, err, errOpaqueNeedsSysAdmin)
		return
	}
	err = unix.Lsetxattr(replaced, trustedOpaqueXattr, []byte("y"), 0)
	if errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EPERM) {
		t.Skipf("%s keeps no trusted extended attribute: %v", layer, err)
	}
	require.NoError(t, err)
	dirs, err := containerdOpaqueDirs(t.Context(), layers)
	require.NoError(t, err)
	assert.Equal(t, map[string][]string{"sha256:top": {"usr/lib/app"}}, dirs)
}

// TestXattrOpaque checks the values of the opaque attribute that overlayfs
// honors, with a user attribute that any process can set.
func TestXattrOpaque(t *testing.T) {
	const name = "user.datadog.test.opaque"
	dir := t.TempDir()
	for value, want := range map[string]bool{"y": true, "x": false, "yes": false, "": false} {
		p := filepath.Join(dir, "value-"+value)
		require.NoError(t, os.Mkdir(p, 0o755))
		if value != "" {
			err := unix.Lsetxattr(p, name, []byte(value), 0)
			if errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EPERM) {
				t.Skipf("%s keeps no user extended attribute: %v", dir, err)
			}
			require.NoError(t, err)
		}
		ok, err := xattrOpaque(name)(p)
		require.NoError(t, err, value)
		assert.Equal(t, want, ok, value)
	}
}

func TestInitialUIDMap(t *testing.T) {
	assert.True(t, initialUIDMap("         0          0 4294967295\n"))
	assert.False(t, initialUIDMap("         0     100000      65536\n"))
	assert.False(t, initialUIDMap("         0          0 4294967295\n         1          1          1\n"))
	assert.False(t, initialUIDMap(""))
}
