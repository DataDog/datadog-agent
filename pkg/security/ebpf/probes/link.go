// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

// Package probes holds probes related files
package probes

import manager "github.com/DataDog/ebpf-manager"

func getLinkProbe(fentry bool) []*manager.Probe {
	var linkProbes = []*manager.Probe{
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "rethook___lookup_hash",
		},
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "rethook_lookup_one_qstr_excl",
		},
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "rethook_filename_create",
		},
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "rethook___filename_create",
		},
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "hook_complete_walk",
		},
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "hook_do_linkat",
		},
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "rethook_do_linkat",
		},
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "hook_filename_linkat",
		},
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "rethook_filename_linkat",
		},
	}

	linkProbes = append(linkProbes, ExpandSyscallProbes(&manager.Probe{
		UID:             SecurityAgentUID,
		SyscallFuncName: "link",
	}, fentry, EntryAndExit)...)
	linkProbes = append(linkProbes, ExpandSyscallProbes(&manager.Probe{
		UID:             SecurityAgentUID,
		SyscallFuncName: "linkat",
	}, fentry, EntryAndExit)...)
	return linkProbes
}
