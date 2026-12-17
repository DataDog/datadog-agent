// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2024-present Datadog, Inc.

// Package config provides the GPU monitoring config.
package config

import (
	"strings"
	"time"

	"github.com/DataDog/datadog-agent/pkg/config/model"
	pkgconfigsetup "github.com/DataDog/datadog-agent/pkg/config/setup"
	"github.com/DataDog/datadog-agent/pkg/gpu/config/consts"
	sysconfig "github.com/DataDog/datadog-agent/pkg/system-probe/config"
)

// Config holds the configuration for the GPU monitoring probe.
type Config struct {
	Resources ResourcesConfig
	// DisabledCollectors lists Agent GPU collectors that should not be created.
	DisabledCollectors []string
	// NVLinkFECLightErrorThreshold is the maximum corrected-error count classified as light.
	NVLinkFECLightErrorThreshold int
	// LegacySMActive indicates whether the legacy sm_active metric should be emitted.
	LegacySMActive bool
	// PreferGrEngineSMActive indicates whether the sm_active metric reported from the GPM GR engine activity should
	// have priority over the other sm_active sources.
	PreferGrEngineSMActive bool
	// StaticMetricsReportingInterval is the reporting interval for static GPU metrics.
	StaticMetricsReportingInterval time.Duration
	// GPUMonitoringEnabled indicates whether GPU monitoring is enabled in the core Agent. Not to be
	// confused with Enabled, which is the system-probe setting.
	GPUMonitoringEnabled bool
	// IntegrateWithWorkloadmetaProcesses indicates whether the NVML workloadmeta collector should link
	// GPUs to the processes reported by workloadmeta.
	IntegrateWithWorkloadmetaProcesses bool
	// KAISchedulerEnabled indicates whether the NVML workloadmeta collector should map KAI Scheduler
	// fractional GPU workloads to their device.
	KAISchedulerEnabled bool
	// Enabled indicates whether the GPU monitoring probe is enabled.
	Enabled bool
	// EnableEBPFProbes indicates whether the GPU monitoring eBPF probes should be loaded.
	EnableEBPFProbes bool
	// DriverEventsEnabled indicates whether NVIDIA driver events should be collected from the kernel log.
	DriverEventsEnabled bool
	// PRMEndpointEnabled indicates whether the privileged PRM endpoint should be exposed.
	PRMEndpointEnabled bool
	// NVSDMTopologyEnabled indicates whether NVSwitch topology discovery via NVSDM is enabled.
	NVSDMTopologyEnabled bool
	// MigGrEndpointEnabled indicates whether system-probe serves, and the core agent uses, the GPM GRAPHICS_UTIL of
	// MIG devices read with system-probe's privileges.
	MigGrEndpointEnabled bool
	// ScanProcessesInterval is the interval at which the probe scans for new or terminated processes.
	ScanProcessesInterval time.Duration
	// InitialProcessSync indicates whether the probe should sync the process list on startup.
	InitialProcessSync bool
	// ConfigureCgroupPerms indicates whether the probe should configure cgroup permissions for GPU monitoring
	ConfigureCgroupPerms bool
	// EnableFatbinParsing indicates whether the probe should enable fatbin parsing.
	EnableFatbinParsing bool
	// KernelCacheQueueSize is the size of the kernel cache queue for parsing requests
	KernelCacheQueueSize int
	// RingBufferSizePagesPerDevice is the number of pages to use for the ring buffer per device.
	RingBufferSizePagesPerDevice int
	// RingBufferWakeupSize is the number of bytes that need to be available in the ring buffer before waking up userspace.
	RingBufferWakeupSize int
	// RingBufferFlushInterval is the interval at which the ring buffer should be flushed
	RingBufferFlushInterval time.Duration
	// StreamConfig is the configuration for the streams.
	StreamConfig StreamConfig
	// AttacherDetailedLogs indicates whether the probe should enable detailed logs for the uprobe attacher.
	AttacherDetailedLogs bool
	// DeviceCacheRefreshInterval is the interval at which the probe scans for the latest devices
	DeviceCacheRefreshInterval time.Duration
	// CgroupReapplyInterval is the interval at which to re-apply cgroup device configuration. 0 means no re-application.
	// Defaults to 30 seconds. It is used to fix race conditions between systemd and the system-probe permission patching.
	CgroupReapplyInterval time.Duration
	// CgroupReapplyInfinitely controls whether the cgroup device configuration should be reapplied infinitely (true) or only once (false).
	// Defaults to true: the container runtime or systemd can reset the device permissions at any time (agent
	// container restart, systemctl daemon-reload). When true, the configuration will be reapplied every
	// CgroupReapplyInterval interval; when false, once more after CgroupReapplyInterval. Only used when
	// ConfigureCgroupPerms is set.
	CgroupReapplyInfinitely bool
	// JobsConfig provides the ability for the user to define run/group identifiers to be attached to traces and metrics.
	JobsConfig JobsConfig
	// TracingConfig configures the tracers injected into GPU workloads.
	TracingConfig TracingConfig
}

