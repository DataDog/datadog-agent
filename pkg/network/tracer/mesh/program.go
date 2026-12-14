// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && bpf

package mesh

import (
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	manager "github.com/DataDog/ebpf-manager"
	"github.com/cilium/ebpf"

	telemetryimpl "github.com/DataDog/datadog-agent/comp/core/telemetry/impl"
	ddebpf "github.com/DataDog/datadog-agent/pkg/ebpf"
	"github.com/DataDog/datadog-agent/pkg/ebpf/bytecode"
	"github.com/DataDog/datadog-agent/pkg/ebpf/perf"
	ebpftelemetry "github.com/DataDog/datadog-agent/pkg/ebpf/telemetry"
	"github.com/DataDog/datadog-agent/pkg/ebpf/uprobes"
	usmutils "github.com/DataDog/datadog-agent/pkg/network/usm/utils"
	"github.com/DataDog/datadog-agent/pkg/process/monitor"
	"github.com/DataDog/datadog-agent/pkg/util/kernel"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

const (
	meshModuleName   = "network_tracer_mesh"
	meshAttacherName = "cnm-mesh-stitching"
	meshCOREAsset    = "mesh-stitching.o"

	meshEventsMapName     = "mesh_events"
	meshTargetPIDsMapName = "mesh_target_pids"
	meshStatsMapName      = "mesh_stats"

	defaultRingBufferSize = 8 * 1024 * 1024 // 8 MiB
	defaultChannelSize    = 4096
	defaultScanInterval   = 30 * time.Second
	bpfStatCount          = 19
)

// CaptureConfig configures the eBPF mesh capture manager.
type CaptureConfig struct {
	EbpfConfig        *ddebpf.Config
	EnableEnvoy       bool
	EnableZtunnel     bool
	EnvoyBinaryName   string // basename match, default "envoy"
	ZtunnelBinaryName string // basename match, default "ztunnel"
	HBONEPort         uint16 // default 15008; 0 matches all ports (tests only)
	EnvoyCapturePort  uint16 // default 15001 (0 disables Leg 1 plaintext capture)
	RingBufferSize    int    // bytes, power of two; default 8 MiB
	ChannelSize       int    // default 4096
	ProcRoot          string // default kernel.ProcFSRoot()
	ProcessMonitor    uprobes.ProcessMonitor
}

func (c *CaptureConfig) setDefaults() {
	if c.EnvoyBinaryName == "" {
		c.EnvoyBinaryName = "envoy"
	}
	if c.ZtunnelBinaryName == "" {
		c.ZtunnelBinaryName = "ztunnel"
	}
	if c.RingBufferSize <= 0 {
		c.RingBufferSize = defaultRingBufferSize
	}
	if c.ChannelSize <= 0 {
		c.ChannelSize = defaultChannelSize
	}
	if c.ProcRoot == "" {
		c.ProcRoot = kernel.ProcFSRoot()
	}
	if c.EbpfConfig == nil {
		c.EbpfConfig = ddebpf.NewConfig()
	}
	if c.ProcessMonitor == nil {
		c.ProcessMonitor = monitor.GetProcessMonitor()
	}
}

func meshIDPair(funcName string) manager.ProbeIdentificationPair {
	return manager.ProbeIdentificationPair{
		EBPFFuncName: funcName,
		UID:          "cnm_mesh",
	}
}

var (
	envoyProbeSelectors = []manager.ProbesSelector{
		&manager.AllOf{
			Selectors: []manager.ProbesSelector{
				&manager.ProbeSelector{ProbeIdentificationPair: meshIDPair("uprobe__mesh_ssl_do_handshake")},
				&manager.ProbeSelector{ProbeIdentificationPair: meshIDPair("uretprobe__mesh_ssl_do_handshake")},
				&manager.ProbeSelector{ProbeIdentificationPair: meshIDPair("uprobe__mesh_ssl_read")},
				&manager.ProbeSelector{ProbeIdentificationPair: meshIDPair("uretprobe__mesh_ssl_read")},
				&manager.ProbeSelector{ProbeIdentificationPair: meshIDPair("uprobe__mesh_ssl_write")},
				&manager.ProbeSelector{ProbeIdentificationPair: meshIDPair("uretprobe__mesh_ssl_write")},
			},
		},
		&manager.BestEffort{
			Selectors: []manager.ProbesSelector{
				&manager.ProbeSelector{ProbeIdentificationPair: meshIDPair("uprobe__mesh_ssl_shutdown")},
				&manager.ProbeSelector{ProbeIdentificationPair: meshIDPair("uprobe__mesh_ssl_free")},
			},
		},
	}

	envoyProbeOptions = map[string]uprobes.ProbeOptions{
		"uprobe__mesh_ssl_do_handshake":    {Symbol: "SSL_do_handshake"},
		"uretprobe__mesh_ssl_do_handshake": {Symbol: "SSL_do_handshake"},
		"uprobe__mesh_ssl_read":            {Symbol: "SSL_read"},
		"uretprobe__mesh_ssl_read":         {Symbol: "SSL_read"},
		"uprobe__mesh_ssl_write":           {Symbol: "SSL_write"},
		"uretprobe__mesh_ssl_write":        {Symbol: "SSL_write"},
		"uprobe__mesh_ssl_shutdown":        {Symbol: "SSL_shutdown"},
		"uprobe__mesh_ssl_free":            {Symbol: "SSL_free"},
	}

	ztunnelProbeSelectors = []manager.ProbesSelector{
		&manager.AllOf{
			Selectors: []manager.ProbesSelector{
				&manager.ProbeSelector{ProbeIdentificationPair: meshIDPair("uprobe__mesh_aead_seal")},
				&manager.ProbeSelector{ProbeIdentificationPair: meshIDPair("uretprobe__mesh_aead_seal")},
				&manager.ProbeSelector{ProbeIdentificationPair: meshIDPair("uprobe__mesh_aead_open")},
				&manager.ProbeSelector{ProbeIdentificationPair: meshIDPair("uretprobe__mesh_aead_open")},
			},
		},
		&manager.BestEffort{
			Selectors: []manager.ProbesSelector{
				&manager.ProbeSelector{ProbeIdentificationPair: meshIDPair("uprobe__mesh_aead_seal_scatter")},
				&manager.ProbeSelector{ProbeIdentificationPair: meshIDPair("uretprobe__mesh_aead_seal_scatter")},
			},
		},
	}

	ztunnelProbeOptions = map[string]uprobes.ProbeOptions{
		"uprobe__mesh_aead_seal":            {Symbol: "EVP_AEAD_CTX_seal"},
		"uretprobe__mesh_aead_seal":         {Symbol: "EVP_AEAD_CTX_seal"},
		"uprobe__mesh_aead_seal_scatter":    {Symbol: "EVP_AEAD_CTX_seal_scatter"},
		"uretprobe__mesh_aead_seal_scatter": {Symbol: "EVP_AEAD_CTX_seal_scatter"},
		"uprobe__mesh_aead_open":            {Symbol: "EVP_AEAD_CTX_open"},
		"uretprobe__mesh_aead_open":         {Symbol: "EVP_AEAD_CTX_open"},
	}
)

// CaptureManager owns the mesh-stitching.o eBPF manager, ringbuf consumer, and UprobeAttacher.
type CaptureManager struct {
	cfg           CaptureConfig
	mgr           *ddebpf.Manager
	eventHandler  *perf.EventHandler
	attacher      *uprobes.UprobeAttacher
	targetPIDsMap *ebpf.Map
	statsMap      *ebpf.Map

	pidMu          sync.Mutex
	trackedPID     map[uint32]ProxyType
	unsubExit      func()
	attachedProbes atomic.Uint64

	stopOnce sync.Once
}

// NewCaptureManager loads mesh-stitching.o via CO-RE and prepares probes and uprobes attachment.
// onEvent is invoked on the single FIFO ringbuf reader goroutine for each decoded event.
func NewCaptureManager(cfg CaptureConfig, onEvent func(Event)) (*CaptureManager, error) {
	if !cfg.EnableEnvoy && !cfg.EnableZtunnel {
		return nil, errors.New("at least one of EnableEnvoy or EnableZtunnel must be true")
	}
	if onEvent == nil {
		return nil, errors.New("onEvent callback is required")
	}
	if err := ValidateSupported(); err != nil {
		return nil, err
	}

	cfg.setDefaults()

	cm := &CaptureManager{
		cfg:        cfg,
		trackedPID: make(map[uint32]ProxyType),
	}

	rawHandler := func(raw []byte) {
		ev, err := DecodeEvent(raw)
		if err != nil {
			log.Debugf("mesh: failed decoding ringbuf event: %v", err)
			return
		}
		onEvent(ev)
	}

	eventHandler, err := perf.NewEventHandler(
		meshEventsMapName,
		rawHandler,
		perf.UseRingBuffers(cfg.RingBufferSize, cfg.ChannelSize),
		perf.SendTelemetry(cfg.EbpfConfig.InternalTelemetryEnabled),
	)
	if err != nil {
		return nil, fmt.Errorf("create mesh ringbuf event handler: %w", err)
	}
	cm.eventHandler = eventHandler

	baseProbes := []*manager.Probe{
		{
			ProbeIdentificationPair: meshIDPair("kprobe__mesh_tcp_sendmsg"),
			HookFuncName:            "tcp_sendmsg",
		},
		{
			ProbeIdentificationPair: meshIDPair("kprobe__mesh_tcp_recvmsg"),
			HookFuncName:            "tcp_recvmsg",
		},
		{
			ProbeIdentificationPair: meshIDPair("kprobe__mesh_tcp_close"),
			HookFuncName:            "tcp_close",
		},
		{
			ProbeIdentificationPair: meshIDPair("raw_tracepoint__mesh_sched_process_exit"),
			HookFuncName:            "sched_process_exit",
		},
	}
	activatedProbes := []manager.ProbesSelector{
		&manager.ProbeSelector{ProbeIdentificationPair: meshIDPair("kprobe__mesh_tcp_sendmsg")},
		&manager.ProbeSelector{ProbeIdentificationPair: meshIDPair("kprobe__mesh_tcp_recvmsg")},
		&manager.ProbeSelector{ProbeIdentificationPair: meshIDPair("kprobe__mesh_tcp_close")},
		&manager.ProbeSelector{ProbeIdentificationPair: meshIDPair("raw_tracepoint__mesh_sched_process_exit")},
	}
	if cfg.EnableZtunnel || (cfg.EnableEnvoy && cfg.EnvoyCapturePort > 0) {
		baseProbes = append(baseProbes, &manager.Probe{
			ProbeIdentificationPair: meshIDPair("kretprobe__mesh_tcp_recvmsg"),
			HookFuncName:            "tcp_recvmsg",
		})
		activatedProbes = append(activatedProbes, &manager.ProbeSelector{
			ProbeIdentificationPair: meshIDPair("kretprobe__mesh_tcp_recvmsg"),
		})
	}

	mgr := ddebpf.NewManagerWithDefault(
		&manager.Manager{Probes: baseProbes},
		meshModuleName,
		eventHandler,
		&ebpftelemetry.ErrorsTelemetryModifier{},
	)

	mgrOpts := manager.Options{
		RemoveRlimit: true,
		ConstantEditors: []manager.ConstantEditor{
			{Name: "tcpv6_enabled", Value: uint64(1)},
			{Name: "udpv6_enabled", Value: uint64(0)},
			{Name: "hbone_port", Value: uint64(cfg.HBONEPort)},
			{Name: "envoy_capture_port", Value: uint64(cfg.EnvoyCapturePort)},
		},
		ActivatedProbes: activatedProbes,
	}

	err = ddebpf.LoadCOREAsset(meshCOREAsset, func(ar bytecode.AssetReader, coreOpts manager.Options) error {
		mgrOpts.VerifierOptions = coreOpts.VerifierOptions
		return mgr.InitWithOptions(ar, &mgrOpts)
	})
	if err != nil {
		return nil, fmt.Errorf("init mesh eBPF manager (%s): %w", meshCOREAsset, err)
	}
	cm.mgr = mgr

	targetPIDsMap, _, err := mgr.GetMap(meshTargetPIDsMapName)
	if err != nil {
		_ = mgr.Stop(manager.CleanAll)
		return nil, fmt.Errorf("get %s map: %w", meshTargetPIDsMapName, err)
	}
	cm.targetPIDsMap = targetPIDsMap

	statsMap, _, err := mgr.GetMap(meshStatsMapName)
	if err != nil {
		_ = mgr.Stop(manager.CleanAll)
		return nil, fmt.Errorf("get %s map: %w", meshStatsMapName, err)
	}
	cm.statsMap = statsMap

	var rules []*uprobes.AttachRule
	if cfg.EnableEnvoy {
		envoyName := cfg.EnvoyBinaryName
		rules = append(rules, &uprobes.AttachRule{
			Targets:              uprobes.AttachToExecutable,
			ProbesSelector:       envoyProbeSelectors,
			ProbeOptionsOverride: envoyProbeOptions,
			ExecutableFilter: func(path string, procInfo *uprobes.ProcInfo) bool {
				if filepath.Base(path) != envoyName {
					return false
				}
				if procInfo != nil {
					cm.trackPID(procInfo.PID, ProxyTypeEnvoy)
				}
				return true
			},
		})
	}
	if cfg.EnableZtunnel {
		ztunnelName := cfg.ZtunnelBinaryName
		rules = append(rules, &uprobes.AttachRule{
			Targets:              uprobes.AttachToExecutable,
			ProbesSelector:       ztunnelProbeSelectors,
			ProbeOptionsOverride: ztunnelProbeOptions,
			ExecutableFilter: func(path string, procInfo *uprobes.ProcInfo) bool {
				if filepath.Base(path) != ztunnelName {
					return false
				}
				if procInfo != nil {
					cm.trackPID(procInfo.PID, ProxyTypeZtunnel)
				}
				return true
			},
		})
	}

	attacherCfg := uprobes.AttacherConfig{
		ProcRoot:                       cfg.ProcRoot,
		Rules:                          rules,
		ExcludeTargets:                 uprobes.ExcludeSelf | uprobes.ExcludeInternal | uprobes.ExcludeBuildkit | uprobes.ExcludeContainerdTmp,
		EbpfConfig:                     cfg.EbpfConfig,
		PerformInitialScan:             true,
		EnablePeriodicScanNewProcesses: true,
		ScanProcessesInterval:          defaultScanInterval,
		OnSyncCallback:                 cm.reconcilePIDs,
	}

	attacher, err := uprobes.NewUprobeAttacher(
		meshModuleName,
		meshAttacherName,
		attacherCfg,
		mgr.Manager,
		func(_ *manager.Probe, _ *usmutils.FilePath) {
			cm.attachedProbes.Add(1)
		},
		uprobes.AttacherDependencies{
			Inspector:      &BinaryInspector{},
			ProcessMonitor: cfg.ProcessMonitor,
			Telemetry:      telemetryimpl.GetCompatComponent(),
		},
	)
	if err != nil {
		_ = mgr.Stop(manager.CleanAll)
		return nil, fmt.Errorf("create mesh uprobe attacher: %w", err)
	}
	cm.attacher = attacher

	return cm, nil
}

// Start activates the eBPF probes, ring buffer consumer, and uprobe attacher.
func (cm *CaptureManager) Start() error {
	cm.unsubExit = cm.cfg.ProcessMonitor.SubscribeExit(cm.untrackPID)

	if err := cm.mgr.Start(); err != nil {
		cm.unsubExit()
		return fmt.Errorf("start mesh eBPF manager: %w", err)
	}

	if err := cm.attacher.Start(); err != nil {
		cm.unsubExit()
		_ = cm.mgr.Stop(manager.CleanAll)
		return fmt.Errorf("start mesh uprobe attacher: %w", err)
	}

	return nil
}

// Stop detaches all uprobes, stops the ring buffer consumer, and closes eBPF resources.
func (cm *CaptureManager) Stop() {
	cm.stopOnce.Do(func() {
		if cm.unsubExit != nil {
			cm.unsubExit()
		}
		if cm.attacher != nil {
			cm.attacher.Stop()
		}
		if cm.mgr != nil {
			_ = cm.mgr.Stop(manager.CleanAll)
		}
	})
}

func (cm *CaptureManager) trackPID(pid uint32, ptype ProxyType) {
	cm.pidMu.Lock()
	defer cm.pidMu.Unlock()
	if existing, ok := cm.trackedPID[pid]; ok && existing == ptype {
		return
	}
	val := uint8(ptype)
	if err := cm.targetPIDsMap.Put(pid, val); err != nil {
		log.Warnf("mesh: failed inserting target pid %d: %v", pid, err)
		return
	}
	cm.trackedPID[pid] = ptype
}

func (cm *CaptureManager) untrackPID(pid uint32) {
	cm.pidMu.Lock()
	defer cm.pidMu.Unlock()
	if _, ok := cm.trackedPID[pid]; !ok {
		return
	}
	_ = cm.targetPIDsMap.Delete(pid)
	delete(cm.trackedPID, pid)
}

func (cm *CaptureManager) reconcilePIDs(alive map[uint32]struct{}) {
	cm.pidMu.Lock()
	defer cm.pidMu.Unlock()
	for pid := range cm.trackedPID {
		if _, ok := alive[pid]; !ok {
			_ = cm.targetPIDsMap.Delete(pid)
			delete(cm.trackedPID, pid)
		}
	}
}

// AttachedProbeCount returns the number of individual uprobe/uretprobe links attached so far.
func (cm *CaptureManager) AttachedProbeCount() uint64 {
	return cm.attachedProbes.Load()
}

// TrackedPIDs returns a snapshot copy of currently tracked proxy PIDs and their proxy types.
func (cm *CaptureManager) TrackedPIDs() map[uint32]ProxyType {
	cm.pidMu.Lock()
	defer cm.pidMu.Unlock()
	out := make(map[uint32]ProxyType, len(cm.trackedPID))
	for k, v := range cm.trackedPID {
		out[k] = v
	}
	return out
}

// Stats reads all eBPF telemetry counters from mesh_stats.
func (cm *CaptureManager) Stats() BPFStats {
	var vals [bpfStatCount]uint64
	if cm.statsMap == nil {
		return BPFStats{}
	}
	for i := uint32(0); i < bpfStatCount; i++ {
		var v uint64
		if err := cm.statsMap.Lookup(i, &v); err == nil {
			vals[i] = v
		}
	}
	return BPFStats{
		EventsEmitted:      vals[0],
		EventsDropped:      vals[1],
		BindEventsEmitted:  vals[2],
		CloseEvents:        vals[3],
		EnvoyRead:          vals[4],
		EnvoyWrite:         vals[5],
		EnvoyBound:         vals[6],
		EnvoyUnbound:       vals[7],
		ZtunnelSeal:        vals[8],
		ZtunnelScatter:     vals[9],
		ZtunnelOpen:        vals[10],
		ZtunnelBound:       vals[11],
		ZtunnelUnbound:     vals[12],
		TxFPMatched:        vals[13],
		RxFPMatched:        vals[14],
		Truncated:          vals[15],
		HandleRebinds:      vals[16],
		SockCloseUnbinds:   vals[17],
		SockCloseUnindexed: vals[18],
	}
}
