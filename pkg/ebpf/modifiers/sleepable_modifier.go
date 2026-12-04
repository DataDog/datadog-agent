// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && bpf

package modifiers

import (
	"errors"
	"fmt"
	"runtime"

	manager "github.com/DataDog/ebpf-manager"
	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/asm"
	"github.com/cilium/ebpf/link"
	"golang.org/x/sys/unix"

	ddebpf "github.com/DataDog/datadog-agent/pkg/ebpf"
	"github.com/DataDog/datadog-agent/pkg/ebpf/btf"
	"github.com/DataDog/datadog-agent/pkg/ebpf/ksyms"
	"github.com/DataDog/datadog-agent/pkg/ebpf/names"
	"github.com/DataDog/datadog-agent/pkg/util/funcs"
	"github.com/DataDog/datadog-agent/pkg/util/kernel"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

func sleepableModifierMinimumKernelVersion() (bool, error) {
	kv, err := kernel.HostVersion()
	if err != nil {
		return false, err
	}

	// Sleepable programs were introduced in kernel 5.10
	// However, sleepable programs were allowed to use ring buffers
	// only after 5.12
	if kv < kernel.VersionCode(5, 12, 0) {
		return false, nil
	}

	return true, nil
}

// SleepableSyscallsSupported checks whether the kernel supports sleepable
// BPF programs on syscall entry/exit points. It does this by attempting to
// load a minimal sleepable fentry program on a syscall wrapper.
var SleepableSyscallsSupported = funcs.Memoize(func() (bool, error) {
	ok, err := sleepableModifierMinimumKernelVersion()
	if err != nil {
		return false, err
	}

	if !ok {
		return false, nil
	}

	missing, err := ksyms.VerifyKernelFuncs("error_injection_list")
	if err != nil {
		return false, err
	}
	if len(missing) > 0 {
		return false, nil
	}

	kernelTypes, err := btf.GetKernelSpec()
	if err != nil {
		return false, err
	}

	spec := &ebpf.ProgramSpec{
		Type:       ebpf.Tracing,
		AttachType: ebpf.AttachTraceFEntry,
		AttachTo:   "__x64_sys_openat",
		Flags:      unix.BPF_F_SLEEPABLE,
		Instructions: asm.Instructions{
			asm.LoadImm(asm.R0, 0, asm.DWord),
			asm.Return(),
		},
	}
	if runtime.GOARCH == "arm64" {
		spec.AttachTo = "__arm64_sys_openat"
	}

	prog, err := ebpf.NewProgramWithOptions(spec, ebpf.ProgramOptions{
		KernelTypes: kernelTypes,
		LogDisabled: true,
	})
	if err != nil {
		return false, err
	}
	defer prog.Close()

	l, err := link.AttachTracing(link.TracingOptions{
		Program: prog,
	})
	if err != nil {
		if errors.Is(err, link.ErrNotSupported) {
			return false, nil
		}
		return false, err
	}
	l.Close()
	return true, nil
})

type SleepableProgramModifier struct {
	ProbeIDs             []manager.ProbeIdentificationPair
	PatchPerfEventOutput bool
}

var _ ddebpf.ModifierBeforeInit = &SleepableProgramModifier{}

func (t *SleepableProgramModifier) String() string {
	return "SleepableProgramModifier"
}

// adapted from https://elixir.bootlin.com/linux/v6.15.4/source/kernel/bpf/verifier.c#L23439
func isProgramSleepable(prog *ebpf.ProgramSpec) bool {
	if prog.Type == ebpf.Tracing {
		switch prog.AttachType {
		case ebpf.AttachTraceFEntry:
			fallthrough
		case ebpf.AttachTraceFExit:
			fallthrough
		case ebpf.AttachModifyReturn:
			fallthrough
		case ebpf.AttachTraceIter:
			return true
		default:
			return false
		}
	}

	return prog.Type == ebpf.LSM || prog.Type == ebpf.Kprobe || prog.Type == ebpf.StructOps
}

func (t *SleepableProgramModifier) BeforeInit(m *manager.Manager, module names.ModuleName, opts *manager.Options) error {
	helperCallReplacers := []HelperReplacer{}
	for _, id := range t.ProbeIDs {
		// passing in a ProbeIdentificationPair with UID set forces the ebpf manager to return the ebpf.ProgramSpec associated with a manager.Probe
		// which is not set at this stage. When just the function name is passed the manager looks inside ebpf.CollectionSpec
		// which is intialized before the call to this function by manager.LoadELF
		specs, found, err := m.GetProgramSpec(manager.ProbeIdentificationPair{EBPFFuncName: id.EBPFFuncName})
		if err != nil {
			return fmt.Errorf("error getting program spec for probe with id %v in sleepable modifier: %w", id, err)
		}
		if !found {
			return fmt.Errorf("program spec for probe with id %v not found", id)
		}

		log.Infof("Marking %s sleepable as requested by %q", id.EBPFFuncName, module.Name())
		for _, spec := range specs {
			if !isProgramSleepable(spec) {
				return fmt.Errorf("program %s of type %v and attach type %v is not sleepable", spec.Name, spec.Type, spec.AttachType)
			}

			spec.Flags |= unix.BPF_F_SLEEPABLE

			helperCallReplacers = append(helperCallReplacers, HelperReplacer{
				Target: asm.FnProbeReadUser,
				New:    asm.FnCopyFromUser,
				Prog:   spec,
			})
		}
	}

	if len(t.ProbeIDs) == 0 {
		return nil
	}

	// we cannot use perf events with sleepable programs so remove this helper calls
	if t.PatchPerfEventOutput {
		patcher := NewHelperCallRemover(asm.FnPerfEventOutput)
		if err := patcher.BeforeInit(m, module, opts); err != nil {
			return fmt.Errorf("error patching helper calls from sleepable modifier on %q: %w", module.Name(), err)
		}
	}

	replacer := NewHelperCallReplacer(helperCallReplacers...)
	if err := replacer.BeforeInit(m, module, opts); err != nil {
		return fmt.Errorf("error replacing probe_read_user with copy_from_user helpers: %w", err)
	}

	return nil
}
