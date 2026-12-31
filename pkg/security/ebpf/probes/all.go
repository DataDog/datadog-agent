// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

// Package probes holds probes related files
package probes

import (
	"math"
	"os"

	manager "github.com/DataDog/ebpf-manager"
	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/btf"
	"golang.org/x/sys/unix"

	"github.com/DataDog/datadog-agent/pkg/security/ebpf/kernel"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
	"github.com/DataDog/datadog-agent/pkg/security/utils"
)

const (
	minPathnamesEntries = 64000 // ~27 MB
	maxPathnamesEntries = 96000

	minProcEntries = 16384
	maxProcEntries = 131072
)

// Sizes of the event sampling dedup maps. The userspace sample cookie LRU is sized from
// these.
const (
	OpenSamplesMaxEntries    = 20000
	BindSamplesMaxEntries    = 10000
	ConnectSamplesMaxEntries = 10000
	// ExcludedCgroupsMaxEntries sizes the excluded_cgroups LRU: it holds host/systemd cgroup
	// inodes plus container cgroups whose v2 profile is excluded or disabled.
	ExcludedCgroupsMaxEntries       = 4096
	OpenSamplePidLimitersMaxEntries = 4096
	MountWrittenSamplesMaxEntries   = 4096
	PendingMountWritesMaxEntries    = 4096
)

var (
	// EventsPerfRingBufferSize is the buffer size of the perf buffers used for events.
	// PLEASE NOTE: for the perf ring buffer usage metrics to be accurate, the provided value must have the
	// following form: (1 + 2^n) * pages. Checkout https://github.com/DataDog/ebpf for more.
	EventsPerfRingBufferSize = 256 * os.Getpagesize()
)

// see kernel definitions
func tailCallFnc(name string) string {
	return "tail_call_" + name
}

func tailCallTracepointFnc(name string) string {
	return "tail_call_tracepoint_" + name
}

func tailCallClassifierFnc(name string) string {
	return "tail_call_classifier_" + name
}

func appendSyscallProbes(probes []*manager.Probe, fentry bool, flag int, compat bool, syscalls ...string) []*manager.Probe {
	for _, syscall := range syscalls {
		probes = append(probes,
			ExpandSyscallProbes(&manager.Probe{
				UID:             SecurityAgentUID,
				SyscallFuncName: syscall,
			}, fentry, flag, compat)...)
	}

	return probes
}

// ComputeDefaultEventsRingBufferSize is the default buffer size of the ring buffers for events.
// Must be a power of 2 and a multiple of the page size
func ComputeDefaultEventsRingBufferSize() uint32 {
	numCPU, err := utils.NumCPU()
	if err != nil {
		numCPU = 1
	}

	if numCPU <= 16 {
		return uint32(8 * 256 * os.Getpagesize())
	}

	return uint32(16 * 256 * os.Getpagesize())
}

