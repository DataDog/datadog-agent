// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && ebpf_bindata

// Package tests holds tests related files
package tests

import (
	"fmt"
	"testing"

	"github.com/cilium/ebpf/asm"
	"github.com/safchain/baloum/pkg/baloum"
)

func newDentryVM(t *testing.T) *baloum.VM {
	spec := loadColSpec(t)
	if m, ok := spec.Maps["pathnames"]; ok {
		m.MaxEntries = 64
	}
	// Synthetic dentry/inode offsets matching test_fake_dentry_t / test_fake_inode_t in dentry_resolver_test.h.
	constants := map[string]uint64{
		"dentry_d_parent_offset": 0,
		"dentry_d_inode_offset":  8,
		"dentry_d_name_offset":   16,
		"qstr_name_offset":       0,
		"inode_ino_offset":       0,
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
	return baloum.NewVM(spec, baloum.Opts{
		Fncs: baloum.Fncs{
			TracePrintk: func(_ *baloum.VM, format string, args ...interface{}) error {
				t.Logf(format, args...)
				return nil
			},
		},
		RawFncs: map[asm.BuiltinFunc]func(*baloum.VM, *asm.Instruction) error{
			// bpf_probe_write_user(dst=R1, src=R2, len=R3) -> R0=0 on success.
			asm.FnProbeWriteUser: func(vm *baloum.VM, _ *asm.Instruction) error {
				regs := vm.Regs()
				data, err := vm.GetBytes(regs[asm.R2], regs[asm.R3])
				if err != nil {
					return fmt.Errorf("probe_write_user read src failed: %w", err)
				}
				if err := vm.SetBytes(regs[asm.R1], data, regs[asm.R3]); err != nil {
					return fmt.Errorf("probe_write_user write dst failed: %w", err)
				}
				ret := baloum.RawContext{Regs: regs}
				ret.Regs[asm.R0] = 0
				ret.SetRegs(vm)
				return nil
			},
		},
		Logger: &testLogger{t: t, trace: trace},
	})
}

func TestDentryResolverERPC(t *testing.T) {
	tests := []struct {
		name    string
		section string
	}{
		{"mmap/valid-path", "test/dentry_erpc_valid_path"},
		{"mmap/recycled-lru-slot", "test/dentry_erpc_recycled_lru_slot"},
		{"mmap/torn-tail-tag", "test/dentry_erpc_torn_tail_tag"},
		{"write-user/valid-path", "test/dentry_erpc_write_user_valid_path"},
		{"write-user/recycled-lru-slot", "test/dentry_erpc_write_user_recycled_lru_slot"},
		{"write-user/torn-tail-tag", "test/dentry_erpc_write_user_torn_tail_tag"},
		{"write-user/buffer-bounds", "test/dentry_erpc_write_user_buffer_bounds"},
		{"resolve-dentry/populates-key-and-tag", "test/resolve_dentry_populates_key_and_tag"},
		{"resolve-dentry/max-tail-call-sentinel", "test/resolve_dentry_max_tail_call_sentinel"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var ctx baloum.StdContext
			code, err := newDentryVM(t).RunProgram(&ctx, tc.section)
			if err != nil || code != 1 {
				t.Errorf("unexpected error: %v, %d", err, code)
			}
		})
	}
}
