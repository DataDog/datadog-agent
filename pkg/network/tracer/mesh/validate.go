// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && bpf

package mesh

import (
	"errors"
	"fmt"

	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/features"

	"github.com/DataDog/datadog-agent/pkg/ebpf/kernelbugs"
)

// ValidateSupported checks whether the host kernel supports CNM mesh flow stitching.
// Requires Linux >= 5.8 (BPF ring buffers + raw tracepoints) and absence of the
// x86_64 uretprobe + seccomp segfault kernel bug.
func ValidateSupported() error {
	if features.HaveMapType(ebpf.RingBuf) != nil {
		return errors.New("mesh flow stitching requires BPF ring buffers (Linux 5.8+)")
	}

	if features.HaveProgramType(ebpf.RawTracepoint) != nil {
		return errors.New("mesh flow stitching requires raw tracepoints (Linux 4.17+)")
	}

	hasUretprobeBug, err := kernelbugs.HasUretprobeSyscallSeccompBug()
	if err != nil {
		return fmt.Errorf("failed checking uretprobe seccomp kernel bug: %w", err)
	}
	if hasUretprobeBug {
		return errors.New("disabling mesh flow stitching due to kernel bug causing segfaults with uretprobes and seccomp filters")
	}

	return nil
}
