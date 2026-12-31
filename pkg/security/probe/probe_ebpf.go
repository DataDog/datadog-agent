// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

// Package probe holds probe related files
package probe

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"math"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/gopacket"
	"github.com/google/gopacket/layers"

	lib "github.com/cilium/ebpf"
	"github.com/cilium/ebpf/asm"
	"github.com/cilium/ebpf/features"
	"github.com/cilium/ebpf/rlimit"
	"github.com/hashicorp/go-multierror"
	"github.com/moby/sys/mountinfo"
	"go.uber.org/atomic"
	"go.yaml.in/yaml/v3"
	"golang.org/x/sys/unix"
	"golang.org/x/time/rate"

	"github.com/DataDog/datadog-go/v5/statsd"
	manager "github.com/DataDog/ebpf-manager"
	"github.com/DataDog/ebpf-manager/tracefs"

	"github.com/DataDog/datadog-agent/pkg/config/env"
	ddebpf "github.com/DataDog/datadog-agent/pkg/ebpf"
	bugs "github.com/DataDog/datadog-agent/pkg/ebpf/kernelbugs"
	"github.com/DataDog/datadog-agent/pkg/ebpf/ksyms"
	ebpftelemetry "github.com/DataDog/datadog-agent/pkg/ebpf/telemetry"
	"github.com/DataDog/datadog-agent/pkg/security/config"
	"github.com/DataDog/datadog-agent/pkg/security/ebpf"
	"github.com/DataDog/datadog-agent/pkg/security/ebpf/kernel"
	"github.com/DataDog/datadog-agent/pkg/security/ebpf/probes"
	"github.com/DataDog/datadog-agent/pkg/security/ebpf/probes/rawpacket"
	"github.com/DataDog/datadog-agent/pkg/security/events"
	"github.com/DataDog/datadog-agent/pkg/security/metrics"
	pconfig "github.com/DataDog/datadog-agent/pkg/security/probe/config"
	"github.com/DataDog/datadog-agent/pkg/security/probe/constantfetch"
	"github.com/DataDog/datadog-agent/pkg/security/probe/erpc"
	"github.com/DataDog/datadog-agent/pkg/security/probe/eventstream"
	"github.com/DataDog/datadog-agent/pkg/security/probe/eventstream/reorderer"
	"github.com/DataDog/datadog-agent/pkg/security/probe/eventstream/ringbuffer"
	"github.com/DataDog/datadog-agent/pkg/security/probe/kfilters"
	"github.com/DataDog/datadog-agent/pkg/security/probe/managerhelper"
	"github.com/DataDog/datadog-agent/pkg/security/probe/procfs"
	"github.com/DataDog/datadog-agent/pkg/security/probe/procfs/procmaps"
	"github.com/DataDog/datadog-agent/pkg/security/probe/sysctl"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers/dns"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers/mount"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers/netns"
	"github.com/DataDog/datadog-agent/pkg/security/resolvers/path"
	"github.com/DataDog/datadog-agent/pkg/security/rules/bundled"
	"github.com/DataDog/datadog-agent/pkg/security/secl/compiler/eval"
	"github.com/DataDog/datadog-agent/pkg/security/secl/containerutils"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
	"github.com/DataDog/datadog-agent/pkg/security/secl/rules"
	"github.com/DataDog/datadog-agent/pkg/security/seclog"
	securityprofile "github.com/DataDog/datadog-agent/pkg/security/security_profile"
	activity_tree "github.com/DataDog/datadog-agent/pkg/security/security_profile/activity_tree"
	"github.com/DataDog/datadog-agent/pkg/security/security_profile/storage/backend"
	"github.com/DataDog/datadog-agent/pkg/security/serializers"
	"github.com/DataDog/datadog-agent/pkg/security/utils"
	utilkernel "github.com/DataDog/datadog-agent/pkg/util/kernel"
	ddsync "github.com/DataDog/datadog-agent/pkg/util/sync"
)

// EventStream describes the interface implemented by reordered perf maps or ring buffers
type EventStream interface {
	Init(*manager.Manager, *pconfig.Config) error
	SetMonitor(eventstream.LostEventCounter)
	Start(*sync.WaitGroup) error
	Pause() error
	Resume() error
	SendStats() error
}

const (
	// MaxOnDemandEventsPerSecond represents the maximum number of on demand events per second
	// allowed before we switch off the subsystem
	MaxOnDemandEventsPerSecond = 1_000
)

var (
	// defaultEventTypes event types used whatever the event handlers or the rules
	defaultEventTypes = []eval.EventType{
		model.ForkEventType.String(),
		model.ExecEventType.String(),
		model.ExitEventType.String(),
		model.TracerMemfdSealEventType.String(),
		model.OTelProcessCtxEventType.String(),
	}
)

var _ PlatformProbe = (*EBPFProbe)(nil)

// EBPFProbe defines a platform probe
type EBPFProbe struct {
	Resolvers *resolvers.EBPFResolvers

	// Constants and configuration
	opts         Opts
	config       *config.Config
	statsdClient statsd.ClientInterface

	probe          *Probe
	Manager        ebpf.ManagerInterface
	managerOptions manager.Options
	kernelVersion  *kernel.Version

	// internals
	event           *model.Event
	dnsLayer        *layers.DNS
	dnsRequests     *dns.RequestTracker
	monitors        *EBPFMonitors
	profileManager  securityprofile.ProfileManager
	fieldHandlers   *EBPFFieldHandlers
	eventPool       *ddsync.TypedPool[model.Event]
	variableStore   *eval.VariableStore
	variableStoreMu sync.RWMutex
	// numCPU is the online CPU count, used to size maps
	numCPU int
	// numPossibleCPUs is the per-CPU value count of per-CPU maps
	numPossibleCPUs int
	pid             uint32

	ctx       context.Context
	cancelFnc context.CancelFunc
	wg        sync.WaitGroup
	hostname  string

	// TC Classifier & raw packets
	rawPacketFilterCollections [2]*lib.Collection
	rawPacketActionCollection  *lib.Collection

	// Ring
	eventStream EventStream

	// ActivityDumps section
	activityDumpHandler backend.ActivityDumpHandler

	// Approvers / discarders section
	Erpc                     *erpc.ERPC
	erpcRequest              *erpc.Request
	inodeDiscarders          *inodeDiscarders
	discarderPushedCallbacks []DiscarderPushedCallback
	kfilters                 map[eval.EventType]kfilters.KFilters

	// Approvers / discarders section
	discarderPushedCallbacksLock sync.RWMutex
	discarderRateLimiter         *rate.Limiter

	// kill action
	killListMap           *lib.Map
	supportsBPFSendSignal bool
	processKiller         *ProcessKiller

	isRuntimeDiscarded    bool
	constantOffsets       *constantfetch.ConstantFetcherStatus
	runtimeCompiled       bool
	useSyscallWrapper     bool
	useFentry             bool
	useRingBuffers        bool
	useMmapableMaps       bool
	useSyscallTaskStorage bool
	cgroup2MountPath      string

	// On demand1
	onDemandManager     *OnDemandProbesManager
	onDemandRateLimiter *rate.Limiter

	// hash action
	fileHasher *FileHasher

	// snapshot
	ruleSetVersion    uint64
	replayEventsState *atomic.Bool
	// replaySysCtl is set when the loaded rule set has sysctl rules, so that
	// the current value of every system control parameter is replayed
	replaySysCtl *atomic.Bool

	// usageGate releases the usage reports once the stream has handed the
	// events queued before it started, when a usage recorder runs.
	usageGate *usageGate

	// Setsockopt and BPF Filter
	BPFFilterTruncated *atomic.Uint64

	// raw packet filter for actions
	rawPacketActionFilters []rawpacket.Filter
	dropActionRuleIDs      map[uint32]string
	dropActionRuleIDsLock  sync.RWMutex

	// remediation tracking
	activeRemediations     map[string]*Remediation
	activeRemediationsLock sync.RWMutex

	// PrCtl and name truncation
	MetricNameTruncated *atomic.Uint64

	// capabilities usage events dropped because the exec or fork event that introduced the
	// program they belong to was missed, leaving userspace unable to resolve it
	capabilitiesExecutableMismatch *atomic.Uint64

	// per-event scratch state — only safe because handleEvent is single-goroutine.
	// onNewPCE / onCgroupUpdate are stored as function values rather than declared as
	// methods because a `p.method` expression allocates a fresh method value on every
	// call; binding them once at probe init keeps the per-event hot path allocation-free.
	relatedEvents  []*model.Event
	onNewPCE       func(*model.ProcessCacheEntry, error)
	onCgroupUpdate func(*model.ProcessCacheEntry)

	// kernelTracksCGroupID mirrors get_current_cgroup_id() in ebpf/c/include/helpers/cgroup.h:
	// the kernel only refreshes proc_cache's cgroup inode when bpf_get_current_cgroup_id() is
	// usable, which requires kernel >= 4.18 and a pure cgroup v2 hierarchy. Cached because it
	// is read on the event hot path.
	kernelTracksCGroupID bool

	// ID of the host's initial mount namespace, 0 if it couldn't be resolved
	hostMntNS uint32
}

// GetUseRingBuffers returns p.useRingBuffers
func (p *EBPFProbe) GetUseRingBuffers() bool {
	return p.useRingBuffers
}

func (p *EBPFProbe) detectKernelVersion() error {
	kernelVersion, err := kernel.NewKernelVersion()
	if err != nil {
		return fmt.Errorf("unable to detect the kernel version: %w", err)
	}
	p.kernelVersion = kernelVersion
	return nil
}

// GetKernelVersion computes and returns the running kernel version
func (p *EBPFProbe) GetKernelVersion() *kernel.Version {
	return p.kernelVersion
}

// selectRingBuffersMode initializes p.useRingBuffers
func (p *EBPFProbe) selectRingBuffersMode() {
	if !p.config.Probe.EventStreamUseRingBuffer {
		p.useRingBuffers = false
		return
	}

	if !p.kernelVersion.HaveRingBuffers() {
		p.useRingBuffers = false
		seclog.Warnf("ringbuffers enabled but not supported on this kernel version, falling back to perf event")
		return
	}

	p.useRingBuffers = true
}

func (p *EBPFProbe) selectSyscallTaskStorageMode() {
	if !p.config.Probe.EventStreamUseSyscallTaskStorage {
		p.useSyscallTaskStorage = false
		return
	}

	if !p.kernelVersion.HasTaskStorage() {
		p.useSyscallTaskStorage = false
		seclog.Warnf("syscall task storage enabled but map type not supported on this kernel version, falling back to LRU hash map")
		return
	}

	var supported bool
	var programType lib.ProgramType
	if p.useFentry {
		supported, programType = p.kernelVersion.HasTaskStorageInTracingPrograms(), lib.Tracing
	} else {
		supported, programType = p.kernelVersion.HasTaskStorageInKprobePrograms(), lib.Kprobe
	}

	if !supported {
		p.useSyscallTaskStorage = false
		seclog.Warnf("syscall task storage enabled but not supported for program type %s on this kernel version, falling back to LRU hash map", programType)
		return
	}

	if !p.kernelVersion.HasTaskStorageInTracePointPrograms() {
		p.useSyscallTaskStorage = false
		seclog.Warnf("syscall task storage enabled but not supported for program type %s on this kernel version, falling back to LRU hash map", lib.TracePoint)
		return
	}

	if p.kernelVersion.Code == 0 || p.kernelVersion.Code < kernel.Kernel5_13 {
		p.useSyscallTaskStorage = false
		seclog.Warnf("syscall task storage enabled but helper availability for tracing program types couldn't be ensured, falling back to LRU hash map")
		return
	}

	p.useSyscallTaskStorage = true
}

// initCgroup2MountPath initiatlizses p.cgroup2MountPath
func (p *EBPFProbe) initCgroup2MountPath() {
	var err error
	p.cgroup2MountPath, err = utils.GetCgroup2MountPoint()
	if err != nil {
		seclog.Warnf("%v", err)
	}
	if len(p.cgroup2MountPath) == 0 {
		seclog.Debugf("cgroup v2 not found on the host")
	}
}

// GetUseFentry returns true if fentry is used
func (p *EBPFProbe) GetUseFentry() bool {
	return p.useFentry
}

// GetUseTCX returns true if the TC classifiers are attached with TCX links
func (p *EBPFProbe) GetUseTCX() bool {
	return p.config.Probe.NetworkTCXEnabled
}

// selectTCAttachMode keeps TCX on, for every device of every namespace, only if the kernel supports it: probing needs TCX on
func selectTCAttachMode(cfg *pconfig.Config, hasTCX func() bool) (tcxUnsupported bool) {
	cfg.NetworkTCXEnabled = cfg.NetworkTCXEnabled && cfg.NetworkEnabled
	if cfg.NetworkTCXEnabled && !hasTCX() {
		cfg.NetworkTCXEnabled = false
		return true
	}
	return false
}

var fentrySupportCache struct {
	sync.Mutex
	previousErr error
	kv          *kernel.Version
}

func isFentrySupported(kernelVersion *kernel.Version) error {
	fentrySupportCache.Lock()
	defer fentrySupportCache.Unlock()

	if fentrySupportCache.kv == kernelVersion {
		return fentrySupportCache.previousErr
	}

	err := isFentrySupportedImpl(kernelVersion)
	fentrySupportCache.kv = kernelVersion
	fentrySupportCache.previousErr = err
	return err
}

func isFentrySupportedImpl(kernelVersion *kernel.Version) error {
	if kernelVersion.Code < kernel.Kernel6_1 {
		return errors.New("fentry enabled but not fully supported on this kernel version (< 6.1)")
	}

	if !kernelVersion.HaveFentrySupport() {
		return errors.New("fentry enabled but not supported")
	}

	if !kernelVersion.HaveFentrySupportWithStructArgs() {
		return errors.New("fentry enabled but not supported with struct args")
	}

	if !kernelVersion.HaveFentryNoDuplicatedWeakSymbols() {
		return errors.New("fentry enabled but not supported with duplicated weak symbols")
	}

	hasPotentialFentryDeadlock, err := bugs.HasTasksRCUExitLockSymbol()
	if err != nil {
		return errors.New("fentry enabled but failed to verify kernel symbols")
	}

	if hasPotentialFentryDeadlock {
		return errors.New("fentry enabled but lock responsible for deadlock was found in kernel symbols")
	}

	return nil
}

func (p *EBPFProbe) selectFentryMode() {
	if !p.config.Probe.EventStreamUseFentry {
		p.useFentry = false
		return
	}

	if err := isFentrySupported(p.kernelVersion); err != nil {
		p.useFentry = false
		seclog.Warnf("disabling fentry and falling back to kprobe mode: %v", err)
		return
	}

	p.useFentry = true
}

func (p *EBPFProbe) isCgroupSysCtlNotSupported() bool {
	return IsCgroupSysCtlNotSupported(p.kernelVersion, p.cgroup2MountPath)
}

func (p *EBPFProbe) isNetworkNotSupported() bool {
	return IsNetworkNotSupported(p.kernelVersion)
}

func (p *EBPFProbe) isRawPacketNotSupported() bool {
	return IsRawPacketNotSupported(p.kernelVersion)
}

func (p *EBPFProbe) isNetworkFlowMonitorNotSupported() bool {
	return IsNetworkFlowMonitorNotSupported(p.kernelVersion)
}

func (p *EBPFProbe) isCapabilitiesMonitoringSupported() bool {
	return IsCapabilitiesMonitoringSupported(p.kernelVersion)
}

func (p *EBPFProbe) sanityChecks() error {
	// make sure debugfs is mounted
	if _, err := tracefs.Root(); err != nil {
		return err
	}

	if utilkernel.GetLockdownMode() == utilkernel.Confidentiality {
		return errors.New("eBPF not supported in lockdown `confidentiality` mode")
	}

	if p.config.Probe.NetworkEnabled && p.isNetworkNotSupported() {
		seclog.Warnf("the network feature of CWS isn't supported on this kernel version")
		p.config.Probe.NetworkEnabled = false
	}

	if p.config.Probe.NetworkRawPacketEnabled && p.isRawPacketNotSupported() {
		seclog.Warnf("the raw packet feature of CWS isn't supported on this kernel version")
		p.config.Probe.NetworkRawPacketEnabled = false
	}

	if p.config.Probe.NetworkRawPacketEnabled && !p.config.Probe.NetworkEnabled {
		seclog.Warnf("the raw packet feature of CWS requires event_monitoring_config.network.enabled to be true, setting event_monitoring_config.network.raw_packet.enabled to false")
		p.config.Probe.NetworkRawPacketEnabled = false
	}

	if p.config.Probe.NetworkFlowMonitorEnabled && !p.config.Probe.NetworkEnabled {
		seclog.Warnf("The network flow monitor feature of CWS requires event_monitoring_config.network.enabled to be true, setting event_monitoring_config.network.flow_monitor.enabled to false")
		p.config.Probe.NetworkFlowMonitorEnabled = false
	}

	if p.config.Probe.NetworkFlowMonitorEnabled && p.isNetworkFlowMonitorNotSupported() {
		seclog.Warnf("The network flow monitor feature of CWS requires a more recent kernel (at least 5.13) with support for the bpf_for_each_elem map helper, setting event_monitoring_config.network.flow_monitor.enabled to false")
		p.config.Probe.NetworkFlowMonitorEnabled = false
	}

	if tcxUnsupported := selectTCAttachMode(p.config.Probe, p.kernelVersion.HasTCX); tcxUnsupported {
		seclog.Infof("TCX isn't supported on this kernel, the network classifiers of CWS are attached as legacy tc filters")
	}

	if p.config.Probe.NetworkTCXEnabled {
		seclog.Infof("the network classifiers of CWS are attached with TCX links")
		if settings := p.config.Probe.NetworkTCFilterSettings; len(settings) > 0 {
			seclog.Warnf("%s only apply to legacy tc filters, they're ignored with TCX links", strings.Join(settings, ", "))
		}
	}

	if p.config.Probe.NetworkSkLookupPidResolutionEnabled && !p.config.Probe.NetworkEnabled {
		p.config.Probe.NetworkSkLookupPidResolutionEnabled = false
	}

	if p.config.Probe.NetworkSkLookupPidResolutionEnabled && !p.IsSkLookupPidResolutionSupported() {
		seclog.Warnf("The sk_lookup based network pid resolution feature of CWS isn't supported on this kernel version, setting event_monitoring_config.network.sk_lookup_pid_resolution.enabled to false")
		p.config.Probe.NetworkSkLookupPidResolutionEnabled = false
	}

	if p.config.RuntimeSecurity.IsSysctlEventEnabled() && p.isCgroupSysCtlNotSupported() {
		seclog.Warnf("The sysctl tracking feature of CWS requires a more recent kernel with support for the cgroup/sysctl program type, setting runtime_security_config.sysctl.enabled to false")
		p.config.RuntimeSecurity.SysCtlEBPFEnabled = false
	}

	if p.config.Probe.CapabilitiesMonitoringEnabled && !p.isCapabilitiesMonitoringSupported() {
		seclog.Warnf("The capabilities monitoring feature of CWS requires kernel 5.19 or later (or 5.17.13+ / 5.18.2+), setting event_monitoring_config.capabilities_monitoring.enabled to false")
		p.config.Probe.CapabilitiesMonitoringEnabled = false
	}

	if p.config.RuntimeSecurity.SecurityProfileV2EnabledFor(model.SyscallsEventType) && !p.kernelVersion.HasBPFForEachMapElemHelper() {
		seclog.Warnf("The syscalls event type of workload profiles requires a kernel with support for the bpf_for_each_map_elem helper, removing it from runtime_security_config.security_profile.v2.event_types")
		p.config.RuntimeSecurity.SecurityProfileV2EventTypes = slices.DeleteFunc(slices.Clone(p.config.RuntimeSecurity.SecurityProfileV2EventTypes), func(eventType model.EventType) bool {
			return eventType == model.SyscallsEventType
		})
	}

	if p.config.Probe.CapabilitiesMonitoringEnabled && p.config.Probe.CapabilitiesMonitoringPeriod < 1*time.Second {
		seclog.Warnf("The capabilities monitoring period is too short (minimum is 1 second), setting event_monitoring_config.capabilities_monitoring.period to 1 second")
		p.config.Probe.CapabilitiesMonitoringPeriod = 1 * time.Second
	}

	// without these capable and netlink_capable hooks, the initial/host user ns capabilities fields stay empty
	// which reads like a process that uses no capability in this user namespace rather than missing data, so better warn about this
	if p.config.Probe.CapabilitiesMonitoringEnabled {
		if missing, err := ksyms.VerifyKernelFuncs("capable", "netlink_capable"); err != nil {
			seclog.Warnf("Unable to tell whether capabilities monitoring can report usage of the initial user namespace: %v", err)
		} else if len(missing) > 0 {
			seclog.Warnf("Capabilities monitoring cannot report which capabilities were used in the initial user namespace on this kernel: %v not available", slices.Sorted(maps.Keys(missing)))
		}
	}

	return nil
}

// NewModel returns a new Model
func (p *EBPFProbe) NewModel() *model.Model {
	return NewEBPFModel(p)
}

// VerifyOSVersion returns an error if the current kernel version is not supported
func (p *EBPFProbe) VerifyOSVersion() error {
	if !p.kernelVersion.IsRH7Kernel() && !p.kernelVersion.IsRH8Kernel() && p.kernelVersion.Code < kernel.Kernel4_15 {
		return fmt.Errorf("the following kernel is not supported: %s", p.kernelVersion)
	}
	return nil
}

// VerifyEnvironment returns an error if the current environment seems to be misconfigured
func (p *EBPFProbe) VerifyEnvironment() *multierror.Error {
	var err *multierror.Error
	if env.IsContainerized() {
		if mounted, _ := mountinfo.Mounted("/etc/passwd"); !mounted {
			err = multierror.Append(err, errors.New("/etc/passwd doesn't seem to be a mountpoint"))
		}

		if mounted, _ := mountinfo.Mounted("/etc/group"); !mounted {
			err = multierror.Append(err, errors.New("/etc/group doesn't seem to be a mountpoint"))
		}

		if mounted, _ := mountinfo.Mounted(utilkernel.ProcFSRoot()); !mounted {
			err = multierror.Append(err, fmt.Errorf("%s doesn't seem to be a mountpoint", utilkernel.ProcFSRoot()))
		}

		if mounted, _ := mountinfo.Mounted(p.kernelVersion.OsReleasePath); !mounted {
			hostRoot := os.Getenv("HOST_ROOT")
			if hostRoot == "" || !strings.HasPrefix(p.kernelVersion.OsReleasePath, hostRoot) {
				err = multierror.Append(err, fmt.Errorf("%s doesn't seem to be a mountpoint", p.kernelVersion.OsReleasePath))
			} else if mounted, _ := mountinfo.Mounted(hostRoot); !mounted {
				err = multierror.Append(err, fmt.Errorf("neither %s nor %s seem to be a mountpoint", p.kernelVersion.OsReleasePath, hostRoot))
			}
		}

		// securityfs may not be mounted explicitly, but can still be reachable through the host root mount
		securityFSPath := filepath.Join(utilkernel.SysFSRoot(), "kernel/security")
		if mounted, _ := mountinfo.Mounted(securityFSPath); !mounted {
			if mounted, _ := mountinfo.Mounted(utilkernel.SecurityFSHostRootPath); !mounted {
				err = multierror.Append(err, fmt.Errorf("neither %s nor %s seem to be a mountpoint", securityFSPath, utilkernel.SecurityFSHostRootPath))
			}
		}

		capsEffective, _, capErr := utils.CapEffCapEprm(p.pid)
		if capErr != nil {
			err = multierror.Append(capErr, errors.New("failed to get process capabilities"))
		} else {
			requiredCaps := []string{
				"CAP_SYS_ADMIN",
				"CAP_SYS_RESOURCE",
				"CAP_SYS_PTRACE",
				"CAP_NET_ADMIN",
				"CAP_NET_BROADCAST",
				"CAP_NET_RAW",
				"CAP_IPC_LOCK",
				"CAP_CHOWN",
			}

			for _, requiredCap := range requiredCaps {
				capConst := model.KernelCapabilityConstants[requiredCap]
				if capsEffective&capConst == 0 {
					err = multierror.Append(err, fmt.Errorf("%s capability is missing", requiredCap))
				}
			}
		}
	}

	return err
}

// areHostUserNSCapabilitiesHooksRunning reports whether all the hooks collecting the capabilities checked against the
// initial user namespace are attached
func (p *EBPFProbe) areHostUserNSCapabilitiesHooksRunning() bool {
	for _, funcName := range probes.HostUserNSCapabilitiesHooks {
		probe, ok := p.Manager.Get().GetProbe(manager.ProbeIdentificationPair{UID: probes.SecurityAgentUID, EBPFFuncName: funcName})
		if !ok || !probe.IsRunning() {
			return false
		}
	}
	return true
}

