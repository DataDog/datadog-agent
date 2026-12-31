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
	// maxActive configures the maximum number of instances of the kretprobe-probed functions handled simultaneously.
	maxActive = 512

	// maxBackfillDeletes bounds the number of conntrack deletes recorded while
	// the background initial dump runs, to be replayed once it ends.
	maxBackfillDeletes = 1 << 16
)

var defaultBuckets = []float64{10, 25, 50, 75, 100, 250, 500, 1000, 10000}

// conntrackInitBuckets covers the observed range of initial dump durations,
// from a fraction of a second on quiet hosts to minutes on hosts with millions
// of conntrack entries and many network namespaces.
var conntrackInitBuckets = []float64{100e6, 500e6, 1e9, 2.5e9, 5e9, 10e9, 30e9, 60e9, 120e9}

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
}{
	telemetryimpl.GetCompatComponent().NewHistogram(ebpfConntrackerModuleName, "gets_duration_nanoseconds", []string{}, "Histogram measuring the time spent retrieving connection tuples from the EBPF map", defaultBuckets),
	telemetryimpl.GetCompatComponent().NewHistogram(ebpfConntrackerModuleName, "unregisters_duration_nanoseconds", []string{}, "Histogram measuring the time spent deleting connection tuples from the EBPF map", defaultBuckets),
	telemetryimpl.GetCompatComponent().NewCounter(ebpfConntrackerModuleName, "gets_total", []string{}, "Counter measuring the total number of attempts to get connection tuples from the EBPF map"),
	telemetryimpl.GetCompatComponent().NewCounter(ebpfConntrackerModuleName, "unregisters_total", []string{}, "Counter measuring the total number of attempts to delete connection tuples from the EBPF map"),
	prometheus.NewDesc(ebpfConntrackerModuleName+"__registers_total", "Counter measuring the total number of attempts to update/create connection tuples in the EBPF map", nil, nil),
	telemetryimpl.GetCompatComponent().NewHistogram(ebpfConntrackerModuleName, "init_duration_nanoseconds", []string{}, "Histogram measuring the time spent on the eBPF conntracker's initial conntrack dump", conntrackInitBuckets),
	telemetryimpl.GetCompatComponent().NewGauge(ebpfConntrackerModuleName, "init_entries", []string{}, "Gauge measuring the number of netlink messages read during the eBPF conntracker's initial conntrack dump, including the end-of-dump message"),
	telemetryimpl.GetCompatComponent().NewGauge(ebpfConntrackerModuleName, "init_namespaces", []string{}, "Gauge measuring the number of network namespaces dumped by the most recent initial conntrack dump"),
	telemetryimpl.GetCompatComponent().NewCounter(ebpfConntrackerModuleName, "init_total", []string{"result"}, "Counter measuring the result of the eBPF conntracker init, including the netlink fallback taken when it fails, tagged by result: ok (eBPF conntracker initialized; with network_config.conntrack_init_async, once its probes attached, see init_backfill_total for its initial dump), timeout-ebpf (its blocking initial dump timed out and the netlink conntracker was used), fallback-netlink (it failed otherwise and the netlink conntracker was used) or fatal (no conntracker could be initialized)"),
}

type ebpfConntracker struct {
	m            *manager.Manager
	ctMap        *maps.GenericMap[netebpf.ConntrackTuple, netebpf.ConntrackTuple]
	telemetryMap *maps.GenericMap[uint32, netebpf.ConntrackTelemetry]
	rootNS       uint32

	// backfill runs the initial conntrack dump in the background; nil when
	// startup waited for the dump (network_config.conntrack_init_async off)
	backfill *conntrackBackfill
	// backfillDeletes records the deletes made while the background dump
	// runs, to replay them once it ends; nil without a background dump
	backfillDeletes *backfillDeletes

	stop chan struct{}

	isPrebuilt bool
}

var ebpfConntrackerCORECreator func(cfg *config.Config) (*manager.Manager, error) = getCOREConntracker
var ebpfConntrackerRCCreator func(cfg *config.Config) (*manager.Manager, error) = getRCConntracker
var ebpfConntrackerPrebuiltCreator func(cfg *config.Config) (*manager.Manager, error) = getPrebuiltConntracker
var verifyKernelFuncs = ksyms.VerifyKernelFuncs

