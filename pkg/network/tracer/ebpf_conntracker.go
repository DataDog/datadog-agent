// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && bpf

package tracer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"time"

	manager "github.com/DataDog/ebpf-manager"
	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/features"
	"github.com/prometheus/client_golang/prometheus"
	"go.uber.org/atomic"
	"golang.org/x/sys/unix"

	telemetryComp "github.com/DataDog/datadog-agent/comp/core/telemetry/def"
	telemetryimpl "github.com/DataDog/datadog-agent/comp/core/telemetry/impl"
	ddebpf "github.com/DataDog/datadog-agent/pkg/ebpf"
	"github.com/DataDog/datadog-agent/pkg/ebpf/bytecode"
	"github.com/DataDog/datadog-agent/pkg/ebpf/ksyms"
	"github.com/DataDog/datadog-agent/pkg/ebpf/maps"
	"github.com/DataDog/datadog-agent/pkg/ebpf/prebuilt"
	ebpftelemetry "github.com/DataDog/datadog-agent/pkg/ebpf/telemetry"
	"github.com/DataDog/datadog-agent/pkg/network"
	"github.com/DataDog/datadog-agent/pkg/network/config"
	netebpf "github.com/DataDog/datadog-agent/pkg/network/ebpf"
	"github.com/DataDog/datadog-agent/pkg/network/ebpf/probes"
	"github.com/DataDog/datadog-agent/pkg/network/netlink"
	"github.com/DataDog/datadog-agent/pkg/network/tracer/offsetguess"
	"github.com/DataDog/datadog-agent/pkg/network/usm/buildmode"
	"github.com/DataDog/datadog-agent/pkg/process/util"
	ebpfkernel "github.com/DataDog/datadog-agent/pkg/security/ebpf/kernel"
	"github.com/DataDog/datadog-agent/pkg/util/kernel"
	"github.com/DataDog/datadog-agent/pkg/util/kernel/netns"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	ddsync "github.com/DataDog/datadog-agent/pkg/util/sync"
)

var zero uint32

var tuplePool = ddsync.NewDefaultTypedPool[netebpf.ConntrackTuple]()

const (
	ebpfConntrackerModuleName = "network_tracer__ebpf_conntracker"

	// maxActive configures the maximum number of instances of the kretprobe-probed functions handled simultaneously.
	maxActive = 512

	// defaultConntrackInitAsyncTimeout is the deadline of the background initial
	// conntrack dump when network_config.conntrack_init_async_timeout is unset
	// (a zero or negative value), for instance when the config was built
	// directly instead of from the schema. The slowest dump observed so far
	// took 87s (1.3M conntrack entries across ~176 namespaces), and startup
	// contention slows it further, so the default leaves it an order of
	// magnitude of headroom.
	defaultConntrackInitAsyncTimeout = 5 * time.Minute
)

var defaultBuckets = []float64{10, 25, 50, 75, 100, 250, 500, 1000, 10000}

// conntrackInitBuckets covers the observed range of initial dump durations,
// from a fraction of a second on quiet hosts to minutes on hosts with millions
// of conntrack entries and many network namespaces.
var conntrackInitBuckets = []float64{100e6, 500e6, 1e9, 2.5e9, 5e9, 10e9, 30e9, 60e9, 120e9}

// States of the eBPF conntracker's initial conntrack dump, reported by
// ebpfConntracker.BackfillState in the tracer's status output. When the dump
// runs in the background (network_config.conntrack_init_async), connections
// created before it finishes lack NAT translations, so the state says whether
// the conntrack map is fully seeded yet.
const (
	// backfillComplete is the state of a conntracker whose initial conntrack
	// dump seeded the conntrack map: after a synchronous dump, or once a
	// background dump finished successfully. It is the zero value so a
	// conntracker built before this state was introduced reports complete.
	backfillComplete int32 = iota
	// backfillRunning is the state while a background initial conntrack dump
	// is still running
	backfillRunning
	// backfillTimeout is the state of a background initial conntrack dump that
	// exceeded conntrack_init_async_timeout
	backfillTimeout
	// backfillCancelled is the state of a background initial conntrack dump
	// aborted by closing the conntracker
	backfillCancelled
	// backfillFailed is the state of a background initial conntrack dump that
	// returned an error
	backfillFailed
)

// backfillStateNames holds the status-output name of every backfill state.
var backfillStateNames = map[int32]string{
	backfillComplete:  "complete",
	backfillRunning:   "running",
	backfillTimeout:   "timeout",
	backfillCancelled: "cancelled",
	backfillFailed:    "failed",
}

