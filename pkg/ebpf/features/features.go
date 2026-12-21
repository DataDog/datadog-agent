// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

//go:build linux && bpf

// Package features contains feature detection for eBPF
package features

import (
	"errors"

	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/asm"
	"github.com/cilium/ebpf/features"
	"github.com/cilium/ebpf/link"

	"github.com/DataDog/datadog-agent/pkg/ebpf/btf"
	"github.com/DataDog/datadog-agent/pkg/ebpf/kernelbugs"
	"github.com/DataDog/datadog-agent/pkg/util/funcs"
)

// Closer is the interface that wraps the basic Close method
type Closer interface {
	Close()
}

// FeatureCheck loads the provided program spec while reusing the kernel BTF cache.
func FeatureCheck(spec *ebpf.ProgramSpec) (*ebpf.Program, Closer, error) {
	return featureCheck(spec, ebpf.ProgramOptions{
		LogDisabled: true,
	})
}

// FeatureCheckWithLog loads the provided program spec while reusing the kernel BTF cache.
// This variant retains the verifier log output.
func FeatureCheckWithLog(spec *ebpf.ProgramSpec) (*ebpf.Program, Closer, error) {
	return featureCheck(spec, ebpf.ProgramOptions{})
}

// TODO this can be changed to use ebpf.NewProgramWithOptions once it takes a *btf.Cache
func featureCheck(spec *ebpf.ProgramSpec, progOpts ebpf.ProgramOptions) (*ebpf.Program, Closer, error) {
	progName := "feature_check"
	coll, err := ebpf.NewCollectionWithOptions(&ebpf.CollectionSpec{
		Programs: map[string]*ebpf.ProgramSpec{progName: spec},
	}, ebpf.CollectionOptions{
		Programs: progOpts,
		Cache:    btf.Cache(),
	})
	if err != nil {
		return nil, nil, err
	}
	return coll.Programs[progName], coll, nil
}

// SupportsFexit returns nil if the kernel supports fexit functions and has no known related bugs.
var SupportsFexit = funcs.MemoizeArgValue(func(funcName string) error {
	return supportFentryFexit(funcName, ebpf.AttachTraceFExit)
})

// SupportsFentry returns nil if the kernel supports fentry/fexit functions and has no known related bugs.
var SupportsFentry = funcs.MemoizeArgValue(func(funcName string) error {
	return supportFentryFexit(funcName, ebpf.AttachTraceFEntry)
})

func supportFentryFexit(funcName string, attachType ebpf.AttachType) error {
	if err := features.HaveProgramType(ebpf.Tracing); err != nil {
		return err
	}

	spec := &ebpf.ProgramSpec{
		Type:       ebpf.Tracing,
		AttachType: attachType,
		AttachTo:   funcName,
		Instructions: asm.Instructions{
			asm.LoadImm(asm.R0, 0, asm.DWord),
			asm.Return(),
		},
	}
	prog, closer, err := FeatureCheck(spec)
	if err != nil {
		return err
	}
	defer closer.Close()

	// deadlock check must come before attach, since deadlock is upon detach
	hasPotentialFentryDeadlock, err := kernelbugs.HasTasksRCUExitLockSymbol()
	if err != nil {
		// in case of error, let's be safe and assume the bug is present
		return err
	} else if hasPotentialFentryDeadlock {
		return errors.New("has potential fentry deadlock")
	}

	l, err := link.AttachTracing(link.TracingOptions{
		Program: prog,
	})
	if err != nil {
		return err
	}
	defer l.Close()

	return nil
}
