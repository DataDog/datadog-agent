// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

// Package mount holds mount related files
package mount

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
	"github.com/DataDog/datadog-agent/pkg/security/utils"
)

var getDefaultRootCGroupRelPath = func() string {
	if !utils.IsPureCGroupV2Available() {
		return ""
	}
	return utils.DefaultCGroupFS().GetRootCGroupRelPath()
}

func getInodeNumFromLink(link string) (uint64, error) {
	start := strings.LastIndexByte(link, '[')
	end := strings.LastIndexByte(link, ']')
	if start == -1 || end == -1 || start >= end-1 {
		return 0, fmt.Errorf("invalid link: %s", link)
	}
	inodeStr := link[start+1 : end]
	ino, err := strconv.ParseUint(inodeStr, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid link: %s", link)
	}
	return ino, nil
}

// relativizeSnapshotMountPoints makes the absolute mount points of a mount namespace snapshot relative to the
// mount point of their parent, like the mount points from kernel events, so that the path of a mount can be
// computed again once one of its ancestors moved
func relativizeSnapshotMountPoints(mnts []*model.Mount) {
	paths := make(map[uint32]string, len(mnts))
	for _, m := range mnts {
		paths[m.MountID] = m.Path
	}

	for _, m := range mnts {
		parentPath, ok := paths[m.ParentPathKey.MountID]
		if !ok || m.ParentPathKey.MountID == m.MountID {
			continue
		}

		switch {
		case m.Path == parentPath:
			// "/" would be taken as the root of the namespace
			m.MountPointStr = "."
		case parentPath == "/":
			m.MountPointStr = strings.TrimPrefix(m.Path, "/")
		default:
			if rel, found := strings.CutPrefix(m.Path, parentPath+"/"); found {
				m.MountPointStr = rel
			}
		}
	}
}

// CleanMountRoot strips the kernel dentry_path "//deleted" suffix added when a bind-mounted dentry is unlinked.
func CleanMountRoot(root string) string {
	if trimmed, ok := strings.CutSuffix(root, "//deleted"); ok {
		if trimmed == "" {
			return "/"
		}
		return trimmed
	}
	return root
}

func trimBtrfsSubvol(root, opts string) string {
	var subvol string
	for opt := range strings.SplitSeq(opts, ",") {
		name, val, ok := strings.Cut(opt, "=")
		if ok && name == "subvol" {
			subvol = val
		}
	}
	if subvol == "" {
		return root
	}
	subvol = "/" + strings.TrimPrefix(subvol, "/")
	if subvol == "/" {
		return root
	}
	if root == subvol {
		return "/"
	}
	if after, ok := strings.CutPrefix(root, subvol+"/"); ok {
		return "/" + after
	}
	return root
}

func normalizeSnapshotMountRoot(fsType, root, opts string, hasOpts bool) string {
	switch fsType {
	case "nsfs", "apparmorfs":
		return "/"
	case "btrfs":
		if hasOpts {
			root = trimBtrfsSubvol(root, opts)
		}
	case "cgroup2":
		if relRoot := getDefaultRootCGroupRelPath(); relRoot != "" {
			root = filepath.Join(relRoot, root)
		}
	}
	root = CleanMountRoot(root)
	if root == "" {
		return "/"
	}
	return root
}

// IsReliableRootFSType reports whether mnt_root from mountinfo/statmount uses the same
// superblock-relative dentry hierarchy as eBPF dentry resolution (no custom s_op->show_path or subvolume root skipping).
func IsReliableRootFSType(fsType string) bool {
	switch baseFSType(fsType) {
	case "ext2", "ext3", "ext4", "xfs", "f2fs", "tmpfs", "devtmpfs", "overlay", "erofs", "squashfs", "vfat", "msdos":
		return true
	default:
		return false
	}
}

// IsReliableDeviceFSType reports whether file->dev from VFS/LSM hooks always matches mnt->mnt_sb->s_dev.
// Excludes stacked filesystems like overlay (where setattr reads upperdentry's sb->s_dev) and btrfs (anonymous subvol devs).
func IsReliableDeviceFSType(fsType string) bool {
	switch baseFSType(fsType) {
	case "ext2", "ext3", "ext4", "xfs", "f2fs", "tmpfs", "devtmpfs", "erofs", "squashfs", "vfat", "msdos":
		return true
	default:
		return false
	}
}

// TrimMountRoot makes a path relative to the file system root, relative to a mount root instead
func TrimMountRoot(p string, root string) string {
	root = CleanMountRoot(root)
	if root == "" || root == "/" {
		return p
	}

	absPath := "/" + strings.TrimPrefix(p, "/")
	if absPath == root {
		return "/"
	}
	if rel, found := strings.CutPrefix(absPath, root+"/"); found {
		return rel
	}
	return p
}

// IsPathConsistentWithMountRoot checks whether a path resolved from the superblock root
// is within a mount's root (or equal to it).
func IsPathConsistentWithMountRoot(pathStr, rootStr string) bool {
	rootStr = CleanMountRoot(rootStr)
	if rootStr == "" || rootStr == "/" || pathStr == "" || pathStr == "/" {
		return true
	}
	absPath := "/" + strings.TrimPrefix(pathStr, "/")
	return absPath == rootStr || strings.HasPrefix(absPath, rootStr+"/")
}