// Results of the eBPF conntracker's background initial conntrack dump, used as
// the result tag of its init_backfill_total counter.
const (
	// backfillResultCompleted is used when the background dump finished and
	// seeded the conntrack map
	backfillResultCompleted = "completed"
	// backfillResultTimeout is used when the background dump exceeded
	// conntrack_init_async_timeout
	backfillResultTimeout = "timeout"
	// backfillResultCancelled is used when the background dump was aborted by
	// closing the conntracker
	backfillResultCancelled = "cancelled"
	// backfillResultFailed is used when the background dump returned an error
	backfillResultFailed = "failed"
)

var conntrackerTelemetry = struct {
	getsDuration        telemetryComp.Histogram
	unregistersDuration telemetryComp.Histogram
	getsTotal           telemetryComp.Counter
	unregistersTotal    telemetryComp.Counter
	registersTotal      *prometheus.Desc
	initDuration        telemetryComp.Histogram
	initEntries         telemetryComp.Gauge
	initNamespaces      telemetryComp.Gauge
	initTotal           telemetryComp.Counter
	initBackfillTotal   telemetryComp.Counter
}{
	telemetryimpl.GetCompatComponent().NewHistogram(ebpfConntrackerModuleName, "gets_duration_nanoseconds", []string{}, "Histogram measuring the time spent retrieving connection tuples from the EBPF map", defaultBuckets),
	telemetryimpl.GetCompatComponent().NewHistogram(ebpfConntrackerModuleName, "unregisters_duration_nanoseconds", []string{}, "Histogram measuring the time spent deleting connection tuples from the EBPF map", defaultBuckets),
	telemetryimpl.GetCompatComponent().NewCounter(ebpfConntrackerModuleName, "gets_total", []string{}, "Counter measuring the total number of attempts to get connection tuples from the EBPF map"),
	telemetryimpl.GetCompatComponent().NewCounter(ebpfConntrackerModuleName, "unregisters_total", []string{}, "Counter measuring the total number of attempts to delete connection tuples from the EBPF map"),
	prometheus.NewDesc(ebpfConntrackerModuleName+"__registers_total", "Counter measuring the total number of attempts to update/create connection tuples in the EBPF map", nil, nil),
	telemetryimpl.GetCompatComponent().NewHistogram(ebpfConntrackerModuleName, "init_duration_nanoseconds", []string{}, "Histogram measuring the time spent on the eBPF conntracker's initial conntrack dump", conntrackInitBuckets),
	telemetryimpl.GetCompatComponent().NewGauge(ebpfConntrackerModuleName, "init_entries", []string{}, "Gauge measuring the number of netlink messages read during the eBPF conntracker's initial conntrack dump, including the end-of-dump message"),
	telemetryimpl.GetCompatComponent().NewGauge(ebpfConntrackerModuleName, "init_namespaces", []string{}, "Gauge measuring the number of network namespaces dumped by the most recent initial conntrack dump"),
	telemetryimpl.GetCompatComponent().NewCounter(ebpfConntrackerModuleName, "init_total", []string{"result"}, "Counter measuring the result of the eBPF conntracker init, including the netlink fallback taken when it fails, tagged by result: ok (eBPF conntracker initialized), timeout-ebpf (its initial dump timed out and the netlink conntracker was used), fallback-netlink (it failed otherwise and the netlink conntracker was used) or fatal (no conntracker could be initialized)"),
	telemetryimpl.GetCompatComponent().NewCounter(ebpfConntrackerModuleName, "init_backfill_total", []string{"result"}, "Counter measuring the outcome of the eBPF conntracker's background initial conntrack dump (network_config.conntrack_init_async), tagged by result: completed (the conntrack map was seeded), timeout (the dump exceeded network_config.conntrack_init_async_timeout, so pre-existing NAT'd connections stay without translations), cancelled (the conntracker was closed during the dump) or failed (the dump returned an error, with the same consequence as timeout)"),
}

type ebpfConntracker struct {
	m            *manager.Manager
	ctMap        *maps.GenericMap[netebpf.ConntrackTuple, netebpf.ConntrackTuple]
	telemetryMap *maps.GenericMap[uint32, netebpf.ConntrackTelemetry]
	rootNS       uint32
	// only kept around for stats purposes from initial dump
	consumer *netlink.Consumer

	// backfillState is the state of the initial conntrack dump: it is
	// backfillComplete once the dump seeded the conntrack map, whether it ran
	// synchronously before this conntracker was returned or in the background
	// afterwards. Read through BackfillState for the status output.
	backfillState atomic.Int32

	// backfillCancel cancels the background initial dump and backfillDone is
	// closed once that dump fully exited, releasing the ctnetlink_fill_info
	// probe and the netlink consumer it used. Both are nil when the dump ran
	// synchronously before the conntracker was returned. They are set before
	// the goroutine starts and never change afterwards, so Close can read them
	// without synchronization.
	backfillCancel context.CancelFunc
	backfillDone   chan struct{}

	stop chan struct{}

	isPrebuilt bool
}