func (p *EBPFProbe) initEBPFManager() error {
	loader := ebpf.NewProbeLoader(p.config.Probe, p.useSyscallWrapper, p.useRingBuffers, p.useFentry, p.useSyscallTaskStorage)
	defer loader.Close()

	bytecodeReader, runtimeCompiled, err := loader.Load()
	if err != nil {
		return err
	}
	defer bytecodeReader.Close()

	p.runtimeCompiled = runtimeCompiled

	if err := p.initManagerOptions(); err != nil {
		seclog.Warnf("managerOptions init failed: %v", err)
		return err
	}

	p.Manager.Get().Probes = probes.AllProbes(p.useFentry, p.cgroup2MountPath)

	if err := p.Manager.InitWithOptions(bytecodeReader, p.managerOptions); err != nil {
		return fmt.Errorf("failed to init manager: %w", err)
	}

	if err := p.Manager.Start(); err != nil {
		return err
	}

	p.applyDefaultFilterPolicies()

	needRawSyscalls := p.isNeededForActivityDump(model.SyscallsEventType.String())

	if err := p.updateProbes(defaultEventTypes, needRawSyscalls); err != nil {
		return err
	}

	// these hooks are best-effort, so the kernel symbols being there doesn't mean they were attached. Checked once
	// updateProbes retried the selected probes that failed to attach at start.
	p.config.Probe.CapabilitiesMonitoringHostUserNSEnabled = p.config.Probe.CapabilitiesMonitoringEnabled && p.areHostUserNSCapabilitiesHooksRunning()

	return nil

}

// CgroupMountIDNoFilter defines the value used to disable cgroup filter on cgroup v2
// MUST match the ebpf/c/include/hooks/cgroup.h value of CGROUP_MOUNT_ID_NO_FILTER
const CgroupMountIDNoFilter = math.MaxUint32

func (p *EBPFProbe) initCgroupMountIDFilter() error {
	// get mount id of /sys/fs/cgroup

	cgroupMountIDMap, _, err := p.Manager.Get().GetMap("cgroup_mount_id")
	if err != nil {
		return nil
	} else if cgroupMountIDMap == nil {
		return errors.New("cgroup_mount_id map not found")
	}

	sysfs := utils.GetFSTypeFromFilePath("/sys/fs/cgroup")
	if sysfs == "" { // error
		return errors.New("failed to retrieve cgroup version")
	} else if sysfs == "cgroup2" { // cgroup v2
		return cgroupMountIDMap.Put(uint32(0), uint32(CgroupMountIDNoFilter))
	} else if sysfs == "tmpfs" { // cgroup v1
		mountID, err := utils.GetHostMountPathID("/sys/fs/cgroup/systemd")
		if err != nil {
			return err
		}
		return cgroupMountIDMap.Put(uint32(0), uint32(mountID))
	}
	return errors.New("failed to retrieve cgroup version")
}

// Init initializes the probe
func (p *EBPFProbe) Init() error {
	useSyscallWrapper, err := ebpf.IsSyscallWrapperRequired()
	if err != nil {
		return err
	}
	p.useSyscallWrapper = useSyscallWrapper

	if err := p.eventStream.Init(p.Manager.Get(), p.config.Probe); err != nil {
		return err
	}

	if err := p.initEBPFManager(); err != nil {
		if !p.useFentry || !p.config.Probe.EventStreamUseKprobeFallback {
			return err
		}

		seclog.Warnf("fentry not supported, fallback to kprobes: %v", err)
		p.useFentry = false

		if err := p.Manager.Stop(manager.CleanAll); err != nil {
			seclog.Errorf("failed to clean manager while deactivating fentry mode: %v", err)
		}

		if err = p.initEBPFManager(); err != nil {
			return err
		}
	}

	p.inodeDiscarders = newInodeDiscarders(p.Erpc, p.Resolvers.DentryResolver)

	if err := p.Resolvers.Start(p.ctx); err != nil {
		return err
	}

	err = p.monitors.Init()
	if err != nil {
		return err
	}

	if p.config.RuntimeSecurity.SecurityProfileV2Enabled {
		p.profileManager, err = securityprofile.NewManagerV2(p.config, p.statsdClient, p.Manager.Get(), p.Resolvers, p.kernelVersion, p.activityDumpHandler, p.sendAnomalyDetection, p.triggerNopEvent, p.hostname, p.probe.startTime, p.opts.FilterStore)
		if err != nil {
			return err
		}
	} else {
		p.profileManager, err = securityprofile.NewManager(p.config, p.statsdClient, p.Manager.Get(), p.Resolvers, p.kernelVersion, p.NewEvent, p.activityDumpHandler, p.hostname, p.opts.FilterStore)
		if err != nil {
			return err
		}
	}

	p.eventStream.SetMonitor(p.monitors.eventStreamMonitor)

	p.killListMap, err = managerhelper.Map(p.Manager.Get(), "kill_list")
	if err != nil {
		return err
	}

	p.processKiller.Start(p.ctx, &p.wg)

	if p.config.RuntimeSecurity.ActivityDumpEnabled || p.config.RuntimeSecurity.SecurityProfileEnabled || p.config.RuntimeSecurity.SecurityProfileV2Enabled {
		p.wg.Go(func() {
			if p.profileManager != nil {
				p.profileManager.Start(p.ctx)
			}
		})
	}

	if err := p.initCgroupMountIDFilter(); err != nil {
		seclog.Errorf("initCgroupMountIDFilter error: %s\n", err)
		return err
	}

	if err := p.initCredentialEndpoints(); err != nil {
		return fmt.Errorf("initCredentialEndpoints error: %w", err)
	}

	return nil
}

// initCredentialEndpoints fills the `credential_endpoints` map used by the TC classifier
func (p *EBPFProbe) initCredentialEndpoints() error {
	// map only exists when the TC classifiers are loaded
	if !p.probe.IsNetworkEnabled() {
		return nil
	}

	endpoints, err := p.config.RuntimeSecurity.CredentialEndpoints()
	if err != nil {
		return err
	}

	endpointsMap, err := managerhelper.Map(p.Manager.Get(), "credential_endpoints")
	if err != nil {
		return err
	}

	for _, endpoint := range endpoints {
		key := credentialEndpointKey(endpoint.Addr)
		if err := endpointsMap.Put(key, uint32(endpoint.Source)); err != nil {
			return fmt.Errorf("couldn't push credential endpoint %s: %w", endpoint.Addr, err)
		}
	}
	return nil
}

// credentialEndpointKey builds a `credential_endpoints` map key, matching flow_t's layout
func credentialEndpointKey(addr netip.Addr) [2]uint64 {
	var raw [16]byte
	if addr.Is4() {
		v4 := addr.As4()
		copy(raw[0:4], v4[:])
	} else {
		raw = addr.As16()
	}

	return [2]uint64{
		binary.NativeEndian.Uint64(raw[0:8]),
		binary.NativeEndian.Uint64(raw[8:16]),
	}
}

// IsRuntimeCompiled returns true if the eBPF programs where successfully runtime compiled
func (p *EBPFProbe) IsRuntimeCompiled() bool {
	return p.runtimeCompiled
}

func (p *EBPFProbe) getRawPacketMaps(writeInactiveBuffer bool) (rawPacketEventMap, routerMap *lib.Map, err error) {
	rawPacketEventMap, _, err = p.Manager.Get().GetMap("raw_packet_event")
	if err != nil {
		return nil, nil, err
	}
	if rawPacketEventMap == nil {
		return nil, nil, errors.New("unable to find `rawpacket_event` map")
	}
	active, err := probes.GetActiveRawPacketMapNumber(p.Manager.Get())
	if err != nil {
		return nil, nil, err
	}
	name := probes.GetActiveRawPacketMapName(active, writeInactiveBuffer)
	routerMap, _, err = p.Manager.Get().GetMap(name)
	if err != nil {
		return nil, nil, err
	}
	if routerMap == nil {
		return nil, nil, errors.New("unable to find `classifier_router` map")
	}

	return rawPacketEventMap, routerMap, nil
}

func (p *EBPFProbe) enableRawPacket(enable bool) error {
	enabledMap, _, err := p.Manager.Get().GetMap("raw_packet_enabled")
	if err != nil {
		return err
	}
	if enabledMap == nil {
		return errors.New("unable to find `raw_packet_enabled` map")
	}

	enabledData := make([]uint32, p.numPossibleCPUs)
	if enable {
		for i := range enabledData {
			enabledData[i] = 1
		}
	}
	return enabledMap.Put(uint32(0), enabledData)
}

func (p *EBPFProbe) swapRawPacketRouterSelValue(active uint32) error {
	selMap, _, err := p.Manager.Get().GetMap("raw_packet_router_sel")
	if err != nil {
		return err
	}
	if selMap == nil {
		return errors.New("unable to find `raw_packet_router_sel` map")
	}
	// push the value to the sel map
	return selMap.Put(uint32(0), uint32(1-active))
}

func (p *EBPFProbe) setupRawPacketProgs(progSpecs []*lib.ProgramSpec, progKey uint32, maxProgs int, collectionPtr **lib.Collection, writeInactiveBuffer bool) error {
	collection := *collectionPtr

	// unload the previous one
	if collection != nil {
		collection.Close()
		ddebpf.RemoveNameMappingsCollection(collection)
		*collectionPtr = nil
	}

	if len(progSpecs) > 0 {
		if err := p.enableRawPacket(true); err != nil {
			return err
		}
	} else {
		// No programs to load - remove tail call entries from the router map
		_, routerMap, err := p.getRawPacketMaps(writeInactiveBuffer)
		if err == nil && routerMap != nil {
			// Remove all potential tail call entries for this program key range
			for i := range maxProgs {
				key := progKey + uint32(i)
				_ = routerMap.Delete(key)
			}
		}
		return nil
	}

	colSpec := lib.CollectionSpec{
		Programs: make(map[string]*lib.ProgramSpec),
	}
	for _, progSpec := range progSpecs {
		colSpec.Programs[progSpec.Name] = progSpec
	}

	// verify that the programs are using the TC_ACT_UNSPEC return code
	if err := probes.CheckUnspecReturnCode(colSpec.Programs); err != nil {
		return fmt.Errorf("programs are not using the TC_ACT_UNSPEC return code: %w", err)
	}

	col, err := lib.NewCollection(&colSpec)
	if err != nil {
		return fmt.Errorf("failed to load program: %w", err)
	}
	*collectionPtr = col

	if len(progSpecs) > maxProgs {
		return fmt.Errorf("too many programs, max is %d", maxProgs)
	}
	active, err := probes.GetActiveRawPacketMapNumber(p.Manager.Get())
	if err != nil {
		return err
	}
	progArrayName := probes.GetActiveRawPacketMapName(active, writeInactiveBuffer)
	// setup tail calls
	for i, progSpec := range progSpecs {
		if err := p.Manager.Get().UpdateTailCallRoutes(manager.TailCallRoute{
			Program:       col.Programs[progSpec.Name],
			Key:           progKey + uint32(i),
			ProgArrayName: progArrayName,
		}); err != nil {
			return err
		}
	}

	return nil
}

func allowFiltersFromRuleset(rs *rules.RuleSet) []rawpacket.Filter {
	var allowFilters []rawpacket.Filter
	for _, rule := range rs.GetRules() {
		for _, field := range rule.GetFieldValues("packet.filter") {
			allowFilters = append(allowFilters, rawpacket.Filter{
				RuleID:    rule.Def.ID,
				BPFFilter: field.Value.(string),
				Policy:    rawpacket.PolicyAllow,
			})
		}
	}
	return allowFilters
}

func (p *EBPFProbe) applyAllowFiltersOnRouterBuffer(allowFilters []rawpacket.Filter, writeInactiveBuffer bool) error {
	opts := rawpacket.DefaultProgOpts()
	opts.WithProgPrefix("raw_packet_filter_")

	// adapt max instruction limits depending of the kernel version
	if p.kernelVersion.Code >= kernel.Kernel5_2 {
		opts.MaxProgSize = 1_000_000
	}

	seclog.Debugf("generate rawpacket filter programs with a limit of %d max instructions", opts.MaxProgSize)

	rawPacketEventMap, routerMap, err := p.getRawPacketMaps(writeInactiveBuffer)
	if err != nil {
		return err
	}

	// required, unlike the drop stats map, since nothing else limits the packets sent to user space
	rateLimitersMap, err := managerhelper.Map(p.Manager.Get(), "raw_packet_filter_rate_limiters")
	if err != nil {
		return err
	}
	opts.WithRateLimiter(rateLimitersMap.FD(), p.config.Probe.NetworkRawPacketLimiterRate)

	var progSpecs []*lib.ProgramSpec
	if len(allowFilters) > 0 {
		progSpecs, err = rawpacket.FiltersToProgramSpecs(rawPacketEventMap.FD(), routerMap.FD(), allowFilters, opts)
		if err != nil {
			return err
		}
	}

	// Determine which physical buffer slot this write targets so each slot has
	// its own Collection and the two calls in applyAllowFiltersToBothRouterBuffers
	// do not close each other's programs.
	active, err := probes.GetActiveRawPacketMapNumber(p.Manager.Get())
	if err != nil {
		return err
	}
	bufferIdx := active
	if writeInactiveBuffer {
		bufferIdx = 1 - active
	}

	return p.setupRawPacketProgs(progSpecs, probes.TCRawPacketFilterKey, probes.RawPacketMaxTailCall, &p.rawPacketFilterCollections[bufferIdx], writeInactiveBuffer)
}

func (p *EBPFProbe) applyAllowFiltersToBothRouterBuffers(allowFilters []rawpacket.Filter) error {
	if err := p.applyAllowFiltersOnRouterBuffer(allowFilters, true); err != nil {
		return err
	}
	if err := p.applyAllowFiltersOnRouterBuffer(allowFilters, false); err != nil {
		return err
	}

	// slots are numbered per load, so a rule could otherwise inherit the budget that another rule spent
	rateLimitersMap, err := managerhelper.Map(p.Manager.Get(), "raw_packet_filter_rate_limiters")
	if err != nil {
		return err
	}
	for slot := range rateLimitersMap.MaxEntries() {
		if err := rateLimitersMap.Put(slot, uint64(0)); err != nil {
			return err
		}
	}
	return nil
}

func (p *EBPFProbe) setupRawPacketFiltersOnNewRuleset(rs *rules.RuleSet) error {
	return p.applyAllowFiltersToBothRouterBuffers(allowFiltersFromRuleset(rs))
}

func (p *EBPFProbe) applyRawPacketActionFilters() error {
	// TODO check cgroupv2

	// We must reset the stats since the filter order can change
	if err := p.resetRawPacketDropStats(); err != nil {
		seclog.Debugf("failed to reset raw packet drop stats: %s", err)
	}

	// then we can rebuild the map between rule IDs and filter indexes
	// the monitor will use this map to map rule IDs to filter indexes
	p.rebuildDropActionRuleIDs()

	opts := rawpacket.DefaultProgOpts()
	opts.WithProgPrefix("raw_packet_drop_action_")
	opts.WithGetCurrentCgroupID(p.kernelVersion.HasBpfGetCurrentPidTgidForSchedCLS())

	if droppedPacketsMap, err := managerhelper.Map(p.Manager.Get(), "dropped_packets"); err == nil {
		opts.WithDropStatsMapFd(droppedPacketsMap.FD())
	}

	// adapt max instruction limits depending of the kernel version
	if p.kernelVersion.Code >= kernel.Kernel5_2 {
		opts.MaxProgSize = 1_000_000
	}

	seclog.Debugf("generate rawpacket filter programs with a limit of %d max instructions", opts.MaxProgSize)

	rawPacketEventMap, routerMap, err := p.getRawPacketMaps(true)
	if err != nil {
		return err
	}

	var errs *multierror.Error

	var progSpecs []*lib.ProgramSpec
	if len(p.rawPacketActionFilters) > 0 {
		progSpecs, err = rawpacket.DropActionsToProgramSpecs(rawPacketEventMap.FD(), routerMap.FD(), p.rawPacketActionFilters, opts)
		// if there is an error, keep it but we still want to load the valid programs
		if err != nil {
			errs = multierror.Append(errs, err)
		}
	}

	// add or close if none
	// we always write in the inactive buffer since we will flip the router buffer
	if err := p.setupRawPacketProgs(progSpecs, probes.TCRawPacketDropActionKey, probes.RawPacketMaxTailCall, &p.rawPacketActionCollection, true); err != nil {
		errs = multierror.Append(errs, err)
	}
	// all the filters are ready so we can flip
	if err = p.flipRawPacketRouterBuffer(); err != nil {
		errs = multierror.Append(errs, err)
	}
	return errs.ErrorOrNil()
}

func (p *EBPFProbe) addRawPacketActionFilter(actionFilter rawpacket.Filter) error {
	seclog.Infof("add raw packet action filter: %+v\n", actionFilter)

	if slices.ContainsFunc(p.rawPacketActionFilters, func(af rawpacket.Filter) bool {
		return actionFilter.Key() == af.Key()
	}) {
		return nil
	}
	p.rawPacketActionFilters = append(p.rawPacketActionFilters, actionFilter)

	return p.applyRawPacketActionFilters()
}

func (p *EBPFProbe) rebuildDropActionRuleIDs() {
	ruleIDs := make(map[uint32]string, len(p.rawPacketActionFilters))
	for i, filter := range p.rawPacketActionFilters {
		if i >= rawpacket.MaxDropActionFilters {
			seclog.Errorf("too many drop action filters, stop adding them is ruleID mapping, max is %d", rawpacket.MaxDropActionFilters)
			break
		}
		ruleIDs[uint32(i)] = string(filter.RuleID)
	}

	p.dropActionRuleIDsLock.Lock()
	p.dropActionRuleIDs = ruleIDs
	p.dropActionRuleIDsLock.Unlock()
}

// function to get the drop action rule IDs up to date for the monitor
func (p *EBPFProbe) getDropActionRuleIDs() map[uint32]string {
	p.dropActionRuleIDsLock.RLock()
	defer p.dropActionRuleIDsLock.RUnlock()

	out := make(map[uint32]string, len(p.dropActionRuleIDs))
	maps.Copy(out, p.dropActionRuleIDs)
	return out
}

func (p *EBPFProbe) clearDroppedPacketsMap(droppedPacketsMap *lib.Map) {
	zero := make([]uint32, p.numPossibleCPUs)
	for i := range uint32(rawpacket.MaxDropActionFilters) {
		_ = droppedPacketsMap.Put(i, zero)
	}
}

func (p *EBPFProbe) resetRawPacketDropStats() error {
	if err := p.monitors.FlushRawPacketDropStats(); err != nil {
		return err
	}

	droppedPacketsMap, err := managerhelper.Map(p.Manager.Get(), "dropped_packets")
	if err != nil {
		return err
	}

	p.clearDroppedPacketsMap(droppedPacketsMap)
	p.monitors.ResetRawPacketDropCounters()
	return nil
}

// Start the probe
func (p *EBPFProbe) Start() error {
	// Apply rules to the already stored data before starting the event stream to avoid concurrency issues
	p.replayEvents(true)
	if recorder := p.Resolvers.UsageRecorder; recorder != nil {
		p.usageGate = newUsageGate(recorder.Release, p.triggerNopEvent)
	}

	if p.config.RuntimeSecurity.IsSysctlSnapshotEnabled() {
		// start sysctl snapshot loop
		p.wg.Go(func() {
			p.startSysCtlSnapshotLoop()
		})
	}

	return p.startEventStream()
}

// usageGateBackstop bounds the wait of the usage gate for an event stamped
// after the start of the event stream, as on a host where eRPC fails.
const usageGateBackstop = time.Minute

// startEventStream starts the event stream, then the clock and the NOP events
// of the usage gate, or opens the gate when the stream fails to start.
func (p *EBPFProbe) startEventStream() error {
	err := p.eventStream.Start(&p.wg)
	if p.usageGate == nil {
		return err
	}
	if err != nil {
		p.usageGate.open()
		return err
	}
	p.usageGate.started(uint64(p.Resolvers.TimeResolver.ComputeMonotonicTimestamp(time.Now())))
	p.wg.Go(func() {
		timedOut, err := p.usageGate.push(p.ctx, usageGateBackstop)
		switch {
		case timedOut && err != nil:
			seclog.Warnf("usage gate: opened %s after the start of the event stream, the last NOP event failing: %v", usageGateBackstop, err)
		case timedOut:
			seclog.Warnf("usage gate: opened %s after the start of the event stream, ahead of an event stamped after it", usageGateBackstop)
		}
	})
	return nil
}

// ReplayEvents replays the events from the rule set
func (p *EBPFProbe) ReplayEvents() {
	p.replayEventsState.Store(true)

	// trigger a nop event to ensure that the replayed events are processed
	if err := p.triggerNopEvent(); err != nil {
		seclog.Warnf("unable to trigger nop event: %v", err)
	}
}

// replayEntry is a process event to replay, along with the memory-mapped files
// to replay right after it. The open events are built during the dispatch loop
// rather than upfront: materializing them all would hold one pooled event per
// (process, mmaped file) pair, which the pool never gets to recycle.
type replayEntry struct {
	event       *model.Event
	mmapedFiles []procfs.MmapedFile
	// script is the script the process runs through an interpreter, see
	// procfsScript.
	script string
}

func (p *EBPFProbe) replayEvents(notifyConsumers bool) {
	seclog.Debugf("playing the snapshot")

	var entries []replayEntry

	entryToEvent := func(entry *model.ProcessCacheEntry) {
		event := p.newEBPFPooledEventFromPCE(entry)
		event.Source = model.EventSourceReplay

		if _, err := entry.HasValidLineage(); err != nil {
			event.Error = &model.ErrProcessBrokenLineage{Err: err}
		}

		event.AddToFlags(model.EventFlagsFromReplay)

		var mmapedFiles []procfs.MmapedFile
		var script string

		// Replay mmaped files and the script, for the package fields of CWS and
		// the usage recorder
		if p.config.RuntimeSecurity.SBOMResolverEnabled || p.Resolvers.UsageRecorder != nil {
			var err error
			if mmapedFiles, err = procfs.GetMmapedFiles(entry.Pid); err != nil {
				seclog.Debugf("mmaped files snapshot failed for (pid: %v): %s", entry.Pid, err)
			}
			script = procfsScript(entry)
		}

		entries = append(entries, replayEntry{event: event, mmapedFiles: mmapedFiles, script: script})
	}

	p.Walk(entryToEvent)

	// replay synthetic load_module events for every entry in /proc/modules.
	for _, event := range p.snapshotLoadedModules() {
		entries = append(entries, replayEntry{event: event})
	}

	// order events so that they're dispatched in creation time order
	sort.Slice(entries, func(i, j int) bool {
		eventA := entries[i].event
		eventB := entries[j].event

		tsA := eventA.ProcessContext.ExecTime
		tsB := eventB.ProcessContext.ExecTime
		if tsA.IsZero() || tsB.IsZero() || tsA.Equal(tsB) {
			return eventA.ProcessContext.Pid < eventB.ProcessContext.Pid
		}

		return tsA.Before(tsB)
	})

	for _, re := range entries {
		p.DispatchEvent(re.event, notifyConsumers)

		if re.script != "" {
			p.creditScript(re.event.ProcessCacheEntry, re.script)
		}

		for _, file := range re.mmapedFiles {
			openEvent := p.newOpenEventFromReplay(re.event.ProcessCacheEntry, file)
			openEvent.Source = model.EventSourceReplay
			p.DispatchEvent(openEvent, notifyConsumers)
			p.putBackPoolEvent(openEvent)
		}

		p.putBackPoolEvent(re.event)
	}

	if p.replaySysCtl.Load() {
		p.replaySysCtlEvents(notifyConsumers)
	}

	// send not triggered remediations
	p.HandleRemediationNotTriggered()
	// if this is not the first ruleset loaded, remove filters that are not used
	if !notifyConsumers {
		p.removeFiltersNotUsedAndApplyPersistantOnes()
	}
}

// procfsScript returns the path of the script that entry, a process read from
// procfs, runs through an interpreter, or "". procfs gives the interpreter as
// the executable of the process, where the exec event of a script names the
// script.
func procfsScript(entry *model.ProcessCacheEntry) string {
	if (entry.Source != model.ProcessCacheEntryFromSnapshot && entry.Source != model.ProcessCacheEntryFromProcFS) || entry.ArgsEntry == nil {
		return ""
	}
	// The scrubber of the arguments rewrites their values in place, under the
	// lock.
	entry.ArgsEntry.Lock()
	defer entry.ArgsEntry.Unlock()
	return procfs.ScriptPath(entry.Comm, entry.FileEvent.PathnameStr, entry.ArgsEntry.Values)
}

// creditScript records the run of script by entry, a process read from procfs,
// with the usage recorder. The path comes from the arguments of the process,
// so it goes to the recorder alone, which resolves it through the root of the
// process, rather than to the rule engine and its discarders, which take the
// paths the kernel resolves.
func (p *EBPFProbe) creditScript(entry *model.ProcessCacheEntry, script string) {
	if p.Resolvers.UsageRecorder != nil {
		p.Resolvers.UsageRecorder.RecordScript(&entry.ProcessContext, script)
	}
}

// newSyntheticUnknownLoaderEntry returns a transient PCE used as the anchor for
// synthetic load_module events whose real loader cannot be determined.
func newSyntheticUnknownLoaderEntry() *model.ProcessCacheEntry {
	entry := model.NewPlaceholderProcessCacheEntry(0, 0, false)
	entry.Source = model.ProcessCacheEntryFromUnknownLoader
	return entry
}

// snapshotLoadedModules synthesises a load_module event for every entry in
// /proc/modules, all anchored on a shared synthetic unknown-loader PCE.
func (p *EBPFProbe) snapshotLoadedModules() []*model.Event {
	modules, err := utils.FetchLoadedModules()
	if err != nil {
		seclog.Debugf("loaded-module snapshot skipped: %v", err)
		return nil
	}
	if len(modules) == 0 {
		return nil
	}

	modulePaths := utils.ScanKernelModulePaths()
	anchor := newSyntheticUnknownLoaderEntry()

	events := make([]*model.Event, 0, len(modules))
	for _, mod := range modules {
		events = append(events, p.newLoadModuleEventFromProcFSSnapshot(mod, modulePaths[mod.Name], anchor))
	}
	return events
}

