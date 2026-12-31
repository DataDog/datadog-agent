// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

// Package probes holds probes related files
package probes

import manager "github.com/DataDog/ebpf-manager"

func getMountProbes(fentry bool) []*manager.Probe {
	var mountProbes = []*manager.Probe{
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "hook_attach_recursive_mnt",
		},
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "hook_propagate_mnt",
		},
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "hook_security_sb_umount",
		},
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "hook_clone_mnt",
		},
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "rethook_clone_mnt",
		},
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "hook___attach_mnt",
		},
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "hook_attach_mnt",
		},
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "hook_make_visible",
		},
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "hook_cleanup_mnt",
		},
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "hook_mnt_change_mountpoint",
		},
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "hook_mnt_set_mountpoint",
		},
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "rethook_alloc_vfsmnt",
		},
	}

	mountProbes = append(mountProbes, ExpandSyscallProbes(&manager.Probe{
		UID:             SecurityAgentUID,
		SyscallFuncName: "mount",
	}, fentry, EntryAndExit, true)...)
	mountProbes = append(mountProbes, ExpandSyscallProbes(&manager.Probe{
		UID:             SecurityAgentUID,
		SyscallFuncName: "umount",
	}, fentry, Exit)...)
	mountProbes = append(mountProbes, ExpandSyscallProbes(&manager.Probe{
		UID:             SecurityAgentUID,
		SyscallFuncName: "unshare",
	}, fentry, EntryAndExit)...)
	mountProbes = append(mountProbes, ExpandSyscallProbes(&manager.Probe{
		UID:             SecurityAgentUID,
		SyscallFuncName: "fsmount",
	}, fentry, EntryAndExit)...)
	mountProbes = append(mountProbes, ExpandSyscallProbes(&manager.Probe{
		UID:             SecurityAgentUID,
		SyscallFuncName: "open_tree",
	}, fentry, EntryAndExit)...)
	mountProbes = append(mountProbes, ExpandSyscallProbes(&manager.Probe{
		UID:             SecurityAgentUID,
		SyscallFuncName: "move_mount",
	}, fentry, EntryAndExit)...)
	mountProbes = append(mountProbes, ExpandSyscallProbes(&manager.Probe{
		UID:             SecurityAgentUID,
		SyscallFuncName: "pivot_root",
	}, fentry, EntryAndExit)...)
	return mountProbes
}