var ebpfConntrackerCORECreator func(cfg *config.Config) (*manager.Manager, error) = getCOREConntracker
var ebpfConntrackerRCCreator func(cfg *config.Config) (*manager.Manager, error) = getRCConntracker
var ebpfConntrackerPrebuiltCreator func(cfg *config.Config) (*manager.Manager, error) = getPrebuiltConntracker
var verifyKernelFuncs = ksyms.VerifyKernelFuncs

// NewEBPFConntracker creates a netlink.Conntracker that monitor conntrack NAT entries via eBPF
func NewEBPFConntracker(cfg *config.Config, telemetrycomp telemetryComp.Component) (netlink.Conntracker, error) {
	allowRC := cfg.EnableRuntimeCompiler
	var m *manager.Manager
	var err error
	if cfg.EnableCORE {
		m, err = ebpfConntrackerCORECreator(cfg)
		if err != nil {
			if cfg.EnableRuntimeCompiler && cfg.AllowRuntimeCompiledFallback {
				log.Warnf("error loading CO-RE conntracker, falling back to runtime compiled: %s", err)
			} else if cfg.AllowPrebuiltFallback {
				allowRC = false
				log.Warnf("error loading CO-RE conntracker, falling back to prebuilt: %s", err)
			} else {
				return nil, fmt.Errorf("error loading CO-RE conntracker: %w", err)
			}
		}
	}

	if m == nil && allowRC {
		m, err = ebpfConntrackerRCCreator(cfg)
		if err != nil {
			if !cfg.AllowPrebuiltFallback {
				return nil, fmt.Errorf("unable to compile ebpf conntracker: %w", err)
			}

			log.Warnf("unable to compile ebpf conntracker, falling back to prebuilt ebpf conntracker: %s", err)
		}
	}

	var isPrebuilt bool
	if m == nil {
		m, err = ebpfConntrackerPrebuiltCreator(cfg)
		if err != nil {
			return nil, fmt.Errorf("could not load prebuilt ebpf conntracker: %w", err)
		}

		isPrebuilt = true
	}

	if isPrebuilt && prebuilt.IsDeprecated() {
		log.Warn("using deprecated prebuilt conntracker")
	}

	err = m.Start()
	if err != nil {
		stopManager(m)
		return nil, fmt.Errorf("failed to start ebpf conntracker: %w", err)
	}

	ddebpf.AddProbeFDMappings(m)

	ctMap, err := maps.GetMap[netebpf.ConntrackTuple, netebpf.ConntrackTuple](m, probes.ConntrackMap)
	if err != nil {
		stopManager(m)
		return nil, fmt.Errorf("unable to get conntrack map: %w", err)
	}

	telemetryMap, err := maps.GetMap[uint32, netebpf.ConntrackTelemetry](m, probes.ConntrackTelemetryMap)
	if err != nil {
		stopManager(m)
		return nil, fmt.Errorf("unable to get telemetry map: %w", err)
	}

	rootNS, err := netns.GetNetNsInoFromPid(cfg.ProcRoot, 1)
	if err != nil {
		stopManager(m)
		return nil, fmt.Errorf("could not find network root namespace: %w", err)
	}

	e := &ebpfConntracker{
		m:            m,
		ctMap:        ctMap,
		telemetryMap: telemetryMap,
		rootNS:       rootNS,
		stop:         make(chan struct{}),
		isPrebuilt:   isPrebuilt,
	}

	// Run the initial dump in the background so the tracer starts without
	// waiting for it: the dump backfills NAT state for connections created
	// before system-probe started (long-lived ClusterIP DNAT, SNAT egress,
	// sidecar REDIRECT), and hosts with large conntrack tables or many network
	// namespaces can spend minutes in it. A slow dump no longer falls back to
	// the netlink conntracker either, which would only redo the same dump.
	if cfg.ConntrackInitAsync {
		e.startInitialDumpAsync(cfg, telemetrycomp)
		return e, nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), cfg.ConntrackInitTimeout)
	defer cancel()

	err = e.dumpInitialTables(ctx, cfg, telemetrycomp)
	if err != nil {
		// release the eBPF objects so no probes stay attached and no maps stay
		// loaded once the caller falls back to the netlink conntracker
		stopManager(m)
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, fmt.Errorf("could not initialize conntrack after %s: %w", cfg.ConntrackInitTimeout, err)
		}
		return nil, err
	}
	log.Infof("initialized ebpf conntracker")
	return e, nil
}

