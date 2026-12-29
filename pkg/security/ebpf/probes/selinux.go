// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

// Package probes holds probes related files
package probes

import manager "github.com/DataDog/ebpf-manager"

func getSELinuxProbes() []*manager.Probe {
	selinuxProbes := []*manager.Probe{
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "hook_sel_write_enforce",
		},
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "hook_sel_write_bool",
		},
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "hook_sel_commit_bools_write",
		},
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "hook_sel_write_disable",
		},
	}

	return selinuxProbes
}
