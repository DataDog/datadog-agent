// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && ebpf_bindata

// Package tests holds tests related files
package tests

import (
	"encoding/binary"
	"testing"

	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/asm"
	"github.com/safchain/baloum/pkg/baloum"
	"github.com/stretchr/testify/require"
)

func TestFlagApprover(t *testing.T) {
	var ctx baloum.StdContext
	code, err := newVM(t).RunProgram(&ctx, "test/flag_approver")
	if err != nil || code != 1 {
		t.Errorf("unexpected error: %v, %d", err, code)
	}
}

func TestConnectBindApprovers(t *testing.T) {
	spec := loadColSpec(t)
	for _, mapName := range []string{"connect_samples", "bind_samples"} {
		if m, ok := spec.Maps[mapName]; ok {
			m.MaxEntries = 16
		}
	}
	constants := map[string]uint64{
		"security_profile_v2_enabled":    1,
		"event_sampling_connect_enabled": 1,
		"event_sampling_bind_enabled":    1,
	}
	for _, progSpec := range spec.Programs {
		for i := range progSpec.Instructions {
			if ins := &progSpec.Instructions[i]; ins.IsConstantLoad(asm.DWord) {
				if val, ok := constants[ins.Reference()]; ok {
					ins.Constant = int64(val)
				}
			}
		}
	}

	vm := baloum.NewVM(spec, baloum.Opts{
		Logger: &testLogger{t: t, trace: trace},
		RawFncs: map[asm.BuiltinFunc]func(*baloum.VM, *asm.Instruction) error{
			asm.FnGetPrandomU32: func(vm *baloum.VM, _ *asm.Instruction) error {
				ret := baloum.RawContext{Regs: vm.Regs()}
				ret.Regs[asm.R0] = 0x12345678
				ret.SetRegs(vm)
				return nil
			},
		},
	})
	var ctx baloum.StdContext
	code, err := vm.RunProgram(&ctx, "test/connect_bind_approvers")
	if err != nil || code != 1 {
		t.Errorf("unexpected error: %v, %d", err, code)
	}
}

const (
	syscallStateApproved  = int64(1)
	syscallStateDiscarded = int64(2)
	syscallStateSampled   = int64(3)
)

func newSamplerTestVM(t *testing.T, spec *ebpf.CollectionSpec, currentCgroupID *uint64) *baloum.VM {
	return baloum.NewVM(spec, baloum.Opts{
		Logger: &testLogger{t: t, trace: trace},
		Fncs: baloum.Fncs{
			TracePrintk: func(_ *baloum.VM, format string, args ...interface{}) error {
				t.Logf(format, args...)
				return nil
			},
			KtimeGetNS: func(_ *baloum.VM) (uint64, error) {
				return 1, nil
			},
		},
		RawFncs: map[asm.BuiltinFunc]func(*baloum.VM, *asm.Instruction) error{
			asm.FnGetPrandomU32: func(vm *baloum.VM, _ *asm.Instruction) error {
				ret := baloum.RawContext{Regs: vm.Regs()}
				ret.Regs[asm.R0] = 42
				ret.SetRegs(vm)
				return nil
			},
			asm.FnGetCurrentTask: func(vm *baloum.VM, _ *asm.Instruction) error {
				ret := baloum.RawContext{Regs: vm.Regs()}
				ret.Regs[asm.R0] = 0
				ret.SetRegs(vm)
				return nil
			},
			asm.FnGetCurrentComm: func(vm *baloum.VM, _ *asm.Instruction) error {
				ret := baloum.RawContext{Regs: vm.Regs()}
				ret.Regs[asm.R0] = 0
				ret.SetRegs(vm)
				return nil
			},
			asm.FnGetCurrentCgroupId: func(vm *baloum.VM, _ *asm.Instruction) error {
				ret := baloum.RawContext{Regs: vm.Regs()}
				if currentCgroupID != nil {
					ret.Regs[asm.R0] = *currentCgroupID
				}
				ret.SetRegs(vm)
				return nil
			},
		},
	})
}