// ebpfConntrackerInitialDump performs the eBPF conntracker's initial conntrack
// dump; tests replace it to simulate a slow dump.
var ebpfConntrackerInitialDump = func(e *ebpfConntracker, ctx context.Context, cfg *config.Config, telemetrycomp telemetryComp.Component) error {
	return e.dumpInitialTables(ctx, cfg, telemetrycomp)
}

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

	if cfg.ConntrackInitAsync {
		// The probes are attached, so the insert hook already captures every
		// connection created from now on: the dump only backfills the ones
		// that existed before, and startup doesn't wait for it. Both writers
		// update the map with BPF_ANY, so an entry seen by both is harmless.
		e.backfillDeletes = newBackfillDeletes(maxBackfillDeletes)
		e.backfill = startConntrackBackfill(cfg.ConntrackInitAsyncTimeout, func(ctx context.Context) error {
			return ebpfConntrackerInitialDump(e, ctx, cfg, telemetrycomp)
		}, e.endBackfill)
		log.Infof("initialized ebpf conntracker, its initial conntrack dump runs in the background")
		return e, nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), cfg.ConntrackInitTimeout)
	defer cancel()

	err = ebpfConntrackerInitialDump(e, ctx, cfg, telemetrycomp)
	if err != nil {
		// release the eBPF objects so no probes stay attached and no maps stay
		// loaded once the caller falls back to the netlink conntracker
		stopManager(m)
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, fmt.Errorf("could not initialize conntrack after %s: %w", cfg.ConntrackInitTimeout, err)
		}
		return nil, err
	}
	e.detachFillInfo()
	log.Infof("initialized ebpf conntracker")
	return e, nil
}

// endBackfill runs once the background initial dump has returned, whatever
// its outcome: it detaches ctnetlink_fill_info, then replays the deletes made
// while the dump ran, so no entry the dump wrote back for a connection that
// had already closed stays in the map.
func (e *ebpfConntracker) endBackfill() {
	e.detachFillInfo()

	keys, dropped := e.backfillDeletes.stop()
	for i := range keys {
		e.deleteTranslation(&keys[i])
	}
	conntrackBackfillTelemetry.deletes.Add(float64(len(keys)), "replayed")
	if dropped > 0 {
		conntrackBackfillTelemetry.deletes.Add(float64(dropped), "dropped")
		log.Warnf("ebpf conntracker: %d connections closed while the initial conntrack dump ran were not recorded (limit %d), so the dump may have left their entries in the conntrack map", dropped, maxBackfillDeletes)
	}
	log.Debugf("ebpf conntracker: replayed %d conntrack deletes made during the initial conntrack dump", len(keys))
}

// detachFillInfo detaches the ctnetlink_fill_info kprobe, which only serves
// the initial dump. The kprobe only fires for ctnetlink dumps that
// system-probe itself requests (it checks the caller against
// systemprobe_pid()), so once the initial dump is over, system-probe's later
// conntrack dumps, such as the netlink conntracker's or the debug endpoint's,
// must not keep writing to the map.
func (e *ebpfConntracker) detachFillInfo() {
	if err := e.m.DetachHook(manager.ProbeIdentificationPair{EBPFFuncName: probes.ConntrackFillInfo, UID: "conntracker"}); err != nil {
		log.Debugf("detachHook %s : %s", probes.ConntrackFillInfo, err)
	}
}

// initialDumpStatus reports the state of the initial conntrack dump.
func (e *ebpfConntracker) initialDumpStatus() conntrackBackfillStatus {
	if e.backfill == nil {
		// startup waited for the dump, and the conntracker only exists if it
		// completed
		return conntrackBackfillStatus{Async: false, State: backfillComplete}
	}
	return e.backfill.Status()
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
	}()

	consumer, err := netlink.NewConsumer(cfg, telemetrycomp)
	if err != nil {
		return err
	}
	defer func() {
		entries, namespaces := consumer.InitialDumpStats()
		conntrackerTelemetry.initEntries.Set(float64(entries))
		conntrackerTelemetry.initNamespaces.Set(float64(namespaces))
	}()
	// Stop also interrupts the dump if it is still running when this function
	// returns, and waits for the dump goroutine to exit, so no dump goroutine
	// or netlink socket outlives the conntracker init
	defer consumer.Stop()

	var done <-chan bool
	for _, family := range []uint8{unix.AF_INET, unix.AF_INET6} {
		done, err = consumer.DumpAndDiscardTable(ctx, family)
		if err != nil {
			return err
		}

		if err = e.processEvents(ctx, done); err != nil {
			return err
		}
	}
	return nil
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

// DeleteTranslation deletes the conntrack entries of a connection. While the
// background initial dump runs, the connection is also recorded so the delete
// is replayed once the dump ends, in case the dump writes the entries back.
func (e *ebpfConntracker) DeleteTranslation(stats *network.ConnectionTuple) {
	e.backfillDeletes.record(stats)
	e.deleteTranslation(stats)
}

// closedWithoutTranslation records a connection that closed while it had no
// translation, if the background initial dump is still running: the dump may
// not have reached the connection's conntrack entry yet, and would write it
// with nothing left to delete it.
func (e *ebpfConntracker) closedWithoutTranslation(stats *network.ConnectionTuple) {
	e.backfillDeletes.record(stats)
}

func (e *ebpfConntracker) deleteTranslation(stats *network.ConnectionTuple) {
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

// Close stops the conntracker. A background initial dump is cancelled first,
// and Close waits for it to exit before releasing the eBPF objects it uses.
func (e *ebpfConntracker) Close() {
	if e.backfill != nil {
		e.backfill.Stop()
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