// replaySysCtlEvents dispatches a synthetic sysctl read event for every
// parameter in /proc/sys, so that rules can match on the values set before the
// agent started (e.g. at boot), which no sysctl event reports. The events are
// built and dispatched one at a time, and neither the walk nor the evaluation of
// an event that matches no rule allocates per parameter: a host has thousands of
// parameters, about 130 more per network interface.
func (p *EBPFProbe) replaySysCtlEvents(notifyConsumers bool) {
	// /proc/sys gives no process to attribute the values to
	anchor := model.NewPlaceholderProcessCacheEntry(0, 0, false)
	timestamp := time.Now()
	timestampRaw := uint64(p.Resolvers.TimeResolver.ComputeMonotonicTimestamp(timestamp))

	// the walk reuses its buffers, while the events need their own copy of the
	// strings, as a `set` action can keep a field value in a variable
	var arena sysctl.StringArena

	var count int
	err := sysctl.WalkProcSys(p.config.RuntimeSecurity.SysCtlSnapshotIgnoredBaseNames, func(rawName, rawValue []byte) {
		name, value := arena.Copy(rawName, rawValue)
		event := p.newSysCtlEventFromProcFSSnapshot(name, value, anchor, timestamp, timestampRaw)
		p.DispatchEvent(event, notifyConsumers)
		p.putBackPoolEvent(event)
		count++
	})
	if err != nil {
		seclog.Warnf("sysctl replay failed after %d parameters: %v", count, err)
		return
	}
	seclog.Debugf("replayed %d sysctl parameters", count)
}

// newSysCtlEventFromProcFSSnapshot returns a sysctl read event reporting the
// current value of a system control parameter, read from /proc/sys.
func (p *EBPFProbe) newSysCtlEventFromProcFSSnapshot(name, value string, anchor *model.ProcessCacheEntry, timestamp time.Time, timestampRaw uint64) *model.Event {
	event := p.getPoolEvent()
	event.Timestamp = timestamp
	event.TimestampRaw = timestampRaw
	event.Type = uint32(model.SysCtlEventType)
	event.ProcessCacheEntry = anchor
	event.ProcessContext = &anchor.ProcessContext
	event.Source = model.EventSourceReplay
	event.AddToFlags(model.EventFlagsFromReplay)

	event.SysCtl.Action = uint32(model.SysCtlReadAction)
	event.SysCtl.Name = name
	// as for the read events from the kernel, both values are the current one
	event.SysCtl.OldValue = value
	event.SysCtl.Value = value

	return event
}

func (p *EBPFProbe) sendAnomalyDetection(event *model.Event) {
	tags := p.probe.GetEventTags(event.ProcessContext.Process.ContainerContext.ContainerID)
	if service := p.probe.GetService(event); service != "" {
		tags = append(tags, "service:"+service)
	}

	rule := events.NewCustomRule(events.AnomalyDetectionRuleID, events.AnomalyDetectionRuleDesc, p.evalOpts())

	p.probe.DispatchCustomEvent(
		rule,
		events.NewCustomEventLazy(event.GetEventType(), p.EventMarshallerCtorWithRule(event, rule), tags...).WithWorkloadID(event.GetWorkloadID()),
	)
}

// AddActivityDumpHandler set the probe activity dump handler
func (p *EBPFProbe) AddActivityDumpHandler(handler backend.ActivityDumpHandler) {
	p.activityDumpHandler = handler
}

// DispatchEvent sends an event to the probe event handler
func (p *EBPFProbe) DispatchEvent(event *model.Event, notifyConsumers bool) {
	p.probe.logTraceEvent(event.GetEventType(), event)

	// filter out event if already present on a profile
	if !p.config.RuntimeSecurity.SecurityProfileV2Enabled {
		p.profileManager.LookupEventInProfiles(event)

		// mark the events that have an associated activity dump
		if p.profileManager.HasActiveActivityDump(event) {
			event.AddToFlags(model.EventFlagsHasActiveActivityDump)
		}
	}

	// send event to wildcard handlers, like the CWS rule engine, first
	p.probe.sendEventToHandlers(event)

	// send event to specific event handlers, like the event monitor consumers, subsequently
	if notifyConsumers {
		p.probe.sendEventToConsumers(event)
	}

	// record the files that run, for the runtime usage enrichment of SBOMs
	if recorder := p.Resolvers.UsageRecorder; recorder != nil {
		if event.GetEventType() == model.ExecEventType {
			recorder.RecordRun(event.ProcessContext, &event.Exec.Process.FileEvent)
			// The kernel runs a script through its interpreter, which LinuxBinprm names.
			if event.Exec.Process.HasInterpreter() {
				recorder.RecordRun(event.ProcessContext, &event.Exec.Process.LinuxBinprm.FileEvent)
			}
		} else if event.GetEventType() == model.FileOpenEventType && readsFile(&event.Open) &&
			(!event.ProcessContext.Process.ContainerContext.IsNull() || p.config.RuntimeSecurity.SBOMUsageHostEnabled) {
			// Resolve the path on a copy of the file, which keeps the error of a
			// path the recorder fails to resolve off the event: the v1 profiles
			// skip an event carrying an error, and the probe monitor reports it
			// as an abnormal path.
			file := event.Open.File
			if !file.IsPathnameStrResolved && len(file.PathnameStr) == 0 {
				if path, _, _, _, err := p.Resolvers.PathResolver.ResolveFullFilePath(&file.FileFields, &event.PIDContext); err == nil {
					file.SetPathnameStr(path)
				}
			}

			if event.IsEventFromReplay() {
				// A replayed open stands for an executable mapping of a
				// running process, which runs whatever becomes of the file.
				recorder.RecordRun(event.ProcessContext, &file)
			} else {
				recorder.RecordOpen(event.ProcessContext, &file)
			}
		}
	}

	// handle anomaly detections
	if !p.config.RuntimeSecurity.SecurityProfileV2Enabled {
		if event.IsAnomalyDetectionEvent() {
			var workloadID containerutils.WorkloadID
			var imageTag string

			if !event.ProcessContext.Process.ContainerContext.IsNull() {
				workloadID = event.ProcessContext.Process.ContainerContext.ContainerID
				imageTag = utils.GetTagValue("image_tag", event.ProcessContext.Process.ContainerContext.Tags)
			} else if event.ProcessContext.Process.CGroup.IsResolved() {
				workloadID = event.ProcessContext.Process.CGroup.CGroupID
				tags, err := p.Resolvers.TagsResolver.ResolveWithErr(workloadID)
				if err != nil {
					seclog.Errorf("failed to resolve tags for cgroup %s: %v", workloadID, err)
					return
				}
				imageTag = utils.GetTagValue("version", tags)
			}

			if workloadID != nil {
				p.profileManager.FillProfileContextFromWorkloadID(workloadID, &event.SecurityProfileContext, imageTag)
			}

			if p.config.RuntimeSecurity.AnomalyDetectionEnabled {
				p.sendAnomalyDetection(event)
			}
		} else if event.Error == nil {
			// Process event after evaluation because some monitors need the DentryResolver to have been called first.
			p.profileManager.ProcessEvent(event)
		}
	} else {
		p.profileManager.ProcessEvent(event)
	}

	p.monitors.ProcessEvent(event, p.probe.scrubber)
}

// readsFile reports whether an open succeeded and opened its file for reading,
// as a process opens the libraries and data files of a package it uses.
func readsFile(open *model.OpenEvent) bool {
	return open.Retval >= 0 && open.Flags&unix.O_PATH == 0 && open.Flags&unix.O_ACCMODE != unix.O_WRONLY
}

// SendStats sends statistics about the probe to Datadog
func (p *EBPFProbe) SendStats() error {
	p.Resolvers.TCResolver.SendTCProgramsStats(p.statsdClient)

	p.processKiller.SendStats(p.statsdClient)

	if p.profileManager != nil {
		if err := p.profileManager.SendStats(); err != nil {
			return err
		}
	}

	value := p.BPFFilterTruncated.Swap(0)
	if err := p.statsdClient.Count(metrics.MetricBPFFilterTruncated, int64(value), []string{}, 1.0); err != nil {
		return err
	}

	valueNameTruncated := p.MetricNameTruncated.Swap(0)
	if err := p.statsdClient.Count(metrics.MetricNameTruncated, int64(valueNameTruncated), []string{}, 1.0); err != nil {
		return err
	}

	if executableMismatchCount := p.capabilitiesExecutableMismatch.Swap(0); executableMismatchCount > 0 {
		_ = p.statsdClient.Count(metrics.MetricCapabilitiesExecutableMismatch, int64(executableMismatchCount), []string{}, 1.0)
	}

	if p.dnsRequests != nil {
		if err := p.dnsRequests.SendStats(p.statsdClient); err != nil {
			return err
		}
	}

	if err := p.eventStream.SendStats(); err != nil {
		return err
	}

	return p.monitors.SendStats()
}

// GetMonitors returns the monitor of the probe
func (p *EBPFProbe) GetMonitors() *EBPFMonitors {
	return p.monitors
}

// EventMarshallerCtor returns the event marshaller ctor
func (p *EBPFProbe) EventMarshallerCtor(event *model.Event) func() events.EventMarshaler {
	return func() events.EventMarshaler {
		return serializers.NewEventSerializer(event, nil, p.probe.scrubber)
	}
}

// evalOpts returns the eval options containing the current variable store
func (p *EBPFProbe) evalOpts() *eval.Opts {
	p.variableStoreMu.RLock()
	defer p.variableStoreMu.RUnlock()
	return &eval.Opts{VariableStore: p.variableStore}
}

// EventMarshallerCtorWithRule returns the event marshaller ctor with a rule for variable serialization
func (p *EBPFProbe) EventMarshallerCtorWithRule(event *model.Event, rule *rules.Rule) func() events.EventMarshaler {
	return func() events.EventMarshaler {
		return serializers.NewEventSerializer(event, rule, p.probe.scrubber)
	}
}

func (p *EBPFProbe) unmarshalContexts(data []byte, event *model.Event, cgroupContext *model.CGroupContext) (int, error) {
	read, err := model.UnmarshalBinary(data, &event.PIDContext, &event.SpanContext, &event.GoLabels, cgroupContext)
	if err != nil {
		return 0, err
	}
	return read, nil
}

func eventWithNoProcessContext(eventType model.EventType) bool {
	switch eventType {
	case model.DNSEventType,
		model.IMDSEventType,
		model.RawPacketFilterEventType,
		model.LoadModuleEventType,
		model.UnloadModuleEventType,
		model.NetworkFlowMonitorEventType:
		return true
	default:
		return false
	}
}

func (p *EBPFProbe) unmarshalProcessCacheEntry(ev *model.Event, data []byte) (int, error) {
	var sc model.SyscallContext

	n, err := sc.UnmarshalBinary(data)
	if err != nil {
		return n, err
	}

	// don't provide a syscall context for Fork event for now
	if ev.BaseEvent.Type == uint32(model.ExecEventType) {
		ev.Exec.SyscallContext.ID = sc.ID
	}

	entry := p.Resolvers.ProcessResolver.NewProcessCacheEntry(ev.PIDContext)
	ev.ProcessCacheEntry = entry

	n, err = entry.Process.UnmarshalBinary(data[n:])
	if err != nil {
		return n, err
	}

	entry.Source = model.ProcessCacheEntryFromEvent

	return n, nil
}

func (p *EBPFProbe) onEventLost(_ string, perEvent map[string]uint64) {
	// snapshot traced cgroups if a CgroupTracing event was lost
	if p.probe.IsActivityDumpEnabled() && perEvent[model.CgroupTracingEventType.String()] > 0 {
		if p.profileManager != nil {
			p.profileManager.SyncTracedCgroups()
		}
	}
}

func (p *EBPFProbe) triggerNopEvent() error {
	req := erpc.NewERPCRequest(erpc.NopEventOp)
	return p.Erpc.Request(req)
}

func (p *EBPFProbe) newRelatedProcessEvent(pce *model.ProcessCacheEntry, err error) *model.Event {
	// all Execs are forwarded since used by AD. Forks are forwarded only if there are consumers
	if !pce.IsExec && p.probe.eventConsumers[model.ForkEventType] == nil {
		return nil
	}

	var errResolution *path.ErrPathResolution
	if err != nil && !errors.As(err, &errResolution) {
		return nil
	}

	relatedEvent := p.newEBPFPooledEventFromPCE(pce)
	relatedEvent.Source = model.EventSourceRelated

	if errResolution != nil {
		relatedEvent.SetPathResolutionError(&relatedEvent.ProcessCacheEntry.FileEvent, err)
	}

	p.Resolvers.ProcessResolver.TryReparentFromProcfsLocked(pce, metrics.ReparentCallpathRelatedEvent, nil)

	return relatedEvent
}

// newRelatedCGroupWriteEvent synthesizes a cgroup_write event when a process is
// observed in a cgroup that differs from the cached one. It backstops cgroup
// migrations that bypass cgroup.procs and therefore never trigger the real
// cgroup_write tracepoint (notably CLONE_INTO_CGROUP).
func (p *EBPFProbe) newRelatedCGroupWriteEvent(pce *model.ProcessCacheEntry) *model.Event {
	relatedEvent := p.getPoolEvent()

	relatedEvent.Type = uint32(model.CgroupWriteEventType)
	relatedEvent.Source = model.EventSourceRelated
	relatedEvent.Timestamp = time.Now()
	relatedEvent.TimestampRaw = uint64(p.Resolvers.TimeResolver.ComputeMonotonicTimestamp(relatedEvent.Timestamp))
	relatedEvent.ProcessCacheEntry = pce
	relatedEvent.ProcessContext = &pce.ProcessContext
	relatedEvent.CgroupWrite.File.PathKey = pce.CGroup.CGroupPathKey
	relatedEvent.CgroupWrite.Pid = pce.Pid

	return relatedEvent
}

// newContainerPlaceholder returns the placeholder of a process that couldn't be resolved, in the container of the
// cgroup reported by the kernel. Returns nil if that cgroup isn't the one of a known container.
func (p *EBPFProbe) newContainerPlaceholder(pidContext model.PIDContext, cgroupContext model.CGroupContext) *model.ProcessCacheEntry {
	// without bpf_get_current_cgroup_id(), the cgroup reported by the kernel can be stale
	if !p.kernelTracksCGroupID || cgroupContext.CGroupPathKey.Inode == 0 {
		return nil
	}
	cgroupEntry := p.Resolvers.CGroupResolver.GetCacheEntryByInode(cgroupContext.CGroupPathKey.Inode)
	if cgroupEntry == nil || cgroupEntry.IsContainerContextNull() {
		return nil
	}
	entry := model.NewPlaceholderProcessCacheEntry(pidContext.Pid, pidContext.Tid, false)
	entry.PIDContext = pidContext
	entry.CGroup = cgroupEntry.GetCGroupContext()
	entry.ContainerContext = cgroupEntry.GetContainerContext()
	return entry
}

// setProcessContext set the process context, should return false if the event shouldn't be dispatched
func (p *EBPFProbe) setProcessContext(eventType model.EventType, event *model.Event, cgroupContext model.CGroupContext) bool {
	entry, isResolved := p.fieldHandlers.ResolveProcessCacheEntry(event, p.onNewPCE)
	if !isResolved && !event.PIDContext.IsKworker {
		if placeholder := p.newContainerPlaceholder(event.PIDContext, cgroupContext); placeholder != nil {
			entry = placeholder
		}
	}
	event.ProcessCacheEntry = entry
	if event.ProcessCacheEntry == nil {
		panic("should always return a process cache entry")
	}

	event.ProcessContext = &event.ProcessCacheEntry.ProcessContext

	if !eventWithNoProcessContext(eventType) {
		if !isResolved {
			// Kworker/kthread processes run in kernel space and have no user-space
			// process context by design; missing context is expected for them.
			// For all other processes it is a genuine resolution error.
			if !event.ProcessContext.IsKworker {
				event.Error = model.ErrNoProcessContext
			}
		} else {
			// If the kernel reports a different ppid than the one in our
			// cache, the process was reparented (e.g. subreaper). Update
			// the cache tree immediately using the authoritative kernel value.
			if event.PIDContext.PPid != 0 {
				p.Resolvers.ProcessResolver.TryReparentFromKernelPPid(entry, event.PIDContext.PPid, p.onNewPCE)
			}

			// If the kernel reports a different SID than the one in our
			// cache, the process called setsid(). Update the cache entry.
			if event.PIDContext.SID != 0 {
				p.Resolvers.ProcessResolver.UpdateSID(entry, event.PIDContext.SID)
			}

			if event.PIDContext.MntNS != 0 {
				p.Resolvers.ProcessResolver.UpdateMntNS(entry, event.PIDContext.MntNS)
			}

			// Attempt to repair the lineage of processes that were orphaned
			// during subreaper reparenting (the exit tracepoint may fire
			// before the kernel has completed forget_original_parent).
			p.Resolvers.ProcessResolver.TryReparentFromProcfs(entry, metrics.ReparentCallpathSetProcessContext, p.onNewPCE)

			if _, err := entry.HasValidLineage(); err != nil {
				event.Error = &model.ErrProcessBrokenLineage{Err: err}
				p.Resolvers.ProcessResolver.CountBrokenLineage()
			}

			// the kernel updates proc_cache's cgroup inode on every syscall (see
			// cache_syscall); a divergence here means the process migrated cgroups
			// since the cache entry was created, so refresh both resolvers from the
			// authoritative event-time cgroupContext.
			//
			// Only when the kernel actually maintains that inode: without
			// bpf_get_current_cgroup_id() (cgroup v1, or kernel < 4.18) the kernel side is
			// stale by design while the cached side comes from procfs, so the two never
			// match and every process would look like it just migrated. Nothing is lost on
			// those hosts: this backstops CLONE_INTO_CGROUP, which is cgroup v2 only.
			if p.kernelTracksCGroupID && entry.CGroup.CGroupPathKey.Inode != cgroupContext.CGroupPathKey.Inode && event.PIDContext.Pid != p.pid {
				if cacheEntry := p.Resolvers.CGroupResolver.AddPID(entry.Pid, cgroupContext); cacheEntry == nil {
					seclog.Debugf("Failed to resolve cgroup for pid %d: %+v", entry.Pid, cgroupContext.CGroupPathKey)
				} else {
					p.Resolvers.ProcessResolver.UpdateProcessContexts(entry, cacheEntry.GetCGroupContext(), cacheEntry.GetContainerContext())
					p.onCgroupUpdate(entry)
				}
			}
		}
	}

	// flush exited process
	p.Resolvers.ProcessResolver.DequeueExited()

	return true
}

func (p *EBPFProbe) zeroEvent() *model.Event {
	probeEventZeroer(p.event)
	p.event.FieldHandlers = p.fieldHandlers
	p.event.Origin = EBPFOrigin
	p.event.Source = model.EventSourceRuntime
	return p.event
}

func (p *EBPFProbe) getPoolEvent() *model.Event {
	event := p.eventPool.Get()
	relatedEventZeroer(event)
	event.FieldHandlers = p.fieldHandlers
	return event
}

var relatedEventZeroer = model.NewEventZeroer()

func (p *EBPFProbe) putBackPoolEvent(event *model.Event) {
	p.eventPool.Put(event)
}

// BinaryUnmarshaler is the interface used to unmarshal binary data
type BinaryUnmarshaler interface {
	UnmarshalBinary(data []byte) (int, error)
}

// regularUnmarshalEvent do the regular unmarshaling common to all events.
// It returns false if an error occurs during the unmarshaling, true otherwise.
func (p *EBPFProbe) regularUnmarshalEvent(bu BinaryUnmarshaler, eventType model.EventType, offset int, dataLen uint64, data []byte) bool {
	if _, err := bu.UnmarshalBinary(data[offset:]); err != nil {
		seclog.Errorf("failed to decode %s event: %s (offset %d, len %d)", eventType.String(), err, offset, dataLen)
		return false
	}
	return true
}

// handleEvent processes raw eBPF events received from the kernel, unmarshaling and dispatching them appropriately.
func (p *EBPFProbe) handleEvent(CPU int, data []byte) {
	// Apply completed async OTel process context resolutions before handling or
	// replaying events so ProcessCacheEntry.Tracer stays single-writer.
	p.Resolvers.ProcessResolver.ApplyPendingOTelUpdates()

	// handle play snapshot
	if p.replayEventsState.Swap(false) {
		// do not notify consumers as we are replaying the process cache entries after a ruleset reload
		p.replayEvents(false)
	}

	// Return any related events to the pool on every exit path (success, early
	// return, or panic). Nil-out the backing slots so completed entries don't
	// pin pool memory between calls.
	defer func() {
		for i, re := range p.relatedEvents {
			p.putBackPoolEvent(re)
			p.relatedEvents[i] = nil
		}
		p.relatedEvents = p.relatedEvents[:0]
	}()

	var (
		offset        = 0
		event         = p.zeroEvent()
		dataLen       = uint64(len(data))
		cgroupContext model.CGroupContext
	)

	read, err := event.UnmarshalBinary(data)
	if err != nil {
		seclog.Errorf("failed to decode event: %s", err)
		return
	}
	offset += read
	if p.usageGate != nil {
		p.usageGate.observe(event.TimestampRaw)
	}

	eventType := event.GetEventType()
	if eventType > model.MaxKernelEventType {
		p.monitors.eventStreamMonitor.CountInvalidEvent(dataLen)
		seclog.Errorf("unsupported event type %d", eventType)
		return
	}

	p.monitors.eventStreamMonitor.CountEvent(eventType, event, dataLen, CPU, !p.useRingBuffers)

	// some events don't need to be dispatched and return early after unmarshaling
	if !p.handleEarlyReturnEvents(event, offset, dataLen, data) {
		return
	}
	// unmarshall contexts
	read, err = p.unmarshalContexts(data[offset:], event, &cgroupContext)
	if err != nil {
		seclog.Errorf("failed to decode event `%s`: %s", eventType, err)
		return
	}
	offset += read

	// save netns handle if applicable
	p.Resolvers.NamespaceResolver.PushNetworkNamespaceHandleRequest(event.PIDContext.NetNS, event.PIDContext.Pid)

	// handle exec and fork before process context resolution as they modify the process context resolution
	if !p.handleBeforeProcessContext(event, data, offset, dataLen, cgroupContext) {
		return
	}
	// resolve process context
	if !p.setProcessContext(eventType, event, cgroupContext) {
		return
	}

	// fork and exec persist their span context on the process cache entry they
	// created.
	if eventType == model.ForkEventType || eventType == model.ExecEventType {
		p.fieldHandlers.ResolveSpanContext(event)
	}

	// handle regular events
	if !p.handleRegularEvent(event, offset, dataLen, data) {
		return
	}

	// send related events; pool return is handled by the deferred drain.
	for _, relatedEvent := range p.relatedEvents {
		p.DispatchEvent(relatedEvent, true)
	}

	p.DispatchEvent(event, true)

	// applyPostDispatchProcessUpdates runs after the event has been dispatched,
	// so a rule is evaluated against the process state that preceded the event.
	p.applyPostDispatchProcessUpdates(event)

	// flush pending actions
	p.processKiller.FlushPendingReports()
	p.fileHasher.FlushPendingReports()
}

func (p *EBPFProbe) applyPostDispatchProcessUpdates(event *model.Event) {
	switch event.GetEventType() {
	case model.SetuidEventType:
		// the process context may be incorrect, do not modify it
		if event.Error == nil {
			p.Resolvers.ProcessResolver.UpdateUID(event.PIDContext.Pid, event)
		}
	case model.SetgidEventType:
		// the process context may be incorrect, do not modify it
		if event.Error == nil {
			p.Resolvers.ProcessResolver.UpdateGID(event.PIDContext.Pid, event)
		}
	case model.CapsetEventType:
		// the process context may be incorrect, do not modify it
		if event.Error == nil {
			p.Resolvers.ProcessResolver.UpdateCapset(event.PIDContext.Pid, event)
		}
	case model.LoginUIDWriteEventType:
		// the process context may be incorrect, do not modify it
		if event.Error == nil {
			p.Resolvers.ProcessResolver.UpdateLoginUID(event.PIDContext.Pid, event)
		}
	case model.IMDSEventType:
		p.Resolvers.ProcessResolver.UpdateAWSSecurityCredentials(event.PIDContext.Pid, event)
	case model.ExitEventType:
		p.Resolvers.ProcessResolver.DeleteEntry(event.ProcessContext.Pid, event.ResolveEventTime())
	}
}

