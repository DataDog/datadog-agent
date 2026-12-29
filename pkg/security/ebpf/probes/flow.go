// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

// Package probes holds probes related files
package probes

import manager "github.com/DataDog/ebpf-manager"

func getFlowProbes() []*manager.Probe {
	return []*manager.Probe{
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "hook_security_sk_classify_flow",
		},
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "hook_inet_release",
		},
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "hook_inet_csk_destroy_sock",
		},
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "hook_sk_destruct",
		},
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "hook_inet_put_port",
		},
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "hook_sk_common_release",
		},
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "hook_inet_shutdown",
		},
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "hook_inet_bind",
		},
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "rethook_inet_bind",
		},
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "hook_inet6_bind",
		},
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "rethook_inet6_bind",
		},
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "hook_nf_nat_manip_pkt",
		},
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "hook_nf_nat_packet",
		},
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "hook_nf_ct_delete",
		},
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "hook_path_get",
		},
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "hook_proc_fd_link",
		},
	}
}

// GetAllFlushNetworkStatsTaillCallFunctions returns the list of network flush tail call functions
func GetAllFlushNetworkStatsTaillCallFunctions() []string {
	return []string{
		tailCallFnc("flush_network_stats_exec"),
		tailCallFnc("flush_network_stats_exit"),
	}
}

func getFlushNetworkStatsTailCallRoutes() []manager.TailCallRoute {
	return []manager.TailCallRoute{
		{
			ProgArrayName: "flush_network_stats_progs",
			Key:           FlushNetworkStatsExecKey,
			ProbeIdentificationPair: manager.ProbeIdentificationPair{
				EBPFFuncName: tailCallFnc("flush_network_stats_exec"),
			},
		},
		{
			ProgArrayName: "flush_network_stats_progs",
			Key:           FlushNetworkStatsExitKey,
			ProbeIdentificationPair: manager.ProbeIdentificationPair{
				EBPFFuncName: tailCallFnc("flush_network_stats_exit"),
			},
		},
	}
}