// startInitialDumpAsync starts the initial conntrack dump in the background,
// under its own deadline: the blocking conntrack_init_timeout budget is far
// too small for the hosts that need this (the slowest dump observed took 87s
// over 1.3M entries and ~176 namespaces), so the background deadline comes
// from conntrack_init_async_timeout instead. Connections created before the
// dump finishes lack NAT translations until it does; connections created
// after the probes attached are captured by the insert probes either way,
// and both writers update the conntrack map with BPF_ANY, so a connection
// seen by both is harmless.
func (e *ebpfConntracker) startInitialDumpAsync(cfg *config.Config, telemetrycomp telemetryComp.Component) {
	timeout := cfg.ConntrackInitAsyncTimeout
	if timeout <= 0 {
		timeout = defaultConntrackInitAsyncTimeout
	}

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	e.backfillCancel = cancel
	e.backfillDone = make(chan struct{})
	e.backfillState.Store(backfillRunning)

	go func() {
		defer close(e.backfillDone)
		defer cancel()

		err := e.dumpInitialTables(ctx, cfg, telemetrycomp)
		switch {
		case err == nil:
			e.backfillState.Store(backfillComplete)
			conntrackerTelemetry.initBackfillTotal.Inc(backfillResultCompleted)
			log.Infof("background initial conntrack dump completed, connections created before system-probe started now have NAT translations")
		case errors.Is(err, context.DeadlineExceeded):
			e.backfillState.Store(backfillTimeout)
			conntrackerTelemetry.initBackfillTotal.Inc(backfillResultTimeout)
			log.Warnf("background initial conntrack dump timed out after %s, connections created before system-probe started will not get NAT translations; increase network_config.conntrack_init_async_timeout if the conntrack tables are this large", timeout)
		case errors.Is(err, context.Canceled):
			e.backfillState.Store(backfillCancelled)
			conntrackerTelemetry.initBackfillTotal.Inc(backfillResultCancelled)
			log.Infof("background initial conntrack dump cancelled, connections created before system-probe started were not all dumped")
		default:
			e.backfillState.Store(backfillFailed)
			conntrackerTelemetry.initBackfillTotal.Inc(backfillResultFailed)
			log.Warnf("background initial conntrack dump failed, connections created before system-probe started will not get NAT translations: %s", err)
		}
	}()
}

// BackfillState returns the state of the initial conntrack dump, for the
// tracer's status output: "running" while the background dump still seeds the
// conntrack map, "complete" once it did, or why it stopped early ("timeout",
// "cancelled" or "failed"). Until it completes, connections created before
// system-probe started may lack NAT translations.
func (e *ebpfConntracker) BackfillState() string {
	if name, ok := backfillStateNames[e.backfillState.Load()]; ok {
		return name
	}
	return "unknown"
}

// stopManager releases the eBPF objects a conntracker manager loaded: it
// detaches the probes, closes the maps and removes their reporting mappings.
// It is used by Close and by the initialization error paths, so a failed init
// leaves nothing attached.
func stopManager(m *manager.Manager) {
	ddebpf.RemoveNameMappings(m)
	err := m.Stop(manager.CleanAll)
	if err != nil {
		log.Warnf("error cleaning up ebpf conntrack: %s", err)
	}
}

// dumpInitialTables performs the initial conntrack dump that seeds the eBPF
// conntrack maps, and reports telemetry for it: how long it took and how many
// netlink messages and namespaces were read (partial values if the dump was
// interrupted). The init result itself is reported by newConntracker, which
// also sees the failures that happen before the dump.
func (e *ebpfConntracker) dumpInitialTables(ctx context.Context, cfg *config.Config, telemetrycomp telemetryComp.Component) (err error) {
	start := time.Now()

	defer func() {
		conntrackerTelemetry.initDuration.Observe(float64(time.Since(start).Nanoseconds()))
		if e.consumer != nil {
			entries, namespaces := e.consumer.InitialDumpStats()
			conntrackerTelemetry.initEntries.Set(float64(entries))
			conntrackerTelemetry.initNamespaces.Set(float64(namespaces))
		}
	}()

	// the ctnetlink_fill_info probe only exists to fill the conntrack map from
	// this dump: connections created after the probes attached are captured by
	// the insert probes. Detach it once the dump finishes, whatever its outcome
	// -- the background dump's failures no longer reach the caller, so the
	// detach can't stay on the success path only. It runs after the consumer
	// stopped, so the dump is no longer using the probe when it goes away.
	defer func() {
		if err := e.m.DetachHook(manager.ProbeIdentificationPair{EBPFFuncName: probes.ConntrackFillInfo}); err != nil {
			log.Debugf("detachHook %s : %s", probes.ConntrackFillInfo, err)
		}
	}()

	e.consumer, err = netlink.NewConsumer(cfg, telemetrycomp)
	if err != nil {
		return err
	}
	// Stop also interrupts the dump if it is still running when this function
	// returns, and waits for the dump goroutine to exit, so no dump goroutine
	// or netlink socket outlives the conntracker init
	defer e.consumer.Stop()

	for _, family := range []uint8{unix.AF_INET, unix.AF_INET6} {
		if err = dumpConntrackTable(ctx, e, family); err != nil {
			return err
		}
	}
	return nil
}

