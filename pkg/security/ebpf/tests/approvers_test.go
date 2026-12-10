// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && ebpf_bindata

// Package tests holds tests related files
package tests

import (
	"testing"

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