// ResourcesConfig controls GPU inventory publication.
type ResourcesConfig struct {
	Enabled bool
	TTL     time.Duration
}

// StreamConfig is the configuration for the streams.
type StreamConfig struct {
	// MaxActiveStreams is the maximum number of streams that can be processed concurrently.
	MaxActiveStreams int
	// Timeout is the maximum time to wait for a stream to be inactive before flushing it.
	Timeout time.Duration
	// MaxKernelLaunches is the maximum number of kernel launches to process per stream before forcing a sync.
	MaxKernelLaunches int
	// MaxMemAllocEvents is the maximum number of memory allocation events to process per stream before evicting the oldest events.
	MaxMemAllocEvents int
	// MaxPendingKernelSpans is the maximum number of pending kernel spans to keep in each stream handler.
	MaxPendingKernelSpans int
	// MaxPendingMemorySpans is the maximum number of pending memory allocation spans to keep in each stream handler.
	MaxPendingMemorySpans int
}

// JobsConfig lets users define where the identifiers of a training job are read from.
type JobsConfig struct {
	// Run is a unique id for a training run.
	Run IdentifierConfig
	// Group is an id for a group of training runs.
	Group IdentifierConfig
}

// IdentifierType is the kind of metadata an identifier is read from.
type IdentifierType string

const (
	// IdentifierTypeLabel means the identifier is read from a pod label.
	IdentifierTypeLabel IdentifierType = "label"
	// IdentifierTypeAnnotation means the identifier is read from a pod annotation.
	IdentifierTypeAnnotation IdentifierType = "annotation"
	// IdentifierTypeEnv means the identifier is read from an environment variable of the process using the GPU.
	IdentifierTypeEnv IdentifierType = "env"
)

// IdentifierConfig points at a pod label, pod annotation or environment variable holding an identifier.
type IdentifierConfig struct {
	// Key is the name of the label, annotation or environment variable. Empty means not configured.
	Key string
	// Type is where Key is read from.
	Type IdentifierType
}

// Configured returns true if the identifier has a key and a supported type.
func (i IdentifierConfig) Configured() bool {
	if i.Key == "" {
		return false
	}
	switch i.Type {
	case IdentifierTypeLabel, IdentifierTypeAnnotation, IdentifierTypeEnv:
		return true
	default:
		return false
	}
}

// NewJobsConfig reads the training job identifiers from the agent configuration.
func NewJobsConfig(cfg model.Reader) JobsConfig {
	return JobsConfig{
		Run:   newIdentifierConfig(cfg, "gpu.jobs.run"),
		Group: newIdentifierConfig(cfg, "gpu.jobs.group"),
	}
}

func newIdentifierConfig(cfg model.Reader, prefix string) IdentifierConfig {
	return IdentifierConfig{
		Key:  cfg.GetString(prefix + ".key"),
		Type: IdentifierType(strings.ToLower(cfg.GetString(prefix + ".type"))),
	}
}

// TracingConfig configures the tracers injected into GPU workloads. Its fields match an
// apm_config.instrumentation.targets entry of Single Step Instrumentation.
type TracingConfig struct {
	// Enabled indicates whether tracers should be injected into GPU workloads.
	Enabled bool
	// TracerVersions maps a tracer language to the tracer version to inject.
	TracerVersions map[string]string
}

// NewTracingConfig reads the GPU tracing configuration from the agent configuration.
func NewTracingConfig(cfg model.Reader) TracingConfig {
	return TracingConfig{
		Enabled:        cfg.GetBool("gpu.tracing.enabled"),
		TracerVersions: cfg.GetStringMapString("gpu.tracing.tracer_versions"),
	}
}