// handleRegularEvent performs the standard unmarshaling process common to all events.
// It returns false if an error occurs during processing, indicating the event should be dropped.
func (p *EBPFProbe) handleRegularEvent(event *model.Event, offset int, dataLen uint64, data []byte) bool {
	var err error
	var read int
	eventType := event.GetEventType()
	switch eventType {

	case model.FileMountEventType, model.FileMoveMountEventType, model.PivotRootEventType:
		if !p.regularUnmarshalEvent(&event.Mount, eventType, offset, dataLen, data) {
			return false
		}

		if err := p.handleNewMount(event, &event.Mount.Mount); err != nil {
			seclog.Debugf("failed to handle new mount from mount event: %s\n", err)
			return false
		}

		// TODO: this should be moved in the resolver itself in order to handle the fallbacks
		if event.Mount.GetFSType() == "nsfs" {
			nsid := uint32(event.Mount.RootPathKey.Inode)
			mountPath, _, _, err := p.Resolvers.MountResolver.ResolveMountPath(event.Mount.MountID, event.PIDContext.Pid)
			if err != nil {
				seclog.Debugf("failed to get mount path: %v", err)
			} else {
				p.Resolvers.NamespaceResolver.PushNetworkNamespaceMountRequest(nsid, event.PIDContext.Pid, mountPath)
			}
		}

	case model.FileUmountEventType:
		if !p.regularUnmarshalEvent(&event.Umount, eventType, offset, dataLen, data) {
			return false
		}

		// we can skip this error as this is for the umount only and there is no impact on the filepath resolution
		mount, _, _, _ := p.Resolvers.MountResolver.ResolveMount(event.Umount.MountID, event.PIDContext.Pid)
		if mount != nil && mount.GetFSType() == "nsfs" {
			nsid := uint32(mount.RootPathKey.Inode)
			// a dropped release would leave our handle keeping the namespace alive, so flush it here instead
			if !p.Resolvers.NamespaceResolver.PushNetworkNamespaceUnmountRequest(nsid) {
				if namespace := p.Resolvers.NamespaceResolver.ResolveNetworkNamespace(nsid); namespace != nil {
					p.FlushNetworkNamespace(namespace)
				}
			}
		}

	case model.FileOpenEventType:
		if !p.regularUnmarshalEvent(&event.Open, eventType, offset, dataLen, data) {
			return false
		}

		// handle cgroup v2 creation
		fs := p.fieldHandlers.ResolveFileFilesystem(event, &event.Open.File)

		if fs == "cgroup2" && event.Open.File.PathKey.Inode != 0 && event.Open.File.FileFields.IsDir() {
			if event.Open.Retval >= 0 && event.PIDContext.Pid != p.pid {
				cgroupContext := model.CGroupContext{
					CGroupPathKey: event.Open.File.PathKey,
					CGroupSource:  model.CGroupSourceEvent,
					CreatedAt:     uint64(time.Now().UnixNano()),
				}
				p.Resolvers.CGroupResolver.Add(cgroupContext)
			}

			// internal open events are emitted only to populate the cgroup
			// resolver above; they don't reflect a user action so skip rule
			// evaluation
			if event.IsEventInternal() || event.PIDContext.Pid == p.pid {
				return false
			}
		}
	case model.FileMkdirEventType:
		if !p.regularUnmarshalEvent(&event.Mkdir, eventType, offset, dataLen, data) {
			return false
		}
	case model.FileRmdirEventType:
		if !p.regularUnmarshalEvent(&event.Rmdir, eventType, offset, dataLen, data) {
			return false
		}

		// handle cgroup v2 deletion
		fs := p.fieldHandlers.ResolveFileFilesystem(event, &event.Rmdir.File)
		if fs == "cgroup2" && event.Rmdir.File.PathKey.Inode != 0 && event.Rmdir.File.IsDir() {
			if event.Rmdir.Retval == 0 && event.PIDContext.Pid != p.pid {
				p.Resolvers.CGroupResolver.Delete(event.Rmdir.File.PathKey.Inode)
			}

			// internal rmdir events are emitted only to populate the cgroup
			// resolver above; they don't reflect a user action so skip rule
			// evaluation
			if event.IsEventInternal() || event.PIDContext.Pid == p.pid {
				return false
			}
		}
	case model.FileUnlinkEventType:
		if !p.regularUnmarshalEvent(&event.Unlink, eventType, offset, dataLen, data) {
			return false
		}

		// handle cgroup v2 deletion
		fs := p.fieldHandlers.ResolveFileFilesystem(event, &event.Unlink.File)
		if fs == "cgroup2" && event.Unlink.File.PathKey.Inode != 0 && event.Unlink.File.IsDir() {
			if event.Unlink.Retval == 0 && event.PIDContext.Pid != p.pid {
				p.Resolvers.CGroupResolver.Delete(event.Unlink.File.PathKey.Inode)
			}
			// internal unlink events are emitted only to populate the cgroup
			// resolver above; they don't reflect a user action so skip rule
			// evaluation
			if event.IsEventInternal() || event.PIDContext.Pid == p.pid {
				return false
			}
		}
	case model.FileRenameEventType:
		if !p.regularUnmarshalEvent(&event.Rename, eventType, offset, dataLen, data) {
			return false
		}
	case model.FileChdirEventType:
		if !p.regularUnmarshalEvent(&event.Chdir, eventType, offset, dataLen, data) {
			return false
		}
	case model.FileChmodEventType:
		if !p.regularUnmarshalEvent(&event.Chmod, eventType, offset, dataLen, data) {
			return false
		}
	case model.FileChownEventType:
		if !p.regularUnmarshalEvent(&event.Chown, eventType, offset, dataLen, data) {
			return false
		}
	case model.FileUtimesEventType:
		if !p.regularUnmarshalEvent(&event.Utimes, eventType, offset, dataLen, data) {
			return false
		}
	case model.FileLinkEventType:
		if !p.regularUnmarshalEvent(&event.Link, eventType, offset, dataLen, data) {
			return false
		}
	case model.FileSetXAttrEventType:
		if !p.regularUnmarshalEvent(&event.SetXAttr, eventType, offset, dataLen, data) {
			return false
		}
	case model.FileRemoveXAttrEventType:
		if !p.regularUnmarshalEvent(&event.RemoveXAttr, eventType, offset, dataLen, data) {
			return false
		}
	case model.ExitEventType:
		if !p.regularUnmarshalEvent(&event.Exit, eventType, offset, dataLen, data) {
			return false
		}
		exists := p.Resolvers.ProcessResolver.ApplyExitEntry(event, p.onNewPCE)
		if exists {
			// update action reports
			p.processKiller.HandleProcessExited(event)
			p.fileHasher.HandleProcessExited(event)
		}
	case model.SetuidEventType:
		// the process context may be incorrect, do not modify it
		if event.Error != nil {
			break
		}

		if !p.regularUnmarshalEvent(&event.SetUID, eventType, offset, dataLen, data) {
			return false
		}
	case model.SetgidEventType:
		// the process context may be incorrect, do not modify it
		if event.Error != nil {
			break
		}

		if !p.regularUnmarshalEvent(&event.SetGID, eventType, offset, dataLen, data) {
			return false
		}
	case model.CapsetEventType:
		// the process context may be incorrect, do not modify it
		if event.Error != nil {
			break
		}

		if !p.regularUnmarshalEvent(&event.Capset, eventType, offset, dataLen, data) {
			return false
		}
	case model.LoginUIDWriteEventType:
		if event.Error != nil {
			break
		}

		if !p.regularUnmarshalEvent(&event.LoginUIDWrite, eventType, offset, dataLen, data) {
			return false
		}
	case model.SELinuxEventType:
		if !p.regularUnmarshalEvent(&event.SELinux, eventType, offset, dataLen, data) {
			return false
		}
	case model.BPFEventType:
		if !p.regularUnmarshalEvent(&event.BPF, eventType, offset, dataLen, data) {
			return false
		}
	case model.PTraceEventType:
		if !p.regularUnmarshalEvent(&event.PTrace, eventType, offset, dataLen, data) {
			return false
		}
		ok := resolveTraceProcessContext(event, p)
		if !ok {
			return false
		}
	case model.MMapEventType:
		if !p.regularUnmarshalEvent(&event.MMap, eventType, offset, dataLen, data) {
			return false
		}

		if event.MMap.Flags&unix.MAP_ANONYMOUS != 0 {
			// no need to trigger a dentry resolver, not backed by any file
			event.MMap.File.SetPathnameStr("")
			event.MMap.File.SetBasenameStr("")
		}
	case model.MProtectEventType:
		if !p.regularUnmarshalEvent(&event.MProtect, eventType, offset, dataLen, data) {
			return false
		}
	case model.LoadModuleEventType:
		if !p.regularUnmarshalEvent(&event.LoadModule, eventType, offset, dataLen, data) {
			return false
		}

		if event.LoadModule.LoadedFromMemory {
			// no need to trigger a dentry resolver, not backed by any file
			event.LoadModule.File.SetPathnameStr("")
			event.LoadModule.File.SetBasenameStr("")
		} else if event.LoadModule.Name == "" {
			event.LoadModule.Name = utils.ModuleNameFromFilename(p.fieldHandlers.ResolveFileBasename(event, &event.LoadModule.File))
		}
	case model.UnloadModuleEventType:
		if !p.regularUnmarshalEvent(&event.UnloadModule, eventType, offset, dataLen, data) {
			return false
		}
	case model.SignalEventType:
		if !p.regularUnmarshalEvent(&event.Signal, eventType, offset, dataLen, data) {
			return false
		}
		event.Signal.Target = resolveTargetProcessContext(event.Signal.PID, p)
	case model.SpliceEventType:
		if !p.regularUnmarshalEvent(&event.Splice, eventType, offset, dataLen, data) {
			return false
		}
	case model.NetDeviceEventType:
		if !p.regularUnmarshalEvent(&event.NetDevice, eventType, offset, dataLen, data) {
			return false
		}

		request := netns.TcClassifierRequest{
			RequestType: netns.TcRegisteredDeviceRequestType,
			Device:      event.NetDevice.Device,
		}

		p.Resolvers.NamespaceResolver.PushNewTCClassifierRequest(request)
	case model.VethPairEventType, model.VethPairNsEventType:
		if !p.regularUnmarshalEvent(&event.VethPair, eventType, offset, dataLen, data) {
			return false
		}

		request := netns.TcClassifierRequest{
			Device: event.VethPair.PeerDevice,
		}

		if eventType == model.VethPairEventType {
			request.RequestType = netns.TcNewDeviceRequestType
		} else {
			request.RequestType = netns.TcDeviceUpdateRequestType
		}

		p.Resolvers.NamespaceResolver.PushNewTCClassifierRequest(request)
	case model.DNSEventType:
		if read, err = event.NetworkContext.UnmarshalBinary(data[offset:]); err != nil {
			seclog.Errorf("failed to decode Network Context")
			return false
		}
		offset += read

		if _, err = event.DNS.UnmarshalBinary(data[offset:]); err != nil {
			if errors.Is(err, model.ErrDNSNameMalformatted) {
				seclog.Debugf("failed to validate DNS request event: %s", event.DNS.Question.Name)
				return false
			} else if errors.Is(err, model.ErrDNSNamePointerNotSupported) {
				seclog.Tracef("failed to decode DNS request: %s (offset %d, len %d, data %s)", err, offset, len(data), string(data[offset:]))
				return false
			}
			seclog.Debugf("failed to decode DNS request: %s", err)
			event.Error = model.ErrFailedDNSPacketDecoding
			event.FailedDNS = model.FailedDNSEvent{
				Payload: trimRightZeros(data[offset:]),
			}
		}

		// remember who sent the request, so that the response can be attributed to it
		if p.dnsRequests != nil && needsDNSRequestTracking(event) {
			p.dnsRequests.RecordRequest(event.DNS.ID, event.DNS.Question.Name, event.DNS.Question.Type, event.ProcessCacheEntry, time.Now())
		}

	case model.FullDNSResponseEventType:
		if p.config.Probe.DNSResolutionEnabled {
			if read, err = event.NetworkContext.UnmarshalBinary(data[offset:]); err != nil {
				seclog.Errorf("failed to decode Network Context")
				return false
			}
			offset += read

			if err := p.dnsLayer.DecodeFromBytes(data[offset:], gopacket.NilDecodeFeedback); err != nil {
				seclog.Debugf("failed to decode the full DNS response: %s", err)
				event.Error = model.ErrFailedDNSPacketDecoding
				event.FailedDNS = model.FailedDNSEvent{
					Payload: trimRightZeros(data[offset:]),
				}
			} else {
				ips, cnames := p.addToDNSResolver(p.dnsLayer)
				event.Type = uint32(model.DNSEventType) // remap to regular DNS event type
				event.DNS = model.DNSEvent{
					ID: p.dnsLayer.ID,
					Response: &model.DNSResponse{
						ResponseCode: uint8(p.dnsLayer.ResponseCode),
						IPs:          ips,
						CNames:       cnames,
					},
				}
				if len(p.dnsLayer.Questions) != 0 {
					event.DNS.Question = model.DNSQuestion{
						Name:  string(p.dnsLayer.Questions[0].Name),
						Class: uint16(p.dnsLayer.Questions[0].Class),
						Type:  uint16(p.dnsLayer.Questions[0].Type),
						Size:  uint16(len(data[offset:])),
					}
				}

				// a rule needing the response sends it here instead of the short path
				if needsDNSResponseCorrelation(event) {
					p.correlateDNSResponseForActivityDump(p.dnsLayer, ips, cnames)
				}
			}
		}

	case model.IMDSEventType:
		if read, err = event.NetworkContext.UnmarshalBinary(data[offset:]); err != nil {
			seclog.Errorf("failed to decode Network Context")
			return false
		}
		offset += read

		if _, err = event.IMDS.UnmarshalBinary(data[offset:]); err != nil {
			if err != model.ErrNoUsefulData {
				// it's very possible we can't parse the IMDS body, as such let's put it as debug for now
				seclog.Debugf("failed to decode IMDS event: %s (offset %d, len %d)", err, offset, len(data))
			}
			return false
		}
	case model.RawPacketFilterEventType:
		if !p.regularUnmarshalEvent(&event.RawPacket, eventType, offset, dataLen, data) {
			return false
		}
		event.NetworkContext = event.RawPacket.NetworkContext
	case model.RawPacketActionEventType:
		if !p.regularUnmarshalEvent(&event.RawPacket, eventType, offset, dataLen, data) {
			return false
		}
		event.NetworkContext = event.RawPacket.NetworkContext

		tags := p.probe.GetEventTags(event.ProcessContext.Process.ContainerContext.ContainerID)
		if service := p.probe.GetService(event); service != "" {
			tags = append(tags, "service:"+service)
		}
		rule := events.NewCustomRule(events.RawPacketActionRuleID, events.RawPacketActionRuleDesc, p.evalOpts())
		p.probe.DispatchCustomEvent(
			rule,
			events.NewCustomEventLazy(event.GetEventType(), p.EventMarshallerCtorWithRule(event, rule), tags...),
		)
		return false
	case model.NetworkFlowMonitorEventType:
		if !p.regularUnmarshalEvent(&event.NetworkFlowMonitor, eventType, offset, dataLen, data) {
			return false
		}
	case model.AcceptEventType:
		if !p.regularUnmarshalEvent(&event.Accept, eventType, offset, dataLen, data) {
			return false
		}
	case model.BindEventType:
		if !p.regularUnmarshalEvent(&event.Bind, eventType, offset, dataLen, data) {
			return false
		}
	case model.ConnectEventType:
		if !p.regularUnmarshalEvent(&event.Connect, eventType, offset, dataLen, data) {
			return false
		}
	case model.SyscallsEventType:
		if !p.regularUnmarshalEvent(&event.Syscalls, eventType, offset, dataLen, data) {
			return false
		}
	case model.OnDemandEventType:
		if p.onDemandManager.isDisabled() {
			seclog.Debugf("on-demand event received but on-demand probes are disabled")
			return false
		}

		if !p.onDemandRateLimiter.Allow() {
			seclog.Errorf("on-demand event rate limit reached, disabling on-demand probes to protect the system")
			p.onDemandManager.disable()
			return false
		}

		if !p.regularUnmarshalEvent(&event.OnDemand, eventType, offset, dataLen, data) {
			return false
		}

	case model.SysCtlEventType:
		if !p.regularUnmarshalEvent(&event.SysCtl, eventType, offset, dataLen, data) {
			return false
		}

	case model.SetSockOptEventType:
		if !p.regularUnmarshalEvent(&event.SetSockOpt, eventType, offset, dataLen, data) {
			return false
		}
		if event.SetSockOpt.IsFilterTruncated {
			p.BPFFilterTruncated.Add(1)
		}

	case model.SocketEventType:
		if !p.regularUnmarshalEvent(&event.Socket, eventType, offset, dataLen, data) {
			return false
		}

	case model.SetrlimitEventType:
		if !p.regularUnmarshalEvent(&event.Setrlimit, eventType, offset, dataLen, data) {
			return false
		}
		event.Setrlimit.Target = resolveTargetProcessContext(event.Setrlimit.TargetPid, p)
	case model.UnshareEventType:
		if !p.regularUnmarshalEvent(&event.Unshare, eventType, offset, dataLen, data) {
			return false
		}
	case model.SetNSEventType:
		if !p.regularUnmarshalEvent(&event.SetNS, eventType, offset, dataLen, data) {
			return false
		}
		event.SetNS.MntNSHost = p.hostMntNS != 0 && event.SetNS.MntNS == p.hostMntNS
		// the root's MntNS follows its unshare and setns calls, its initial one stays the
		// container's base even when the root itself is the one leaving it
		if event.SetNS.MntNS != 0 && event.ProcessContext.ContainerContext.ContainerID != "" {
			if root := activity_tree.FindRootProcess(event.ProcessContext); root != nil {
				if baseMntNS := root.Process.GetInitialMntNS(); baseMntNS != 0 {
					event.SetNS.MntNSOutsideBase = event.SetNS.MntNS != baseMntNS
				}
			}
		}
	case model.CapabilitiesEventType:
		if !p.regularUnmarshalEvent(&event.CapabilitiesUsage, eventType, offset, dataLen, data) {
			return false
		}
		if event.CapabilitiesUsage.Attempted == 0 && event.CapabilitiesUsage.Used == 0 {
			seclog.Debugf("capabilities usage event with no attempted or used capabilities, skipping")
			return false
		}
		// Usage is aggregated per exec and reported asynchronously, so the process may already be
		// running another program by the time this lands. If we missed the exec or fork event that
		// introduced the program the usage belongs to, nothing is cached for the pid and resolution
		// falls back to the kernel maps or procfs, both of which describe a new executable instead
		// of the executable entry for which this capabilities event is reported.
		if event.ProcessCacheEntry.Cookie != event.CapabilitiesUsage.Cookie {
			p.capabilitiesExecutableMismatch.Add(1)
			seclog.Debugf("capabilities usage event for pid %d resolved to a different executable (cookie %d != %d), skipping", event.PIDContext.Pid, event.ProcessCacheEntry.Cookie, event.CapabilitiesUsage.Cookie)
			return false
		}
		// is this thread-safe?
		event.ProcessCacheEntry.CapsAttempted |= event.CapabilitiesUsage.Attempted
		event.ProcessCacheEntry.CapsUsed |= event.CapabilitiesUsage.Used
		event.ProcessCacheEntry.CapsAttemptedHostUserNS |= event.CapabilitiesUsage.AttemptedHostUserNS
		event.ProcessCacheEntry.CapsUsedHostUserNS |= event.CapabilitiesUsage.UsedHostUserNS
	case model.PrCtlEventType:
		if !p.regularUnmarshalEvent(&event.PrCtl, eventType, offset, dataLen, data) {
			return false
		}
		if event.PrCtl.IsNameTruncated {
			p.MetricNameTruncated.Add(1)
		}
	case model.TracerMemfdSealEventType:
		if !p.regularUnmarshalEvent(&event.TracerMemfdSeal, eventType, offset, dataLen, data) {
			return false
		}
		if err := p.Resolvers.ProcessResolver.AddTracerMetadata(event.PIDContext.Pid, event); err != nil {
			seclog.Debugf("failed to add tracer metadata: %s (pid %d, fd %d)", err, event.PIDContext.Pid, event.TracerMemfdSeal.Fd)
		}
		// Second handle for exec event because the context is required to detect a ssh session
	case model.CgroupWriteEventType:
		if _, err = event.CgroupWrite.UnmarshalBinary(data[offset:]); err != nil {
			seclog.Errorf("failed to decode cgroup write released event: %s (offset %d, len %d)", err, offset, dataLen)
			return false
		}
		// the process remains in its previous cgroup if the write failed
		if event.CgroupWrite.Retval < 0 {
			return false
		}
		pid := event.CgroupWrite.Pid

		pce := p.Resolvers.ProcessResolver.Resolve(pid, pid, 0, 0, true, p.onNewPCE)
		if pce == nil {
			seclog.Debugf("failed to resolve process: %d", pid)
			return false
		}

		cgroupContext := model.CGroupContext{
			CGroupPathKey: event.CgroupWrite.File.PathKey,
			CGroupSource:  model.CGroupSourceEvent,
			CreatedAt:     uint64(event.GetTimestamp().UnixNano()),
		}

		if cacheEntry := p.Resolvers.CGroupResolver.AddPID(pce.Pid, cgroupContext); cacheEntry == nil {
			seclog.Debugf("Failed to resolve cgroup for pid %d: %+v", pid, event.CgroupWrite.File.PathKey)
		} else {
			p.Resolvers.ProcessResolver.UpdateProcessContexts(pce, cacheEntry.GetCGroupContext(), cacheEntry.GetContainerContext())
		}
	case model.ExecEventType:
		p.HandleSSHUserSessionFromEvent(event)

	case model.ForkEventType:
		p.HandleSSHUserSessionFromEvent(event)
	}
	return true
}

// handleBeforeProcessContext unmarshals and populates the process cache entry for fork and exec events before setting the process context.
// It returns false if the event should be dropped due to processing errors.
func (p *EBPFProbe) handleBeforeProcessContext(event *model.Event, data []byte, offset int, dataLen uint64, cgroupContext model.CGroupContext) bool {
	var err error
	eventType := event.GetEventType()

	switch eventType {
	case model.ForkEventType:
		if _, err = p.unmarshalProcessCacheEntry(event, data[offset:]); err != nil {
			seclog.Errorf("failed to decode fork event: %s (offset %d, len %d)", err, offset, dataLen)
			return false
		}

		if err := p.Resolvers.ProcessResolver.AddForkEntry(event, cgroupContext, p.onNewPCE); err != nil {
			seclog.Errorf("failed to insert fork event: %s (pid %d, offset %d, len %d)", err, event.PIDContext.Pid, offset, len(data))
			return false
		}
	case model.ExecEventType:
		// unmarshal and fill event.processCacheEntry
		if _, err = p.unmarshalProcessCacheEntry(event, data[offset:]); err != nil {
			seclog.Errorf("failed to decode exec event: %s (offset %d, len %d)", err, offset, len(data))
			return false
		}

		err = p.Resolvers.ProcessResolver.AddExecEntry(event, cgroupContext)
		if err != nil {
			seclog.Errorf("failed to insert exec event: %s (pid %d, offset %d, len %d)", err, event.PIDContext.Pid, offset, len(data))
			return false
		}
	}
	return true
}

// handleEarlyReturnEvents processes events that may require early termination of the event handling pipeline.
// It returns false if an error occurs or if the event should not be dispatched further, true otherwise
func (p *EBPFProbe) handleEarlyReturnEvents(event *model.Event, offset int, dataLen uint64, data []byte) bool {
	var err error
	eventType := event.GetEventType()
	switch eventType {
	case model.SampleRefreshEventType:
		var ev model.SampleRefreshEvent
		if _, err := ev.UnmarshalBinary(data[offset:]); err == nil {
			p.profileManager.HandleSampleRefresh(ev.Cookie)
		}
		return false
	case model.OTelProcessCtxEventType:
		var ev model.OTelProcessCtxEvent
		if _, err := ev.UnmarshalBinary(data[offset:]); err == nil {
			p.Resolvers.ProcessResolver.ResolveOTelProcessContext(ev.Pid)
		}
		return false
	case model.NopEventType:
		if p.profileManager != nil {
			p.profileManager.DrainPendingEvents()
		}
		// nop event, do not dispatch further. Most likely triggered by a ruleset reload
		seclog.Debugf("nop event received, skipping further event handling")
		return false
	case model.MountReleasedEventType:
		if !p.regularUnmarshalEvent(&event.MountReleased, eventType, offset, dataLen, data) {
			return false
		}

		p.Resolvers.DentryResolver.DelCacheEntriesForMountID(event.MountReleased.MountID)

		// Delete new mount point from cache
		if err = p.Resolvers.MountResolver.Delete(event.MountReleased.MountID, event.MountReleased.MountIDUnique); err != nil {
			seclog.Tracef("failed to delete mount point %d from cache: %s", event.MountReleased.MountID, err)
		}

		return false
	case model.ArgsEnvsEventType:
		if !p.regularUnmarshalEvent(&event.ArgsEnvs, eventType, offset, dataLen, data) {
			return false
		}
		p.Resolvers.ProcessResolver.UpdateArgsEnvs(&event.ArgsEnvs)
		return false
	case model.CgroupTracingEventType:
		if !p.config.RuntimeSecurity.ActivityDumpEnabled {
			seclog.Errorf("shouldn't receive Cgroup event if activity dumps are disabled")
			return false
		}
		if !p.regularUnmarshalEvent(&event.CgroupTracing, eventType, offset, dataLen, data) {
			return false
		}

		cacheEntry := p.Resolvers.CGroupResolver.GetCacheEntryByInode(event.CgroupTracing.CGroupContext.CGroupPathKey.Inode)
		if cacheEntry == nil {
			seclog.Debugf("failed to resolve cgroup: %+v", event.CgroupTracing.CGroupContext.CGroupPathKey)
			return false
		}

		pathKey := event.CgroupTracing.CGroupContext.CGroupPathKey
		event.CgroupTracing.CGroupContext = cacheEntry.GetCGroupContext()
		if pathKey.Inode != 0 {
			event.CgroupTracing.CGroupContext.CGroupPathKey = pathKey
		}
		event.CgroupTracing.ContainerContext = cacheEntry.GetContainerContext()

		if p.profileManager != nil {
			p.profileManager.HandleCGroupTracingEvent(&event.CgroupTracing)
		}
		return false
	case model.UnshareMountNsEventType:
		if _, err = event.UnshareMountNS.UnmarshalBinary(data[offset:]); err != nil {
			seclog.Errorf("failed to decode unshare mnt ns event: %s (offset %d, len %d)", err, offset, dataLen)
			return false
		}
		if err := p.handleNewMount(event, &event.UnshareMountNS.Mount); err != nil {
			seclog.Debugf("failed to handle new mount from unshare mnt ns event: %s", err)
		}
		return false
	case model.ShortDNSResponseEventType:
		// Always stop here: the record has no process, span or cgroup context to decode.
		if p.config.Probe.DNSResolutionEnabled {
			decodeErr := p.dnsLayer.DecodeFromBytes(data[offset:], gopacket.NilDecodeFeedback)
			if decodeErr == nil {
				ips, cnames := p.addToDNSResolver(p.dnsLayer)
				p.correlateDNSResponseForActivityDump(p.dnsLayer, ips, cnames)
				return false
			}

			seclog.Debugf("failed to decode the short DNS response: %s", decodeErr)
			event.Error = model.ErrFailedDNSPacketDecoding
			event.FailedDNS = model.FailedDNSEvent{
				Payload: trimRightZeros(data[offset:]),
			}
			p.monitors.ProcessEvent(event, p.probe.scrubber)
		}
		return false
	}
	return true
}