func TestApproveBindConnectSample(t *testing.T) {
	spec := loadColSpec(t)
	for _, mapName := range []string{"connect_samples", "excluded_cgroups", "proc_cache", "pid_cache"} {
		m := spec.Maps[mapName].Copy()
		m.MaxEntries = 16
		spec.Maps[mapName] = m
	}
	constants := map[string]uint64{
		"security_profile_v2_enabled":  1,
		"is_pure_cgroupv2_available":   1,
		"has_current_cgroup_id_helper": 1,
		"is_cgroup_id_u64":             1,
	}
	for _, progSpec := range spec.Programs {
		for i := range progSpec.Instructions {
			ins := &progSpec.Instructions[i]
			if val, ok := constants[ins.Reference()]; ok && ins.IsConstantLoad(asm.DWord) {
				ins.Constant = int64(val)
			}
		}
	}

	var currentCgroupID uint64
	vm := newSamplerTestVM(t, spec, &currentCgroupID)
	procBuf := vm.Heap().AllocWith(make([]byte, 512))

	run := func(procCgroupID, excludedCgroupID, port, submitterPID uint64) int64 {
		context := make([]byte, 5*8)
		binary.LittleEndian.PutUint64(context[0:8], procBuf)
		binary.LittleEndian.PutUint64(context[8:16], procCgroupID)
		binary.LittleEndian.PutUint64(context[16:24], excludedCgroupID)
		binary.LittleEndian.PutUint64(context[24:32], port)
		binary.LittleEndian.PutUint64(context[32:40], submitterPID)
		ctx := baloum.RawContext{}
		ctx.Regs[asm.R1] = vm.Heap().AllocWith(context)
		code, err := vm.RunProgram(&ctx, "test/approve_bind_connect_sample")
		require.NoError(t, err)
		return code
	}

	// Fallback to proc_cache when get_current_cgroup_id() returns 0 (cgroup v1).
	currentCgroupID = 0
	require.Equal(t, syscallStateSampled, run(100, 0, 443, 4242), "first connect for unexcluded cgroup should be sampled")
	require.Equal(t, syscallStateDiscarded, run(100, 0, 443, 4242), "duplicate connect for same endpoint should be discarded")
	require.Equal(t, syscallStateDiscarded, run(100, 100, 8443, 4242), "connect for excluded cgroup should be discarded")

	// Pure cgroup v2: current task prefers get_current_cgroup_id() over stale proc_cache cookie shared after fork.
	currentCgroupID = 200
	require.Equal(t, syscallStateSampled, run(100, 100, 9443, 0), "current task in container cgroup 200 must ignore stale excluded proc_cache cgroup 100")

	// io_uring SQPOLL (submitter pid != current tgid): must not fall back to SQPOLL kthread's currentCgroupID.
	currentCgroupID = 100
	require.Equal(t, syscallStateSampled, run(0, 100, 10443, 7777), "SQPOLL connect with uncached submitter must not inherit excluded kthread cgroup")
	require.Equal(t, syscallStateDiscarded, run(100, 0, 11443, 4242), "SQPOLL connect for submitter in excluded proc_cache cgroup 100 must be discarded")
}