// AllProbes returns the list of all the probes of the runtime security module
func AllProbes(fentry bool, cgroup2MountPoint string) []*manager.Probe {
	var allProbes []*manager.Probe
	allProbes = append(allProbes, getAttrProbes(fentry)...)
	allProbes = append(allProbes, getExecProbes(fentry)...)
	allProbes = append(allProbes, getLinkProbe(fentry)...)
	allProbes = append(allProbes, getMkdirProbes(fentry)...)
	allProbes = append(allProbes, getMountProbes(fentry)...)
	allProbes = append(allProbes, getMountWriteProbes()...)
	allProbes = append(allProbes, getOpenProbes(fentry)...)
	allProbes = append(allProbes, getRenameProbes(fentry)...)
	allProbes = append(allProbes, getRmdirProbe(fentry)...)
	allProbes = append(allProbes, getSharedProbes()...)
	allProbes = append(allProbes, getIouringProbes()...)
	allProbes = append(allProbes, getUnlinkProbes(fentry)...)
	allProbes = append(allProbes, getXattrProbes(fentry)...)
	allProbes = append(allProbes, getIoctlProbes()...)
	allProbes = append(allProbes, getSELinuxProbes()...)
	allProbes = append(allProbes, getBPFProbes(fentry)...)
	allProbes = append(allProbes, getPTraceProbes(fentry)...)
	allProbes = append(allProbes, getMMapProbes()...)
	allProbes = append(allProbes, getMProtectProbes(fentry)...)
	allProbes = append(allProbes, getModuleProbes(fentry)...)
	allProbes = append(allProbes, getSignalProbes(fentry)...)
	allProbes = append(allProbes, getSpliceProbes(fentry)...)
	allProbes = append(allProbes, getFlowProbes()...)
	allProbes = append(allProbes, getNetDeviceProbes()...)
	allProbes = append(allProbes, GetTCProbes(true, true)...)
	allProbes = append(allProbes, getBindProbes(fentry)...)
	allProbes = append(allProbes, getAcceptProbes()...)
	allProbes = append(allProbes, getConnectProbes(fentry)...)
	allProbes = append(allProbes, getSyscallMonitorProbes()...)
	allProbes = append(allProbes, getChdirProbes(fentry)...)
	allProbes = append(allProbes, GetOnDemandProbes()...)
	allProbes = append(allProbes, GetPerfEventProbes()...)
	allProbes = append(allProbes, getSysCtlProbes(cgroup2MountPoint)...)
	allProbes = append(allProbes, getSetSockOptProbe(fentry)...)
	allProbes = append(allProbes, getSetrlimitProbes(fentry)...)
	allProbes = append(allProbes, getCapabilitiesMonitoringProbes()...)
	allProbes = append(allProbes, getPrCtlProbes(fentry)...)
	allProbes = append(allProbes, getSocketProbes(fentry, cgroup2MountPoint)...)
	allProbes = append(allProbes, getMemfdProbes(fentry)...)
	allProbes = appendSyscallProbes(allProbes, fentry, EntryAndExit, false, "setsid")
	allProbes = append(allProbes, getSetNSProbes(fentry)...)

	allProbes = append(allProbes,
		&manager.Probe{
			UID:          SecurityAgentUID,
			EBPFFuncName: "sys_exit",
		},
	)

	// procfs fallback, used to get mount_id
	allProbes = append(allProbes,
		&manager.Probe{
			UID:          SecurityAgentUID,
			EBPFFuncName: "hook_security_inode_getattr",
		},
	)
	allProbes = appendSyscallProbes(allProbes, fentry, EntryAndExit, false, "newfstatat")

	return allProbes
}

// AllMaps returns the list of maps of the runtime security module
func AllMaps() []*manager.Map {
	return []*manager.Map{
		// Syscall table map
		getSyscallTableMap(),
		// Filters
		{Name: "filter_policy"},
		{Name: "inode_discarders"},
		{Name: "prctl_discarders"},
		{Name: "auid_discarders"},
		{Name: "inode_disc_revisions"},
		{Name: "basename_approvers"},
		// Dentry resolver table
		{Name: "pathnames"},
		// Procfs fallback table
		{Name: "inode_file"},
		// Open tables
		{Name: "open_flags_approvers"},
		// Exec tables
		{Name: "proc_cache"},
		{Name: "pid_cache"},
		{Name: "str_array_buffers"},
		// SELinux tables
		{Name: "selinux_write_buffer"},
		{Name: "selinux_enforce_status"},
		// Enabled event mask
		{Name: "enabled_events"},
		// Syscall stats monitor (inflight syscall)
		{Name: "syscalls_stats_enabled"},
		{Name: "kill_list"},
		// used by raw packet filters
		{Name: "raw_packet_event"},
	}
}

// AllBPFForEachMapElemProgramFunctions returns the list of programs that leverage the bpf_for_each_map_elem helper
func AllBPFForEachMapElemProgramFunctions() []string {
	return []string{
		"network_stats_worker",
		SyscallUsageTickerFunctionName,
	}
}