// resolveTraceProcessContext resolves the process context of a ptrace event.
// It returns false if an error occurs, true otherwise.
func resolveTraceProcessContext(event *model.Event, p *EBPFProbe) bool {
	var pce *model.ProcessCacheEntry
	if event.PTrace.Request == unix.PTRACE_TRACEME { // pid can be 0 for a PTRACE_TRACEME request
		pce = newPlaceholderProcessCacheEntryPTraceMe()
	} else if event.PTrace.PID == 0 && event.PTrace.NSPID == 0 {
		seclog.Errorf("ptrace event without any PID to resolve for process %s: request=%d retval=%d",
			event.ProcessContext.Process.FileEvent.PathnameStr,
			event.PTrace.Request,
			event.PTrace.Retval)
		return false
	} else {
		pidToResolve := event.PTrace.PID

		if pidToResolve == 0 { // resolve the PID given as argument instead
			containerID := p.fieldHandlers.ResolveContainerID(event, &event.ProcessContext.Process.ContainerContext)
			if containerID == "" && event.PTrace.Request != unix.PTRACE_ATTACH {
				pidToResolve = event.PTrace.NSPID
			} else {
				nsid, err := p.fieldHandlers.ResolveProcessNSID(event)
				if err != nil {
					seclog.Debugf("PTrace NSID resolution error for process %s in container %s: %v",
						event.ProcessContext.Process.FileEvent.PathnameStr, containerID, err)
					return false
				}

				pid, err := utils.TryToResolveTraceePid(event.ProcessContext.Process.Pid, nsid, event.PTrace.NSPID)
				if err != nil {
					seclog.Debugf("PTrace tracee resolution error for process %s in container %s: %v",
						event.ProcessContext.Process.FileEvent.PathnameStr, containerID, err)
					return false
				}
				pidToResolve = pid
			}
		}

		pce = resolveAndRepairTargetProcessCacheEntry(pidToResolve, p)
		if pce == nil {
			pce = model.NewPlaceholderProcessCacheEntry(pidToResolve, pidToResolve, false)
		}
	}
	event.PTrace.Tracee = &pce.ProcessContext
	return true
}

func resolveAndRepairTargetProcessCacheEntry(pid uint32, p *EBPFProbe) *model.ProcessCacheEntry {
	pce := p.Resolvers.ProcessResolver.Resolve(pid, pid, 0, 0, false, p.onNewPCE)
	if pce != nil {
		p.Resolvers.ProcessResolver.TryReparentFromProcfs(pce, metrics.ReparentCallpathTargetProcess, p.onNewPCE)
	}
	return pce
}

func resolveTargetProcessContext(pid uint32, p *EBPFProbe) *model.ProcessContext {
	var pce *model.ProcessCacheEntry
	if pid > 0 { // Linux accepts a kill syscall with both negative and zero pid
		pce = resolveAndRepairTargetProcessCacheEntry(pid, p)
	}
	if pce == nil {
		pce = model.NewPlaceholderProcessCacheEntry(pid, pid, false)
	}
	return &pce.ProcessContext
}

// AddDiscarderPushedCallback add a callback to the list of func that have to be called when a discarder is pushed to kernel
func (p *EBPFProbe) AddDiscarderPushedCallback(cb DiscarderPushedCallback) {
	p.discarderPushedCallbacksLock.Lock()
	defer p.discarderPushedCallbacksLock.Unlock()

	p.discarderPushedCallbacks = append(p.discarderPushedCallbacks, cb)
}

// GetEventTags returns the event tags
func (p *EBPFProbe) GetEventTags(containerID containerutils.ContainerID) []string {
	return p.Resolvers.TagsResolver.Resolve(containerID)
}

// ShouldEvaluateDiscarders returns whether discarder evaluation should proceed for the given event
func (p *EBPFProbe) ShouldEvaluateDiscarders(ev *model.Event) bool {
	if !p.config.Probe.EnableDiscarders || replayedRemovedFile(ev) {
		return false
	}
	if p.isRuntimeDiscarded {
		fakeTime := time.Unix(0, int64(ev.TimestampRaw))
		if p.discarderRateLimiter.TokensAt(fakeTime) < 1 {
			return false
		}
	}
	return true
}

// replayedRemovedFile reports whether ev is the open that the replay of the
// process snapshot gives for a mapping of a removed file, whose path procfs
// suffixes. Its inode, and those of its directories, can go to other files,
// so ShouldEvaluateDiscarders skips it.
func replayedRemovedFile(ev *model.Event) bool {
	return ev.IsEventFromReplay() && ev.GetEventType() == model.FileOpenEventType && strings.HasSuffix(ev.Open.File.PathnameStr, procmaps.DeletedSuffix)
}

// OnNewDiscarder handles new discarders
func (p *EBPFProbe) OnNewDiscarder(rs *rules.RuleSet, ev *model.Event, field eval.Field, eventType eval.EventType) {
	if p.isRuntimeDiscarded {
		fakeTime := time.Unix(0, int64(ev.TimestampRaw))
		if !p.discarderRateLimiter.AllowN(fakeTime, 1) {
			return
		}
	}

	seclog.Tracef("New discarder of type %s for field %s", eventType, field)

	if d, ok := allDiscarders[field]; ok {
		discarderPushed, _ := d.handler(rs, ev, p, Discarder{Field: field})

		if discarderPushed {
			p.discarderPushedCallbacksLock.RLock()
			defer p.discarderPushedCallbacksLock.RUnlock()
			for _, cb := range p.discarderPushedCallbacks {
				cb(eventType, ev, field)
			}
		}
	}
}

type filterPolicyBlock struct {
	eventTypes []ebpf.Uint32MapItem
	policies   ebpf.SliceBinaryMarshaller[*kfilters.FilterPolicy]
}

func newFilterPolicyBlock() *filterPolicyBlock {
	return &filterPolicyBlock{}
}

func (b *filterPolicyBlock) add(eventType eval.EventType, mode kfilters.PolicyMode) error {
	et, err := model.ParseEvalEventType(eventType)
	if err != nil {
		return err
	}

	b.addRaw(et, mode)
	return nil
}

func (b *filterPolicyBlock) addRaw(eventType model.EventType, mode kfilters.PolicyMode) {
	b.eventTypes = append(b.eventTypes, ebpf.Uint32MapItem(eventType))
	policy := &kfilters.FilterPolicy{Mode: mode}
	b.policies = append(b.policies, policy)
}

func (b *filterPolicyBlock) apply(m *manager.Manager) error {
	// log part
	var sb strings.Builder
	for i := range b.eventTypes {
		if i > 0 {
			sb.WriteString(", ")
		}
		sb.WriteString(fmt.Sprintf("`%s`: `%s`", model.EventType(b.eventTypes[i]), b.policies[i].Mode))
	}
	seclog.Infof("Setting in-kernel filter policy to [%s]", sb.String())

	table, err := managerhelper.Map(m, "filter_policy")
	if err != nil {
		return fmt.Errorf("unable to find policy table: %w", err)
	}

	if ebpf.BatchAPISupported() {
		_, err := table.BatchUpdate(b.eventTypes, b.policies, &lib.BatchOptions{ElemFlags: uint64(lib.UpdateAny)})
		return err
	}

	for i := range b.eventTypes {
		if err := table.Put(b.eventTypes[i], b.policies[i]); err != nil {
			return fmt.Errorf("unable to set policy for event type `%s`: %w", model.EventType(b.eventTypes[i]), err)
		}
	}

	return nil
}

// setApprovers applies approvers and removes the unused ones
func (p *EBPFProbe) setApprovers(eventType eval.EventType, approvers rules.Approvers) error {
	newKFilters, err := kfilters.NewKFilters(eventType, approvers)
	if err != nil {
		return err
	}

	type tag struct {
		eventType    eval.EventType
		approverType string
	}
	approverAddedMetricCounter := make(map[tag]float64)

	for _, newKFilter := range newKFilters {
		seclog.Tracef("Applying kfilter %+v for event type %s", newKFilter, eventType)
		if err := newKFilter.Apply(p.Manager.Get()); err != nil {
			return err
		}

		approverType := newKFilter.GetApproverType()
		approverAddedMetricCounter[tag{eventType, approverType}]++
	}

	if previousKFilters, exist := p.kfilters[eventType]; exist {
		previousKFilters.Sub(newKFilters)
		for _, previousKFilter := range previousKFilters {
			seclog.Tracef("Removing previous kfilter %+v for event type %s", previousKFilter, eventType)
			if err := previousKFilter.Remove(p.Manager.Get()); err != nil {
				return err
			}

			approverType := previousKFilter.GetApproverType()
			approverAddedMetricCounter[tag{eventType, approverType}]--
			if approverAddedMetricCounter[tag{eventType, approverType}] <= 0 {
				delete(approverAddedMetricCounter, tag{eventType, approverType})
			}
		}
	}

	for tags, count := range approverAddedMetricCounter {
		tags := []string{
			"approver_type:" + tags.approverType,
			"event_type:" + tags.eventType,
		}

		if err := p.statsdClient.Gauge(metrics.MetricApproverAdded, count, tags, 1.0); err != nil {
			seclog.Tracef("couldn't set MetricApproverAdded metric: %s", err)
		}
	}

	p.kfilters[eventType] = newKFilters
	return nil
}

func (p *EBPFProbe) isNeededForActivityDump(eventType eval.EventType) bool {
	if p.config.RuntimeSecurity.ActivityDumpEnabled {
		for _, e := range p.config.RuntimeSecurity.ActivityDumpTracedEventTypes {
			if e.String() == eventType {
				return true
			}
		}
	}
	return false
}

// isSyscallMonitorEnabled reports whether activity dumps or syscall drift detection consume raw syscalls
func (p *EBPFProbe) isSyscallMonitorEnabled() bool {
	return (p.config.RuntimeSecurity.ActivityDumpEnabled && slices.Contains(p.config.RuntimeSecurity.ActivityDumpTracedEventTypes, model.SyscallsEventType)) ||
		(p.config.RuntimeSecurity.AnomalyDetectionEnabled && slices.Contains(p.config.RuntimeSecurity.AnomalyDetectionEventTypes, model.SyscallsEventType))
}

func (p *EBPFProbe) isNeededForSecurityProfile(eventType eval.EventType) bool {
	if p.config.RuntimeSecurity.SecurityProfileEnabled {
		for _, e := range p.config.RuntimeSecurity.AnomalyDetectionEventTypes {
			if e.String() == eventType {
				return true
			}
		}
	}
	if p.config.RuntimeSecurity.SecurityProfileV2Enabled {
		for _, e := range p.config.RuntimeSecurity.SecurityProfileV2EventTypes {
			if e.String() == eventType {
				return true
			}
		}
	}
	return false
}

func (p *EBPFProbe) isNeededForEventSampling(eventType eval.EventType) bool {
	switch eventType {
	case model.FileOpenEventType.String():
		return p.config.RuntimeSecurity.EventSamplingEnabledFor(model.FileOpenEventType)
	case model.ConnectEventType.String():
		return p.config.RuntimeSecurity.EventSamplingEnabledFor(model.ConnectEventType)
	case model.BindEventType.String():
		return p.config.RuntimeSecurity.EventSamplingEnabledFor(model.BindEventType)
	}
	return false
}

func (p *EBPFProbe) validEventTypeForConfig(eventType string) bool {
	switch eventType {
	case model.DNSEventType.String():
		return p.probe.IsNetworkEnabled()
	case model.IMDSEventType.String():
		return p.probe.IsNetworkEnabled()
	case model.RawPacketFilterEventType.String():
		return p.probe.IsNetworkRawPacketEnabled()
	case model.RawPacketActionEventType.String():
		return p.probe.IsNetworkRawPacketEnabled()
	case model.NetworkFlowMonitorEventType.String():
		return p.probe.IsNetworkFlowMonitorEnabled()
	case model.SysCtlEventType.String():
		return p.config.RuntimeSecurity.IsSysctlEventEnabled()
	case model.OTelProcessCtxEventType.String():
		return p.config.Probe.SpanTrackingEnabled
	}
	return true
}

// updateProbes applies the loaded set of rules and returns a report
// of the applied approvers for it.
func (p *EBPFProbe) updateProbes(ruleSetEventTypes []eval.EventType, needRawSyscalls bool) error {
	// event types enabled either by event handlers or by rules
	requestedEventTypes := append([]eval.EventType{}, defaultEventTypes...)
	requestedEventTypes = append(requestedEventTypes, ruleSetEventTypes...)
	for eventType, handlers := range p.probe.eventConsumers {
		if len(handlers) == 0 {
			continue
		}
		if slices.Contains(requestedEventTypes, model.EventType(eventType).String()) {
			continue
		}
		if eventType != int(model.UnknownEventType) && eventType != int(model.MaxAllEventType) {
			requestedEventTypes = append(requestedEventTypes, model.EventType(eventType).String())
		}
	}

	activatedProbes := probes.SnapshotSelectors(p.useFentry)

	// Network interface and socket tracking probes are required independently of the current ruleset or
	// network filter actions as these are used to track resources that are needed if we later
	// dynamically load network rules or network filter actions.
	if p.config.Probe.NetworkEnabled {
		activatedProbes = append(activatedProbes, probes.GetNetworkSelectors(p.useFentry, p.kernelVersion.HasBpfGetSocketCookieForCgroupSocket(), p.kernelVersion.HaveIOURing())...)
	}

	if p.config.Probe.CapabilitiesMonitoringEnabled {
		activatedProbes = append(activatedProbes, probes.GetCapabilitiesMonitoringSelectors()...)
	}

	// extract probe to activate per the event types
	selectorsPerEventType := probes.GetSelectorsPerEventType(p.useFentry, p.kernelVersion.HaveIOURing())
	// The CWS file, mount and credential hooks are only needed when path resolution is enabled (CWS or
	// SBOM usage). Taking them out first leaves only event types (and "*") for requestedEventTypes.
	activatedProbes = append(activatedProbes, probes.TakePathResolutionSelectors(selectorsPerEventType, p.probe.Opts.PathResolutionEnabled, p.config.Probe.EnableAllProbes)...)
	for eventType, selectors := range selectorsPerEventType {
		if (eventType == "*" || slices.Contains(requestedEventTypes, eventType) ||
			p.isNeededForActivityDump(eventType) ||
			p.isNeededForSecurityProfile(eventType) ||
			p.isNeededForEventSampling(eventType) ||
			p.config.Probe.EnableAllProbes) && p.validEventTypeForConfig(eventType) {
			activatedProbes = append(activatedProbes, selectors...)

			// to ensure the `enabled_events` map is correctly set with events that are enabled because of ADs
			if !slices.Contains(requestedEventTypes, eventType) {
				requestedEventTypes = append(requestedEventTypes, eventType)
			}
		}
	}

	// if we are using tracepoints to probe syscall exits, i.e. if we are using an old kernel version (< 4.12)
	// we need to use raw_syscall tracepoints for exits, as syscall are not trace when running an ia32 userspace
	// process
	if probes.ShouldUseSyscallExitTracepoints() {
		activatedProbes = append(activatedProbes, &manager.ProbeSelector{UID: probes.SecurityAgentUID, EBPFFuncName: "sys_exit"})
	}

	// on-demand probes
	if p.config.RuntimeSecurity.OnDemandEnabled {
		p.onDemandManager.updateProbes()
		activatedProbes = append(activatedProbes, p.onDemandManager.selectProbes())
	}

	// Attach raw_syscalls tracepoints once when any consumer needs them.
	if needRawSyscalls || p.isSyscallMonitorEnabled() {
		activatedProbes = append(activatedProbes, probes.SyscallMonitorSelectors()...)
	}
	if p.config.RuntimeSecurity.SecurityProfileV2EnabledFor(model.SyscallsEventType) {
		activatedProbes = append(activatedProbes, probes.SyscallUsageSelectors()...)
	}

	// Print the list of unique probe identification IDs that are registered
	var selectedIDs []manager.ProbeIdentificationPair
	for _, selector := range activatedProbes {
		for _, id := range selector.GetProbesIdentificationPairList() {
			var exists bool
			for _, selectedID := range selectedIDs {
				if selectedID == id {
					exists = true
				}
			}
			if !exists {
				selectedIDs = append(selectedIDs, id)
				seclog.Tracef("probe %s selected", id)
			}
		}
	}

	enabledEventsMap, err := managerhelper.Map(p.Manager.Get(), "enabled_events")
	if err != nil {
		return err
	}

	enabledEvents := uint64(0)
	for _, eventName := range requestedEventTypes {
		if eventName != "*" {
			eventType, err := model.ParseEvalEventType(eventName)
			if err != nil {
				return err
			}
			enabledEvents |= 1 << (eventType - 1)
		}
	}

	if err := enabledEventsMap.Put(ebpf.ZeroUint32MapItem, enabledEvents); err != nil {
		return fmt.Errorf("failed to set enabled events: %w", err)
	}

	// step 1, TC programs frozen: BestEffort skips the validators, as a failed one would stop the manager, which waits
	// for event handlers that can be blocked on the frozen TC programs (deadlock)
	running, unfreeze := p.Resolvers.TCResolver.FreezePrograms()
	err = p.Manager.Get().UpdateActivatedProbes([]manager.ProbesSelector{&manager.BestEffort{Selectors: append(slices.Clone(activatedProbes), running)}})
	unfreeze()
	if err != nil {
		return err
	}
	// step 2, TC programs unfrozen: run the validators skipped in step 1, which can now safely stop the manager
	if err = validateProbes(p.Manager.Get(), activatedProbes); err != nil {
		return err
	}

	p.updateEBPFCheckMapping()
	return nil
}

// validateProbes runs the validators of the provided selectors, and stops the manager if one fails
func validateProbes(m *manager.Manager, selectors []manager.ProbesSelector) error {
	var validationErrs error
	for _, selector := range selectors {
		if err := selector.RunValidator(m); err != nil {
			validationErrs = errors.Join(validationErrs, err)
		}
	}
	if validationErrs != nil {
		_ = m.Stop(manager.CleanInternal)
		return fmt.Errorf("probes activation validation failed: %w", validationErrs)
	}
	return nil
}

func (p *EBPFProbe) updateEBPFCheckMapping() {
	ddebpf.ClearProgramIDMappings("cws")
	p.Manager.AddNameMappings("cws")
	p.Resolvers.TCResolver.AddProgramNameMappings()
	ddebpf.AddProbeFDMappings(p.Manager.Get())

}

// GetDiscarders retrieve the discarders
func (p *EBPFProbe) GetDiscarders() (*DiscardersDump, error) {
	inodeMap, err := managerhelper.Map(p.Manager.Get(), "inode_discarders")
	if err != nil {
		return nil, err
	}

	statsFB, err := managerhelper.Map(p.Manager.Get(), "fb_discarder_stats")
	if err != nil {
		return nil, err
	}

	statsBB, err := managerhelper.Map(p.Manager.Get(), "bb_discarder_stats")
	if err != nil {
		return nil, err
	}

	dump, err := dumpDiscarders(p.Resolvers.DentryResolver, inodeMap, statsFB, statsBB)
	if err != nil {
		return nil, err
	}
	return &dump, nil
}

// DumpDiscarders dump the discarders
func (p *EBPFProbe) DumpDiscarders() (string, error) {
	dump, err := p.GetDiscarders()
	if err != nil {
		return "", err
	}

	fp, err := os.CreateTemp("/tmp", "discarder-dump-")
	if err != nil {
		return "", err
	}
	defer fp.Close()

	if err := os.Chmod(fp.Name(), 0400); err != nil {
		return "", err
	}

	encoder := yaml.NewEncoder(fp)
	defer encoder.Close()

	if err := encoder.Encode(dump); err != nil {
		return "", err
	}
	err = fp.Close()
	if err != nil {
		return "", fmt.Errorf("could not close file [%s]: %w", fp.Name(), err)
	}
	return fp.Name(), err
}

// FlushDiscarders flush the discarders
func (p *EBPFProbe) FlushDiscarders() error {
	return bumpDiscardersRevision(p.Erpc)
}

// RefreshUserCache refreshes the user cache
func (p *EBPFProbe) RefreshUserCache(containerID containerutils.ContainerID) error {
	return p.Resolvers.UserGroupResolver.RefreshCache(containerID)
}

// Snapshot runs the different snapshot functions of the resolvers that
// require to sync with the current state of the system
func (p *EBPFProbe) Snapshot() error {
	return p.Resolvers.Snapshot()
}

// Walk iterates through the entire tree and call the provided callback on each entry
func (p *EBPFProbe) Walk(callback func(*model.ProcessCacheEntry)) {
	p.Resolvers.ProcessResolver.Walk(callback)
}

// Stop the probe
func (p *EBPFProbe) Stop() {
	_ = p.Manager.Get().StopReaders(manager.CleanAll)

	// Cancel the context and wait for all goroutines to exit before proceeding.
	// This must happen before event consumers are stopped
	// and reporter channels are closed, to avoid sending on a closed channel.
	p.cancelFnc()
	// wait for the following goroutines to exit:
	// - the perfmap reorderer (if used/enabled)
	// - the perfmap reorderer monitor (if used/enabled)
	// - the ring-buffer dispatcher (if the user-space queue is enabled)
	// - the security profile manager
	// - the process killer goroutine
	// - the startSysCtlSnapshotLoop goroutine
	// - the usage gate's NOP events (if a usage recorder runs)
	p.wg.Wait()
}

// Close the probe
func (p *EBPFProbe) Close() error {
	// the namespace resolver goroutines clone TC programs, they must be done before the manager stops
	p.Resolvers.NamespaceResolver.Stop()

	for i, col := range p.rawPacketFilterCollections {
		if col != nil {
			col.Close()
			p.rawPacketFilterCollections[i] = nil
		}
	}

	if p.rawPacketActionCollection != nil {
		p.rawPacketActionCollection.Close()
	}

	ddebpf.RemoveNameMappings(p.Manager.Get())
	ebpftelemetry.UnregisterTelemetry(p.Manager.Get())
	// Stopping the manager will stop the perf map reader and unload eBPF programs
	if err := p.Manager.Stop(manager.CleanAll); err != nil {
		return err
	}

	if err := p.Erpc.Close(); err != nil {
		return err
	}

	// when we reach this point, we do not generate nor consume events anymore, we can close the resolvers
	return p.Resolvers.Close()
}

func (p *EBPFProbe) startSysCtlSnapshotLoop() {
	ticker := time.NewTicker(p.config.RuntimeSecurity.SysCtlSnapshotPeriod)
	defer ticker.Stop()
	for {
		select {
		case <-p.ctx.Done():
			return
		case <-ticker.C:
			// create the sysctl snapshot
			event, err := sysctl.NewSnapshotEvent(p.config.RuntimeSecurity.SysCtlSnapshotIgnoredBaseNames, p.config.RuntimeSecurity.SysCtlSnapshotKernelCompilationFlags)
			if errors.Is(err, sysctl.ErrRequiredSysctlSnapshotFileNotFound) {
				p.config.RuntimeSecurity.SysCtlSnapshotEnabled = false
				seclog.Infof("disabling sysctl snapshots: %v", err)
				return
			}
			if err != nil {
				seclog.Warnf("sysctl snapshot failed: %v", err)
				continue
			}

			// send a sysctl snapshot event
			rule := events.NewCustomRule(events.SysCtlSnapshotRuleID, events.SysCtlSnapshotRuleDesc, p.evalOpts())
			customEvent := events.NewCustomEvent(model.CustomEventType, event)

			p.probe.DispatchCustomEvent(rule, customEvent)
			seclog.Tracef("sysctl snapshot sent !")
		}
	}
}

// FlushNetworkNamespace removes all references and stops all TC programs in the provided network namespace
func (p *EBPFProbe) FlushNetworkNamespace(namespace *netns.NetworkNamespace) {
	p.Resolvers.NamespaceResolver.FlushNetworkNamespace(namespace)
}

