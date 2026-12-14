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
	"slices"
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

// loaderPairSelector attaches a loader's uretprobe before its uprobe: a thread entering the loader
// between the two would otherwise never leave it, and ignore d2i_X509 for good.
func loaderPairSelector(pair [2]probes.ProbeFuncName) []manager.ProbesSelector {
	return []manager.ProbesSelector{
		&manager.ProbeSelector{ProbeIdentificationPair: IDPairFromFuncName(pair[1])},
		&manager.ProbeSelector{ProbeIdentificationPair: IDPairFromFuncName(pair[0])},
	}
}

// peerCertCryptoProbes collect the certificates received from the peer. The PEM loaders differ by
// version, so each loader pair is attached if present. d2i_X509 is attached last, after the loaders
// it must ignore certificates in, and only with X509_verify_cert.
var peerCertCryptoProbes = func() []manager.ProbesSelector {
	var selectors []manager.ProbesSelector
	for _, pair := range notPeerCertLoaderUProbes[1:] {
		selectors = append(selectors, &manager.BestEffort{Selectors: []manager.ProbesSelector{
			&manager.AllOf{Selectors: loaderPairSelector(pair)},
		}})
	}
	required := append(loaderPairSelector(notPeerCertLoaderUProbes[0]),
		&manager.ProbeSelector{ProbeIdentificationPair: IDPairFromFuncName(probes.D2IX509Probe)})
	return append(selectors, &manager.AllOf{Selectors: required})
}()

// peerCertSSLProbes are the libssl probes of peer cert collection: the DER certificate loaders, and
// SSL_free to drop unreported flights.
var peerCertSSLProbes = func() []manager.ProbesSelector {
	var selectors []manager.ProbesSelector
	for _, pair := range sslNotPeerCertLoaderUProbes {
		selectors = append(selectors, &manager.BestEffort{Selectors: []manager.ProbesSelector{
			&manager.AllOf{Selectors: loaderPairSelector(pair)},
		}})
	}
	return append(selectors, &manager.AllOf{Selectors: []manager.ProbesSelector{
		&manager.ProbeSelector{ProbeIdentificationPair: IDPairFromFuncName(probes.SSLFreeProbe)},
	}})
}()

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
	options.MapSpecEditors[probes.SSLCertsNotPeerDepthMap] = manager.MapSpecEditor{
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
	if cfg.EnablePeerCertCollection {
		// received flights get a budget of their own, the same size as the local one
		options.MapSpecEditors[probes.SSLPeerHandshakeStateMap] = manager.MapSpecEditor{
			MaxEntries: cfg.MaxTrackedConnections / 32,
			EditorFlag: manager.EditMaxEntries,
		}
		options.MapSpecEditors[probes.SSLPeerCertInfoMap] = manager.MapSpecEditor{
			MaxEntries: cfg.CertCollectionMaxTrackedCerts,
			EditorFlag: manager.EditMaxEntries,
		}
		// the same headroom as the local last-seen map
		options.MapSpecEditors[probes.SSLPeerCertLastSeenMap] = manager.MapSpecEditor{
			MaxEntries: 2 * cfg.CertCollectionMaxTrackedCerts,
			EditorFlag: manager.EditMaxEntries,
		}
	}

	schedExitIDPair := IDPairFromFuncName(probes.RawTracepointSchedProcessExit)
	options.ActivatedProbes = append(options.ActivatedProbes, &manager.ProbeSelector{ProbeIdentificationPair: schedExitIDPair})

	return nil
}