// dumpConntrackTable dumps one address family of the conntrack table and waits
// for the dump's outcome. It is a variable so tests can substitute a dump that
// blocks, fails or completes without touching netlink or the kernel.
var dumpConntrackTable = func(ctx context.Context, e *ebpfConntracker, family uint8) error {
	done, err := e.consumer.DumpAndDiscardTable(ctx, family)
	if err != nil {
		return err
	}

	return e.processEvents(ctx, done)
}

func (e *ebpfConntracker) processEvents(ctx context.Context, done <-chan bool) error {
	// check the context first so an expired deadline wins even if the dump
	// already finished
	if err := ctx.Err(); err != nil {
		return err
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case completed := <-done:
			if completed {
				return nil
			}
			// the dump was aborted; an expired deadline is the reason when the
			// context is done, otherwise the consumer was stopped
			if err := ctx.Err(); err != nil {
				return err
			}
			return netlink.ErrDumpAborted
		}
	}
}

func toConntrackTupleFromTuple(src *netebpf.ConntrackTuple, stats *network.ConnectionTuple) {
	src.Sport = stats.SPort
	src.Dport = stats.DPort
	src.Saddr_l, src.Saddr_h = util.ToLowHigh(stats.Source)
	src.Daddr_l, src.Daddr_h = util.ToLowHigh(stats.Dest)
	src.Metadata = 0
	switch stats.Type {
	case network.TCP:
		src.Metadata |= uint32(netebpf.TCP)
	case network.UDP:
		src.Metadata |= uint32(netebpf.UDP)
	}
	switch stats.Family {
	case network.AFINET:
		src.Metadata |= uint32(netebpf.IPv4)
	case network.AFINET6:
		src.Metadata |= uint32(netebpf.IPv6)
	}
}

// GetType returns a string describing whether the conntracker is "ebpf" or "netlink"
func (e *ebpfConntracker) GetType() string {
	return "ebpf"
}

func (e *ebpfConntracker) GetTranslationForConn(stats *network.ConnectionTuple) *network.IPTranslation {
	start := time.Now()
	src := tuplePool.Get()
	defer tuplePool.Put(src)

	toConntrackTupleFromTuple(src, stats)
	if log.ShouldLog(log.TraceLvl) {
		log.Tracef("looking up in conntrack (stats): %s", stats)
	}

	// Try the lookup in the root namespace first, since usually
	// NAT rules referencing conntrack are installed there instead
	// of other network namespaces (for pods, for instance)
	src.Netns = e.rootNS
	if log.ShouldLog(log.TraceLvl) {
		log.Tracef("looking up in conntrack (tuple): %s", src)
	}
	dst := e.get(src)
	if dst == nil && stats.NetNS != e.rootNS {
		// Perform another lookup, this time using the connection namespace
		src.Netns = stats.NetNS
		if log.ShouldLog(log.TraceLvl) {
			log.Tracef("looking up in conntrack (tuple,netns): %s", src)
		}
		dst = e.get(src)
	}

	if dst == nil {
		return nil
	}
	defer tuplePool.Put(dst)

	conntrackerTelemetry.getsTotal.Inc()
	conntrackerTelemetry.getsDuration.Observe(float64(time.Since(start).Nanoseconds()))
	return &network.IPTranslation{
		ReplSrcIP:   dst.SourceAddress(),
		ReplDstIP:   dst.DestAddress(),
		ReplSrcPort: dst.Sport,
		ReplDstPort: dst.Dport,
	}
}

func (*ebpfConntracker) IsSampling() bool {
	return false
}

func (e *ebpfConntracker) get(src *netebpf.ConntrackTuple) *netebpf.ConntrackTuple {
	dst := tuplePool.Get()
	if err := e.ctMap.Lookup(src, dst); err != nil {
		if !errors.Is(err, ebpf.ErrKeyNotExist) {
			log.Warnf("error looking up connection in ebpf conntrack map: %s", err)
		}
		tuplePool.Put(dst)
		return nil
	}
	return dst
}

func (e *ebpfConntracker) delete(key *netebpf.ConntrackTuple) {
	start := time.Now()
	defer func() {
		conntrackerTelemetry.unregistersDuration.Observe(float64(time.Since(start).Nanoseconds()))
	}()

	if err := e.ctMap.Delete(key); err != nil {
		if errors.Is(err, ebpf.ErrKeyNotExist) {
			if log.ShouldLog(log.TraceLvl) {
				log.Tracef("connection does not exist in ebpf conntrack map: %s", key)
			}

			return
		}

		log.Warnf("unable to delete conntrack entry from eBPF map: %s", err)
		return
	}

	conntrackerTelemetry.unregistersTotal.Inc()
}