func (p *EBPFProbe) handleNewMount(ev *model.Event, m *model.Mount) error {
	// There could be entries of a previous mount_id in the cache for instance,
	// runc does the following : it bind mounts itself (using /proc/exe/self),
	// opens a file descriptor on the new file with O_CLOEXEC then umount the bind mount using
	// MNT_DETACH. It then does an exec syscall, that will cause the fd to be closed.
	// Our dentry resolution of the exec event causes the inode/mount_id to be put in cache,
	// so we remove all dentry entries belonging to the mountID.
	p.Resolvers.DentryResolver.DelCacheEntriesForMountID(m.MountID)

	if !m.Detached {
		// Moved mounts resolve their mount point in InsertMoved
		if ev.GetEventType() != model.FileMoveMountEventType && ev.GetEventType() != model.PivotRootEventType {
			if err := p.Resolvers.PathResolver.SetMountPoint(ev, m); err != nil {
				_ = p.Resolvers.MountResolver.Delete(m.MountID, 0)
				return fmt.Errorf("failed to set mount point: %w", err)
			}
		}

		// Resolve root
		if err := p.Resolvers.PathResolver.SetMountRoot(ev, m); err != nil {
			_ = p.Resolvers.MountResolver.Delete(m.MountID, 0)
			return fmt.Errorf("failed to set mount root: %w", err)
		}
	}

	var err error
	if ev.GetEventType() == model.FileMoveMountEventType || ev.GetEventType() == model.PivotRootEventType {
		err = p.Resolvers.MountResolver.InsertMoved(*m)
	} else {
		err = p.Resolvers.MountResolver.Insert(*m)
	}

	if err != nil {
		return fmt.Errorf("failed to insert mount event: %w", err)
	}

	return nil
}

func (p *EBPFProbe) applyDefaultFilterPolicies() {
	if !p.config.Probe.EnableKernelFilters {
		seclog.Warnf("Forcing in-kernel filter policy to `pass`: filtering not enabled")
	}

	fpb := newFilterPolicyBlock()

	for eventType := model.FirstEventType; eventType <= model.LastEventType; eventType++ {
		var mode kfilters.PolicyMode

		if !p.config.Probe.EnableKernelFilters {
			mode = kfilters.PolicyModeNoFilter
		} else if len(p.probe.eventConsumers[eventType]) > 0 {
			mode = kfilters.PolicyModeAccept
		} else {
			mode = kfilters.PolicyModeDeny
		}

		fpb.addRaw(eventType, mode)
	}

	if err := fpb.apply(p.Manager.Get()); err != nil {
		seclog.Debugf("unable to apply to filter policy: %v", err)
	}

}

func isKillActionPresent(rs *rules.RuleSet) bool {
	for _, rule := range rs.GetRules() {
		for _, action := range rule.Def.Actions {
			if action != nil && action.Kill != nil {
				return true
			}
		}
	}
	return false
}

func isRawPacketActionPresent(rs *rules.RuleSet) bool {
	for _, rule := range rs.GetRules() {
		for _, action := range rule.Def.Actions {
			if action != nil && action.NetworkFilter != nil {
				return true
			}
		}
	}
	return false
}

// ApplyRuleSet apply the required update to handle the new ruleset
func (p *EBPFProbe) ApplyRuleSet(rs *rules.RuleSet) (*kfilters.FilterReport, bool, error) {
	if p.opts.SyscallsMonitorEnabled {
		if err := p.monitors.syscallsMonitor.Disable(); err != nil {
			return nil, false, err
		}
	}

	filterReport, err := kfilters.ComputeFilters(p.config.Probe, rs)
	if err != nil {
		return nil, false, err
	}

	if p.config.Probe.EnableDiscarders {
		if err := applyDNSDefaultDropMaskFromRules(p.Manager.Get(), rs); err != nil {
			seclog.Warnf("failed to apply DNS default-drop mask: %v", err)
		}
	} else {
		if err := setDNSDiscarderMask(p.Manager.Get(), 0); err != nil {
			seclog.Warnf("failed to disable DNS default-drop mask: %v", err)
		}
	}

	fpb := newFilterPolicyBlock()

	for eventType, report := range filterReport.ApproverReports {
		if err := p.setApprovers(eventType, report.Approvers); err != nil {
			seclog.Errorf("Error while adding approvers fallback in-kernel policy to `%s` for `%s`: %s", kfilters.PolicyModeAccept, eventType, err)
			if err := fpb.add(eventType, kfilters.PolicyModeAccept); err != nil {
				return nil, false, err
			}
		} else {
			if err := fpb.add(eventType, report.Mode); err != nil {
				return nil, false, err
			}
		}
	}
	if err := fpb.apply(p.Manager.Get()); err != nil {
		return nil, false, fmt.Errorf("unable to apply to filter policy: %w", err)
	}

	eventTypes := rs.GetEventTypes()
	p.replaySysCtl.Store(slices.Contains(eventTypes, model.SysCtlEventType.String()))

	// activity dump & security profiles
	needRawSyscalls := p.isNeededForActivityDump(model.SyscallsEventType.String())

	// kill action
	if p.config.RuntimeSecurity.EnforcementEnabled && isKillActionPresent(rs) {
		if !p.config.RuntimeSecurity.EnforcementRawSyscallEnabled {
			// force FIM and Process category so that we can catch most of the activity
			categories := model.GetEventTypePerCategory(model.FIMCategory, model.ProcessCategory)
			for _, list := range categories {
				for _, eventType := range list {
					if !slices.Contains(eventTypes, eventType) {
						eventTypes = append(eventTypes, eventType)
					}
				}
			}
		} else {
			needRawSyscalls = true
		}
	}

	if p.config.RuntimeSecurity.OnDemandEnabled {
		hookPoints, err := rs.GetOnDemandHookPoints()
		if err != nil {
			seclog.Errorf("failed to get on-demand hook points from ruleset: %v", err)
		}
		p.onDemandManager.setHookPoints(hookPoints)
	}

	// check if there is a network packet action
	if isRawPacketActionPresent(rs) && p.config.RuntimeSecurity.EnforcementEnabled {
		if !slices.Contains(eventTypes, model.RawPacketFilterEventType.String()) {
			eventTypes = append(eventTypes, model.RawPacketFilterEventType.String())
		}
	}

	if err := p.updateProbes(eventTypes, needRawSyscalls); err != nil {
		return nil, false, fmt.Errorf("failed to select probes: %w", err)
	}

	if p.opts.SyscallsMonitorEnabled {
		if err := p.monitors.syscallsMonitor.Flush(); err != nil {
			return nil, false, err
		}
		if err := p.monitors.syscallsMonitor.Enable(); err != nil {
			return nil, false, err
		}
	}

	if p.probe.IsNetworkRawPacketEnabled() {
		// reload allow filters on both router buffers so they stay valid across flips
		if err := p.setupRawPacketFiltersOnNewRuleset(rs); err != nil {
			seclog.Errorf("unable to load raw packet filter programs: %v", err)
		}
	}

	// do not replay the snapshot if we are in the first rule set version, this was already done in the start method
	replayEvents := p.ruleSetVersion != 0
	p.ruleSetVersion++

	return filterReport, replayEvents, nil
}

// OnNewRuleSetLoaded resets statistics and states once a new rule set is loaded
func (p *EBPFProbe) OnNewRuleSetLoaded(rs *rules.RuleSet) {
	p.processKiller.Reset(rs)
	p.variableStoreMu.Lock()
	p.variableStore = rs.GetVariableStore()
	p.variableStoreMu.Unlock()

	// Snapshot inherited SECL variables onto an entry before its parent link
	// is changed, so the values resolved through inheritance survive the
	// reparenting.
	p.Resolvers.ProcessResolver.SetPreReparentCb(func(entry *model.ProcessCacheEntry) {
		rs.CopyInheritedVariables(entry)
	})

	p.HandleRemediationStatus(rs)
}

func (p *EBPFProbe) flipRawPacketRouterBuffer() error {
	if active, err := probes.GetActiveRawPacketMapNumber(p.Manager.Get()); err != nil {
		return fmt.Errorf("unable to read raw_packet_router_sel: %v", err)
	} else if err := p.swapRawPacketRouterSelValue(active); err != nil {
		return fmt.Errorf("unable to swap raw_packet_router_sel: %v", err)
	}
	return nil
}

func (p *EBPFProbe) isNetworkIsolationTriggered(filter rawpacket.Filter) bool {
	p.activeRemediationsLock.RLock()
	defer p.activeRemediationsLock.RUnlock()
	scope := "process"
	if !filter.CGroupPathKey.IsNull() {
		scope = "cgroup"
	}
	baseKey := generateNetworkIsolationActionKey(string(filter.RuleID), scope, filter.BPFFilter)
	potentialKeys := []string{baseKey, generateRemediationActionKey(baseKey)}

	for _, key := range potentialKeys {
		if remediation, ok := p.activeRemediations[key]; ok && remediation.triggered {
			// We found the remediation, now we need to check if the isolation was triggered on this ressource
			if scope == "process" {
				if slices.Contains(remediation.pidsIsolated, filter.Pid) {
					return true
				}
			} else if scope == "cgroup" {
				return slices.Contains(remediation.cgroupIsolated, filter.CGroupPathKey)
			}
		}
	}
	return false
}

func (p *EBPFProbe) removeFiltersNotUsedAndApplyPersistantOnes() {
	newList := make([]rawpacket.Filter, 0, len(p.rawPacketActionFilters))
	for _, dropFilter := range p.rawPacketActionFilters {
		if p.isNetworkIsolationTriggered(dropFilter) {
			newList = append(newList, dropFilter)
		}
	}
	p.rawPacketActionFilters = newList
	// reset action filter
	// At the end of the snapshot, we check if any filter from the previous ruleset need to be removed.
	if p.config.RuntimeSecurity.EnforcementEnabled {
		if err := p.applyRawPacketActionFilters(); err != nil {
			seclog.Errorf("unable to load raw packet action programs: %v", err)
		}
	}
}

// NewEvent returns a new event
func (p *EBPFProbe) NewEvent() *model.Event {
	return newEBPFEvent(p.fieldHandlers)
}

// GetFieldHandlers returns the field handlers
func (p *EBPFProbe) GetFieldHandlers() model.FieldHandlers {
	return p.fieldHandlers
}

// DumpProcessCache dumps the process cache
func (p *EBPFProbe) DumpProcessCache(withArgs bool) (string, error) {
	return p.Resolvers.ProcessResolver.ToDot(withArgs)
}

// EnableEnforcement sets the enforcement mode
func (p *EBPFProbe) EnableEnforcement(state bool) {
	p.processKiller.SetState(state)
}

// initManagerOptionsTailCalls initializes the eBPF manager tail calls
func (p *EBPFProbe) initManagerOptionsTailCalls() {
	p.managerOptions.TailCallRouter = probes.AllTailRoutes(
		p.config.Probe.ERPCDentryResolutionEnabled,
		p.config.Probe.NetworkEnabled,
		p.config.Probe.NetworkFlowMonitorEnabled,
		p.config.Probe.NetworkRawPacketEnabled,
		p.useMmapableMaps,
	)
}

// initManagerOptionsConstants initiatilizes the eBPF manager constants
func (p *EBPFProbe) initManagerOptionsConstants() {
	areCGroupADsEnabled := p.config.RuntimeSecurity.ActivityDumpTracedCgroupsCount > 0

	// Add global constant editors
	p.managerOptions.ConstantEditors = append(p.managerOptions.ConstantEditors, constantfetch.CreateConstantEditors(p.constantOffsets)...)
	p.managerOptions.ConstantEditors = append(p.managerOptions.ConstantEditors, DiscarderConstants...)
	p.managerOptions.ConstantEditors = append(p.managerOptions.ConstantEditors, getCGroupWriteConstants())
	p.managerOptions.ConstantEditors = append(p.managerOptions.ConstantEditors,
		manager.ConstantEditor{
			Name:  constantfetch.OffsetNameSchedProcessForkChildPid,
			Value: constantfetch.ReadTracepointFieldOffsetWithFallback("sched/sched_process_fork", "child_pid", 44),
		},
		manager.ConstantEditor{
			Name:  constantfetch.OffsetNameSchedProcessForkParentPid,
			Value: constantfetch.ReadTracepointFieldOffsetWithFallback("sched/sched_process_fork", "parent_pid", 24),
		},
		manager.ConstantEditor{
			Name:  "runtime_pid",
			Value: uint64(p.pid),
		},
		manager.ConstantEditor{
			Name:  "do_fork_input",
			Value: getDoForkInput(p.kernelVersion),
		},
		manager.ConstantEditor{
			Name:  "do_dentry_open_without_inode",
			Value: getDoDentryOpenWithoutInode(p.kernelVersion),
		},
		manager.ConstantEditor{
			Name:  "exit_itimers_takes_task_struct",
			Value: getExitItimersTakesTaskStruct(p.kernelVersion),
		},
		manager.ConstantEditor{
			Name:  "has_usernamespace_first_arg",
			Value: getHasUsernamespaceFirstArg(p.kernelVersion),
		},
		manager.ConstantEditor{
			Name:  "do_truncate_has_idmap_arg",
			Value: getDoTruncateHasIdmapArg(p.kernelVersion),
		},
		manager.ConstantEditor{
			Name:  "get_vfs_caps_from_disk_argc",
			Value: getVFSCapsFromDiskArgCount(p.kernelVersion),
		},
		manager.ConstantEditor{
			Name:  "ovl_path_in_ovl_inode",
			Value: getOvlPathInOvlInode(p.kernelVersion),
		},
		manager.ConstantEditor{
			Name:  "getattr2",
			Value: getAttr2(p.kernelVersion),
		},
		manager.ConstantEditor{
			Name:  "vfs_unlink_dentry_position",
			Value: mount.GetVFSLinkDentryPosition(p.kernelVersion),
		},
		manager.ConstantEditor{
			Name:  "vfs_mkdir_dentry_position",
			Value: mount.GetVFSMKDirDentryPosition(p.kernelVersion),
		},
		manager.ConstantEditor{
			Name:  "vfs_setxattr_dentry_position",
			Value: mount.GetVFSSetxattrDentryPosition(p.kernelVersion),
		},
		manager.ConstantEditor{
			Name:  "vfs_removexattr_dentry_position",
			Value: mount.GetVFSRemovexattrDentryPosition(p.kernelVersion),
		},
		manager.ConstantEditor{
			Name:  "vfs_rename_input_type",
			Value: getVFSRenameRegisterArgsOrStruct(p.kernelVersion),
		},
		manager.ConstantEditor{
			Name:  "check_helper_call_input",
			Value: getCheckHelperCallInputType(p.kernelVersion),
		},
		manager.ConstantEditor{
			Name:  "cgroup_activity_dumps_enabled",
			Value: utils.BoolTouint64(p.config.RuntimeSecurity.ActivityDumpEnabled && areCGroupADsEnabled),
		},
		manager.ConstantEditor{
			Name:  "net_struct_type",
			Value: getNetStructType(p.kernelVersion),
		},
		manager.ConstantEditor{
			Name:  "syscall_monitor_event_period",
			Value: uint64(p.config.RuntimeSecurity.ActivityDumpSyscallMonitorPeriod.Nanoseconds()),
		},
		manager.ConstantEditor{
			Name:  "network_monitor_period",
			Value: uint64(p.config.Probe.NetworkFlowMonitorPeriod.Nanoseconds()),
		},
		manager.ConstantEditor{
			Name:  "is_sk_storage_supported",
			Value: utils.BoolTouint64(p.isSKStorageSupported()),
		},
		manager.ConstantEditor{
			Name:  "is_network_flow_monitor_enabled",
			Value: utils.BoolTouint64(p.config.Probe.NetworkFlowMonitorEnabled),
		},
		manager.ConstantEditor{
			Name:  "is_span_tracking_enabled",
			Value: utils.BoolTouint64(p.config.Probe.SpanTrackingEnabled),
		},
		manager.ConstantEditor{
			Name:  "has_task_pt_regs_helper",
			Value: utils.BoolTouint64(hasTaskPtRegsHelper()),
		},
		manager.ConstantEditor{
			Name:  "send_signal",
			Value: utils.BoolTouint64(p.kernelVersion.SupportBPFSendSignal()),
		},
		manager.ConstantEditor{
			Name:  "anomaly_syscalls",
			Value: utils.BoolTouint64(slices.Contains(p.config.RuntimeSecurity.AnomalyDetectionEventTypes, model.SyscallsEventType)),
		},
		manager.ConstantEditor{
			Name:  "syscall_monitor_enabled",
			Value: utils.BoolTouint64(p.isSyscallMonitorEnabled()),
		},
		manager.ConstantEditor{
			Name:  "raw_syscall_kill_enabled",
			Value: utils.BoolTouint64(p.config.RuntimeSecurity.EnforcementEnabled && p.config.RuntimeSecurity.EnforcementRawSyscallEnabled),
		},
		manager.ConstantEditor{
			Name:  "monitor_syscalls_map_enabled",
			Value: utils.BoolTouint64(p.probe.Opts.SyscallsMonitorEnabled),
		},
		manager.ConstantEditor{
			Name:  "capture_all_errors_enabled",
			Value: utils.BoolTouint64(p.config.RuntimeSecurity.CaptureAllSyscallErrorsEnabled),
		},
		manager.ConstantEditor{
			Name:  "dns_port",
			Value: uint64(utils.HostToNetworkShort(p.probe.Opts.DNSPort)),
		},
		manager.ConstantEditor{
			Name:  "use_ring_buffer",
			Value: utils.BoolTouint64(p.useRingBuffers),
		},
		manager.ConstantEditor{
			Name:  "use_syscall_task_storage",
			Value: utils.BoolTouint64(p.useSyscallTaskStorage),
		},
		manager.ConstantEditor{
			Name: "fentry_func_argc",
			ValueCallback: func(prog *lib.ProgramSpec) interface{} {
				// use a separate function to make sure we always return a uint64
				return getFuncArgCount(prog)
			},
		},
		manager.ConstantEditor{
			Name:  "tracing_helpers_in_cgroup_sysctl",
			Value: utils.BoolTouint64(p.kernelVersion.HasTracingHelpersInCgroupSysctlPrograms()),
		},
		manager.ConstantEditor{
			Name:  "raw_packet_filter",
			Value: utils.BoolTouint64(p.config.Probe.NetworkRawPacketFilter != "none"),
		},
		manager.ConstantEditor{
			Name:  "sched_cls_has_current_pid_tgid_helper",
			Value: utils.BoolTouint64(p.kernelVersion.HasBpfGetCurrentPidTgidForSchedCLS()),
		},
		manager.ConstantEditor{
			Name:  "sk_lookup_pid_enabled",
			Value: utils.BoolTouint64(p.config.Probe.NetworkSkLookupPidResolutionEnabled),
		},
		manager.ConstantEditor{
			Name:  "sched_cls_has_current_cgroup_id_helper",
			Value: utils.BoolTouint64(p.kernelVersion.HasBpfGetCurrentCgroupIDForSchedCLS()),
		},
		manager.ConstantEditor{
			Name:  "has_current_cgroup_id_helper",
			Value: utils.BoolTouint64(p.kernelVersion.HasBpfGetCurrentCgroupID()),
		},
		// https://github.com/torvalds/linux/commit/96c0a6a72d181a330db6dc9848ff2e6584b1aa5b
		manager.ConstantEditor{
			Name:  "is_cgroup_id_u64",
			Value: utils.BoolTouint64(p.kernelVersion.Code >= kernel.Kernel5_12),
		},
		manager.ConstantEditor{
			Name:  "is_pure_cgroupv2_available",
			Value: utils.BoolTouint64(utils.IsPureCGroupV2Available()),
		},
		manager.ConstantEditor{
			Name:  "event_sampling_open_enabled",
			Value: utils.BoolTouint64(p.config.RuntimeSecurity.EventSamplingEnabledFor(model.FileOpenEventType)),
		},
		manager.ConstantEditor{
			Name:  "sbom_open_usage_mask",
			Value: uint64(p.config.RuntimeSecurity.SBOMOpenUsageMask()),
		},
		manager.ConstantEditor{
			Name:  "event_sampling_open_rate",
			Value: uint64(p.config.RuntimeSecurity.EventSamplingOpenRate),
		},
		manager.ConstantEditor{
			Name:  "event_sampling_open_threshold",
			Value: uint64(p.config.RuntimeSecurity.EventSamplingOpenThreshold),
		},
		manager.ConstantEditor{
			Name:  "event_sampling_connect_enabled",
			Value: utils.BoolTouint64(p.config.RuntimeSecurity.EventSamplingEnabledFor(model.ConnectEventType)),
		},
		manager.ConstantEditor{
			Name:  "event_sampling_connect_rate",
			Value: uint64(p.config.RuntimeSecurity.EventSamplingConnectRate),
		},
		manager.ConstantEditor{
			Name:  "event_sampling_connect_threshold",
			Value: uint64(p.config.RuntimeSecurity.EventSamplingConnectThreshold),
		},
		manager.ConstantEditor{
			Name:  "event_sampling_bind_enabled",
			Value: utils.BoolTouint64(p.config.RuntimeSecurity.EventSamplingEnabledFor(model.BindEventType)),
		},
		manager.ConstantEditor{
			Name:  "event_sampling_bind_rate",
			Value: uint64(p.config.RuntimeSecurity.EventSamplingBindRate),
		},
		manager.ConstantEditor{
			Name:  "event_sampling_bind_threshold",
			Value: uint64(p.config.RuntimeSecurity.EventSamplingBindThreshold),
		},
		manager.ConstantEditor{
			Name:  "sample_refresh_period_ns",
			Value: utils.BoolTouint64(p.config.RuntimeSecurity.SecurityProfileV2Enabled) * uint64(p.config.RuntimeSecurity.SecurityProfileSampleRefreshPeriod.Nanoseconds()),
		},
		manager.ConstantEditor{
			Name:  "syscall_usage_max_events_per_tick",
			Value: uint64(p.config.RuntimeSecurity.SecurityProfileV2MaxSyscallsEventsPerSecond),
		},
		manager.ConstantEditor{
			Name:  "sample_entry_ttl_ns",
			Value: utils.BoolTouint64(p.config.RuntimeSecurity.SecurityProfileV2Enabled) * uint64(p.config.RuntimeSecurity.SecurityProfileNodeEvictionTimeout.Nanoseconds()),
		},
		manager.ConstantEditor{
			Name:  "dynamic_sampling_enabled",
			Value: utils.BoolTouint64(p.config.RuntimeSecurity.EventSamplingDynamicEnabled),
		},
		manager.ConstantEditor{
			Name:  "security_profile_v2_enabled",
			Value: utils.BoolTouint64(p.config.RuntimeSecurity.SecurityProfileV2Enabled),
		},
		manager.ConstantEditor{
			Name: "ring_buffer_size",
			Value: func() uint64 {
				if p.config.Probe.EventStreamBufferSize != 0 {
					return uint64(p.config.Probe.EventStreamBufferSize)
				}
				return uint64(probes.ComputeDefaultEventsRingBufferSize())
			}(),
		},
		manager.ConstantEditor{
			Name:  "capabilities_monitoring_enabled",
			Value: utils.BoolTouint64(p.config.Probe.CapabilitiesMonitoringEnabled),
		},
		manager.ConstantEditor{
			Name:  "capabilities_monitoring_period",
			Value: uint64(p.config.Probe.CapabilitiesMonitoringPeriod.Nanoseconds()),
		},
	)

	if p.kernelVersion.HavePIDLinkStruct() {
		p.managerOptions.ConstantEditors = append(p.managerOptions.ConstantEditors,
			manager.ConstantEditor{
				Name:  "kernel_has_pid_link_struct",
				Value: utils.BoolTouint64(true),
			},
		)
	}

	if p.kernelVersion.HaveLegacyPipeInodeInfoStruct() {
		p.managerOptions.ConstantEditors = append(p.managerOptions.ConstantEditors,
			manager.ConstantEditor{
				Name:  "kernel_has_legacy_pipe_inode_info",
				Value: utils.BoolTouint64(true),
			},
		)
	}

	// mostly used for testing purpose
	if p.isRuntimeDiscarded {
		p.managerOptions.ConstantEditors = append(p.managerOptions.ConstantEditors, manager.ConstantEditor{
			Name:  "runtime_discarded",
			Value: uint64(1),
		})
	}
}

// hasTaskPtRegsHelper reports whether the running kernel can resolve a task's
// entry pt_regs from eBPF.
func hasTaskPtRegsHelper() bool {
	for _, fn := range []asm.BuiltinFunc{asm.FnGetCurrentTaskBtf, asm.FnTaskPtRegs} {
		if err := features.HaveProgramHelper(lib.Kprobe, fn); err != nil {
			seclog.Debugf("%s unavailable, Go pprof labels will not use the g register: %v", fn, err)
			return false
		}
	}
	return true
}

func (p *EBPFProbe) isSKStorageSupported() bool {
	if !p.config.Probe.NetworkFlowMonitorSKStorageEnabled {
		return false
	}

	// BPF_SK_STORAGE is not supported for kprobes
	if !p.useFentry {
		return false
	}

	return p.kernelVersion.HasSKStorageInTracingPrograms()
}