func getMaxEntries(numCPU int, min int, max int) uint32 {
	maxEntries := int(math.Min(float64(max), float64(min*numCPU)/4))
	if maxEntries < min {
		maxEntries = min
	}

	return uint32(maxEntries)
}

// MapSpecEditorOpts defines some options of the map spec editor
type MapSpecEditorOpts struct {
	TracedCgroupSize                 int
	UseMmapableMaps                  bool
	UseRingBuffers                   bool
	UseSyscallTaskStorage            bool
	RingBufferSize                   uint32
	PathResolutionEnabled            bool
	SecurityProfileMaxCount          int
	ReducedProcPidCacheSize          bool
	NetworkFlowMonitorEnabled        bool
	NetworkSkStorageEnabled          bool
	NetworkSkLookupPidEnabled        bool
	SpanTrackMaxCount                int
	CapabilitiesMonitoringEnabled    bool
	CgroupSocketEnabled              bool
	SecurityProfileSyscallAnomaly    bool
	EventSamplingOpenEnabled         bool
	EventSamplingBindEnabled         bool
	EventSamplingConnectEnabled      bool
	EventSamplingSyscallsEnabled     bool
	EventSamplingMountWrittenEnabled bool
	BasenameApproversSize            int
}

// AllMapSpecEditors returns the list of map editors
func AllMapSpecEditors(numCPU int, opts MapSpecEditorOpts, kv *kernel.Version) map[string]manager.MapSpecEditor {
	procPidCacheMaxEntries := getMaxEntries(numCPU, minProcEntries, maxProcEntries)
	reducedProcPidCacheSize := getMaxEntries(numCPU, minProcEntries/2, maxProcEntries/2)
	superReducedProcPidCacheSize := getMaxEntries(numCPU, minProcEntries/4, maxProcEntries/4)
	if opts.ReducedProcPidCacheSize {
		procPidCacheMaxEntries = reducedProcPidCacheSize
	}

	var activeFlowsMaxEntries, nsFlowToNetworkStats uint32
	if opts.NetworkFlowMonitorEnabled {
		activeFlowsMaxEntries = procPidCacheMaxEntries
		nsFlowToNetworkStats = 4096
	} else {
		activeFlowsMaxEntries = 1
		nsFlowToNetworkStats = 1
	}

	var capabilitiesUsageMaxEntries, capabilitiesContextsMaxEntries uint32
	if opts.CapabilitiesMonitoringEnabled {
		capabilitiesUsageMaxEntries = procPidCacheMaxEntries
		capabilitiesContextsMaxEntries = 4096
	} else {
		capabilitiesUsageMaxEntries = 1
		capabilitiesContextsMaxEntries = 1
	}

	editors := map[string]manager.MapSpecEditor{
		"proc_cache": {
			MaxEntries: procPidCacheMaxEntries,
			EditorFlag: manager.EditMaxEntries,
		},
		"pid_cache": {
			MaxEntries: procPidCacheMaxEntries,
			EditorFlag: manager.EditMaxEntries,
		},
		"pid_rate_limiters": {
			MaxEntries: superReducedProcPidCacheSize,
			EditorFlag: manager.EditMaxEntries,
		},
		"active_flows_spin_locks": {
			MaxEntries: activeFlowsMaxEntries,
			EditorFlag: manager.EditMaxEntries,
		},
		"ns_flow_to_network_stats": {
			MaxEntries: nsFlowToNetworkStats,
			EditorFlag: manager.EditMaxEntries,
		},
		"secprofs_syscalls": {
			MaxEntries: uint32(opts.SecurityProfileMaxCount),
			EditorFlag: manager.EditMaxEntries,
		},
		"go_labels_procs": {
			MaxEntries: uint32(opts.SpanTrackMaxCount),
			EditorFlag: manager.EditMaxEntries,
		},
		"otel_tls": {
			MaxEntries: uint32(opts.SpanTrackMaxCount),
			EditorFlag: manager.EditMaxEntries,
		},
		"capabilities_usage": {
			MaxEntries: capabilitiesUsageMaxEntries,
			EditorFlag: manager.EditMaxEntries,
		},
		"capabilities_contexts": {
			MaxEntries: capabilitiesContextsMaxEntries,
			EditorFlag: manager.EditMaxEntries,
		},
		"basename_approvers": {
			MaxEntries: uint32(opts.BasenameApproversSize),
			EditorFlag: manager.EditMaxEntries,
		},
	}

	if opts.SecurityProfileSyscallAnomaly {
		editors["security_profiles"] = manager.MapSpecEditor{
			MaxEntries: uint32(opts.SecurityProfileMaxCount),
			EditorFlag: manager.EditMaxEntries,
		}
	}

	if opts.EventSamplingOpenEnabled {
		editors["pid_path_keys"] = manager.MapSpecEditor{
			MaxEntries: 20000,
			EditorFlag: manager.EditMaxEntries,
		}
		editors["open_samples"] = manager.MapSpecEditor{
			MaxEntries: OpenSamplesMaxEntries,
			EditorFlag: manager.EditMaxEntries,
		}
		editors["open_sample_pid_limiters"] = manager.MapSpecEditor{
			MaxEntries: OpenSamplePidLimitersMaxEntries,
			EditorFlag: manager.EditMaxEntries,
		}
	}

	if opts.EventSamplingBindEnabled {
		editors["bind_samples"] = manager.MapSpecEditor{
			MaxEntries: BindSamplesMaxEntries,
			EditorFlag: manager.EditMaxEntries,
		}
	}

	if opts.EventSamplingConnectEnabled {
		editors["connect_samples"] = manager.MapSpecEditor{
			MaxEntries: ConnectSamplesMaxEntries,
			EditorFlag: manager.EditMaxEntries,
		}
	}

	if opts.EventSamplingSyscallsEnabled {
		editors["syscall_usage"] = manager.MapSpecEditor{
			MaxEntries: superReducedProcPidCacheSize,
			EditorFlag: manager.EditMaxEntries,
		}
	}

	if opts.EventSamplingMountWrittenEnabled {
		editors["mount_written_samples"] = manager.MapSpecEditor{
			MaxEntries: MountWrittenSamplesMaxEntries,
			EditorFlag: manager.EditMaxEntries,
		}
		editors["pending_mount_writes"] = manager.MapSpecEditor{
			MaxEntries: PendingMountWritesMaxEntries,
			EditorFlag: manager.EditMaxEntries,
		}
		editors["pending_open_mount_writes"] = manager.MapSpecEditor{
			MaxEntries: PendingMountWritesMaxEntries,
			EditorFlag: manager.EditMaxEntries,
		}
	}

	if opts.EventSamplingOpenEnabled || opts.EventSamplingBindEnabled || opts.EventSamplingConnectEnabled || opts.EventSamplingSyscallsEnabled || opts.EventSamplingMountWrittenEnabled {
		editors["excluded_cgroups"] = manager.MapSpecEditor{
			MaxEntries: ExcludedCgroupsMaxEntries,
			EditorFlag: manager.EditMaxEntries,
		}
	}

	if opts.PathResolutionEnabled {
		editors["pathnames"] = manager.MapSpecEditor{
			MaxEntries: getMaxEntries(numCPU, minPathnamesEntries, maxPathnamesEntries),
			EditorFlag: manager.EditMaxEntries,
		}
	}

	if opts.TracedCgroupSize > 0 {
		editors["traced_cgroups"] = manager.MapSpecEditor{
			MaxEntries: uint32(opts.TracedCgroupSize),
			EditorFlag: manager.EditMaxEntries,
		}
		editors["activity_dumps_config"] = manager.MapSpecEditor{
			MaxEntries: uint32(opts.TracedCgroupSize * 2),
			EditorFlag: manager.EditMaxEntries,
		}
		editors["activity_dump_rate_limiters"] = manager.MapSpecEditor{
			MaxEntries: uint32(opts.TracedCgroupSize * 2),
			EditorFlag: manager.EditMaxEntries,
		}
		editors["cgroup_wait_list"] = manager.MapSpecEditor{
			MaxEntries: model.MaxTracedCgroupsCount,
			EditorFlag: manager.EditMaxEntries,
		}
	}

	if opts.UseMmapableMaps {
		editors["dr_erpc_buffer"] = manager.MapSpecEditor{
			Flags:      unix.BPF_F_MMAPABLE,
			EditorFlag: manager.EditFlags,
		}
	}
	if opts.UseRingBuffers {
		if opts.RingBufferSize == 0 {
			opts.RingBufferSize = ComputeDefaultEventsRingBufferSize()
		}
		editors["events"] = manager.MapSpecEditor{
			MaxEntries: opts.RingBufferSize,
			Type:       ebpf.RingBuf,
			EditorFlag: manager.EditMaxEntries | manager.EditType | manager.EditKeyValue,
		}
	}

	if opts.CgroupSocketEnabled {
		editors["sock_cookie_pid"] = manager.MapSpecEditor{
			MaxEntries: 40000,
			EditorFlag: manager.EditMaxEntries,
		}
	}

	if opts.NetworkSkStorageEnabled {
		// SK_Storage maps are enabled and available, delete fall back
		editors["sock_meta"] = manager.MapSpecEditor{
			Type:       ebpf.Hash,
			KeySize:    1,
			ValueSize:  1,
			MaxEntries: 1,
			EditorFlag: manager.EditKeyValue | manager.EditType | manager.EditMaxEntries,
		}
	} else {
		// Edit each SK_Storage map and transform them to a basic hash maps so they can be loaded by older kernels.
		// We need this so that the eBPF manager can link the SK_Storage maps in our eBPF programs, even if deadcode
		// elimination will clean up the piece of code that work with them prior to running the verifier.
		editors["sk_storage_meta"] = manager.MapSpecEditor{
			Type:       ebpf.Hash,
			KeySize:    1,
			ValueSize:  1,
			MaxEntries: 1,
			Flags:      unix.BPF_ANY,
			EditorFlag: manager.EditKeyValue | manager.EditType | manager.EditMaxEntries | manager.EditFlags,
		}
	}

	if !opts.NetworkSkLookupPidEnabled {
		// Transform the sk_storage_pid SK_Storage map into a basic hash map so it can be loaded by
		// kernels that don't support sk-local storage or bpf_sk_lookup. Dead code elimination removes
		// the code working with it before the verifier runs.
		editors["sk_storage_pid"] = manager.MapSpecEditor{
			Type:       ebpf.Hash,
			KeySize:    1,
			ValueSize:  1,
			MaxEntries: 1,
			Flags:      unix.BPF_ANY,
			EditorFlag: manager.EditKeyValue | manager.EditType | manager.EditMaxEntries | manager.EditFlags,
		}
	}

	if !kv.HasSafeBPFMemoryAllocations() {
		editors["active_flows"] = manager.MapSpecEditor{
			MaxEntries: activeFlowsMaxEntries,
			Flags:      unix.BPF_ANY,
			EditorFlag: manager.EditMaxEntries | manager.EditFlags,
		}
		editors["inet_bind_args"] = manager.MapSpecEditor{
			MaxEntries: superReducedProcPidCacheSize,
			Flags:      unix.BPF_ANY,
			EditorFlag: manager.EditMaxEntries | manager.EditFlags,
		}
	} else {
		editors["active_flows"] = manager.MapSpecEditor{
			MaxEntries: activeFlowsMaxEntries,
			EditorFlag: manager.EditMaxEntries,
		}
		editors["inet_bind_args"] = manager.MapSpecEditor{
			MaxEntries: superReducedProcPidCacheSize,
			EditorFlag: manager.EditMaxEntries,
		}
	}

	if opts.UseSyscallTaskStorage {
		editors["syscalls"] = manager.MapSpecEditor{
			Type:       ebpf.TaskStorage,
			MaxEntries: 0,
			KeySize:    4, // sizeof(unsigned int)
			Key:        &btf.Int{Name: "unsigned int", Size: 4, Encoding: btf.Unsigned},
			Flags:      unix.BPF_F_NO_PREALLOC,
			EditorFlag: manager.EditType | manager.EditMaxEntries | manager.EditKey | manager.EditFlags,
		}
		editors["capabilities_contexts"] = manager.MapSpecEditor{
			Type:       ebpf.TaskStorage,
			MaxEntries: 0,
			KeySize:    4, // sizeof(unsigned int)
			Key:        &btf.Int{Name: "unsigned int", Size: 4, Encoding: btf.Unsigned},
			Flags:      unix.BPF_F_NO_PREALLOC,
			EditorFlag: manager.EditType | manager.EditMaxEntries | manager.EditKey | manager.EditFlags,
		}
		editors["dentry_resolver_inputs"] = manager.MapSpecEditor{
			Type:       ebpf.TaskStorage,
			MaxEntries: 0,
			KeySize:    4, // sizeof(unsigned int)
			Key:        &btf.Int{Name: "unsigned int", Size: 4, Encoding: btf.Unsigned},
			Flags:      unix.BPF_F_NO_PREALLOC,
			EditorFlag: manager.EditType | manager.EditMaxEntries | manager.EditKey | manager.EditFlags,
		}
	} else {
		editors["syscalls"] = manager.MapSpecEditor{
			MaxEntries: 8192,
			EditorFlag: manager.EditMaxEntries,
		}
	}

	return editors
}