func (e *ebpfConntracker) deleteTranslationNs(key *netebpf.ConntrackTuple, ns uint32) *netebpf.ConntrackTuple {
	key.Netns = ns
	dst := e.get(key)
	e.delete(key)
	if dst != nil {
		e.delete(dst)
	}

	return dst
}

func (e *ebpfConntracker) DeleteTranslation(stats *network.ConnectionTuple) {
	key := tuplePool.Get()
	defer tuplePool.Put(key)

	toConntrackTupleFromTuple(key, stats)

	// attempt a delete from both root and connection's network namespace
	if dst := e.deleteTranslationNs(key, e.rootNS); dst != nil {
		tuplePool.Put(dst)
	}

	if dst := e.deleteTranslationNs(key, stats.NetNS); dst != nil {
		tuplePool.Put(dst)
	}
}

func (e *ebpfConntracker) GetTelemetryMap() *ebpf.Map {
	return e.telemetryMap.Map()
}

func (e *ebpfConntracker) Close() {
	// cancel the background initial dump, if one is running, and wait for it
	// to exit: it holds the ctnetlink_fill_info probe attached and a netlink
	// consumer open, both released only once it exits, and the manager must
	// not be stopped while the dump still uses its probes and maps.
	if e.backfillCancel != nil {
		e.backfillCancel()
	}
	if e.backfillDone != nil {
		<-e.backfillDone
	}
	stopManager(e.m)
	close(e.stop)
}

// DumpCachedTable dumps the cached conntrack NAT entries grouped by network namespace
func (e *ebpfConntracker) DumpCachedTable(ctx context.Context) (map[uint32][]netlink.DebugConntrackEntry, error) {
	src := tuplePool.Get()
	defer tuplePool.Put(src)
	dst := tuplePool.Get()
	defer tuplePool.Put(dst)

	entries := make(map[uint32][]netlink.DebugConntrackEntry)

	it := e.ctMap.Iterate()
	for it.Next(src, dst) {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}

		_, ok := entries[src.Netns]
		if !ok {
			entries[src.Netns] = []netlink.DebugConntrackEntry{}
		}
		entries[src.Netns] = append(entries[src.Netns], netlink.DebugConntrackEntry{
			Family: src.Family().String(),
			Proto:  src.Type().String(),
			Origin: netlink.DebugConntrackTuple{
				Src: netip.AddrPortFrom(src.SourceAddress().Addr, src.Sport),
				Dst: netip.AddrPortFrom(src.DestAddress().Addr, src.Dport),
			},
			Reply: netlink.DebugConntrackTuple{
				Src: netip.AddrPortFrom(dst.SourceAddress().Addr, dst.Sport),
				Dst: netip.AddrPortFrom(dst.DestAddress().Addr, dst.Dport),
			},
		})
	}
	if it.Err() != nil {
		return nil, it.Err()
	}
	return entries, nil
}

// Describe returns all descriptions of the collector
func (e *ebpfConntracker) Describe(ch chan<- *prometheus.Desc) {
	ch <- conntrackerTelemetry.registersTotal
}

// Collect returns the current state of all metrics of the collector. The eBPF
// register count is a running total and is published as-is, so that Collect
// changes no state: every Gather of the telemetry registry calls it.
func (e *ebpfConntracker) Collect(ch chan<- prometheus.Metric) {
	ebpfTelemetry := &netebpf.ConntrackTelemetry{}
	if err := e.telemetryMap.Lookup(&zero, ebpfTelemetry); err != nil {
		log.Tracef("error retrieving the telemetry struct: %s", err)
	} else {
		ch <- prometheus.MustNewConstMetric(conntrackerTelemetry.registersTotal, prometheus.CounterValue, float64(ebpfTelemetry.Registers))
	}
}

