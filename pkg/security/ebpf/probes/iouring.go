// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

// Package probes holds probes related files
package probes

import manager "github.com/DataDog/ebpf-manager"

// iouringProbes is the list of probes that are used for iouring monitoring
func getIouringProbes() []*manager.Probe {
	return []*manager.Probe{
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "io_uring_create",
		},
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "rethook_io_ring_ctx_alloc",
		},
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "hook_io_allocate_scq_urings",
		},
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "hook_io_sq_offload_start",
		},
	}
}
