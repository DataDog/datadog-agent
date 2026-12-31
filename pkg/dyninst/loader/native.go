// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && bpf

package loader

import (
	"unsafe"

	"github.com/DataDog/datadog-agent/pkg/dyninst/compiler"
	"github.com/DataDog/datadog-agent/pkg/dyninst/ir"
)

// NativeProgram is a compiled program in the form that a userspace runtime,
// running the event program compiled as native code instead of loading it
// into the kernel, consumes.
type NativeProgram struct {
	// Vars holds the values of the program's load-time constants.
	Vars map[string]uint64
	// Maps holds the array maps whose size or contents the loader sets.
	Maps []NativeMap
	// AttachPoints are the PCs to attach to, with their cookies.
	AttachPoints []BPFAttachPoint
}

// NativeMap describes one array map of a NativeProgram.
type NativeMap struct {
	Name string
	// ValueSize is the size of one value; 0 means the size the program
	// declares.
	ValueSize  uint32
	MaxEntries uint32
	// Data, if not nil, is the initial contents of the map.
	Data []byte
}

// SerializeNative serializes program for a userspace runtime. It mirrors
// what Load does to the eBPF collection spec.
func SerializeNative(program compiler.Program) (*NativeProgram, error) {
	s, err := serializeProgram(program, nil /* additionalSerializer */)
	if err != nil {
		return nil, err
	}
	np := &NativeProgram{
		Vars:         map[string]uint64{},
		AttachPoints: s.bpfAttachPoints,
	}
	set := func(name string, value any) error {
		switch v := value.(type) {
		case uint32:
			np.Vars[name] = uint64(v)
		case uint64:
			np.Vars[name] = v
		}
		return nil
	}

	np.Maps = append(np.Maps, NativeMap{
		Name:       "stack_machine_code",
		ValueSize:  uint32(len(s.code)),
		MaxEntries: 1,
		Data:       s.code,
	})
	_ = set("stack_machine_code_len", uint32(len(s.code)))
	_ = set("stack_machine_code_max_op", s.maxOpLen)
	_ = set("chase_pointers_entrypoint", s.chasePointersEntrypoint)
	_ = set("prog_id", s.programID)

	np.Maps = append(np.Maps, nativeArray("type_ids", s.typeIDs))
	_ = set("num_types", uint32(len(s.typeIDs)))
	np.Maps = append(np.Maps, nativeArray("type_info", s.typeInfos))

	grts := &s.goRuntimeTypeIDs
	numGoRuntimeTypes := uint32(grts.Len())
	if numGoRuntimeTypes == 0 {
		grts.goRuntimeTypes = []uint64{0}
		grts.typeIDs = []uint64{0}
		grts.directTypeIDs = []uint64{0}
	}
	np.Maps = append(np.Maps,
		nativeArray("go_runtime_type_ids", grts.typeIDs),
		nativeArray("go_runtime_types", grts.goRuntimeTypes),
		nativeArray("go_runtime_type_direct_ids", grts.directTypeIDs),
	)
	_ = set("num_go_runtime_types", numGoRuntimeTypes)
	_ = set("trace_context_type_id", uint32(s.traceContextTypeID))
	_ = set("session_throttler_idx", s.sessionThrottlerIdx)
	if s.commonTypes != (ir.CommonTypes{}) {
		if err := setCommonConstants(set, s); err != nil {
			return nil, err
		}
	}
	if err := setMapHashConstants(set, s); err != nil {
		return nil, err
	}
	if s.isARM64 {
		_ = set("is_arm64", uint32(1))
	}

	np.Maps = append(np.Maps, nativeArray("throttler_params", s.throttlerParams))
	_ = set("num_throttlers", uint32(len(s.throttlerParams)))
	np.Maps = append(np.Maps, NativeMap{
		Name:       "throttler_buf",
		MaxEntries: uint32(len(s.throttlerParams)),
	})
	np.Maps = append(np.Maps, nativeArray("probe_params", s.probeParams))
	_ = set("num_probe_params", uint32(len(s.probeParams)))

	statsBufSize := max(s.numProbes, 1)
	np.Maps = append(np.Maps,
		NativeMap{Name: "stats_buf", MaxEntries: statsBufSize},
		NativeMap{Name: "metrics_buf", MaxEntries: statsBufSize},
	)
	return np, nil
}

func nativeArray[T any](name string, data []T) NativeMap {
	var zero T
	elemSize := uint32(unsafe.Sizeof(zero))
	var b []byte
	if len(data) > 0 {
		b = unsafe.Slice((*byte)(unsafe.Pointer(&data[0])), int(elemSize)*len(data))
	}
	return NativeMap{
		Name:       name,
		ValueSize:  elemSize,
		MaxEntries: uint32(len(data)),
		Data:       b,
	}
}
