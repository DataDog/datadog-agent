// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build trivy && containerd && linux

package trivy

import (
	"context"
	"errors"

	ftypes "github.com/aquasecurity/trivy/pkg/fanal/types"
	"golang.org/x/sys/unix"
)

// errOpaqueNeedsSysAdmin reports that the Agent lacks CAP_SYS_ADMIN, without
// which the kernel reports every trusted extended attribute absent.
var errOpaqueNeedsSysAdmin = errors.New("reading the opaque markers of containerd layers needs the SYS_ADMIN capability")

// containerdOpaqueDirs returns the directories that each layer marks opaque,
// from the trusted.overlay.opaque extended attribute that containerd's
// overlayfs snapshotter sets when it applies a layer. It reads no
// user.overlay.opaque attribute: an image sets that one through its layer
// tar, and a rootful overlay ignores it.
func containerdOpaqueDirs(ctx context.Context, layers []ftypes.LayerPath) (map[string][]string, error) {
	ok, err := hasCapSysAdmin()
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errOpaqueNeedsSysAdmin
	}
	return walkOpaqueDirs(ctx, layers, trustedOpaque)
}

// trustedOpaque reports whether the directory at path carries the
// trusted.overlay.opaque attribute set to "y", as overlayfs checks it.
func trustedOpaque(path string) (bool, error) {
	var buf [1]byte
	n, err := unix.Lgetxattr(path, "trusted.overlay.opaque", buf[:])
	switch {
	case errors.Is(err, unix.ENODATA), errors.Is(err, unix.ENOTSUP), errors.Is(err, unix.ERANGE):
		return false, nil
	case err != nil:
		return false, err
	}
	return n == 1 && buf[0] == 'y', nil
}

// hasCapSysAdmin reports whether CAP_SYS_ADMIN is in the effective set of the
// process.
func hasCapSysAdmin() (bool, error) {
	hdr := unix.CapUserHeader{Version: unix.LINUX_CAPABILITY_VERSION_3}
	var data [2]unix.CapUserData
	if err := unix.Capget(&hdr, &data[0]); err != nil {
		return false, err
	}
	return data[0].Effective&(1<<unix.CAP_SYS_ADMIN) != 0, nil
}
