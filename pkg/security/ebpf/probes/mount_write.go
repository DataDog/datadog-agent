// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

// Package probes holds probes related files
package probes

import manager "github.com/DataDog/ebpf-manager"

var mountWriteExclusiveFunctions = []string{
	"rethook_mnt_want_write",
	"rethook_mnt_want_write_file",
	"rethook_mnt_want_write_file_path",
	"hook_mnt_drop_write",
	"hook_mnt_drop_write_file",
	"hook_mnt_get_write_access",
	"rethook_mnt_get_write_access",
	"hook___mnt_want_write",
	"rethook___mnt_want_write",
	"rethook_security_inode_create",
	"rethook_path_openat",
	"rethook_do_dentry_open",
	"rethook_do_truncate",
	"rethook_notify_change",
	"rethook_vfs_create",
	"rethook_vfs_mkdir",
	"rethook_vfs_mknod",
	"rethook_vfs_symlink",
	"rethook_vfs_unlink",
	"rethook_vfs_rmdir",
	"rethook_vfs_link",
	"rethook_vfs_rename",
	"rethook_vfs_setxattr",
	"rethook_vfs_removexattr",
	"hook_vfs_fallocate",
	"rethook_vfs_fallocate",
}

// MountWriteExclusiveFunctionNames returns the eBPF functions that are only used by the
// workload profiles v2 per-mount write sampler (excluding hooks shared with other probes).
func MountWriteExclusiveFunctionNames() []string {
	out := make([]string, len(mountWriteExclusiveFunctions))
	copy(out, mountWriteExclusiveFunctions)
	return out
}

func getMountWriteProbes() []*manager.Probe {
	probes := make([]*manager.Probe, 0, len(mountWriteExclusiveFunctions))
	for _, funcName := range mountWriteExclusiveFunctions {
		probes = append(probes, &manager.Probe{
			UID:          SecurityAgentUID,
			EBPFFuncName: funcName,
		})
	}
	return probes
}

// MountWriteSelectors returns the probe selectors that track per-mount write activity
// for workload profiles v2.
func MountWriteSelectors() []manager.ProbesSelector {
	return []manager.ProbesSelector{
		&manager.BestEffort{Selectors: []manager.ProbesSelector{
			&manager.AllOf{Selectors: []manager.ProbesSelector{
				hookFunc("hook_mnt_want_write"),
				hookFunc("rethook_mnt_want_write"),
				hookFunc("hook_mnt_drop_write"),
			}},
			&manager.AllOf{Selectors: []manager.ProbesSelector{
				hookFunc("hook_mnt_want_write_file"),
				hookFunc("rethook_mnt_want_write_file"),
				hookFunc("hook_mnt_drop_write_file"),
			}},
			&manager.AllOf{Selectors: []manager.ProbesSelector{
				hookFunc("hook_mnt_want_write_file_path"),
				hookFunc("rethook_mnt_want_write_file_path"),
				hookFunc("hook_mnt_drop_write_file"),
			}},
			&manager.OneOf{Selectors: []manager.ProbesSelector{
				&manager.AllOf{Selectors: []manager.ProbesSelector{
					hookFunc("hook_mnt_get_write_access"),
					hookFunc("rethook_mnt_get_write_access"),
				}},
				&manager.AllOf{Selectors: []manager.ProbesSelector{
					hookFunc("hook___mnt_want_write"),
					hookFunc("rethook___mnt_want_write"),
				}},
			}},
			&manager.AllOf{Selectors: []manager.ProbesSelector{
				hookFunc("rethook_security_inode_create"),
				hookFunc("rethook_path_openat"),
				hookFunc("rethook_do_dentry_open"),
			}},
			hookFunc("rethook_do_dentry_open"),
			&manager.AllOf{Selectors: []manager.ProbesSelector{
				hookFunc("hook_do_truncate"),
				hookFunc("rethook_do_truncate"),
			}},
			hookFunc("rethook_notify_change"),
			hookFunc("rethook_vfs_create"),
			hookFunc("rethook_vfs_mkdir"),
			hookFunc("rethook_vfs_mknod"),
			hookFunc("rethook_vfs_symlink"),
			hookFunc("rethook_vfs_unlink"),
			hookFunc("rethook_vfs_rmdir"),
			hookFunc("rethook_vfs_link"),
			hookFunc("rethook_vfs_rename"),
			hookFunc("rethook_vfs_setxattr"),
			hookFunc("rethook_vfs_removexattr"),
			&manager.AllOf{Selectors: []manager.ProbesSelector{
				hookFunc("hook_vfs_fallocate"),
				hookFunc("rethook_vfs_fallocate"),
			}},
			hookFunc("hook_cleanup_mnt"),
		}},
	}
}
