// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build trivy && containerd && linux

package trivy

import (
	"context"
	"errors"
	"os"
	"strings"

	ftypes "github.com/aquasecurity/trivy/pkg/fanal/types"
	"golang.org/x/sys/unix"
)

// trustedOpaqueXattr is the extended attribute that containerd sets on a
// directory that a layer marks opaque when it applies the layer. A rootful
// overlay honors this attribute alone: an image can set user.overlay.opaque
// through its layer tar, and the container still sees the lower layers
// through such a directory.
const trustedOpaqueXattr = "trusted.overlay.opaque"

// containerdOpaqueDirs returns the directories that each layer marks opaque,
// from the trustedOpaqueXattr attribute of the layer directories.
func containerdOpaqueDirs(ctx context.Context, layers []ftypes.LayerPath) (map[string][]string, error) {
	ok, err := hasCapSysAdmin()
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errOpaqueNeedsSysAdmin
	}
	return walkOpaqueDirs(ctx, layers, xattrOpaque(trustedOpaqueXattr))
}

// CanReadContainerdOpaqueDirs reports whether the Agent can read the opaque
// directories of containerd layers in place, which needs CAP_SYS_ADMIN in the
// host user namespace.
func CanReadContainerdOpaqueDirs() (bool, error) {
	return hasCapSysAdmin()
}

// xattrOpaque returns a function that reports whether the directory at its
// path carries the extended attribute name set to "y", as overlayfs checks
// it.
func xattrOpaque(name string) func(path string) (bool, error) {
	return func(path string) (bool, error) {
		var buf [1]byte
		n, err := unix.Lgetxattr(path, name, buf[:])
		switch {
		case errors.Is(err, unix.ENODATA), errors.Is(err, unix.ENOTSUP), errors.Is(err, unix.ERANGE):
			return false, nil
		case err != nil:
			return false, err
		}
		return n == 1 && buf[0] == 'y', nil
	}
}

// hasCapSysAdmin reports whether the process has CAP_SYS_ADMIN in its
// effective set and runs in the initial user namespace, where the kernel
// checks the capability for trusted extended attributes.
func hasCapSysAdmin() (bool, error) {
	hdr := unix.CapUserHeader{Version: unix.LINUX_CAPABILITY_VERSION_3}
	var data [2]unix.CapUserData
	if err := unix.Capget(&hdr, &data[0]); err != nil {
		return false, err
	}
	if data[0].Effective&(1<<unix.CAP_SYS_ADMIN) == 0 {
		return false, nil
	}
	uidMap, err := os.ReadFile("/proc/self/uid_map")
	if err != nil {
		return false, err
	}
	return initialUIDMap(string(uidMap)), nil
}

// initialUIDMap reports whether uidMap, the content of /proc/self/uid_map,
// maps every user ID onto itself, as the initial user namespace does.
func initialUIDMap(uidMap string) bool {
	return strings.Join(strings.Fields(uidMap), " ") == "0 0 4294967295"
}