// AllPerfMaps returns the list of perf maps of the runtime security module
func AllPerfMaps() []*manager.PerfMap {
	return []*manager.PerfMap{
		{
			Name: "events",
		},
	}
}

// AllRingBuffers returns the list of ring buffers of the runtime security module
func AllRingBuffers() []*manager.RingBuffer {
	return []*manager.RingBuffer{
		{
			Name: "events",
		},
	}
}

// AllTailRoutes returns the list of all the tail call routes
func AllTailRoutes(eRPCDentryResolutionEnabled, networkEnabled, networkFlowMonitorEnabled, rawPacketEnabled, supportMmapableMaps bool) []manager.TailCallRoute {
	var routes []manager.TailCallRoute

	routes = append(routes, getOpenTailCallRoutes()...)
	routes = append(routes, getExecTailCallRoutes()...)
	routes = append(routes, getSpanFillTailCallRoutes()...)
	routes = append(routes, getDentryResolverTailCallRoutes(eRPCDentryResolutionEnabled, supportMmapableMaps)...)
	routes = append(routes, getSysExitTailCallRoutes()...)
	routes = append(routes, getCacheSyscallTailCallRoutes()...)
	if networkEnabled {
		routes = append(routes, getTCTailCallRoutes(rawPacketEnabled)...)
	}
	if networkFlowMonitorEnabled {
		routes = append(routes, getFlushNetworkStatsTailCallRoutes()...)
	}

	return routes
}

// AllBPFProbeWriteUserProgramFunctions returns the list of program functions that use the bpf_probe_write_user helper
func AllBPFProbeWriteUserProgramFunctions() []string {
	return []string{
		tailCallFnc("dentry_resolver_erpc_write_user"),
	}
}

// GetPerfBufferStatisticsMaps returns the list of maps used to monitor the performances of each perf buffers
func GetPerfBufferStatisticsMaps() map[string]string {
	return map[string]string{
		"events": "events_stats",
	}
}

// GetRingBufferStatisticsMaps returns the list of maps used to monitor the performances of each ring buffer
func GetRingBufferStatisticsMaps() map[string]string {
	return map[string]string{
		"events": "events_ringbuf_stats",
	}
}