func getManager(cfg *config.Config, buf io.ReaderAt, opts manager.Options, buildMode buildmode.Type) (*manager.Manager, error) {
	conntrackMaps := []*manager.Map{
		{Name: probes.ConntrackMap},
		{Name: probes.ConntrackTelemetryMap},
	}

	conntrackProbes := []*manager.Probe{
		{
			ProbeIdentificationPair: manager.ProbeIdentificationPair{
				EBPFFuncName: probes.ConntrackFillInfo,
				UID:          "conntracker",
			},
			MatchFuncName: "^ctnetlink_fill_info(\\.constprop\\.0)?$",
		},
	}

	// Determine which probe(s) to use based on buildMode, kernel version and availability
	// - prebuilt or kernel version < 4.11: alternate probes are not supported, use default probe
	// - CO-RE/runtime compiled: use default probe if available, otherwise fall back to alternate probes
	useDefaultProbe := true
	alternateProbesSupported, err := ebpfConntrackerAlternateProbesSupportedOnKernel()
	if err != nil {
		return nil, fmt.Errorf("could not check if ebpf conntracker alternate probes are supported on kernel: %w", err)
	}
	if buildMode != buildmode.Prebuilt && alternateProbesSupported {
		missing, err := verifyKernelFuncs("__nf_conntrack_hash_insert")
		if err != nil {
			return nil, fmt.Errorf("error verifying kernel function for conntracker: %s", err)
		}
		if len(missing) > 0 {
			useDefaultProbe = false
			log.Info("__nf_conntrack_hash_insert not available")
		}
	}

	if useDefaultProbe {
		log.Infof("using __nf_conntrack_hash_insert probe for conntracker (buildMode %s)", buildMode)
		conntrackProbes = append(conntrackProbes, &manager.Probe{
			ProbeIdentificationPair: manager.ProbeIdentificationPair{
				EBPFFuncName: probes.ConntrackHashInsert,
				UID:          "conntracker",
			},
		})
	} else {
		log.Infof("using __nf_conntrack_confirm and nf_conntrack_hash_check_insert probes for conntracker (buildMode %s)", buildMode)
		conntrackMaps = append(conntrackMaps, &manager.Map{Name: probes.ConntrackArgsMap})
		conntrackProbes = append(conntrackProbes,
			&manager.Probe{
				ProbeIdentificationPair: manager.ProbeIdentificationPair{
					EBPFFuncName: probes.ConntrackConfirmReturn,
					UID:          "conntracker",
				},
			},
			&manager.Probe{
				ProbeIdentificationPair: manager.ProbeIdentificationPair{
					EBPFFuncName: probes.ConntrackConfirm,
					UID:          "conntracker",
				},
			},
			&manager.Probe{
				ProbeIdentificationPair: manager.ProbeIdentificationPair{
					EBPFFuncName: probes.ConntrackHashCheckInsertReturn,
					UID:          "conntracker",
				},
			},
			&manager.Probe{
				ProbeIdentificationPair: manager.ProbeIdentificationPair{
					EBPFFuncName: probes.ConntrackHashCheckInsert,
					UID:          "conntracker",
				},
			},
		)
	}

	mgr := ddebpf.NewManagerWithDefault(&manager.Manager{
		Maps:     conntrackMaps,
		PerfMaps: []*manager.PerfMap{},
		Probes:   conntrackProbes,
	}, "conntrack", &ebpftelemetry.ErrorsTelemetryModifier{})

	opts.DefaultKprobeAttachMethod = manager.AttachKprobeWithPerfEventOpen
	if cfg.AttachKprobesWithKprobeEventsABI {
		opts.DefaultKprobeAttachMethod = manager.AttachKprobeWithKprobeEvents
	}
	opts.DefaultKProbeMaxActive = maxActive

	pid, err := kernel.RootNSPID()
	if err != nil {
		return nil, errors.New("failed to get system-probe pid in root pid namespace")
	}

	opts.ConstantEditors = append(opts.ConstantEditors, manager.ConstantEditor{
		Name:  "systemprobe_pid",
		Value: uint64(pid),
	})

	if opts.MapSpecEditors == nil {
		opts.MapSpecEditors = make(map[string]manager.MapSpecEditor)
	}
	opts.MapSpecEditors[probes.ConntrackMap] = manager.MapSpecEditor{MaxEntries: uint32(cfg.ConntrackMaxStateSize), EditorFlag: manager.EditMaxEntries}
	if opts.MapEditors == nil {
		opts.MapEditors = make(map[string]*ebpf.Map)
	}
	opts.BypassEnabled = cfg.BypassEnabled

	if err := features.HaveMapType(ebpf.LRUHash); err == nil {
		me := opts.MapSpecEditors[probes.ConntrackMap]
		me.Type = ebpf.LRUHash
		me.EditorFlag |= manager.EditType
		opts.MapSpecEditors[probes.ConntrackMap] = me
	}

	err = mgr.InitWithOptions(buf, &opts)
	if err != nil {
		return nil, err
	}
	ddebpf.AddNameMappings(mgr.Manager, ebpfConntrackerModule)
	return mgr.Manager, nil
}

// ebpfConntrackerModule is the module the eBPF conntracker's maps and programs are reported under
const ebpfConntrackerModule = "npm_conntracker"

var errPrebuiltConntrackerUnsupported = errors.New("prebuilt ebpf conntracker requires kernel version 4.14 or higher or a RHEL kernel with backported eBPF support")
var errCOREConntrackerUnsupported = errors.New("CO-RE ebpf conntracker requires kernel version 4.14 or higher or a RHEL kernel with backported eBPF support")