// SSLCertsProgram handles attaching SSL uprobes
type SSLCertsProgram struct {
	cfg         *config.Config
	ebpfManager *manager.Manager
	attacher    *uprobes.UprobeAttacher
	mapCleaners []interface{ Stop() }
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

	libsslProbes := openSSLProbes
	libcryptoProbes := cryptoProbes
	if cfg.EnablePeerCertCollection {
		libsslProbes = append(slices.Clone(openSSLProbes), peerCertSSLProbes...)
		libcryptoProbes = append(slices.Clone(cryptoProbes), peerCertCryptoProbes...)
	}
	rules := []*uprobes.AttachRule{
		{
			Targets:          uprobes.AttachToSharedLibraries,
			ProbesSelector:   libsslProbes,
			LibraryNameRegex: regexp.MustCompile(`libssl.so`),
		},
		{
			Targets:          uprobes.AttachToSharedLibraries,
			ProbesSelector:   libcryptoProbes,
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
	handshakeStateMaps := []probes.BPFMapName{probes.SSLHandshakeStateMap}
	// each cert info map with its last-seen map
	certInfoMaps := [][2]probes.BPFMapName{{probes.SSLCertInfoMap, probes.SSLCertLastSeenMap}}
	if cfg.EnablePeerCertCollection {
		handshakeStateMaps = append(handshakeStateMaps, probes.SSLPeerHandshakeStateMap)
		certInfoMaps = append(certInfoMaps, [2]probes.BPFMapName{probes.SSLPeerCertInfoMap, probes.SSLPeerCertLastSeenMap})
	}
	for _, mapName := range handshakeStateMaps {
		cleaner, err := newHandshakeStateMapCleaner(mgr, cfg, mapName)
		if err != nil {
			program.Stop()
			return nil, fmt.Errorf("error creating handshake map cleaner: %w", err)
		}
		program.mapCleaners = append(program.mapCleaners, cleaner)
	}
	for _, maps := range certInfoMaps {
		cleaners, err := newCertInfoMapCleaners(mgr, cfg, maps[0], maps[1])
		program.mapCleaners = append(program.mapCleaners, cleaners...)
		if err != nil {
			program.Stop()
			return nil, fmt.Errorf("error creating cert info map cleaner: %w", err)
		}
	}

	var err error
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
	// handshakes should finish quickly, ten seconds is fine.
	handshakeStateTTL = 10 * time.Second
	// a reported flight is published when the call into the state machine that sent it returns,
	// which can block for a long time, for instance waiting for the peer's Finished
	reportedHandshakeStateTTL = 2 * time.Minute
	// certs need to hang around for a while until connections aren't referencing its ID anymore.
	// the connections check renews the last-seen time for long-lived connections every 30s
	certItemTTL = 2 * time.Minute
)

func newHandshakeStateMapCleaner(mgr *manager.Manager, cfg *config.Config, mapName probes.BPFMapName) (*ddebpf.MapCleaner[netebpf.SSLHandshakeKey, netebpf.SSLHandshakeState], error) {
	mapObj, _, err := mgr.GetMap(mapName)
	if err != nil {
		return nil, fmt.Errorf("failed to get map %s: %w", mapName, err)
	}

	cleaner, err := ddebpf.NewMapCleaner[netebpf.SSLHandshakeKey, netebpf.SSLHandshakeState](mapObj, defaultMapCleanerBatchSize, mapName, CNMModuleName)
	if err != nil {
		return nil, fmt.Errorf("failed to create cleaner for %s: %w", mapName, err)
	}

	cleaner.Start(cfg.CertCollectionMapCleanerInterval, nil, nil, func(now int64, _ netebpf.SSLHandshakeKey, val netebpf.SSLHandshakeState) bool {
		return handshakeStateExpired(now, val, handshakeStateTTL, reportedHandshakeStateTTL)
	})

	return cleaner, nil
}

// handshakeStateExpired reports whether a handshake state has been idle for longer than ttl, or
// reportedTTL once a connection points at its flight but the flight isn't published yet. The
// state's timestamp is its last activity: its creation, a report, or a publish.
func handshakeStateExpired(now int64, state netebpf.SSLHandshakeState, ttl, reportedTTL time.Duration) bool {
	if state.Reported != 0 && state.Published == 0 {
		ttl = reportedTTL
	}
	ts := int64(state.Item.Timestamp)
	return ts > 0 && now-ts > ttl.Nanoseconds()
}

// newCertInfoMapCleaners cleans a cert info map and its last-seen map
func newCertInfoMapCleaners(mgr *manager.Manager, cfg *config.Config, infoMapName, lastSeenMapName probes.BPFMapName) ([]interface{ Stop() }, error) {
	mapObj, _, err := mgr.GetMap(infoMapName)
	if err != nil {
		return nil, fmt.Errorf("failed to get map %s: %w", infoMapName, err)
	}
	lastSeenObj, _, err := mgr.GetMap(lastSeenMapName)
	if err != nil {
		return nil, fmt.Errorf("failed to get map %s: %w", lastSeenMapName, err)
	}

	infoCleaner, err := ddebpf.NewMapCleaner[uint64, netebpf.CertItem](mapObj, defaultMapCleanerBatchSize, infoMapName, CNMModuleName)
	if err != nil {
		return nil, fmt.Errorf("failed to create cleaner for %s: %w", infoMapName, err)
	}
	infoCleaner.Start(cfg.CertCollectionMapCleanerInterval, nil, nil, certInfoExpired(func(certID uint64) uint64 {
		var lastSeen uint64
		if err := lastSeenObj.Lookup(&certID, &lastSeen); err != nil {
			return 0
		}
		return lastSeen
	}))

	// entries whose cert is gone, for instance refreshed just as the cert expired
	lastSeenCleaner, err := ddebpf.NewMapCleaner[uint64, uint64](lastSeenObj, defaultMapCleanerBatchSize, lastSeenMapName, CNMModuleName)
	if err != nil {
		return []interface{ Stop() }{infoCleaner}, fmt.Errorf("failed to create cleaner for %s: %w", lastSeenMapName, err)
	}
	lastSeenCleaner.Start(cfg.CertCollectionMapCleanerInterval, nil, nil, func(now int64, _ uint64, lastSeen uint64) bool {
		return certExpired(now, lastSeen, 0)
	})

	return []interface{ Stop() }{infoCleaner, lastSeenCleaner}, nil
}

// certInfoExpired returns a cert info map cleaner's predicate, which keeps a cert while either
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
	for _, cleaner := range p.mapCleaners {
		cleaner.Stop()
	}
	if p.attacher != nil {
		p.attacher.Stop()
	}
}
