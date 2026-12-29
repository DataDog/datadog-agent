// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

// Package probes holds probes related files
package probes

import (
	manager "github.com/DataDog/ebpf-manager"
)

func getExecProbes(fentry bool) []*manager.Probe {
	var execProbes = []*manager.Probe{
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "hook_bprm_execve",
		},
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "hook_security_bprm_check",
		},
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "hook_get_vfs_caps_from_disk",
		},
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "rethook_get_vfs_caps_from_disk",
		},
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "sched_process_fork",
		},
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "hook_do_exit",
		},
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "hook_kernel_clone",
		},
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "hook_kernel_thread",
		},
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "rethook_get_task_pid",
		},
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "hook_user_mode_thread",
		},
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "hook_cgroup_procs_write",
		},
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "rethook_cgroup_procs_write",
		},
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "hook_cgroup1_procs_write",
		},
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "rethook_cgroup1_procs_write",
		},
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "hook_cgroup_procs_open",
		},
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "hook_cgroup_tasks_open",
		},
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "hook_exit_itimers",
		},
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "hook_setup_new_exec_interp",
		},
		{
			// kernels < 4.17 will rely on the tracefs events interface to attach kprobes, which requires event names to be unique
			// because the setup_new_exec_interp and setup_new_exec_args_envs probes are attached to the same function, we rely on using a secondary uid for that purpose
			UID:          SecurityAgentUID + "_a",
			EBPFFuncName: "hook_setup_new_exec_args_envs",
		},
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "hook_setup_arg_pages",
		},
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "hook_mprotect_fixup",
		},
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "hook_audit_set_loginuid",
		},
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "rethook_audit_set_loginuid",
		},
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "hook_commit_creds",
		},
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "hook_switch_task_namespaces",
		},
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "hook_do_coredump",
		},
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "hook_vfs_coredump",
		},
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "hook_prepare_binprm",
		},
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "hook_do_fork",
		},
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "hook__do_fork",
		},
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "hook_cgroup_tasks_write",
		},
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "rethook_cgroup_tasks_write",
		},
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "hook_cgroup1_tasks_write",
		},
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "rethook_cgroup1_tasks_write",
		},
		{
			UID:          SecurityAgentUID,
			EBPFFuncName: "hook_security_inode_follow_link",
		},
	}

	execProbes = append(execProbes, ExpandSyscallProbes(&manager.Probe{
		UID:             SecurityAgentUID,
		SyscallFuncName: "execve",
	}, fentry, EntryAndExit)...)
	execProbes = append(execProbes, ExpandSyscallProbes(&manager.Probe{
		UID:             SecurityAgentUID,
		SyscallFuncName: "execveat",
	}, fentry, EntryAndExit)...)

	for _, name := range []string{
		"setuid",
		"setuid16",
		"setgid",
		"setgid16",
		"setfsuid",
		"setfsuid16",
		"setfsgid",
		"setfsgid16",
		"setreuid",
		"setreuid16",
		"setregid",
		"setregid16",
		"setresuid",
		"setresuid16",
		"setresgid",
		"setresgid16",
		"capset",
	} {
		flags := EntryAndExit

		execProbes = append(execProbes, ExpandSyscallProbes(&manager.Probe{
			UID:             SecurityAgentUID,
			SyscallFuncName: name,
		}, fentry, flags)...)
	}

	return execProbes
}

func getExecTailCallRoutes() []manager.TailCallRoute {
	return []manager.TailCallRoute{
		{
			ProgArrayName: "args_envs_progs",
			Key:           ExecGetEnvsOffsetKey,
			ProbeIdentificationPair: manager.ProbeIdentificationPair{
				EBPFFuncName: tailCallFnc("get_envs_offset"),
			},
		},
		{
			ProgArrayName: "args_envs_progs",
			Key:           ExecParseArgsEnvsSplitKey,
			ProbeIdentificationPair: manager.ProbeIdentificationPair{
				EBPFFuncName: tailCallFnc("parse_args_envs_split"),
			},
		},
		{
			ProgArrayName: "args_envs_progs",
			Key:           ExecParseArgsEnvsKey,
			ProbeIdentificationPair: manager.ProbeIdentificationPair{
				EBPFFuncName: tailCallFnc("parse_args_envs"),
			},
		},
	}
}
