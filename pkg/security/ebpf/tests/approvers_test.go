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

	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/asm"
	"github.com/safchain/baloum/pkg/baloum"

	secebpf "github.com/DataDog/datadog-agent/pkg/security/ebpf"
	"github.com/DataDog/datadog-agent/pkg/security/probe/config"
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
	for _, mapName := range []string{"connect_samples", "bind_samples", "excluded_cgroups", "pid_cache", "proc_cache"} {
		if m, ok := spec.Maps[mapName]; ok {
			m.MaxEntries = 16
		}
	}
	constants := map[string]uint64{
		"security_profile_enabled":       1,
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

func TestOpenSampleExcluded(t *testing.T) {
	for _, tc := range []struct {
		name     string
		sbomMask uint64
	}{
		{"security_profile_only", 0},
		{"sbom_containers_only", 1 << 1},
		{"sbom_host_and_containers", (1 << 0) | (1 << 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := loadColSpec(t)
			for _, mapName := range []string{"open_samples", "open_sample_pid_limiters", "pid_path_keys", "excluded_cgroups", "pid_cache", "proc_cache"} {
				if m, ok := spec.Maps[mapName]; ok {
					m.MaxEntries = 16
				}
			}
			constants := map[string]uint64{
				"security_profile_enabled":    1,
				"event_sampling_open_enabled": 1,
				"sbom_open_usage_mask":        tc.sbomMask,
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
					asm.FnGetCurrentComm: func(vm *baloum.VM, _ *asm.Instruction) error {
						ret := baloum.RawContext{Regs: vm.Regs()}
						ret.Regs[asm.R0] = 0
						ret.SetRegs(vm)
						return nil
					},
				},
			})
			var ctx baloum.StdContext
			code, err := vm.RunProgram(&ctx, "test/open_sample_excluded")
			if err != nil || code != 1 {
				t.Fatalf("unexpected error: %v, %d", err, code)
			}
		})
	}
}

func TestOpenSampleSBOMFilter(t *testing.T) {
	for _, tc := range []struct {
		name           string
		profileEnabled uint64
	}{
		{"sbom_only_no_profile", 0},
		{"sbom_and_profile", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := loadColSpec(t)
			for _, mapName := range []string{"open_samples", "open_sample_pid_limiters", "pid_path_keys", "excluded_cgroups", "pid_cache", "proc_cache"} {
				if m, ok := spec.Maps[mapName]; ok {
					m.MaxEntries = 16
				}
			}
			constants := map[string]uint64{
				"security_profile_enabled":    tc.profileEnabled,
				"event_sampling_open_enabled": 1,
				"sbom_open_usage_mask":        (1 << 0) | (1 << 1),
				"dentry_d_name_offset":        8,
				"qstr_len_offset":             4,
				"qstr_name_offset":            8,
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
					asm.FnGetCurrentComm: func(vm *baloum.VM, _ *asm.Instruction) error {
						ret := baloum.RawContext{Regs: vm.Regs()}
						ret.Regs[asm.R0] = 0
						ret.SetRegs(vm)
						return nil
					},
				},
			})
			var ctx baloum.StdContext
			code, err := vm.RunProgram(&ctx, "test/open_sample_sbom_filter")
			if err != nil || code != 1 {
				t.Fatalf("unexpected error: %v, %d", err, code)
			}
		})
	}
}

