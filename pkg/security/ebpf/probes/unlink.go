// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

// Package probes holds probes related files
package probes

import manager "github.com/DataDog/ebpf-manager"

func getUnlinkProbes(fentry bool) []*manager.Probe {
	var unlinkProbes = []*manager.Probe{
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "hook_vfs_unlink",
		},
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "hook_do_unlinkat",
		},
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "rethook_do_unlinkat",
		},
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "hook_filename_unlinkat",
		},
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "rethook_filename_unlinkat",
		},
	}

	unlinkProbes = append(unlinkProbes, ExpandSyscallProbes(&manager.Probe{
		UID:             SecurityAgentUID,
		SyscallFuncName: "unlink",
	}, fentry, EntryAndExit)...)
	unlinkProbes = append(unlinkProbes, ExpandSyscallProbes(&manager.Probe{
		UID:             SecurityAgentUID,
		SyscallFuncName: "unlinkat",
	}, fentry, EntryAndExit)...)
	return unlinkProbes
}