// New generates a new configuration for the GPU monitoring probe.
func New() *Config {
	spCfg := pkgconfigsetup.SystemProbe()
	agentCfg := pkgconfigsetup.Datadog()
	return &Config{
		Resources: ResourcesConfig{
			Enabled: agentCfg.GetBool("gpu.resources.enabled"),
			TTL:     agentCfg.GetDuration("gpu.resources.ttl"),
		},
		DisabledCollectors:             agentCfg.GetStringSlice("gpu.disabled_collectors"),
		NVLinkFECLightErrorThreshold:   agentCfg.GetInt("gpu.nvlink.fec_light_error_threshold"),
		LegacySMActive:                 agentCfg.GetBool("gpu.legacy_sm_active"),
		PreferGrEngineSMActive:         agentCfg.GetBool("gpu.prefer_gr_engine_sm_active"),
		StaticMetricsReportingInterval: agentCfg.GetDuration("gpu.static_metrics_reporting_interval"),
		ScanProcessesInterval:          time.Duration(spCfg.GetInt(sysconfig.FullKeyPath(consts.GPUNS, "process_scan_interval_seconds"))) * time.Second,
		InitialProcessSync:             spCfg.GetBool(sysconfig.FullKeyPath(consts.GPUNS, "initial_process_sync")),
		Enabled:                        spCfg.GetBool(sysconfig.FullKeyPath(consts.GPUNS, "enabled")),
		EnableEBPFProbes:               spCfg.GetBool(sysconfig.FullKeyPath(consts.GPUNS, "enable_ebpf_probes")),
		DriverEventsEnabled:            spCfg.GetBool(sysconfig.FullKeyPath(consts.GPUNS, "driver_events_enabled")),
		PRMEndpointEnabled:             spCfg.GetBool(sysconfig.FullKeyPath(consts.GPUNS, "prm_endpoint_enabled")),
		NVSDMTopologyEnabled:           spCfg.GetBool(sysconfig.FullKeyPath(consts.GPUNS, "nvsdm_topology_enabled")),
		MigGrEndpointEnabled:           spCfg.GetBool(sysconfig.FullKeyPath(consts.GPUNS, "mig_gr_endpoint_enabled")),
		ConfigureCgroupPerms:           spCfg.GetBool(sysconfig.FullKeyPath(consts.GPUNS, "configure_cgroup_perms")),
		EnableFatbinParsing:            spCfg.GetBool(sysconfig.FullKeyPath(consts.GPUNS, "enable_fatbin_parsing")),
		KernelCacheQueueSize:           spCfg.GetInt(sysconfig.FullKeyPath(consts.GPUNS, "fatbin_request_queue_size")),
		RingBufferSizePagesPerDevice:   spCfg.GetInt(sysconfig.FullKeyPath(consts.GPUNS, "ring_buffer_pages_per_device")),
		RingBufferWakeupSize:           spCfg.GetInt(sysconfig.FullKeyPath(consts.GPUNS, "ringbuffer_wakeup_size")),
		RingBufferFlushInterval:        spCfg.GetDuration(sysconfig.FullKeyPath(consts.GPUNS, "ringbuffer_flush_interval")),
		StreamConfig: StreamConfig{
			MaxActiveStreams:      spCfg.GetInt(sysconfig.FullKeyPath(consts.GPUNS, "streams", "max_active")),
			Timeout:               time.Duration(spCfg.GetInt(sysconfig.FullKeyPath(consts.GPUNS, "streams", "timeout_seconds"))) * time.Second,
			MaxKernelLaunches:     spCfg.GetInt(sysconfig.FullKeyPath(consts.GPUNS, "streams", "max_kernel_launches")),
			MaxMemAllocEvents:     spCfg.GetInt(sysconfig.FullKeyPath(consts.GPUNS, "streams", "max_mem_alloc_events")),
			MaxPendingKernelSpans: spCfg.GetInt(sysconfig.FullKeyPath(consts.GPUNS, "streams", "max_pending_kernel_spans")),
			MaxPendingMemorySpans: spCfg.GetInt(sysconfig.FullKeyPath(consts.GPUNS, "streams", "max_pending_memory_spans")),
		},
		AttacherDetailedLogs:       spCfg.GetBool(sysconfig.FullKeyPath(consts.GPUNS, "attacher_detailed_logs")),
		DeviceCacheRefreshInterval: spCfg.GetDuration(sysconfig.FullKeyPath(consts.GPUNS, "device_cache_refresh_interval")),
		CgroupReapplyInterval:      spCfg.GetDuration(sysconfig.FullKeyPath(consts.GPUNS, "cgroup_reapply_interval")),
		CgroupReapplyInfinitely:    spCfg.GetBool(sysconfig.FullKeyPath(consts.GPUNS, "cgroup_reapply_infinitely")),
		JobsConfig:                 NewJobsConfig(agentCfg),
		TracingConfig:              NewTracingConfig(agentCfg),

		GPUMonitoringEnabled:               agentCfg.GetBool("gpu.enabled"),
		IntegrateWithWorkloadmetaProcesses: agentCfg.GetBool("gpu.integrate_with_workloadmeta_processes"),
		KAISchedulerEnabled:                agentCfg.GetBool("gpu.kai_scheduler.enabled"),
	}
}
