// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

// Package probes holds probes related files
package probes

import manager "github.com/DataDog/ebpf-manager"

func getModuleProbes(fentry bool) []*manager.Probe {
	// moduleProbes holds the list of probes used to track kernel module events
	var moduleProbes = []*manager.Probe{
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "hook_security_kernel_read_file",
		},

		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "module_load",
		},
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "hook_mod_sysfs_setup",
		},
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "hook_module_param_sysfs_setup",
		},
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "hook_security_kernel_module_from_file",
		},
	}

	moduleProbes = append(moduleProbes, ExpandSyscallProbes(&manager.Probe{
		UID:             SecurityAgentUID,
		SyscallFuncName: "init_module",
	}, fentry, EntryAndExit)...)
	moduleProbes = append(moduleProbes, ExpandSyscallProbes(&manager.Probe{
		UID:             SecurityAgentUID,
		SyscallFuncName: "finit_module",
	}, fentry, EntryAndExit)...)
	moduleProbes = append(moduleProbes, ExpandSyscallProbes(&manager.Probe{
		UID:             SecurityAgentUID,
		SyscallFuncName: "delete_module",
	}, fentry, EntryAndExit)...)
	return moduleProbes
}