// IsSkLookupPidResolutionSupported reports whether the TC classifiers can resolve packet pids via
// bpf_sk_lookup + sk-local storage (populated by the cgroup/socket hooks) instead of the
// flow_pid map. Requires cgroup v2, the cgroup socket hooks, and bpf_sk_lookup / sk-local storage.
func (p *EBPFProbe) IsSkLookupPidResolutionSupported() bool {
	// the cgroup/sock_create hook that populates sk_storage_pid is attached at the cgroup v2 mount point
	if len(p.cgroup2MountPath) == 0 || !p.kernelVersion.HasBpfGetSocketCookieForCgroupSocket() {
		return false
	}

	return p.kernelVersion.HasSkLookupForSchedCLS() &&
		p.kernelVersion.HasSKStorageInSchedCLS() &&
		p.kernelVersion.HasSKStorageInCgroupSock()
}

// initManagerOptionsMaps initializes the eBPF manager map spec editors and map reader startup
func (p *EBPFProbe) initManagerOptionsMapSpecEditors() {
	opts := probes.MapSpecEditorOpts{
		TracedCgroupSize:              p.config.RuntimeSecurity.ActivityDumpTracedCgroupsCount,
		UseRingBuffers:                p.useRingBuffers,
		UseMmapableMaps:               p.useMmapableMaps,
		UseSyscallTaskStorage:         p.useSyscallTaskStorage,
		RingBufferSize:                uint32(p.config.Probe.EventStreamBufferSize),
		PathResolutionEnabled:         p.probe.Opts.PathResolutionEnabled,
		SecurityProfileMaxCount:       p.config.RuntimeSecurity.SecurityProfileMaxCount,
		NetworkFlowMonitorEnabled:     p.config.Probe.NetworkFlowMonitorEnabled,
		NetworkSkStorageEnabled:       p.isSKStorageSupported(),
		NetworkSkLookupPidEnabled:     p.config.Probe.NetworkSkLookupPidResolutionEnabled,
		SpanTrackMaxCount:             1,
		CapabilitiesMonitoringEnabled: p.config.Probe.CapabilitiesMonitoringEnabled,
		CgroupSocketEnabled:           p.kernelVersion.HasBpfGetSocketCookieForCgroupSocket(),
		SecurityProfileSyscallAnomaly: slices.Contains(p.config.RuntimeSecurity.AnomalyDetectionEventTypes, model.SyscallsEventType),
		EventSamplingOpenEnabled:      p.config.RuntimeSecurity.EventSamplingEnabledFor(model.FileOpenEventType),
		EventSamplingBindEnabled:      p.config.RuntimeSecurity.EventSamplingEnabledFor(model.BindEventType),
		EventSamplingConnectEnabled:   p.config.RuntimeSecurity.EventSamplingEnabledFor(model.ConnectEventType),
		EventSamplingSyscallsEnabled:  p.config.RuntimeSecurity.SecurityProfileV2EnabledFor(model.SyscallsEventType),
		BasenameApproversSize:         p.config.Probe.BasenameApproversSize,
	}

	if p.config.Probe.SpanTrackingEnabled {
		opts.SpanTrackMaxCount = p.config.Probe.SpanTrackingCacheSize
	}

	p.managerOptions.MapSpecEditors = probes.AllMapSpecEditors(p.numCPU, opts, p.kernelVersion)

	if p.useRingBuffers {
		p.managerOptions.SkipRingbufferReaderStartup = map[string]bool{
			eventstream.EventStreamMap: true,
		}
	} else {
		p.managerOptions.SkipPerfMapReaderStartup = map[string]bool{
			eventstream.EventStreamMap: true,
		}
	}
}

// initManagerOptionsExcludedFunctions initializes the excluded functions of the eBPF manager
func (p *EBPFProbe) initManagerOptionsExcludedFunctions() error {
	if !p.config.Probe.ERPCDentryResolutionEnabled || p.useMmapableMaps {
		// exclude the programs that use the bpf_probe_write_user helper
		p.managerOptions.ExcludedFunctions = probes.AllBPFProbeWriteUserProgramFunctions()
	}

	// prevent some TC classifiers from loading
	if !p.config.Probe.NetworkEnabled {
		p.managerOptions.ExcludedFunctions = append(p.managerOptions.ExcludedFunctions, probes.GetAllTCProgramFunctions()...)
		p.managerOptions.ExcludedFunctions = append(p.managerOptions.ExcludedFunctions, probes.GetAllSocketProgramFunctions()...)
	} else if !p.config.Probe.NetworkRawPacketEnabled {
		p.managerOptions.ExcludedFunctions = append(p.managerOptions.ExcludedFunctions, probes.GetRawPacketTCProgramFunctions()...)
	}

	if !p.kernelVersion.HasBpfGetSocketCookieForCgroupSocket() {
		p.managerOptions.ExcludedFunctions = append(p.managerOptions.ExcludedFunctions, probes.GetAllSocketProgramFunctions()...)
	}

	// prevent some tal calls from loading
	if !p.config.Probe.NetworkFlowMonitorEnabled {
		p.managerOptions.ExcludedFunctions = append(p.managerOptions.ExcludedFunctions, probes.GetAllFlushNetworkStatsTaillCallFunctions()...)
	}

	// prevent some helpers from loading
	if !p.kernelVersion.HasBPFForEachMapElemHelper() {
		p.managerOptions.ExcludedFunctions = append(p.managerOptions.ExcludedFunctions, probes.AllBPFForEachMapElemProgramFunctions()...)
	}

	if p.useFentry {
		afBasedExcluder, err := newAvailableFunctionsBasedExcluder()
		if err != nil {
			return err
		}

		p.managerOptions.AdditionalExcludedFunctionCollector = afBasedExcluder
	}

	if !(p.config.RuntimeSecurity.SysCtlEnabled && p.config.RuntimeSecurity.SysCtlEBPFEnabled) {
		p.managerOptions.ExcludedFunctions = append(p.managerOptions.ExcludedFunctions, probes.SysCtlProbeFunctionName)
	}

	if !p.config.Probe.CapabilitiesMonitoringEnabled {
		p.managerOptions.ExcludedFunctions = append(p.managerOptions.ExcludedFunctions, probes.GetCapabilitiesMonitoringProgramFunctions()...)
	}

	if !p.config.RuntimeSecurity.SecurityProfileV2EnabledFor(model.SyscallsEventType) {
		p.managerOptions.ExcludedFunctions = append(p.managerOptions.ExcludedFunctions, probes.SyscallUsageFunctionNames()...)
	}

	// on kernel before 4.15, you can only attach one eBPF program per tracepoint
	// to prevent conflicts with other eBPF using programs, we exclude our sched_process_fork tracepoint program
	// and use the get_task_pid kretprobe fallback instead
	if p.kernelVersion.Code < kernel.Kernel4_15 {
		p.managerOptions.ExcludedFunctions = append(p.managerOptions.ExcludedFunctions, probes.SchedProcessForkTracepointName)
	}

	return nil
}

// initManagerOptionsActivatedProbes initializes the eBPF manager activated probes options
func (p *EBPFProbe) initManagerOptionsActivatedProbes() {
	// Attach raw_syscalls tracepoints once when any consumer needs them.
	if p.isSyscallMonitorEnabled() {
		p.managerOptions.ActivatedProbes = append(p.managerOptions.ActivatedProbes, probes.SyscallMonitorSelectors()...)
	}
	if p.config.RuntimeSecurity.SecurityProfileV2EnabledFor(model.SyscallsEventType) {
		p.managerOptions.ActivatedProbes = append(p.managerOptions.ActivatedProbes, probes.SyscallUsageSelectors()...)
	}
	p.managerOptions.ActivatedProbes = append(p.managerOptions.ActivatedProbes, probes.SnapshotSelectors(p.useFentry)...)

	if p.config.Probe.CapabilitiesMonitoringEnabled {
		p.managerOptions.ActivatedProbes = append(p.managerOptions.ActivatedProbes, probes.GetCapabilitiesMonitoringSelectors()...)
	}
}

// initManagerOptions initializes the eBPF manager options
func (p *EBPFProbe) initManagerOptions() error {
	p.managerOptions = ebpf.NewDefaultOptions()
	p.managerOptions.DefaultKProbeMaxActive = p.config.Probe.EventStreamKretprobeMaxActive
	p.initManagerOptionsActivatedProbes()
	p.initManagerOptionsConstants()
	p.initManagerOptionsTailCalls()
	p.initManagerOptionsMapSpecEditors()
	return p.initManagerOptionsExcludedFunctions()
}

// NewEBPFProbe instantiates a new runtime security agent probe
func NewEBPFProbe(probe *Probe, config *config.Config, hostname string, opts Opts) (*EBPFProbe, error) {
	// kernels < 5.11 account BPF memory against RLIMIT_MEMLOCK; the kernel
	// feature checks below fail with EPERM unless the limit is raised, and
	// CWS would then report those features as unsupported
	if err := rlimit.RemoveMemlock(); err != nil {
		seclog.Warnf("failed to remove the memlock limit: %v", err)
	}

	nerpc, err := erpc.NewERPC()
	if err != nil {
		return nil, err
	}

	onDemandRate := rate.Inf
	onDemandBurst := 0 // if rate is infinite, burst is not used
	if config.RuntimeSecurity.OnDemandRateLimiterEnabled {
		onDemandRate = MaxOnDemandEventsPerSecond
		onDemandBurst = MaxOnDemandEventsPerSecond
	}

	ctx, cancelFnc := context.WithCancel(context.Background())

	var dnsRequests *dns.RequestTracker
	if config.RuntimeSecurity.SecurityProfileV2Enabled {
		if dnsRequests, err = dns.NewRequestTracker(); err != nil {
			cancelFnc()
			return nil, fmt.Errorf("couldn't create the DNS request tracker: %w", err)
		}
	}

	p := &EBPFProbe{
		probe:                probe,
		config:               config,
		opts:                 opts,
		statsdClient:         opts.StatsdClient,
		discarderRateLimiter: rate.NewLimiter(rate.Every(time.Second/5), 100),
		kfilters:             make(map[eval.EventType]kfilters.KFilters),
		Erpc:                 nerpc,
		erpcRequest:          erpc.NewERPCRequest(0),
		isRuntimeDiscarded:   !probe.Opts.DontDiscardRuntime,
		ctx:                  ctx,
		cancelFnc:            cancelFnc,
		onDemandRateLimiter:  rate.NewLimiter(onDemandRate, onDemandBurst),
		replayEventsState:    atomic.NewBool(false),
		replaySysCtl:         atomic.NewBool(false),
		dnsLayer:             new(layers.DNS),
		dnsRequests:          dnsRequests,
		hostname:             hostname,
		BPFFilterTruncated:   atomic.NewUint64(0),
		MetricNameTruncated:  atomic.NewUint64(0),
		activeRemediations:   make(map[string]*Remediation),
		pid:                  utils.Getpid(),
		dropActionRuleIDs:    make(map[uint32]string),

		capabilitiesExecutableMismatch: atomic.NewUint64(0),
	}

	p.onNewPCE = func(pce *model.ProcessCacheEntry, err error) {
		if e := p.newRelatedProcessEvent(pce, err); e != nil {
			p.relatedEvents = append(p.relatedEvents, e)
		}
	}
	p.onCgroupUpdate = func(pce *model.ProcessCacheEntry) {
		p.relatedEvents = append(p.relatedEvents, p.newRelatedCGroupWriteEvent(pce))
	}

	if err := p.detectKernelVersion(); err != nil {
		// we need the kernel version to start, fail if we can't get it
		return nil, err
	}

	p.initCgroup2MountPath()

	// read through the host procfs, so that it's the host's PID 1 even when the agent runs in a container
	if p.hostMntNS, err = utils.NewNSPathFromPid(1, utils.MntNsType).GetNSID(); err != nil {
		seclog.Warnf("failed to resolve the host mount namespace, setns.mntns_host won't be reported: %v", err)
	}
	p.kernelTracksCGroupID = utils.IsPureCGroupV2Available() && p.kernelVersion.HasBpfGetCurrentCgroupID()

	if err := p.sanityChecks(); err != nil {
		return nil, err
	}

	if err := p.VerifyOSVersion(); err != nil {
		seclog.Warnf("the current kernel isn't officially supported, some features might not work properly: %v", err)
	}

	if err := p.VerifyEnvironment(); err != nil {
		seclog.Warnf("the current environment may be misconfigured: %v", err)
	}

	p.selectFentryMode()
	p.selectRingBuffersMode()
	p.selectSyscallTaskStorageMode()
	p.useMmapableMaps = p.kernelVersion.HaveMmapableMaps()

	p.Manager = ebpf.NewRuntimeSecurityManager(p.useRingBuffers, p.useSyscallTaskStorage)

	p.supportsBPFSendSignal = p.kernelVersion.SupportBPFSendSignal()

	p.monitors = NewEBPFMonitors(p)

	p.numCPU, err = utils.NumCPU()
	if err != nil {
		return nil, fmt.Errorf("failed to parse CPU count: %w", err)
	}

	p.numPossibleCPUs, err = lib.PossibleCPU()
	if err != nil {
		return nil, fmt.Errorf("failed to parse possible CPU count: %w", err)
	}

	p.constantOffsets, err = p.getOffsetConstants()
	if err != nil {
		seclog.Warnf("constant fetcher failed: %v", err)
		return nil, err
	}

	// without these offsets, capability checks made under overridden or foreign credentials pass for the task's own
	if p.config.Probe.CapabilitiesMonitoringEnabled && (!p.constantOffsets.IsPresent(constantfetch.OffsetNameTaskStructCred) || !p.constantOffsets.IsPresent(constantfetch.OffsetNameTaskStructRealCred)) {
		seclog.Warnf("The capabilities monitoring feature of CWS requires the task_struct cred and real_cred offsets, setting event_monitoring_config.capabilities_monitoring.enabled to false")
		p.config.Probe.CapabilitiesMonitoringEnabled = false
	}

	resolversOpts := resolvers.Opts{
		PathResolutionEnabled:    probe.Opts.PathResolutionEnabled,
		EnvVarsResolutionEnabled: probe.Opts.EnvsVarResolutionEnabled,
		Tagger:                   probe.Opts.Tagger,
		UseRingBuffer:            p.useRingBuffers,
		TTYFallbackEnabled:       probe.Opts.TTYFallbackEnabled,
		WorkloadMeta:             opts.WorkloadMeta,
	}

	p.Resolvers, err = resolvers.NewEBPFResolvers(config, p.Manager.Get(), probe.StatsdClient, probe.scrubber, p.Erpc, resolversOpts)
	if err != nil {
		return nil, err
	}

	// Create the process killer with the CGroupResolver for container scope support
	pkos := NewProcessKillerOS(func(pid, sig uint32) error {
		if p.supportsBPFSendSignal {
			err := p.killListMap.Put(uint32(pid), uint32(sig))
			if err != nil {
				seclog.Warnf("failed to kill process with eBPF %d: %s", pid, err)
				return err
			}
		}
		return nil
	}, p.Resolvers.CGroupResolver, config.RuntimeSecurity.EnforcementCgroupKillEnabled)
	processKiller, err := NewProcessKiller(config, pkos)
	if err != nil {
		return nil, err
	}
	p.processKiller = processKiller

	p.fileHasher = NewFileHasher(config, p.Resolvers.HashResolver)

	if config.RuntimeSecurity.OnDemandEnabled {
		p.onDemandManager = &OnDemandProbesManager{
			probe:   p,
			manager: p.Manager.Get(),
		}
	}

	fh, err := NewEBPFFieldHandlers(config, p.Resolvers, hostname, p.onDemandManager)
	if err != nil {
		return nil, err
	}
	p.fieldHandlers = fh

	p.eventPool = ddsync.NewTypedPool(func() *model.Event {
		return newEBPFEvent(p.fieldHandlers)
	})

	if p.useRingBuffers {
		p.eventStream = ringbuffer.New(p.ctx, p.handleEvent, probe.StatsdClient)
	} else {
		p.eventStream, err = reorderer.NewOrderedPerfMap(p.ctx, p.handleEvent, probe.StatsdClient)
		if err != nil {
			return nil, err
		}
	}

	p.event = p.NewEvent()

	// be sure to zero the probe event before everything else
	p.zeroEvent()

	return p, nil
}

func getFuncArgCount(prog *lib.ProgramSpec) uint64 {
	if !strings.HasPrefix(prog.SectionName, "fexit/") {
		return 0 // this value should never be used
	}

	argc, err := constantfetch.GetBTFFunctionArgCount(prog.AttachTo)
	if err != nil {
		seclog.Errorf("failed to get function argument count for %s: %v", prog.AttachTo, err)
		return 0
	}

	return uint64(argc)
}

// GetProfileManager returns the V1 security profile manager.
func (p *EBPFProbe) GetProfileManager() securityprofile.ProfileManager {
	return p.profileManager
}

const (
	netStructHasProcINum uint64 = 0
	netStructHasNS       uint64 = 1
)

// getNetStructType returns whether the net structure has a namespace attribute
func getNetStructType(kv *kernel.Version) uint64 {
	if kv.IsRH7Kernel() {
		return netStructHasProcINum
	}
	return netStructHasNS
}

const (
	doForkListInput uint64 = iota
	doForkStructInput
)

func getAttr2(kernelVersion *kernel.Version) uint64 {
	if kernelVersion.IsRH7Kernel() {
		return 1
	}
	return 0
}

// getDoForkInput returns the expected input type of _do_fork, do_fork and kernel_clone
func getDoForkInput(kernelVersion *kernel.Version) uint64 {
	if kernelVersion.Code != 0 && kernelVersion.Code >= kernel.Kernel5_3 {
		return doForkStructInput
	}
	return doForkListInput
}

func getDoDentryOpenWithoutInode(kernelversion *kernel.Version) uint64 {
	if kernelversion.Code != 0 && kernelversion.Code >= kernel.Kernel6_10 {
		return 1
	}
	return 0
}

// getDoTruncateHasIdmapArg reports whether do_truncate takes an idmap/user_namespace first argument,
// which shifts the filp argument from the 4th to the 5th position. This is do_truncate-specific: the
// idmapped-mounts series added it in 5.12, independently of when other hooks gained an idmap argument.
func getDoTruncateHasIdmapArg(kernelVersion *kernel.Version) uint64 {
	// do_truncate is an exported symbol, so prefer its actual BTF prototype: the legacy signature has
	// 4 arguments (dentry, length, time_attrs, filp) while the idmapped one has 5
	if count, err := constantfetch.GetBTFFunctionArgCount("do_truncate"); err == nil {
		if count >= 5 {
			return 1
		}
		return 0
	}

	if kernelVersion.Code != 0 && kernelVersion.Code >= kernel.Kernel5_12 {
		return 1
	}
	return 0
}

func getVFSCapsFromDiskArgCount(kernelVersion *kernel.Version) uint64 {
	count, _ := constantfetch.GetBTFFunctionArgCount("get_vfs_caps_from_disk")
	return vfsCapsFromDiskArgCount(kernelVersion, count)
}

func vfsCapsFromDiskArgCount(kernelVersion *kernel.Version, btfArgCount int) uint64 {
	// Keep the minimum supported release gate separate from prototype and
	// structure-layout detection. The latter uses the constant fetchers' field offsets.
	if kernelVersion.Code < kernel.Kernel4_14 {
		return 0
	}

	// Prefer the real prototype to account for idmapped-mount backports.
	if btfArgCount != 0 {
		if btfArgCount == 2 || btfArgCount == 3 {
			return uint64(btfArgCount)
		}
		return 0
	}
	if kernelVersion.Code >= kernel.Kernel5_12 {
		return 3
	}
	return 2
}

func getExitItimersTakesTaskStruct(kernelVersion *kernel.Version) uint64 {
	// prefer the actual BTF prototype, as the exit_itimers(struct task_struct *) signature was
	// backported to stable kernels (e.g. 5.10.y, 5.15.y) below the 5.19 mainline cut-off
	if val, err := constantfetch.GetExitItimersTakesTaskStructWithBtf(); err == nil {
		if val {
			return 1
		}
		return 0
	}

	if kernelVersion.Code != 0 && kernelVersion.Code >= kernel.Kernel5_19 {
		return 1
	}
	return 0
}

func getHasUsernamespaceFirstArg(kernelVersion *kernel.Version) uint64 {
	if val, err := constantfetch.GetHasUsernamespaceFirstArgWithBtf(); err == nil {
		if val {
			return 1
		}
		return 0
	}

	switch {
	case kernelVersion.Code != 0 && kernelVersion.Code >= kernel.Kernel6_0:
		return 1
	case kernelVersion.IsInRangeCloseOpen(kernel.Kernel5_14, kernel.Kernel5_15) && kernelVersion.IsRH9_3Kernel():
		return 1
	default:
		return 0
	}
}

func getVFSRenameRegisterArgsOrStruct(kernelVersion *kernel.Version) uint64 {
	if val, err := constantfetch.GetHasVFSRenameStructArgs(); err == nil {
		if val {
			return 2
		}
		return 1
	}

	if kernelVersion.Code >= kernel.Kernel5_12 {
		return 2
	}
	if kernelVersion.IsInRangeCloseOpen(kernel.Kernel5_10, kernel.Kernel5_11) && kernelVersion.Code.Patch() >= 220 {
		return 2
	}

	return 1
}

func getOvlPathInOvlInode(kernelVersion *kernel.Version) uint64 {
	// https://github.com/torvalds/linux/commit/0af950f57fefabab628f1963af881e6b9bfe7f38
	if kernelVersion.Code != 0 && kernelVersion.Code >= kernel.Kernel6_5 {
		return 2
	}

	if kernelVersion.IsInRangeCloseOpen(kernel.Kernel5_14, kernel.Kernel5_15) && kernelVersion.IsRH9_4Kernel() {
		return 2
	}

	// https://github.com/torvalds/linux/commit/ffa5723c6d259b3191f851a50a98d0352b345b39
	// changes a bit how the lower dentry/inode is stored in `ovl_inode`. To check if we
	// are in this configuration we first probe the kernel version, then we check for the
	// presence of the function introduced in the same patch.
	const patchSentinel = "ovl_i_path_real"

	if kernelVersion.Code != 0 && kernelVersion.Code >= kernel.Kernel5_19 {
		return 1
	}

	check, err := ksyms.VerifyKernelFuncs(patchSentinel)
	if err != nil {
		return 0
	}

	// VerifyKernelFuncs returns the missing functions
	if _, ok := check[patchSentinel]; !ok {
		return 1
	}

	return 0
}

// getCGroupWriteConstants returns the value of the constant used to determine how cgroups should be captured in kernel
// space
func getCGroupWriteConstants() manager.ConstantEditor {
	cgroupWriteConst := uint64(1)
	kv, err := kernel.NewKernelVersion()
	if err == nil {
		if kv.IsRH7Kernel() {
			cgroupWriteConst = 2
		}
	}

	return manager.ConstantEditor{
		Name:  "cgroup_write_type",
		Value: cgroupWriteConst,
	}
}

// getOffsetConstants returns the offsets and struct sizes constants
func (p *EBPFProbe) getOffsetConstants() (*constantfetch.ConstantFetcherStatus, error) {
	constantFetcher := constantfetch.ComposeConstantFetchers(constantfetch.GetAvailableConstantFetchers(p.config.Probe, p.kernelVersion))
	AppendProbeRequestsToFetcher(constantFetcher, p.kernelVersion)
	return constantFetcher.FinishAndGetStatus()
}

// GetConstantFetcherStatus returns the status of the constant fetcher associated with this probe
func (p *EBPFProbe) GetConstantFetcherStatus() *constantfetch.ConstantFetcherStatus {
	return p.constantOffsets
}

func appendOffsetofRequest(constantFetcher constantfetch.ConstantFetcher, name string, structName string, memberName string) {
	constantFetcher.AppendOffsetofRequestWithFallbacks(name, constantfetch.TypeFieldPair{
		TypeName:  structName,
		FieldName: memberName,
	})
}