func getPrebuiltConntracker(cfg *config.Config) (*manager.Manager, error) {
	supportedOnKernel, err := ebpfPrebuiltConntrackerSupportedOnKernel()
	if err != nil {
		return nil, fmt.Errorf("could not check if prebuilt ebpf conntracker is supported on kernel: %w", err)
	}
	if !supportedOnKernel {
		return nil, errPrebuiltConntrackerUnsupported
	}

	buf, err := netebpf.ReadConntrackBPFModule(cfg.BPFDir)
	if err != nil {
		return nil, fmt.Errorf("could not read bpf module: %s", err)
	}
	defer buf.Close()

	offsetBuf, err := netebpf.ReadOffsetBPFModule(cfg.BPFDir)
	if err != nil {
		return nil, fmt.Errorf("could not load offset guessing module: %w", err)
	}
	defer offsetBuf.Close()

	constants, err := offsetguess.RunOffsetGuessing(cfg, offsetBuf, func() (offsetguess.OffsetGuesser, error) {
		return offsetguess.NewConntrackOffsetGuesser(cfg)
	})
	if err != nil {
		return nil, fmt.Errorf("could not guess offsets for ebpf conntracker: %w", err)
	}

	opts := manager.Options{ConstantEditors: constants}
	return getManager(cfg, buf, opts, buildmode.Prebuilt)
}

func ebpfPrebuiltConntrackerSupportedOnKernel() (bool, error) {
	kv, err := ebpfkernel.NewKernelVersion()
	if err != nil {
		return false, fmt.Errorf("could not get kernel version: %s", err)
	}

	if kv.Code >= ebpfkernel.Kernel4_14 || kv.IsRH7Kernel() {
		return true, nil
	}
	return false, nil
}

func ebpfCOREConntrackerSupportedOnKernel() (bool, error) {
	kv, err := ebpfkernel.NewKernelVersion()
	if err != nil {
		return false, fmt.Errorf("could not get kernel version: %s", err)
	}

	if kv.Code >= ebpfkernel.Kernel4_14 || kv.IsRH7Kernel() {
		return true, nil
	}
	return false, nil
}

func ebpfConntrackerAlternateProbesSupportedOnKernel() (bool, error) {
	kv, err := ebpfkernel.NewKernelVersion()
	if err != nil {
		return false, fmt.Errorf("could not get kernel version: %s", err)
	}

	if kv.Code >= ebpfkernel.Kernel4_11 {
		return true, nil
	}
	return false, nil
}

func getRCConntracker(cfg *config.Config) (*manager.Manager, error) {
	buf, err := getRuntimeCompiledConntracker(cfg)
	if err != nil {
		return nil, err
	}
	defer buf.Close()

	return getManager(cfg, buf, manager.Options{}, buildmode.RuntimeCompiled)
}

func getCOREConntracker(cfg *config.Config) (*manager.Manager, error) {
	supportedOnKernel, err := ebpfCOREConntrackerSupportedOnKernel()
	if err != nil {
		return nil, fmt.Errorf("could not check if CO-RE ebpf conntracker is supported on kernel: %w", err)
	}
	if !supportedOnKernel {
		return nil, errCOREConntrackerUnsupported
	}

	alternateProbesSupported, err := ebpfConntrackerAlternateProbesSupportedOnKernel()
	if err != nil {
		return nil, fmt.Errorf("could not check if alternate probes are supported on kernel: %w", err)
	}

	var m *manager.Manager
	err = ddebpf.LoadCOREAsset("conntrack.o", func(ar bytecode.AssetReader, o manager.Options) error {
		o.ConstantEditors = append(o.ConstantEditors,
			boolConst("tcpv4_enabled", cfg.CollectTCPv4Conns),
			boolConst("udpv4_enabled", cfg.CollectUDPv4Conns),
			boolConst("tcpv6_enabled", cfg.CollectTCPv6Conns),
			boolConst("udpv6_enabled", cfg.CollectUDPv6Conns),
		)
		if !alternateProbesSupported {
			o.ExcludedFunctions = append(o.ExcludedFunctions,
				probes.ConntrackConfirm,
				probes.ConntrackConfirmReturn,
				probes.ConntrackHashCheckInsert,
				probes.ConntrackHashCheckInsertReturn,
			)
		}
		m, err = getManager(cfg, ar, o, buildmode.CORE)
		return err
	})
	return m, err
}

func boolConst(name string, value bool) manager.ConstantEditor {
	c := manager.ConstantEditor{
		Name:  name,
		Value: uint64(1),
	}
	if !value {
		c.Value = uint64(0)
	}

	return c
}