func TestStaticSamplingAdmission(t *testing.T) {
	loader := secebpf.NewProbeLoader(&config.Config{}, true, true, false, false)
	reader, _, err := loader.Load()
	if err != nil {
		t.Fatal(err)
	}
	spec, err := ebpf.LoadCollectionSpecFromReader(reader)
	if err != nil {
		t.Fatal(err)
	}
	if m, ok := spec.Maps["open_sample_pid_limiters"]; ok {
		m.MaxEntries = 16
	}

	constants := map[string]uint64{
		"dynamic_sampling_enabled": 0,
		"use_ring_buffer":          1,
		"ring_buffer_size":         1000,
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

	var now = time.Unix(10, 0)
	vm := baloum.NewVM(spec, baloum.Opts{
		Logger: &testLogger{t: t, trace: trace},
		Fncs: baloum.Fncs{
			TracePrintk: func(_ *baloum.VM, format string, args ...any) error {
				t.Logf(format, args...)
				return nil
			},
			KtimeGetNS: func(_ *baloum.VM) (uint64, error) {
				return uint64(now.UnixNano()), nil
			},
			Sleep: func(_ *baloum.VM, duration time.Duration) error {
				now = now.Add(duration)
				return nil
			},
		},
		RawFncs: map[asm.BuiltinFunc]func(*baloum.VM, *asm.Instruction) error{
			asm.FnRingbufQuery: func(_ *baloum.VM, _ *asm.Instruction) error {
				t.Fatalf("unexpected bpf_ringbuf_query call when dynamic_sampling_enabled == 0")
				return nil
			},
		},
	})

	var ctx baloum.StdContext
	code, err := vm.RunProgram(&ctx, "test/static_sampling_admission")
	if err != nil || code != 1 {
		t.Fatalf("unexpected error: %v, code=%d", err, code)
	}
}

func TestDynamicSamplingAdmission(t *testing.T) {
	loader := secebpf.NewProbeLoader(&config.Config{}, true, true, false, false)
	reader, _, err := loader.Load()
	if err != nil {
		t.Fatal(err)
	}
	spec, err := ebpf.LoadCollectionSpecFromReader(reader)
	if err != nil {
		t.Fatal(err)
	}

	const ringBufferSize = 1000
	constants := map[string]uint64{
		"dynamic_sampling_enabled": 1,
		"use_ring_buffer":          1,
		"ring_buffer_size":         ringBufferSize,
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

	// Must match the exact bpf_ringbuf_query call count in test_dynamic_sampling_admission.
	var usages []uint64
	appendRepeat := func(val uint64, n int) {
		for range n {
			usages = append(usages, val)
		}
	}
	appendRepeat(100, 20)
	appendRepeat(500, 14)
	usages = append(usages, 900, 900, 996, 1500)
	usages = append(usages, 100, 500, 950)

	var callIdx int
	var now = time.Unix(10, 0)
	vm := baloum.NewVM(spec, baloum.Opts{
		Logger: &testLogger{t: t, trace: trace},
		Fncs: baloum.Fncs{
			TracePrintk: func(_ *baloum.VM, format string, args ...any) error {
				t.Logf(format, args...)
				return nil
			},
			KtimeGetNS: func(_ *baloum.VM) (uint64, error) {
				return uint64(now.UnixNano()), nil
			},
			Sleep: func(_ *baloum.VM, duration time.Duration) error {
				now = now.Add(duration)
				return nil
			},
		},
		RawFncs: map[asm.BuiltinFunc]func(*baloum.VM, *asm.Instruction) error{
			asm.FnRingbufQuery: func(vm *baloum.VM, _ *asm.Instruction) error {
				if callIdx >= len(usages) {
					t.Fatalf("unexpected bpf_ringbuf_query call #%d", callIdx)
				}
				val := usages[callIdx]
				callIdx++
				ret := baloum.RawContext{Regs: vm.Regs()}
				ret.Regs[asm.R0] = val
				ret.SetRegs(vm)
				return nil
			},
		},
	})

	var ctx baloum.StdContext
	code, err := vm.RunProgram(&ctx, "test/dynamic_sampling_admission")
	if err != nil || code != 1 {
		t.Fatalf("unexpected error: %v, code=%d (ringbuf calls=%d/%d)", err, code, callIdx, len(usages))
	}
	if callIdx != len(usages) {
		t.Fatalf("consumed %d/%d mocked ringbuf usages", callIdx, len(usages))
	}
}