func TestOpenApproversSample(t *testing.T) {
	for _, tc := range []struct {
		name         string
		hostEnabled  uint64
		expectedHost int64
	}{
		{name: "host-disabled", hostEnabled: 0, expectedHost: syscallStateDiscarded},
		{name: "host-enabled", hostEnabled: 1, expectedHost: syscallStateSampled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := loadColSpec(t)
			for _, mapName := range []string{"open_samples", "excluded_cgroups", "proc_cache", "pid_cache", "pid_path_keys"} {
				m := spec.Maps[mapName].Copy()
				m.MaxEntries = 16
				spec.Maps[mapName] = m
			}
			constants := map[string]uint64{
				"event_sampling_open_enabled":      1,
				"event_sampling_open_host_enabled": tc.hostEnabled,
				"is_pure_cgroupv2_available":       1,
				"has_current_cgroup_id_helper":     1,
				"is_cgroup_id_u64":                 1,
			}
			for _, progSpec := range spec.Programs {
				for i := range progSpec.Instructions {
					ins := &progSpec.Instructions[i]
					if val, ok := constants[ins.Reference()]; ok && ins.IsConstantLoad(asm.DWord) {
						ins.Constant = int64(val)
					}
				}
			}

			var currentCgroupID uint64
			vm := newSamplerTestVM(t, spec, &currentCgroupID)
			syscallBuf := vm.Heap().AllocWith(make([]byte, 512))
			procBuf := vm.Heap().AllocWith(make([]byte, 512))

			run := func(fromTerminateWalk, procCgroupID, excludedCgroupID uint64) int64 {
				context := make([]byte, 5*8)
				binary.LittleEndian.PutUint64(context[0:8], syscallBuf)
				binary.LittleEndian.PutUint64(context[8:16], fromTerminateWalk)
				binary.LittleEndian.PutUint64(context[16:24], procBuf)
				binary.LittleEndian.PutUint64(context[24:32], procCgroupID)
				binary.LittleEndian.PutUint64(context[32:40], excludedCgroupID)
				ctx := baloum.RawContext{}
				ctx.Regs[asm.R1] = vm.Heap().AllocWith(context)
				code, err := vm.RunProgram(&ctx, "test/open_approvers_sample")
				require.NoError(t, err)
				return code
			}

			require.Equal(t, syscallStateDiscarded, run(1, 100, 0), "terminate_walk open must not be sampled")
			require.Equal(t, syscallStateSampled, run(0, 100, 0), "vfs_open in container cgroup 100 should be sampled")
			require.Equal(t, syscallStateDiscarded, run(0, 100, 0), "duplicate vfs_open in same cgroup 100 should be discarded")
			require.Equal(t, syscallStateSampled, run(0, 200, 0), "same binary and file in container cgroup 200 must not collide with cgroup 100")
			require.Equal(t, tc.expectedHost, run(0, 300, 300), "excluded host cgroup 300 should respect event_sampling_open_host_enabled")

			// Pure cgroup v2: forked container child prefers get_current_cgroup_id() (400) over parent's excluded proc_cache cgroup (300).
			currentCgroupID = 400
			require.Equal(t, syscallStateSampled, run(0, 300, 300), "forked container child in cgroup 400 must ignore stale excluded proc_cache cgroup 300")
			require.Equal(t, syscallStateDiscarded, run(0, 300, 300), "duplicate open in cgroup 400 should be deduped under cgroup 400")
		})
	}
}

func TestOpenHooksOverwriteAndAtomicOpen(t *testing.T) {
	spec := loadColSpec(t)
	for _, mapName := range []string{"open_samples", "excluded_cgroups", "proc_cache", "pid_cache", "pid_path_keys", "basename_approvers", "syscalls"} {
		if orig, ok := spec.Maps[mapName]; ok {
			m := orig.Copy()
			m.MaxEntries = 16
			spec.Maps[mapName] = m
		}
	}

	constants := map[string]uint64{
		"event_sampling_open_enabled":  1,
		"is_pure_cgroupv2_available":   1,
		"has_current_cgroup_id_helper": 1,
		"is_cgroup_id_u64":             1,
		"sb_magic_offset":              0,
		"sb_flags_offset":              8,
		"inode_ino_offset":             0,
		"inode_mode_offset":            8,
		"inode_nlink_offset":           12,
		"dentry_d_parent_offset":       0,
		"dentry_d_inode_offset":        8,
		"dentry_sb_offset":             16,
		"dentry_d_name_offset":         24,
		"qstr_name_offset":             0,
		"mount_ns_offset":              0,
		"mount_id_offset":              8,
		"path_mnt_offset":              0,
		"path_dentry_offset":           8,
		"file_f_path_offset":           0,
	}
	for _, progSpec := range spec.Programs {
		for i := range progSpec.Instructions {
			ins := &progSpec.Instructions[i]
			if val, ok := constants[ins.Reference()]; ok && ins.IsConstantLoad(asm.DWord) {
				ins.Constant = int64(val)
			}
		}
	}

	currentCgroupID := uint64(500)
	vm := newSamplerTestVM(t, spec, &currentCgroupID)

	noopFD, err := vm.LoadProgram("test/open_noop_tail_call")
	require.NoError(t, err)
	drProgs, err := vm.LoadMap("dentry_resolver_kprobe_or_fentry_progs")
	require.NoError(t, err)
	updated, err := drProgs.Update(uint32(1), noopFD, baloum.BPF_ANY)
	require.NoError(t, err)
	require.True(t, updated)

	var ctx baloum.StdContext
	code, err := vm.RunProgram(&ctx, "test/open_hooks_overwrite_and_atomic_open")
	require.NoError(t, err)
	require.Equal(t, int64(1), code)
}
