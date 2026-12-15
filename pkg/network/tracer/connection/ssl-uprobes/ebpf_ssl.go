// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

//go:build linux && bpf

// Package ssluprobes contains the attachment logic for TLS cert collecting uprobes
package ssluprobes

import (
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/features"

	manager "github.com/DataDog/ebpf-manager"

	telemetryimpl "github.com/DataDog/datadog-agent/comp/core/telemetry/impl"
	ddebpf "github.com/DataDog/datadog-agent/pkg/ebpf"
	"github.com/DataDog/datadog-agent/pkg/ebpf/kernelbugs"
	"github.com/DataDog/datadog-agent/pkg/ebpf/uprobes"
	"github.com/DataDog/datadog-agent/pkg/network/config"
	netebpf "github.com/DataDog/datadog-agent/pkg/network/ebpf"
	"github.com/DataDog/datadog-agent/pkg/network/ebpf/probes"
	"github.com/DataDog/datadog-agent/pkg/network/usm/sharedlibraries"
	"github.com/DataDog/datadog-agent/pkg/process/monitor"
	"github.com/DataDog/datadog-agent/pkg/util/kernel"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// ValidateSupported returns an error if TLS cert collection can't be supported
func ValidateSupported() error {
	if features.HaveBoundedLoops() != nil {
		return errors.New("TLS cert collection requires bounded loops (linux 5.4+)")
	}

	if features.HaveProgramType(ebpf.RawTracepoint) != nil {
		return errors.New("TLS cert collection requires raw tracepoints (linux 4.17+)")
	}

	// pass in EnableCORE: true so we're only checking kernel features. This is because
	// ConfigureOptions is called before we even know what tracer loaded successfully.
	// newEbpfTracer properly disables TLS cert collection on prebuilt
	if !sharedlibraries.IsSupported(&ddebpf.Config{EnableCORE: true}) {
		return errors.New("TLS cert collection requires shared library monitoring (kernel 4.14 on x86, 5.5 on arm64)")
	}

	hasUretprobeBug, err := kernelbugs.HasUretprobeSyscallSeccompBug()
	if err != nil {
		return fmt.Errorf("disabling TLS cert collection due to failure to check for uretprobe syscall seccomp bug: %v", err)
	}
	if hasUretprobeBug {
		return errors.New("disabling TLS cert collection due to kernel bug that causes segmentation faults with uretprobes and seccomp filters")
	}
	return nil
}

var openSSLProbes = []manager.ProbesSelector{
	&manager.BestEffort{
		Selectors: []manager.ProbesSelector{
			&manager.ProbeSelector{
				ProbeIdentificationPair: IDPairFromFuncName(probes.SSLReadExProbe),
			},
			&manager.ProbeSelector{
				ProbeIdentificationPair: IDPairFromFuncName(probes.SSLReadExRetprobe),
			},
			&manager.ProbeSelector{
				ProbeIdentificationPair: IDPairFromFuncName(probes.SSLWriteExProbe),
			},
			&manager.ProbeSelector{
				ProbeIdentificationPair: IDPairFromFuncName(probes.SSLWriteExRetprobe),
			},
		},
	},
	&manager.AllOf{
		Selectors: []manager.ProbesSelector{
			&manager.ProbeSelector{
				ProbeIdentificationPair: IDPairFromFuncName(probes.SSLDoHandshakeProbe),
			},
			&manager.ProbeSelector{
				ProbeIdentificationPair: IDPairFromFuncName(probes.SSLDoHandshakeRetprobe),
			},
			&manager.ProbeSelector{
				ProbeIdentificationPair: IDPairFromFuncName(probes.SSLReadProbe),
			},
			&manager.ProbeSelector{
				ProbeIdentificationPair: IDPairFromFuncName(probes.SSLReadRetprobe),
			},
			&manager.ProbeSelector{
				ProbeIdentificationPair: IDPairFromFuncName(probes.SSLWriteProbe),
			},
			&manager.ProbeSelector{
				ProbeIdentificationPair: IDPairFromFuncName(probes.SSLWriteRetprobe),
			},
		},
	},
}

var cryptoProbes = []manager.ProbesSelector{
	&manager.AllOf{
		Selectors: []manager.ProbesSelector{
			&manager.ProbeSelector{
				ProbeIdentificationPair: IDPairFromFuncName(probes.I2DX509Probe),
			},
			&manager.ProbeSelector{
				ProbeIdentificationPair: IDPairFromFuncName(probes.I2DX509Retprobe),
			},
		},
	},
}

// ConfigureOptions applies ssluprobes options to the ebpf manager
func ConfigureOptions(options *manager.Options, cfg *config.Config) error {
	if !cfg.EnableCertCollection {
		return nil
	}
	if err := ValidateSupported(); err != nil {
		return fmt.Errorf("TLS cert collection was requested even though it's not supported (shouldn't get here): %w", err)
	}
	options.MapSpecEditors[probes.SSLCertsStatemArgsMap] = manager.MapSpecEditor{
		MaxEntries: cfg.MaxTrackedConnections / 32,
		EditorFlag: manager.EditMaxEntries,
	}
	options.MapSpecEditors[probes.SSLCertsI2DX509ArgsMap] = manager.MapSpecEditor{
		MaxEntries: cfg.MaxTrackedConnections / 32,
		EditorFlag: manager.EditMaxEntries,
	}
	options.MapSpecEditors[probes.SSLHandshakeStateMap] = manager.MapSpecEditor{
		MaxEntries: cfg.MaxTrackedConnections / 32,
		EditorFlag: manager.EditMaxEntries,
	}
	// one entry per distinct certificate flight on the host, local or peer, not per connection
	options.MapSpecEditors[probes.SSLCertInfoMap] = manager.MapSpecEditor{
		MaxEntries: cfg.CertCollectionMaxTrackedCerts,
		EditorFlag: manager.EditMaxEntries,
	}
	// headroom for entries the map cleaner hasn't removed yet, for certs that already expired
	options.MapSpecEditors[probes.SSLCertLastSeenMap] = manager.MapSpecEditor{
		MaxEntries: 2 * cfg.CertCollectionMaxTrackedCerts,
		EditorFlag: manager.EditMaxEntries,
	}

	schedExitIDPair := IDPairFromFuncName(probes.RawTracepointSchedProcessExit)
	options.ActivatedProbes = append(options.ActivatedProbes, &manager.ProbeSelector{ProbeIdentificationPair: schedExitIDPair})

	return nil
}

// SSLCertsProgram handles attaching SSL uprobes
type SSLCertsProgram struct {
	cfg                      *config.Config
	ebpfManager              *manager.Manager
	attacher                 *uprobes.UprobeAttacher
	handshakeStateMapCleaner *ddebpf.MapCleaner[netebpf.SSLHandshakeKey, netebpf.SSLHandshakeState]
	sslCertInfoMapCleaner    *ddebpf.MapCleaner[uint64, netebpf.CertItem]
	certLastSeenMapCleaner   *ddebpf.MapCleaner[uint64, uint64]
}

// NewSSLCertsProgram creates an SSLCertsProgram for the given ebpf manager
func NewSSLCertsProgram(mgr *manager.Manager, cfg *config.Config) (*SSLCertsProgram, error) {
	if !cfg.EnableCertCollection {
		return nil, nil
	}
	if err := ValidateSupported(); err != nil {
		return nil, fmt.Errorf("TLS cert collection was requested even though it's not supported (shouldn't get here): %w", err)
	}

	procRoot := kernel.ProcFSRoot()

	rules := []*uprobes.AttachRule{
		{
			Targets:          uprobes.AttachToSharedLibraries,
			ProbesSelector:   openSSLProbes,
			LibraryNameRegex: regexp.MustCompile(`libssl.so`),
		},
		{
			Targets:          uprobes.AttachToSharedLibraries,
			ProbesSelector:   cryptoProbes,
			LibraryNameRegex: regexp.MustCompile(`libcrypto.so`),
		},
	}

	program := &SSLCertsProgram{
		cfg:         cfg,
		ebpfManager: mgr,
	}
	attacherConfig := uprobes.AttacherConfig{
		ProcRoot:                       procRoot,
		Rules:                          rules,
		ExcludeTargets:                 uprobes.ExcludeSelf | uprobes.ExcludeInternal | uprobes.ExcludeBuildkit | uprobes.ExcludeContainerdTmp,
		EbpfConfig:                     &cfg.Config,
		PerformInitialScan:             true,
		EnablePeriodicScanNewProcesses: true,
		SharedLibsLibsets:              []sharedlibraries.Libset{sharedlibraries.LibsetCrypto},
		ScanProcessesInterval:          30 * time.Second,
		EnableDetailedLogging:          false,
	}
	err := program.setupHandshakeStateMapCleaner(cfg)
	if err != nil {
		return nil, fmt.Errorf("error creating handshake map cleaner: %w", err)
	}

	err = program.setupSSLCertInfoMapCleaner(cfg)
	if err != nil {
		return nil, fmt.Errorf("error creating cert info map cleaner: %w", err)
	}

	program.attacher, err = uprobes.NewUprobeAttacher(CNMModuleName, CNMTLSAttacherName, attacherConfig, mgr, uprobes.NopOnAttachCallback, uprobes.AttacherDependencies{
		Inspector:      &uprobes.NativeBinaryInspector{},
		ProcessMonitor: monitor.GetProcessMonitor(),
		Telemetry:      telemetryimpl.GetCompatComponent(),
	})
	if err != nil {
		return nil, fmt.Errorf("error initializing uprobes attacher: %w", err)
	}

	return program, nil
}

const (
	defaultMapCleanerBatchSize = 100
	// handshakes should finish quickly, ten seconds is fine. A reported flight is complete, but is
	// published only when the call into the state machine that sent it returns, which can block for
	// a long time (an SSL_read that waits for the request); past the TTL, the cleaner publishes it
	// instead, so a blocked call doesn't hold a handshake state entry.
	handshakeStateTTL = 10 * time.Second
	// how often the handshake state map is cleaned, at most, so a state outlives its TTL briefly
	maxHandshakeCleanerInterval = 5 * time.Second
	// certs need to hang around for a while until connections aren't referencing its ID anymore.
	// the connections check renews the last-seen time for long-lived connections every 30s
	certItemTTL = 2 * time.Minute
)

func (p *SSLCertsProgram) setupHandshakeStateMapCleaner(cfg *config.Config) error {
	mapObj, _, err := p.ebpfManager.GetMap(probes.SSLHandshakeStateMap)
	if err != nil {
		return fmt.Errorf("setupHandshakeStateMapCleaner failed to get map: %w", err)
	}
	certInfoMap, _, err := p.ebpfManager.GetMap(probes.SSLCertInfoMap)
	if err != nil {
		return fmt.Errorf("setupHandshakeStateMapCleaner failed to get cert info map: %w", err)
	}
	lastSeenMap, _, err := p.ebpfManager.GetMap(probes.SSLCertLastSeenMap)
	if err != nil {
		return fmt.Errorf("setupHandshakeStateMapCleaner failed to get last seen map: %w", err)
	}

	p.handshakeStateMapCleaner, err = ddebpf.NewMapCleaner[netebpf.SSLHandshakeKey, netebpf.SSLHandshakeState](mapObj, defaultMapCleanerBatchSize, probes.SSLHandshakeStateMap, CNMModuleName)
	if err != nil {
		return fmt.Errorf("setupHandshakeStateMapCleaner failed to create cleaner: %w", err)
	}

	interval := min(cfg.CertCollectionMapCleanerInterval, maxHandshakeCleanerInterval)
	p.handshakeStateMapCleaner.Start(interval, nil, nil, func(now int64, _ netebpf.SSLHandshakeKey, val netebpf.SSLHandshakeState) bool {
		if !handshakeStateExpired(now, val, handshakeStateTTL) {
			return false
		}
		if err := publishExpiredHandshakeState(now, &val, certInfoMap, lastSeenMap); err != nil {
			log.Debugf("failed to publish an expired TLS handshake state: %s", err)
		}
		return true
	})

	return nil
}

// handshakeStateExpired reports whether a handshake state has been idle for longer than ttl. The
// state's timestamp is its last activity: its creation, a report, or a publish.
func handshakeStateExpired(now int64, state netebpf.SSLHandshakeState, ttl time.Duration) bool {
	ts := int64(state.Item.Timestamp)
	return ts > 0 && now-ts > ttl.Nanoseconds()
}

// mapUpdater is the part of *ebpf.Map that publishing a handshake state writes with
type mapUpdater interface {
	Update(key, value any, flags ebpf.MapUpdateFlags) error
}

// publishExpiredHandshakeState writes the flight of a handshake state that is being removed to
// ssl_cert_info, as the uprobes would have when its call returned, if a connection points at it
// and it isn't published yet. Like the uprobes, it replaces the entry only for a new handshake or
// a successor whose leaf created it, and fills an empty entry otherwise.
func publishExpiredHandshakeState(now int64, state *netebpf.SSLHandshakeState, certInfoMap, lastSeenMap mapUpdater) error {
	if state.Reported == 0 || state.Published != 0 || state.Id == 0 {
		return nil
	}
	certID := state.Id
	item := state.Item
	item.Timestamp = uint64(now)
	flags := ebpf.UpdateNoExist
	if state.Successor == 0 || state.Stored != 0 {
		flags = ebpf.UpdateAny
	}
	if err := certInfoMap.Update(&certID, &item, flags); err != nil && !errors.Is(err, ebpf.ErrKeyExist) {
		return fmt.Errorf("cert %x: %w", certID, err)
	}
	lastSeen := uint64(now)
	return lastSeenMap.Update(&certID, &lastSeen, ebpf.UpdateAny)
}

func (p *SSLCertsProgram) setupSSLCertInfoMapCleaner(cfg *config.Config) error {
	mapObj, _, err := p.ebpfManager.GetMap(probes.SSLCertInfoMap)
	if err != nil {
		return fmt.Errorf("setupSSLCertInfoMapCleaner failed to get map: %w", err)
	}

	lastSeenObj, _, err := p.ebpfManager.GetMap(probes.SSLCertLastSeenMap)
	if err != nil {
		return fmt.Errorf("setupSSLCertInfoMapCleaner failed to get last seen map: %w", err)
	}

	p.sslCertInfoMapCleaner, err = ddebpf.NewMapCleaner[uint64, netebpf.CertItem](mapObj, defaultMapCleanerBatchSize, probes.SSLCertInfoMap, CNMModuleName)
	if err != nil {
		return fmt.Errorf("setupSSLCertInfoMapCleaner failed to create cleaner: %w", err)
	}
	p.sslCertInfoMapCleaner.Start(cfg.CertCollectionMapCleanerInterval, nil, nil, certInfoExpired(func(certID uint64) uint64 {
		var lastSeen uint64
		if err := lastSeenObj.Lookup(&certID, &lastSeen); err != nil {
			return 0
		}
		return lastSeen
	}))

	// entries whose cert is gone, for instance refreshed just as the cert expired
	p.certLastSeenMapCleaner, err = ddebpf.NewMapCleaner[uint64, uint64](lastSeenObj, defaultMapCleanerBatchSize, probes.SSLCertLastSeenMap, CNMModuleName)
	if err != nil {
		return fmt.Errorf("setupSSLCertInfoMapCleaner failed to create last seen cleaner: %w", err)
	}
	p.certLastSeenMapCleaner.Start(cfg.CertCollectionMapCleanerInterval, nil, nil, func(now int64, _ uint64, lastSeen uint64) bool {
		return certExpired(now, lastSeen, 0)
	})

	return nil
}

// certInfoExpired returns the ssl_cert_info cleaner's predicate, which keeps a cert while either
// its publish time or its last-seen time, from lastSeen (0 when unknown), is recent
func certInfoExpired(lastSeen func(certID uint64) uint64) func(now int64, certID uint64, item netebpf.CertItem) bool {
	return func(now int64, certID uint64, item netebpf.CertItem) bool {
		return certExpired(now, item.Timestamp, lastSeen(certID))
	}
}

// certExpired reports whether a cert published at publishedAt and last seen at lastSeen (both
// monotonic nanoseconds, 0 when unknown) has outlived certItemTTL
func certExpired(now int64, publishedAt, lastSeen uint64) bool {
	ts := int64(max(publishedAt, lastSeen))
	return ts > 0 && now-ts > certItemTTL.Nanoseconds()
}

// Start starts the attachment process
func (p *SSLCertsProgram) Start() error {
	return p.attacher.Start()
}

// Stop shuts down the attacher
func (p *SSLCertsProgram) Stop() {
	p.sslCertInfoMapCleaner.Stop()
	p.certLastSeenMapCleaner.Stop()
	p.handshakeStateMapCleaner.Stop()
	p.attacher.Stop()
}
