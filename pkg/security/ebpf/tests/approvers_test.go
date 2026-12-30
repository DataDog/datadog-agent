// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && ebpf_bindata

// Package tests holds tests related files
package tests

import (
	"testing"
	"time"

	"github.com/cilium/ebpf/asm"
	"github.com/safchain/baloum/pkg/baloum"
)

func TestFlagApprover(t *testing.T) {
	var ctx baloum.StdContext
	code, err := newVM(t).RunProgram(&ctx, "test/flag_approver")
	if err != nil || code != 1 {
		t.Errorf("unexpected error: %v, %d", err, code)
	}
}

func TestConnectBindApprovers(t *testing.T) {
	vm := newSamplingVM(t, []string{"connect_samples", "bind_samples"}, map[string]uint64{
		"security_profile_v2_enabled":    1,
		"event_sampling_connect_enabled": 1,
		"event_sampling_bind_enabled":    1,
	})
	var ctx baloum.StdContext
	code, err := vm.RunProgram(&ctx, "test/connect_bind_approvers")
	if err != nil || code != 1 {
		t.Errorf("unexpected error: %v, %d", err, code)
	}
}

// TestOpenSample checks that the sampler keeps one open of a file with
// O_NONBLOCK, as the scans of the Agent make them, and one without, each kind
// within a rate of its own.
func TestOpenSample(t *testing.T) {
	vm := newSamplingVM(t, []string{"open_samples", "pid_path_keys"}, map[string]uint64{
		"event_sampling_open_enabled": 1,
		"event_sampling_open_rate":    2,
		"sample_entry_ttl_ns":         1e9,
	})
	var ctx baloum.StdContext
	code, err := vm.RunProgram(&ctx, "test/open_sample")
	if err != nil || code != 1 {
		t.Errorf("unexpected error: %v, %d", err, code)
	}
}

// newSamplingVM returns a VM whose programs load constants, whose maps named in
// maps have room for 16 entries, and whose clock moves in baloum_sleep alone.
func newSamplingVM(t *testing.T, maps []string, constants map[string]uint64) *baloum.VM {
	spec := loadColSpec(t)
	for _, mapName := range maps {
		if m, ok := spec.Maps[mapName]; ok {
			m.MaxEntries = 16
		}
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

	now := time.Unix(1, 0)
	return baloum.NewVM(spec, baloum.Opts{
		Fncs: baloum.Fncs{
			KtimeGetNS: func(*baloum.VM) (uint64, error) { return uint64(now.UnixNano()), nil },
			Sleep:      func(_ *baloum.VM, d time.Duration) error { now = now.Add(d); return nil },
			TracePrintk: func(_ *baloum.VM, format string, args ...interface{}) error {
				t.Logf(format, args...)
				return nil
			},
		},
		Logger: &testLogger{t: t, trace: trace},
		RawFncs: map[asm.BuiltinFunc]func(*baloum.VM, *asm.Instruction) error{
			asm.FnGetPrandomU32: func(vm *baloum.VM, _ *asm.Instruction) error {
				ret := baloum.RawContext{Regs: vm.Regs()}
				ret.Regs[asm.R0] = 0x12345678
				ret.SetRegs(vm)
				return nil
			},
			asm.FnGetCurrentComm: func(vm *baloum.VM, _ *asm.Instruction) error {
				ret := baloum.RawContext{Regs: vm.Regs()}
				ret.Regs[asm.R0] = 0
				ret.SetRegs(vm)
				return nil
			},
		},
	})
}