// AppendProbeRequestsToFetcher returns the offsets and struct sizes constants, from a constant fetcher
func AppendProbeRequestsToFetcher(constantFetcher constantfetch.ConstantFetcher, kv *kernel.Version) {
	constantFetcher.AppendSizeofRequest(constantfetch.SizeOfInode, "struct inode")
	appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameSuperBlockStructSFlags, "struct super_block", "s_flags")
	appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameSuperBlockStructSMagic, "struct super_block", "s_magic")
	appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameDentryStructDSB, "struct dentry", "d_sb")
	appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameSignalStructLive, "struct signal_struct", "live")
	appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameSignalStructGroupExitCode, "struct signal_struct", "group_exit_code")
	appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameSignalStructFlags, "struct signal_struct", "flags")
	appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameSignalStructStructTTY, "struct signal_struct", "tty")
	appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameTTYStructStructName, "struct tty_struct", "name")
	// since kernel 5.19, exit_itimers takes a struct task_struct* so we need the offset of its signal field
	appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameTaskStructSignal, "struct task_struct", "signal")
	// since kernel 6.13, override_creds/revert_creds are inlined; we detect credential overrides by
	// comparing task_struct->cred and task_struct->real_cred in the capabilities hooks
	appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameTaskStructCred, "struct task_struct", "cred")
	appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameTaskStructRealCred, "struct task_struct", "real_cred")
	appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameCredStructUID, "struct cred", "uid")
	appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameCredStructCapInheritable, "struct cred", "cap_inheritable")
	appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameCPUVFSCapDataStructPermitted, "struct cpu_vfs_cap_data", "permitted")
	appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameCPUVFSCapDataStructInheritable, "struct cpu_vfs_cap_data", "inheritable")
	appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameLinuxBinprmP, "struct linux_binprm", "p")
	appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameLinuxBinprmArgc, "struct linux_binprm", "argc")
	appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameLinuxBinprmEnvc, "struct linux_binprm", "envc")
	appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameLinuxBinprmStructFilename, "struct linux_binprm", "filename")
	appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameLinuxBinprmStructInterp, "struct linux_binprm", "interp")
	appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameVMAreaStructFlags, "struct vm_area_struct", "vm_flags")
	appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameVMAreaStructVMStart, "struct vm_area_struct", "vm_start")
	appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameVMAreaStructVMEnd, "struct vm_area_struct", "vm_end")
	appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameFileFinode, "struct file", "f_inode")
	appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameFileFpath, "struct file", "f_path")
	appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameDentryDSb, "struct dentry", "d_sb")
	appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameMountMntID, "struct mount", "mnt_id")
	appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameMountMntNs, "struct mount", "mnt_ns")
	appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameMountParent, "struct mount", "mnt_parent")
	appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameMountMountpoint, "struct mount", "mnt_mp")

	// setsockopt offsets
	appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameSocketType, "struct socket", "type")

	if kv.Code >= kernel.Kernel3_19 {
		appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameMntNamespaceNs, "struct mnt_namespace", "ns")
		appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameNsCommonInum, "struct ns_common", "inum")
	}

	appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameNsproxyMntNs, "struct nsproxy", "mnt_ns")
	appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameNsproxyNetNs, "struct nsproxy", "net_ns")

	// setns namespace IDs. They are read through struct ns_common, so on older kernels the pointers
	// to the namespaces are left unresolved as well, which makes the IDs report 0 instead of garbage
	if kv.Code >= kernel.Kernel3_19 {
		appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameTaskStructNsproxy, "struct task_struct", "nsproxy")
		appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameNsproxyPidNsForChildren, "struct nsproxy", "pid_ns_for_children")
		appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameNsproxyUtsNs, "struct nsproxy", "uts_ns")
		appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameNsproxyIpcNs, "struct nsproxy", "ipc_ns")
		appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameCredStructUserNs, "struct cred", "user_ns")
		appendOffsetofRequest(constantFetcher, constantfetch.OffsetNamePidNamespaceNs, "struct pid_namespace", "ns")
		appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameUtsNamespaceNs, "struct uts_namespace", "ns")
		appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameIpcNamespaceNs, "struct ipc_namespace", "ns")
		appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameUserNamespaceNs, "struct user_namespace", "ns")

		// cgroup (4.6) and time (5.6) namespaces were backported to older distro kernels (ubuntu 16.04
		// 4.4, sles 15.2 5.3), so they aren't gated on the upstream version: BTF/BTFHub tells whether
		// they exist. They are optional constants: a kernel without them doesn't log an error
		appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameNsproxyCgroupNs, "struct nsproxy", "cgroup_ns")
		appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameCgroupNamespaceNs, "struct cgroup_namespace", "ns")
		appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameNsproxyTimeNs, "struct nsproxy", "time_ns")
		appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameTimeNamespaceNs, "struct time_namespace", "ns")
	}

	if kv.Code >= kernel.Kernel6_8 {
		appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameMountMntIDUnique, "struct mount", "mnt_id_unique")
	}

	if kv.Code >= kernel.Kernel5_3 {
		appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameKernelCloneArgsExitSignal, "struct kernel_clone_args", "exit_signal")
	}

	// inode time offsets
	// no runtime compilation for those, we expect them to default to 0 if not there and use the fallback
	// in the eBPF code itself in that case
	if kv.Code >= kernel.Kernel6_11 {
		appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameInodeCtimeSec, "struct inode", "i_ctime_sec")
		appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameInodeCtimeNsec, "struct inode", "i_ctime_nsec")
		appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameInodeMtimeSec, "struct inode", "i_mtime_sec")
		appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameInodeMtimeNsec, "struct inode", "i_mtime_nsec")
	}

	// rename offsets
	if kv.Code >= kernel.Kernel5_12 || (kv.IsInRangeCloseOpen(kernel.Kernel5_10, kernel.Kernel5_11) && kv.Code.Patch() >= 220) {
		appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameRenameStructOldDentry, "struct renamedata", "old_dentry")
		appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameRenameStructNewDentry, "struct renamedata", "new_dentry")
	}

	// bpf offsets
	appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameBPFMapStructID, "struct bpf_map", "id")
	if kv.Code != 0 && (kv.Code >= kernel.Kernel4_15 || kv.IsRH7Kernel()) {
		appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameBPFMapStructName, "struct bpf_map", "name")
	}
	appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameBPFMapStructMapType, "struct bpf_map", "map_type")
	appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameBPFProgAuxStructID, "struct bpf_prog_aux", "id")
	if kv.Code != 0 && (kv.Code >= kernel.Kernel4_15 || kv.IsRH7Kernel()) {
		appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameBPFProgAuxStructName, "struct bpf_prog_aux", "name")
	}
	appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameBPFProgStructTag, "struct bpf_prog", "tag")
	appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameBPFProgStructAux, "struct bpf_prog", "aux")
	appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameBPFProgStructType, "struct bpf_prog", "type")

	if kv.Code != 0 && (kv.Code > kernel.Kernel4_16 || kv.IsSuse12Kernel() || kv.IsSuse15Kernel()) {
		appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameBPFProgStructExpectedAttachType, "struct bpf_prog", "expected_attach_type")
	}
	// namespace nr offsets
	appendOffsetofRequest(constantFetcher, constantfetch.OffsetNamePIDStructLevel, "struct pid", "level")
	appendOffsetofRequest(constantFetcher, constantfetch.OffsetNamePIDStructNumbers, "struct pid", "numbers")
	constantFetcher.AppendSizeofRequest(constantfetch.SizeOfUPID, "struct upid")
	if kv.HavePIDLinkStruct() {
		appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameTaskStructPIDLink, "struct task_struct", "pids")
		appendOffsetofRequest(constantFetcher, constantfetch.OffsetNamePIDLinkStructPID, "struct pid_link", "pid")
	} else {
		appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameTaskStructPID, "struct task_struct", "thread_pid")
	}
	appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameTaskStructRealParent, "struct task_struct", "real_parent")
	appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameTaskStructTGID, "struct task_struct", "tgid")

	if kv.Code >= kernel.Kernel4_7 {
		appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameTaskStructThread, "struct task_struct", "thread")
		// The field holding the TLS thread pointer is arch-exclusive, so only one
		// of these resolves on any given kernel: fsbase on x86_64, uw.tp_value on
		// arm64 (tp_value is the first member of uw, so uw's offset is tp_value's).
		constantFetcher.AppendOffsetofRequestWithFallbacks(constantfetch.OffsetNameThreadStructTp,
			constantfetch.TypeFieldPair{TypeName: "struct thread_struct", FieldName: "fsbase"},
			constantfetch.TypeFieldPair{TypeName: "struct thread_struct", FieldName: "uw"},
			constantfetch.TypeFieldPair{TypeName: "struct thread_struct", FieldName: "tp_value"},
		)
	}

	// splice event
	constantFetcher.AppendSizeofRequest(constantfetch.SizeOfPipeBuffer, "struct pipe_buffer")
	appendOffsetofRequest(constantFetcher, constantfetch.OffsetNamePipeInodeInfoStructBufs, "struct pipe_inode_info", "bufs")
	appendOffsetofRequest(constantFetcher, constantfetch.OffsetNamePipeBufferStructFlags, "struct pipe_buffer", "flags")
	if kv.HaveLegacyPipeInodeInfoStruct() {
		appendOffsetofRequest(constantFetcher, constantfetch.OffsetNamePipeInodeInfoStructNrbufs, "struct pipe_inode_info", "nrbufs")
		appendOffsetofRequest(constantFetcher, constantfetch.OffsetNamePipeInodeInfoStructCurbuf, "struct pipe_inode_info", "curbuf")
		appendOffsetofRequest(constantFetcher, constantfetch.OffsetNamePipeInodeInfoStructBuffers, "struct pipe_inode_info", "buffers")
	} else {
		appendOffsetofRequest(constantFetcher, constantfetch.OffsetNamePipeInodeInfoStructHead, "struct pipe_inode_info", "head")
		appendOffsetofRequest(constantFetcher, constantfetch.OffsetNamePipeInodeInfoStructRingsize, "struct pipe_inode_info", "ring_size")
	}

	// network related constants
	appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameNetDeviceStructIfIndex, "struct net_device", "ifindex")
	appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameNetDeviceStructName, "struct net_device", "name")
	appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameDeviceStructNdNet, "struct net_device", "nd_net")
	appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameSockCommonStructSKCNet, "struct sock_common", "skc_net")
	appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameSockCommonStructSKCFamily, "struct sock_common", "skc_family")
	appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameFlowI4StructSADDR, "struct flowi4", "saddr")
	appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameFlowI4StructULI, "struct flowi4", "uli")
	appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameFlowI6StructSADDR, "struct flowi6", "saddr")
	appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameFlowI6StructULI, "struct flowi6", "uli")
	appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameSocketStructSK, "struct socket", "sk")
	appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameSockCommonStructSKCNum, "struct sock_common", "skc_num")
	appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameSockStructSKProtocol, "struct sock", "sk_protocol")
	appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameRtnlLinkOpsKind, "struct rtnl_link_ops", "kind")
	constantFetcher.AppendOffsetofRequestWithFallbacks(
		constantfetch.OffsetNameFlowI4StructProto,
		constantfetch.TypeFieldPair{
			TypeName:  "struct flowi4",
			FieldName: "flowi4_proto",
		},
		constantfetch.TypeFieldPair{
			TypeName:  "struct flowi_common",
			FieldName: "flowic_proto",
		},
	)
	constantFetcher.AppendOffsetofRequestWithFallbacks(
		constantfetch.OffsetNameFlowI6StructProto,
		constantfetch.TypeFieldPair{
			TypeName:  "struct flowi6",
			FieldName: "flowi6_proto",
		},
		constantfetch.TypeFieldPair{
			TypeName:  "struct flowi_common",
			FieldName: "flowic_proto",
		},
	)

	// Interpreter constants
	appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameLinuxBinprmStructFile, "struct linux_binprm", "file")

	if !kv.IsRH7Kernel() {
		appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameNFConnStructCTNet, "struct nf_conn", "ct_net")
		appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameNFConnStructTuplehash, "struct nf_conn", "tuplehash")
	}

	if getNetStructType(kv) == netStructHasProcINum {
		appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameNetStructProcInum, "struct net", "proc_inum")
	} else {
		appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameNetStructNS, "struct net", "ns")
	}

	// iouring
	if kv.Code != 0 && (kv.Code >= kernel.Kernel5_1) {
		appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameIoKiocbStructCtx, "struct io_kiocb", "ctx")
		appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameIoKiocbStructOpcode, "struct io_kiocb", "opcode")
	}

	// IORING_OP_SOCKET (struct io_socket) was added in 5.19
	if kv.Code != 0 && (kv.Code >= kernel.Kernel5_19) {
		appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameIoSocketStructDomain, "struct io_socket", "domain")
		appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameIoSocketStructType, "struct io_socket", "type")
		appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameIoSocketStructProtocol, "struct io_socket", "protocol")
	}

	// inode
	appendOffsetofRequest(constantFetcher, constantfetch.OffsetInodeIno, "struct inode", "i_ino")
	appendOffsetofRequest(constantFetcher, constantfetch.OffsetInodeMode, "struct inode", "i_mode")
	appendOffsetofRequest(constantFetcher, constantfetch.OffsetInodeUID, "struct inode", "i_uid")
	appendOffsetofRequest(constantFetcher, constantfetch.OffsetInodeGid, "struct inode", "i_gid")
	appendOffsetofRequest(constantFetcher, constantfetch.OffsetInodeNlink, "struct inode", "i_nlink")
	constantFetcher.AppendOffsetofRequestWithFallbacks(
		constantfetch.OffsetInodeMtime,
		constantfetch.TypeFieldPair{
			TypeName:  "struct inode",
			FieldName: "i_mtime",
		},
		constantfetch.TypeFieldPair{
			TypeName:  "struct inode",
			FieldName: "__i_mtime",
		},
	)
	constantFetcher.AppendOffsetofRequestWithFallbacks(
		constantfetch.OffsetInodeCtime,
		constantfetch.TypeFieldPair{
			TypeName:  "struct inode",
			FieldName: "i_ctime",
		},
		constantfetch.TypeFieldPair{
			TypeName:  "struct inode",
			FieldName: "__i_ctime",
		},
	)

	// module
	appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameModuleName, "struct module", "name")
	appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameTaskStructFiles, "struct task_struct", "files")
	appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameFilesStructFdt, "struct files_struct", "fdt")
	appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameFdtableStructFd, "struct fdtable", "fd")

	// cgroup
	appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameKernfsOpenFileFile, "struct kernfs_open_file", "file")

	// fs
	appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameSbDev, "struct super_block", "s_dev")
	appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameSuperblockSType, "struct super_block", "s_type")
	appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameDentryDInode, "struct dentry", "d_inode")
	appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameDentryDName, "struct dentry", "d_name")
	appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameQstrName, "struct qstr", "name")
	appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameQstrLen, "struct qstr", "len")
	appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameDentryDParent, "struct dentry", "d_parent")
	appendOffsetofRequest(constantFetcher, constantfetch.OffsetNamePathDentry, "struct path", "dentry")
	appendOffsetofRequest(constantFetcher, constantfetch.OffsetNamePathMnt, "struct path", "mnt")
	appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameInodeSuperblock, "struct inode", "i_sb")
	appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameMountMntMountpoint, "struct mount", "mnt_mountpoint")
	appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameMountpointDentry, "struct mountpoint", "m_dentry")
	appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameVfsmountMntFlags, "struct vfsmount", "mnt_flags")
	appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameVfsmountMntRoot, "struct vfsmount", "mnt_root")
	appendOffsetofRequest(constantFetcher, constantfetch.OffsetNameVfsmountMntSb, "struct vfsmount", "mnt_sb")
}

// HandleActions handles the rule actions
func (p *EBPFProbe) HandleActions(ctx *eval.Context, rule *rules.Rule) {
	ev := ctx.Event.(*model.Event)

	for _, action := range rule.Actions {
		if !action.IsAccepted(ctx) {
			continue
		}

		switch {
		case action.InternalCallback != nil && rule.ID == bundled.RefreshUserCacheRuleID:
			_ = p.RefreshUserCache(ev.ProcessContext.Process.ContainerContext.ContainerID)

		case action.InternalCallback != nil && rule.ID == bundled.RefreshSBOMRuleID && p.Resolvers.SBOMResolver != nil && (len(ev.ProcessContext.Process.ContainerContext.ContainerID) > 0 || p.config.RuntimeSecurity.SBOMResolverHostEnabled):
			if err := p.Resolvers.SBOMResolver.RefreshSBOM(ev.ProcessContext.Process.ContainerContext.ContainerID); err != nil {
				seclog.Infof("failed to refresh SBOM for container %s, triggered by %s: %s", ev.ProcessContext.Process.ContainerContext.ContainerID, ev.ProcessContext.Comm, err)
			}

		case action.Def.Kill != nil:
			// do not handle kill action on event with error
			if ev.Error != nil {
				continue
			}

			tryToKill, report := p.processKiller.KillAndReport(action.Def.Kill, rule, ev)
			if tryToKill {
				p.probe.onRuleActionPerformed(rule, action.Def)
			}
			if report != nil {
				p.HandleKillRemediation(rule, ev, action)
			}

		case action.Def.CoreDump != nil:
			if p.config.RuntimeSecurity.InternalMonitoringEnabled {
				dump := NewCoreDump(action.Def.CoreDump, p.Resolvers, serializers.NewEventSerializer(ev, nil, p.probe.scrubber), rule.ID)
				customRule := events.NewCustomRule(events.InternalCoreDumpRuleID, events.InternalCoreDumpRuleDesc, p.evalOpts())
				event := events.NewCustomEvent(model.UnknownEventType, dump)

				p.probe.DispatchCustomEvent(customRule, event)
				p.probe.onRuleActionPerformed(rule, action.Def)
			}
		case action.Def.Hash != nil:
			fileEvent, err := ev.GetFileField(action.Def.Hash.Field)
			if err != nil {
				seclog.Errorf("failed to get file field %s: %v", action.Def.Hash.Field, err)
				continue
			}

			if p.fieldHandlers.ResolveFilePath(ev, fileEvent) == "" {
				continue
			}

			if p.fileHasher.HashAndReport(rule, action.Def.Hash, ev, fileEvent) {
				p.probe.onRuleActionPerformed(rule, action.Def)
			}
		case action.Def.NetworkFilter != nil:
			if !p.config.RuntimeSecurity.EnforcementEnabled {
				continue
			}

			var policy rawpacket.Policy
			switch action.Def.NetworkFilter.Policy {
			case "drop":
				policy = rawpacket.PolicyDrop
			default:
				policy = rawpacket.PolicyAllow
			}

			var reportStatus RawPacketActionStatus
			if policy == rawpacket.PolicyDrop {
				dropActionFilter := rawpacket.Filter{
					RuleID:    rule.ID,
					BPFFilter: action.Def.NetworkFilter.BPFFilter,
					Policy:    policy,
				}

				if action.Def.NetworkFilter.Scope == "cgroup" {
					dropActionFilter.CGroupPathKey = ev.ProcessContext.Process.CGroup.CGroupPathKey
				} else {
					dropActionFilter.Pid = ev.ProcessContext.Pid
					if action.Def.NetworkFilter.Scope != "process" {
						seclog.Warnf("unsupported scope '%s' for rule '%s'", action.Def.NetworkFilter.Scope, rule.ID)
					}
				}
				if err := p.addRawPacketActionFilter(dropActionFilter); err != nil {
					seclog.Errorf("failed to setup raw packet action programs: %s", err)
					reportStatus = RawPacketActionStatusError
				} else {
					reportStatus = RawPacketActionStatusPerformed
				}
			}

			report := &RawPacketActionReport{
				Filter: action.Def.NetworkFilter.BPFFilter,
				Policy: policy.String(),
				rule:   rule,
				Status: reportStatus,
				Scope:  action.Def.NetworkFilter.Scope,
			}

			ev.ActionReports = append(ev.ActionReports, report)

			p.probe.onRuleActionPerformed(rule, action.Def)

			p.HandleNetworkRemediation(rule, ev, report, action)
		}
	}
}

// GetAgentContainerContext returns the agent container context
func (p *EBPFProbe) GetAgentContainerContext() *events.AgentContainerContext {
	return p.probe.GetAgentContainerContext()
}

// newPlaceholderProcessCacheEntryPTraceMe returns a new empty process cache entry for PTRACE_TRACEME calls,
// it's similar to model.NewPlaceholderProcessCacheEntry with pid = tid = 0, and isKworker = false
var newPlaceholderProcessCacheEntryPTraceMe = sync.OnceValue(func() *model.ProcessCacheEntry {
	return model.NewPlaceholderProcessCacheEntry(0, 0, false)
})

// newEBPFPooledEventFromPCE returns a new event from a process cache entry
func (p *EBPFProbe) newEBPFPooledEventFromPCE(entry *model.ProcessCacheEntry) *model.Event {
	eventType := model.ExecEventType
	if !entry.IsExec {
		eventType = model.ForkEventType
	}

	event := p.getPoolEvent()

	event.Type = uint32(eventType)
	event.Timestamp = time.Now()
	event.TimestampRaw = uint64(p.Resolvers.TimeResolver.ComputeMonotonicTimestamp(event.Timestamp))
	event.ProcessCacheEntry = entry
	event.ProcessContext = &entry.ProcessContext
	event.Exec.Process = &entry.Process

	return event
}

// newLoadModuleEventFromProcFSSnapshot builds a synthetic load_module event for
// a module discovered via /proc/modules. modulePath is "" when no on-disk file
// was located under /lib/modules/$(uname -r)/, in which case the event carries
// an empty file path. LoadedFromMemory is always false on snapshot events: the
// real syscall (init_module vs finit_module) was not observed, so the field is
// reserved for runtime events where the kernel told us which one was used.
func (p *EBPFProbe) newLoadModuleEventFromProcFSSnapshot(mod utils.ProcFSModule, modulePath string, anchor *model.ProcessCacheEntry) *model.Event {
	event := p.getPoolEvent()
	event.Timestamp = time.Now()
	event.TimestampRaw = uint64(p.Resolvers.TimeResolver.ComputeMonotonicTimestamp(event.Timestamp))
	event.Type = uint32(model.LoadModuleEventType)
	event.ProcessCacheEntry = anchor
	event.ProcessContext = &anchor.ProcessContext
	event.Source = model.EventSourceReplay
	event.AddToFlags(model.EventFlagsFromReplay)

	event.LoadModule.SyscallEvent.Retval = 0
	event.LoadModule.Name = mod.Name
	event.LoadModule.LoadedFromMemory = false

	if modulePath == "" {
		event.LoadModule.File.SetPathnameStr("")
		event.LoadModule.File.SetBasenameStr("")
		return event
	}

	event.LoadModule.File.SetPathnameStr(modulePath)
	event.LoadModule.File.SetBasenameStr(filepath.Base(modulePath))

	// Best-effort file metadata.
	var fileStats unix.Statx_t
	if err := unix.Statx(unix.AT_FDCWD, modulePath, 0, unix.STATX_ALL, &fileStats); err == nil {
		event.LoadModule.File.FileFields.Mode = uint16(fileStats.Mode)
		event.LoadModule.File.FileFields.Inode = fileStats.Ino
		event.LoadModule.File.FileFields.UID = fileStats.Uid
		event.LoadModule.File.FileFields.GID = fileStats.Gid
		event.LoadModule.File.CTime = uint64(time.Unix(fileStats.Ctime.Sec, int64(fileStats.Ctime.Nsec)).UnixNano())
		event.LoadModule.File.MTime = uint64(time.Unix(fileStats.Mtime.Sec, int64(fileStats.Mtime.Nsec)).UnixNano())
		event.LoadModule.File.Mode = fileStats.Mode
		event.LoadModule.File.Inode = fileStats.Ino
		event.LoadModule.File.Device = fileStats.Dev_major<<20 | fileStats.Dev_minor
		event.LoadModule.File.NLink = fileStats.Nlink
		event.LoadModule.File.MountID = uint32(fileStats.Mnt_id)
	}

	return event
}

// newOpenEventFromReplay returns a new open event for a memory-mapped file with a process context
func (p *EBPFProbe) newOpenEventFromReplay(entry *model.ProcessCacheEntry, snapshottedFile procfs.MmapedFile) *model.Event {
	event := p.getPoolEvent()
	event.Timestamp = time.Now()
	event.TimestampRaw = uint64(p.Resolvers.TimeResolver.ComputeMonotonicTimestamp(event.Timestamp))
	event.Type = uint32(model.FileOpenEventType)
	event.ProcessCacheEntry = entry
	event.ProcessContext = &entry.ProcessContext
	event.AddToFlags(model.EventFlagsFromReplay)

	event.Open.SyscallEvent.Retval = 0
	event.Open.File.PathnameStr = snapshottedFile.Path
	event.Open.File.IsPathnameStrResolved = true
	event.Open.File.BasenameStr = filepath.Base(snapshottedFile.Path)
	event.Open.File.IsBasenameStrResolved = true
	event.Open.File.FileFields = snapshottedFile.FileFields

	return event
}

func (p *EBPFProbe) addToDNSResolver(dnsLayer *layers.DNS) ([]net.IPNet, []string) {
	var ips []net.IPNet
	var cnames []string

	for _, answer := range dnsLayer.Answers {
		switch answer.Type {
		case layers.DNSTypeCNAME:
			cname := string(answer.CNAME)
			cnames = append(cnames, cname)
			p.Resolvers.DNSResolver.AddNewCname(cname, string(answer.Name))
		case layers.DNSTypeA, layers.DNSTypeAAAA:
			ip, ok := netip.AddrFromSlice(answer.IP)
			if ok {
				p.Resolvers.DNSResolver.AddNew(string(answer.Name), ip)
			} else {
				seclog.Errorf("DNS response with an invalid IP received: %v", answer.IP)
				continue
			}

			if ipNet, ok := dnsAnswerIPNet(answer); ok {
				ips = append(ips, ipNet)
			}
		}
	}

	return ips, cnames
}

func dnsAnswerIPNet(answer layers.DNSResourceRecord) (net.IPNet, bool) {
	switch answer.Type {
	case layers.DNSTypeA:
		ip := answer.IP.To4()
		if ip == nil {
			return net.IPNet{}, false
		}
		return net.IPNet{IP: append(net.IP(nil), ip...), Mask: net.CIDRMask(32, 32)}, true
	case layers.DNSTypeAAAA:
		ip := answer.IP.To16()
		if ip == nil {
			return net.IPNet{}, false
		}
		return net.IPNet{IP: append(net.IP(nil), ip...), Mask: net.CIDRMask(128, 128)}, true
	}

	return net.IPNet{}, false
}

func trimRightZeros(b []byte) []byte {
	i := len(b) - 1
	for i >= 0 && b[i] == 0 {
		i--
	}
	return b[:i+1]
}
