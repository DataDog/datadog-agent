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
	"github.com/DataDog/datadog-agent/pkg/ebpf/maps"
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
		return errors.New("TLS cert collection requires bounded loops (linux 5.4+, or a backport such as RHEL 8's 4.18)")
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
			&manager.ProbeSelector{
				ProbeIdentificationPair: IDPairFromFuncName(probes.SSLFreeProbe),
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
	configureMapSizes(options, cfg)

	schedExitIDPair := IDPairFromFuncName(probes.RawTracepointSchedProcessExit)
	options.ActivatedProbes = append(options.ActivatedProbes, &manager.ProbeSelector{ProbeIdentificationPair: schedExitIDPair})

	return nil
}

// configureMapSizes sizes the cert collection maps
func configureMapSizes(options *manager.Options, cfg *config.Config) {
	options.MapSpecEditors[probes.SSLCertsStatemArgsMap] = manager.MapSpecEditor{
		MaxEntries: cfg.MaxTrackedConnections / 32,
		EditorFlag: manager.EditMaxEntries,
	}
	options.MapSpecEditors[probes.SSLCertsI2DX509ArgsMap] = manager.MapSpecEditor{
		MaxEntries: cfg.MaxTrackedConnections / 32,
		EditorFlag: manager.EditMaxEntries,
	}
	// a state lasts until the call that sent its flight returns, or up to handshakeStateTTL plus a
	// cleaner interval after its report when that call blocks, so it holds handshakes in flight
	options.MapSpecEditors[probes.SSLHandshakeStateMap] = manager.MapSpecEditor{
		MaxEntries: handshakeStateMapSize(cfg),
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
}

// ShrinkMaps sizes the cert collection maps to one entry, for tracers that don't collect certs
func ShrinkMaps(options *manager.Options) {
	for _, name := range []string{
		probes.SSLCertsStatemArgsMap,
		probes.SSLCertsI2DX509ArgsMap,
		probes.SSLHandshakeStateMap,
		probes.SSLCertInfoMap,
		probes.SSLCertLastSeenMap,
	} {
		options.MapSpecEditors[name] = manager.MapSpecEditor{MaxEntries: 1, EditorFlag: manager.EditMaxEntries}
	}
}

// minHandshakeStates is the handshake state map's size at the default max_tracked_connections:
// about 500 handshakes a second per side that each hold their state for the full TTL
const minHandshakeStates = 8192

// handshakeStateMapSize is the number of handshakes the state map holds at once. It holds
// handshakes in flight, not tracked certs, so it doesn't grow with the cert setting.
func handshakeStateMapSize(cfg *config.Config) uint32 {
	return max(cfg.MaxTrackedConnections/32, minHandshakeStates)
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

	// The uprobes can replace a state at the same key while the cleaner iterates, so it never
	// deletes during its pass: it collects the expired states, then cleans each one only if it
	// is still the state it saw.
	var expired []expiredHandshakeState
	var passNow int64
	interval := min(cfg.CertCollectionMapCleanerInterval, maxHandshakeCleanerInterval)
	p.handshakeStateMapCleaner.Start(interval, func() bool {
		expired = expired[:0]
		return true
	}, func() {
		for _, e := range expired {
			cleanExpiredHandshakeState(passNow, e, mapObj, certInfoMap, lastSeenMap)
		}
	}, func(now int64, key netebpf.SSLHandshakeKey, val netebpf.SSLHandshakeState) bool {
		passNow = now
		if handshakeStateExpired(now, val, handshakeStateTTL) {
			expired = append(expired, expiredHandshakeState{key: key, version: versionOf(val)})
		}
		return false
	})

	return nil
}

// expiredHandshakeState is a state the cleaner saw expire, keeping only what tells whether it
// changed since, so a pass doesn't buffer whole states
type expiredHandshakeState struct {
	key     netebpf.SSLHandshakeKey
	version handshakeStateVersion
}

// handshakeStateVersion holds the fields that change whenever the uprobes change a state: they
// refresh the timestamp on every change, and a new flight at the same key has a new one too
type handshakeStateVersion struct {
	timestamp, id       uint64
	reported, published uint8
}

func versionOf(state netebpf.SSLHandshakeState) handshakeStateVersion {
	return handshakeStateVersion{
		timestamp: state.Item.Timestamp,
		id:        state.Id,
		reported:  state.Reported,
		published: state.Published,
	}
}

// stateMap is the part of *ebpf.Map that cleaning a handshake state uses
type stateMap interface {
	Lookup(key, valueOut any) error
	Delete(key any) error
}

// cleanExpiredHandshakeState publishes and deletes an expired handshake state, unless the uprobes
// changed or removed it since the cleaner saw it. The check and the delete aren't atomic, so a
// change between them is still lost, but no longer one made at any point in the pass.
func cleanExpiredHandshakeState(now int64, e expiredHandshakeState, states stateMap, certInfoMap, lastSeenMap mapUpdater) {
	var cur netebpf.SSLHandshakeState
	if err := states.Lookup(&e.key, &cur); err != nil || versionOf(cur) != e.version {
		return
	}
	if err := publishExpiredHandshakeState(now, &cur, certInfoMap, lastSeenMap); err != nil {
		log.Debugf("failed to publish an expired TLS handshake state: %s", err)
	}
	if err := states.Delete(&e.key); err != nil && !errors.Is(err, ebpf.ErrKeyNotExist) {
		log.Debugf("failed to delete an expired TLS handshake state: %s", err)
	}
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
	lastSeenMap, err := maps.Map[uint64, uint64](lastSeenObj)
	if err != nil {
		return fmt.Errorf("setupSSLCertInfoMapCleaner failed to wrap last seen map: %w", err)
	}
	// read the last-seen times once per pass rather than once per cert
	lastSeen := make(map[uint64]uint64)
	p.sslCertInfoMapCleaner.Start(cfg.CertCollectionMapCleanerInterval, func() bool {
		if err := snapshotLastSeen(lastSeenMap.IterateWithBatchSize(defaultMapCleanerBatchSize), lastSeen); err != nil {
			// without last-seen times, certs still in use would expire, so skip this pass
			log.Warnf("skipping %s cleanup: failed to read %s: %v", probes.SSLCertInfoMap, probes.SSLCertLastSeenMap, err)
			return false
		}
		return true
	}, nil, certInfoExpired(func(certID uint64) uint64 { return lastSeen[certID] }))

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

// snapshotLastSeen replaces the contents of into with the entries from it
func snapshotLastSeen(it maps.GenericMapIterator[uint64, uint64], into map[uint64]uint64) error {
	clear(into)
	var certID, lastSeen uint64
	for it.Next(&certID, &lastSeen) {
		into[certID] = lastSeen
	}
	return it.Err()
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
