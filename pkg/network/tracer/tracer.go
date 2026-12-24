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
	"sync"
	stdatomic "sync/atomic"
	"time"

	"github.com/DataDog/datadog-go/v5/statsd"
	"github.com/cilium/ebpf"
	"go.uber.org/atomic"
	"go4.org/intern"

	telemetryComponent "github.com/DataDog/datadog-agent/comp/core/telemetry/def"
	telemetryimpl "github.com/DataDog/datadog-agent/comp/core/telemetry/impl"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	ddebpf "github.com/DataDog/datadog-agent/pkg/ebpf"
	"github.com/DataDog/datadog-agent/pkg/ebpf/bytecode/runtime"
	ebpftelemetry "github.com/DataDog/datadog-agent/pkg/ebpf/telemetry"
	"github.com/DataDog/datadog-agent/pkg/network"
	"github.com/DataDog/datadog-agent/pkg/network/config"
	"github.com/DataDog/datadog-agent/pkg/network/config/sysctl"
	"github.com/DataDog/datadog-agent/pkg/network/containers"
	"github.com/DataDog/datadog-agent/pkg/network/dns"
	netebpf "github.com/DataDog/datadog-agent/pkg/network/ebpf"
	"github.com/DataDog/datadog-agent/pkg/network/ebpf/probes"
	"github.com/DataDog/datadog-agent/pkg/network/events"
	"github.com/DataDog/datadog-agent/pkg/network/netlink"
	"github.com/DataDog/datadog-agent/pkg/network/tracer/connection"
	"github.com/DataDog/datadog-agent/pkg/network/tracer/connection/kprobe"
	filter "github.com/DataDog/datadog-agent/pkg/network/tracer/networkfilter"
	"github.com/DataDog/datadog-agent/pkg/network/usm"
	usmconfig "github.com/DataDog/datadog-agent/pkg/network/usm/config"
	"github.com/DataDog/datadog-agent/pkg/process/util"
	"github.com/DataDog/datadog-agent/pkg/util/kernel"
	"github.com/DataDog/datadog-agent/pkg/util/kernel/headers"
	netnsutil "github.com/DataDog/datadog-agent/pkg/util/kernel/netns"
	"github.com/DataDog/datadog-agent/pkg/util/ktime"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	"github.com/DataDog/datadog-agent/pkg/util/os"
)

const defaultUDPConnTimeoutNanoSeconds = uint64(time.Duration(120) * time.Second)
const tracerModuleName = "network_tracer"

// Telemetry
// Will track the count of expired TCP connections
// We are manually expiring TCP connections because it seems that we are losing some TCP close events
// For now we are only tracking the `tcp_close` probe, but we should also track the `tcp_set_state` probe when
// states are set to `TCP_CLOSE_WAIT`, `TCP_CLOSE` and `TCP_FIN_WAIT1` we should probably also track `tcp_time_wait`
// However there are some caveats by doing that:
// - `tcp_set_state` does not have access to the PID of the connection => we have to remove the PID from the connection tuple (which can lead to issues)
// - We will have multiple probes that can trigger for the same connection close event => we would have to add something to dedupe those
// - - Using the timestamp does not seem to be reliable (we are already seeing unordered connections)
// - - Having IDs for those events would need to have an internal monotonic counter and this is tricky to manage (race conditions, cleaning)
//
// If we want to have a way to track the # of active TCP connections in the future we could use the procfs like here: https://github.com/DataDog/datadog-agent/pull/3728
// to determine whether a connection is truly closed or not
var tracerTelemetry = struct {
	skippedConns         telemetryComponent.Counter
	expiredTCPConns      telemetryComponent.Counter
	closedConns          *telemetryComponent.StatCounterWrapper
	connStatsMapSize     telemetryComponent.Gauge
	payloadSizePerClient telemetryComponent.Gauge
	lateProcessMatches   telemetryComponent.Counter
}{
	telemetryimpl.GetCompatComponent().NewCounter(tracerModuleName, "skipped_conns", []string{"ip_proto"}, "Counter measuring skipped connections"),
	telemetryimpl.GetCompatComponent().NewCounter(tracerModuleName, "expired_tcp_conns", []string{}, "Counter measuring expired TCP connections"),
	telemetryComponent.NewStatCounterWrapper(telemetryimpl.GetCompatComponent(), tracerModuleName, "closed_conns", []string{"ip_proto"}, "Counter measuring closed TCP connections"),
	telemetryimpl.GetCompatComponent().NewGauge(tracerModuleName, "conn_stats_map_size", []string{}, "Gauge measuring the size of the active connections map"),
	telemetryimpl.GetCompatComponent().NewGauge(tracerModuleName, "payload_conn_count", []string{"client_id", "ip_proto"}, "Gauge measuring the number of connections in the system-probe payload"),
	telemetryimpl.GetCompatComponent().NewCounter(tracerModuleName, "late_process_matches", []string{"ip_proto"}, "Counter measuring closed connections given process info only at check time"),
}

// Tracer implements the functionality of the network tracer
type Tracer struct {
	config      *config.Config
	state       network.State
	conntracker netlink.Conntracker
	reverseDNS  dns.ReverseDNS
	usmMonitor  *usm.Monitor
	ebpfTracer  connection.Tracer
	lastCheck   *atomic.Int64

	bufferLock sync.Mutex

	// Connections for the tracer to exclude
	sourceExcludes []*filter.ConnectionFilter
	destExcludes   []*filter.ConnectionFilter

	gwLookup network.GatewayLookup

	sysctlUDPConnTimeout       *sysctl.Int
	sysctlUDPConnStreamTimeout *sysctl.Int

	processCache   *processCache
	containerStore *containers.ContainerStore
	netnsResolver  stdatomic.Pointer[netnsContainerResolver]

	timeResolver *ktime.Resolver

	telemetryComp telemetryComponent.Component

	// Used for connection_protocol data expiration
	connectionProtocolMapCleaner *ddebpf.MapCleaner[netebpf.ConnTuple, netebpf.ProtocolStackWrapper]

	// set while the connection tracer shares the eBPF conntracker's map
	closedNATTranslations *deferredTranslationDeletes

	evictedHandshakes *evictedHandshakes
}

// NewTracer creates a Tracer
func NewTracer(config *config.Config, telemetryComponent telemetryComponent.Component, statsd statsd.ClientInterface) (*Tracer, error) {
	tr, err := newTracer(config, telemetryComponent, statsd)
	if err != nil {
		return nil, err
	}

	if err := tr.start(); err != nil {
		return nil, err
	}

	return tr, nil
}

// newTracer is an internal function used by tests primarily
// (and NewTracer above)
func newTracer(cfg *config.Config, telemetryComponent telemetryComponent.Component, statsd statsd.ClientInterface) (_ *Tracer, reterr error) {
	// check if current platform is using old kernel API because it affects what kprobe are we going to enable
	currKernelVersion, err := kernel.HostVersion()
	if err != nil {
		// if the platform couldn't be determined, treat it as new kernel case
		log.Warn("could not detect the kernel version, will use kprobes from kernel version >= 4.1.0")
	}

	// check to see if current kernel is earlier than version 4.1.0
	pre410Kernel := currKernelVersion < kernel.VersionCode(4, 1, 0)
	if pre410Kernel {
		log.Infof("detected kernel version %s, will use kprobes from kernel version < 4.1.0", currKernelVersion)
	}

	if cfg.ServiceMonitoringEnabled {
		if err := usmconfig.CheckUSMSupported(cfg); err != nil {
			// this is the case where USM is enabled and NPM is not enabled
			// in config; we implicitly enable the network tracer module
			// in system-probe if USM is enabled
			if !cfg.NPMEnabled {
				return nil, err
			}

			log.Warn(err)
			log.Warnf("NPM is explicitly enabled, so system-probe will continue with only NPM features enabled")
		}
	}

	tr := &Tracer{
		config:                     cfg,
		lastCheck:                  atomic.NewInt64(time.Now().Unix()),
		sysctlUDPConnTimeout:       sysctl.NewInt(cfg.ProcRoot, "net/netfilter/nf_conntrack_udp_timeout", time.Minute),
		sysctlUDPConnStreamTimeout: sysctl.NewInt(cfg.ProcRoot, "net/netfilter/nf_conntrack_udp_timeout_stream", time.Minute),
		telemetryComp:              telemetryComponent,
	}
	defer func() {
		if reterr != nil {
			tr.Stop()
		}
	}()

	if tr.evictedHandshakes, err = newEvictedHandshakesForConfig(cfg); err != nil {
		return nil, fmt.Errorf("error creating the evicted handshakes set: %w", err)
	}

	// the conntracker comes first so the connection tracer can share the eBPF conntracker's map
	tr.conntracker, err = newConntracker(cfg, telemetryComponent)
	if err != nil {
		return nil, err
	}
	telemetryComponent.RegisterCollector(tr.conntracker)

	var tracerOpts []connection.Option
	natMap := sharedConntrackNATMap(cfg, tr.conntracker, kprobe.ClassificationSupported(cfg), hostBPFNATDataplane)
	if natMap != nil {
		tracerOpts = append(tracerOpts, connection.WithConntrackNATMap(natMap))
	}
	tr.ebpfTracer, err = connection.NewTracer(cfg, telemetryComponent, tracerOpts...)
	if err != nil {
		return nil, err
	}
	if natMap != nil {
		// the tracer registered the shared map under its own module, which is keyed by map ID
		ddebpf.AddNameMappingsForMap(natMap, probes.ConntrackMap, ebpfConntrackerModule)
		tr.closedNATTranslations = newDeferredTranslationDeletes(int(cfg.MaxTrackedConnections))
	}
	telemetryComponent.RegisterCollector(tr.ebpfTracer)
	if tr.evictedHandshakes != nil {
		tr.evictedHandshakes.tcpStats = newTCPStatsLookup(tr.ebpfTracer)
	}

	if cfg.EnableGatewayLookup {
		tr.gwLookup = network.NewGatewayLookup(cfg.GetRootNetNs, cfg.MaxTrackedConnections, telemetryComponent)
	}
	if tr.gwLookup != nil {
		log.Info("gateway lookup enabled")
	}

	tr.reverseDNS = newReverseDNS(cfg, telemetryComponent)
	tr.usmMonitor = newUSMMonitor(cfg, tr.ebpfTracer, statsd)

	// Set up the connection_protocol map cleaner if protocol classification is enabled
	if cfg.ProtocolClassificationEnabled || usmconfig.IsUSMSupportedAndEnabled(cfg) {
		connectionProtocolMap, err := tr.ebpfTracer.GetMap(probes.ConnectionProtocolMap)
		switch {
		case err != nil:
			log.Warnf("couldn't get %q map, will not be able to expire connection protocol data: %s", probes.ConnectionProtocolMap, err)
		case connectionProtocolMap == nil:
			// the eBPF-less tracer classifies connections without eBPF maps
		default:
			tr.connectionProtocolMapCleaner, err = setupConnectionProtocolMapCleaner(connectionProtocolMap, probes.ConnectionProtocolMap)
			if err != nil {
				log.Warnf("could not set up connection protocol map cleaner: %s", err)
			}
		}
	}

	if !cfg.EnableProcessEventMonitoring && cfg.EnableContainerStore {
		log.Warnf("not starting resolv.conf container store, because it depends on process event monitoring which is disabled")
	}
	if cfg.EnableProcessEventMonitoring {
		if tr.processCache, err = newProcessCache(cfg.MaxProcessesTracked); err != nil {
			return nil, fmt.Errorf("could not create process cache; %w", err)
		}
		telemetryComponent.RegisterCollector(tr.processCache)

		if tr.timeResolver, err = ktime.NewResolver(); err != nil {
			return nil, fmt.Errorf("could not create time resolver: %w", err)
		}

		if err = events.Init(); err != nil {
			return nil, fmt.Errorf("could not initialize event monitoring: %w", err)
		}

		events.RegisterHandler(tr.processCache)

		if cfg.EnableContainerStore {
			if tr.containerStore, err = containers.NewContainerStore(cfg.MaxContainersTracked); err != nil {
				return nil, fmt.Errorf("could not create container store: %w", err)
			}
			events.RegisterHandler(tr.containerStore)
		}
	}

	tr.sourceExcludes = filter.ParseConnectionFilters(cfg.ExcludedSourceConnections)
	tr.destExcludes = filter.ParseConnectionFilters(cfg.ExcludedDestinationConnections)
	tr.state = network.NewState(
		telemetryComponent,
		cfg.ClientStateExpiry,
		cfg.MaxClosedConnectionsBuffered,
		cfg.MaxConnectionsStateBuffered,
		cfg.MaxDNSStatsBuffered,
		cfg.MaxHTTPStatsBuffered,
		cfg.MaxKafkaStatsBuffered,
		cfg.MaxPostgresStatsBuffered,
		cfg.MaxRedisStatsBuffered,
		cfg.EnableNPMConnectionRollup,
		cfg.EnableProcessEventMonitoring,
		cfg.DNSMonitoringPortList,
	)
	if tr.processCache != nil {
		// A closed connection is looked up in the process cache when it closes. A short-lived process can
		// close a socket before its exec event reaches the cache, so the state looks it up again when the
		// payload is built.
		tr.state.SetClosedConnectionRetry(func(c *network.ConnectionStats) {
			if tr.retryProcessInfo(c) {
				tracerTelemetry.lateProcessMatches.IncWithTags(c.Type.Tags())
			}
		})
	}

	return tr, nil
}

// start starts the tracer. This function is present to separate
// the creation from the start of the tracer for tests
func (t *Tracer) start() error {
	err := t.ebpfTracer.Start(t.storeClosedConnection)
	if err != nil {
		t.Stop()
		return fmt.Errorf("could not start ebpf tracer: %s", err)
	}

	if err = t.reverseDNS.Start(); err != nil {
		t.Stop()
		return fmt.Errorf("could not start reverse dns monitor: %w", err)
	}

	return nil
}

func loadEbpfConntracker(cfg *config.Config, telemetryComponent telemetryComponent.Component) (netlink.Conntracker, error) {
	if !cfg.EnableEbpfConntracker {
		log.Info("ebpf conntracker disabled")
		return nil, nil
	}

	if err := netlink.LoadNfConntrackKernelModule(cfg); err != nil {
		log.Warnf("failed to load conntrack kernel module, though it may already be loaded: %s", err)
	}

	return NewEBPFConntracker(cfg, telemetryComponent)
}

// sharedConntrackNATMap returns the eBPF conntracker's map of NAT'd connections for the connection tracer to
// share, or nil to keep net_dev_queue. It isn't shared alongside a BPF NAT dataplane, found by Cilium's LB
// conntracker or by findBPFNATDataplane: NAT done in BPF never reaches nf_conntrack, so the map wouldn't hold
// those connections. Nor is it shared without protocol classification, which is the only reader; sharing also
// defers conntrack deletes, which fills the map.
func sharedConntrackNATMap(cfg *config.Config, c netlink.Conntracker, classificationSupported bool, findBPFNATDataplane func() string) *ebpf.Map {
	ctks := []netlink.Conntracker{c}
	if chain, ok := c.(*chainConntracker); ok {
		ctks = chain.ctks
	}
	var ebpfCtk *ebpfConntracker
	cilium := false
	for _, ctk := range ctks {
		switch ctk := ctk.(type) {
		case *ebpfConntracker:
			ebpfCtk = ctk
		case *ciliumLoadBalancerConntracker:
			cilium = true
		}
	}
	if ebpfCtk == nil {
		return nil
	}
	if !cfg.ShareConntrackNATMap {
		log.Info("network_config.share_conntrack_nat_map is false, not sharing the ebpf conntracker's map with the connection tracer")
		return nil
	}
	if !classificationSupported {
		log.Info("protocol classification is not supported, not sharing the ebpf conntracker's map with the connection tracer")
		return nil
	}
	if cilium {
		log.Info("cilium conntracker loaded, not sharing the ebpf conntracker's map with the connection tracer")
		return nil
	}
	if found := findBPFNATDataplane(); found != "" {
		log.Infof("found a BPF NAT dataplane (%s), not sharing the ebpf conntracker's map with the connection tracer", found)
		return nil
	}
	return ebpfCtk.ctMap.Map()
}

// Results of the eBPF conntracker init, used as the result tag of its
// init_total counter.
const (
	// conntrackerInitResultOK is used when the eBPF conntracker initialized
	conntrackerInitResultOK = "ok"
	// conntrackerInitResultTimeoutEbpf is used when the eBPF conntracker's
	// initial conntrack dump timed out and the netlink conntracker was used
	conntrackerInitResultTimeoutEbpf = "timeout-ebpf"
	// conntrackerInitResultFallbackNetlink is used when the eBPF conntracker
	// failed to initialize for another reason and the netlink conntracker was
	// used
	conntrackerInitResultFallbackNetlink = "fallback-netlink"
	// conntrackerInitResultFatal is used when no conntracker could be
	// initialized, so the tracer either runs without conntrack or fails to start
	conntrackerInitResultFatal = "fatal"
)

func newConntracker(cfg *config.Config, telemetryComponent telemetryComponent.Component) (netlink.Conntracker, error) {
	if !cfg.EnableConntrack {
		return netlink.NewNoOpConntracker(), nil
	}

	// report the init outcome once, on return, covering the whole init: the
	// eBPF conntracker's own failures (before and during its initial dump) and
	// the netlink fallback's. Only counted when the eBPF conntracker was
	// actually attempted: not when it's disabled by config or in eBPF-less
	// mode, where the netlink conntracker is the intended one.
	reportInit := cfg.EnableEbpfConntracker && !cfg.EnableEbpfless
	initOutcome := ""
	defer func() {
		if reportInit && initOutcome != "" {
			conntrackerTelemetry.initTotal.Inc(initOutcome)
		}
	}()

	var clb netlink.Conntracker
	var c netlink.Conntracker
	var err error
	if !cfg.EnableEbpfless {
		if c, err = loadEbpfConntracker(cfg, telemetryComponent); err != nil {
			log.Warnf("error initializing ebpf conntracker: %s, falling back to netlink conntracker", err)
			if errors.Is(err, context.DeadlineExceeded) {
				initOutcome = conntrackerInitResultTimeoutEbpf
			} else {
				initOutcome = conntrackerInitResultFallbackNetlink
			}
		} else if c != nil {
			initOutcome = conntrackerInitResultOK
		}

		if clb, err = newCiliumLoadBalancerConntracker(cfg); err != nil {
			log.Warnf("cilium lb conntracker is enabled, but failed to load: %s", err)
		}
	}

	if c == nil {
		if c, err = netlink.NewConntracker(cfg, telemetryComponent); err != nil {
			initOutcome = conntrackerInitResultFatal
			if errors.Is(err, netlink.ErrNotPermitted) || cfg.IgnoreConntrackInitFailure {
				log.Warnf("could not initialize netlink conntracker: %s", err)
			} else {
				return nil, fmt.Errorf("error initializing conntracker: %s. set network_config.ignore_conntrack_init_failure to true to ignore conntrack failures on startup", err)
			}
		}
	}

	c = chainConntrackers(c, clb)
	if c.GetType() == "" {
		// no-op conntracker
		log.Warnf("connection tracking is disabled")
	}

	return c, nil
}

func newReverseDNS(c *config.Config, telemetrycomp telemetryComponent.Component) dns.ReverseDNS {
	if !c.DNSInspection {
		return dns.NewNullReverseDNS()
	}

	rdns, err := dns.NewReverseDNS(c, telemetrycomp)
	if err != nil {
		log.Errorf("could not instantiate dns inspector: %s", err)
		return dns.NewNullReverseDNS()
	}

	log.Info("dns inspection enabled")
	return rdns
}

// storeClosedConnection is triggered when:
// * the current closed connection batch fills up
// * the client asks for the current connections
// this function is responsible for storing the closed connections in the state and
// matching failed connections to closed connections
func (t *Tracer) storeClosedConnection(cs *network.ConnectionStats) {
	cs.IsClosed = true
	t.evictedHandshakes.closed(cs)
	if t.shouldSkipConnection(cs) {
		tracerTelemetry.skippedConns.IncWithTags(cs.Type.Tags())
		return
	}

	cs.IPTranslation = t.conntracker.GetTranslationForConn(&cs.ConnectionTuple)
	t.connVia(cs)
	if cs.IPTranslation != nil && !t.closedNATTranslations.add(cs.ConnectionTuple) {
		t.conntracker.DeleteTranslation(&cs.ConnectionTuple)
	}

	t.addProcessInfo(cs)

	tracerTelemetry.closedConns.IncWithTags(cs.Type.Tags())

	t.state.StoreClosedConnection(cs)
}

func (t *Tracer) addProcessInfo(c *network.ConnectionStats) {
	if t.processCache == nil {
		return
	}

	c.ContainerID.Source, c.ContainerID.Dest = nil, nil
	c.NetNSOriginalContainerID = nil

	if p, ok := t.lookupProcess(c); ok {
		t.applyProcessInfo(c, p)
	}
}

// retryProcessInfo looks up a closed connection that has no container ID again, for a process whose
// exec event reached the cache after the connection closed. It writes only when the entry adds
// something: a container ID, or process tags the connection lacks. A host process that matched when
// the connection closed already has its tags, so it costs a lookup and no writes. It reports whether
// it set anything.
func (t *Tracer) retryProcessInfo(c *network.ConnectionStats) bool {
	if t.processCache == nil {
		return false
	}
	p, ok := t.lookupProcess(c)
	if !ok || (p.ContainerID == nil && (len(p.Tags) == 0 || len(c.Tags) > 0)) {
		return false
	}
	t.applyProcessInfo(c, p)
	return true
}

func (t *Tracer) lookupProcess(c *network.ConnectionStats) (*events.Process, bool) {
	ts := t.timeResolver.ResolveMonotonicTimestamp(c.LastUpdateEpoch)
	p, ok := t.processCache.Get(c.Pid, ts.UnixNano())
	if ok && log.ShouldLog(log.TraceLvl) {
		log.Tracef("got process cache entry for pid %d: %+v", c.Pid, p)
	}
	return p, ok
}

func (t *Tracer) applyProcessInfo(c *network.ConnectionStats, p *events.Process) {
	if len(p.Tags) > 0 {
		c.Tags = make([]*intern.Value, len(p.Tags))
		copy(c.Tags, p.Tags)
	}

	if p.ContainerID != nil {
		c.ContainerID.Source = p.ContainerID
	}

	if r := t.netnsResolver.Load(); r != nil && r.onTunnel(c.SPort, c.DPort) {
		if cid, ok := r.resolve(c.NetNS, c.ContainerID.Source); ok {
			c.NetNSOriginalContainerID = c.ContainerID.Source
			c.ContainerID.Source = cid
			// the process tags (service, env, version) describe the proxy, not the pod
			c.Tags = nil
		}
	}
}

// EnableNetNSContainerAttribution attributes sockets that an allowlisted proxy creates inside another
// container's network namespace to that container. It has no effect without process event monitoring.
func (t *Tracer) EnableNetNSContainerAttribution(ctx context.Context, wmeta workloadmeta.Component) error {
	if !t.config.EnableNetNSContainerAttribution {
		return nil
	}
	if t.processCache == nil {
		log.Warn("not enabling network namespace container attribution, because it depends on process event monitoring which is disabled")
		return nil
	}
	r, err := newNetNSContainerResolver(t.config.NetNSContainerAttributionOwnerImages, t.config.NetNSContainerAttributionIgnoredContainers, t.config.NetNSContainerAttributionPorts)
	if err != nil {
		return fmt.Errorf("could not create network namespace container resolver: %w", err)
	}
	r.start(ctx, wmeta)
	t.netnsResolver.Store(r)
	log.Infof("network namespace container attribution enabled for owner images %v on ports %v", t.config.NetNSContainerAttributionOwnerImages, t.config.NetNSContainerAttributionPorts)
	return nil
}

// Pause bypasses the eBPF programs
func (t *Tracer) Pause() error {
	if err := t.ebpfTracer.Pause(); err != nil {
		return err
	}
	if err := t.usmMonitor.Pause(); err != nil {
		return err
	}
	return nil
}

// Resume enables the previously bypassed eBPF programs
func (t *Tracer) Resume() error {
	if err := t.ebpfTracer.Resume(); err != nil {
		return err
	}
	if err := t.usmMonitor.Resume(); err != nil {
		return err
	}
	return nil
}

// PrepareStop does nothing here. Only the Windows tracer has a collection path
// that shutdown can be left waiting on; see the Windows implementation.
func (t *Tracer) PrepareStop() {}

// Stop stops the tracer
func (t *Tracer) Stop() {
	if t.reverseDNS != nil {
		t.reverseDNS.Close()
	}
	if t.ebpfTracer != nil {
		// Unregister first, so that no Gather collects from closed maps.
		t.telemetryComp.UnregisterCollector(t.ebpfTracer)
		t.ebpfTracer.Stop()
	}
	if t.usmMonitor != nil {
		t.usmMonitor.Stop()
	}
	if t.gwLookup != nil {
		t.gwLookup.Close()
	}
	if t.conntracker != nil {
		t.telemetryComp.UnregisterCollector(t.conntracker)
		t.conntracker.Close()
	}
	if t.processCache != nil {
		events.UnregisterHandler(t.processCache)
		t.processCache.Stop()
		t.telemetryComp.UnregisterCollector(t.processCache)
	}
	if t.containerStore != nil {
		events.UnregisterHandler(t.containerStore)
		t.containerStore.Stop()
	}
	t.connectionProtocolMapCleaner.Stop()
}

// GetActiveConnections returns the delta for connection info from the last time it was called with the same clientID
func (t *Tracer) GetActiveConnections(clientID string) (*network.Connections, func(), error) {
	t.bufferLock.Lock()
	defer t.bufferLock.Unlock()
	if log.ShouldLog(log.TraceLvl) {
		log.Tracef("GetActiveConnections clientID=%s", clientID)
	}
	t.ebpfTracer.FlushPending()

	buffer := network.ClientPool.Get(clientID)
	latestTime, active, err := t.getConnections(buffer.ConnectionBuffer)
	if err != nil {
		return nil, nil, fmt.Errorf("error retrieving connections: %s", err)
	}

	usmStats, cleanup := t.usmMonitor.GetProtocolStats()
	delta := t.state.GetDelta(clientID, latestTime, active, t.reverseDNS.GetDNSStats(), usmStats)

	ips := make(map[util.Address]struct{}, len(delta.Conns)/2)
	var udpConns, tcpConns int
	for i := range delta.Conns {
		conn := &delta.Conns[i]
		ips[conn.Source] = struct{}{}
		ips[conn.Dest] = struct{}{}
		switch conn.Type {
		case network.UDP:
			udpConns++
		case network.TCP:
			tcpConns++
		}
	}

	tracerTelemetry.payloadSizePerClient.Set(float64(udpConns), clientID, network.UDP.String())
	tracerTelemetry.payloadSizePerClient.Set(float64(tcpConns), clientID, network.TCP.String())

	buffer.ConnectionBuffer.Assign(delta.Conns)
	conns := network.NewConnections(buffer)
	conns.DNS = t.reverseDNS.Resolve(ips)
	if t.containerStore != nil {
		conns.ResolvConfs = t.containerStore.GetResolvConfMap(delta.Conns)
	}
	conns.USMData = delta.USMData
	conns.ConnTelemetry = t.state.GetTelemetryDelta(clientID, t.getConnTelemetry(len(active)))
	conns.CompilationTelemetryByAsset = t.getRuntimeCompilationTelemetry()
	conns.KernelHeaderFetchResult = int32(headers.HeaderProvider.GetResult())
	conns.CORETelemetryByAsset = ddebpf.GetCORETelemetryByAsset()
	conns.PrebuiltAssets = netebpf.GetModulesInUse()
	t.lastCheck.Store(time.Now().Unix())

	return conns, cleanup, nil
}

// RegisterClient registers a clientID with the tracer
func (t *Tracer) RegisterClient(clientID string) error {
	t.state.RegisterClient(clientID)
	return nil
}

// GetProcessCacheTags is not implemented on Linux
func (t *Tracer) GetProcessCacheTags() map[uint32][]string {
	return nil
}

func (t *Tracer) removeClient(clientID string) {
	t.state.RemoveClient(clientID)
}

func (t *Tracer) getConnTelemetry(mapSize int) map[network.ConnTelemetryType]int64 {
	kprobeStats := ebpftelemetry.GetProbeTotals()
	tm := map[network.ConnTelemetryType]int64{
		network.MonotonicKprobesTriggered: int64(kprobeStats.Hits),
		network.MonotonicKprobesMissed:    int64(kprobeStats.Misses),
		network.ConnsBpfMapSize:           int64(mapSize),
		network.MonotonicConnsClosed:      tracerTelemetry.closedConns.Load(),
	}

	stateStats := t.state.GetStats()["telemetry"].(map[string]int64)
	if ccd, ok := stateStats["closed_conn_dropped"]; ok {
		tm[network.MonotonicClosedConnDropped] = ccd
	}
	if cd, ok := stateStats["conn_dropped"]; ok {
		tm[network.MonotonicConnDropped] = cd
	}

	return tm
}

func (t *Tracer) getRuntimeCompilationTelemetry() map[string]network.RuntimeCompilationTelemetry {
	telemetryByAsset := map[string]runtime.CompilationTelemetry{
		"tracer":          runtime.Tracer.GetTelemetry(),
		"conntrack":       runtime.Conntrack.GetTelemetry(),
		"usm":             runtime.Usm.GetTelemetry(),
		"oomKill":         runtime.OomKill.GetTelemetry(),
		"runtimeSecurity": runtime.RuntimeSecurity.GetTelemetry(),
		"tcpQueueLength":  runtime.TcpQueueLength.GetTelemetry(),
	}

	result := make(map[string]network.RuntimeCompilationTelemetry)
	for assetName, telemetry := range telemetryByAsset {
		tm := network.RuntimeCompilationTelemetry{
			RuntimeCompilationEnabled:  telemetry.CompilationEnabled(),
			RuntimeCompilationResult:   telemetry.CompilationResult(),
			RuntimeCompilationDuration: telemetry.CompilationDurationNS(),
		}
		result[assetName] = tm
	}

	return result
}

func (t *Tracer) getCachedConntrack() *cachedConntrack {
	newConntrack := netlink.NewConntrack
	// if we already established that netlink conntracker is not supported, don't try again
	if t.conntracker.GetType() == "" {
		newConntrack = netlink.NewNoOpConntrack
	}
	return newCachedConntrack(t.config.ProcRoot, newConntrack, 128)
}

// getConnections returns all the active connections in the ebpf maps along with the latest timestamp.  It takes
// a reusable buffer for appending the active connections so that this doesn't continuously allocate
func (t *Tracer) getConnections(activeBuffer *network.ConnectionBuffer) (latestUint uint64, activeConnections []network.ConnectionStats, err error) {
	cachedConntrack := t.getCachedConntrack()
	defer func() { _ = cachedConntrack.Close() }()

	latestTime, err := ddebpf.NowNanoseconds()
	if err != nil {
		return 0, nil, fmt.Errorf("error retrieving latest timestamp: %s", err)
	}

	var expired []network.ConnectionStats
	err = t.ebpfTracer.GetConnections(activeBuffer, func(c *network.ConnectionStats) bool {
		if t.connectionExpired(c, uint64(latestTime), cachedConntrack) {
			t.evictedHandshakes.evicted(c)
			expired = append(expired, *c)
			if c.Type == network.TCP {
				tracerTelemetry.expiredTCPConns.Inc()
			}
			tracerTelemetry.closedConns.IncWithTags(c.Type.Tags())
			return false
		}

		if t.shouldSkipConnection(c) {
			tracerTelemetry.skippedConns.IncWithTags(c.Type.Tags())
			return false
		}
		return true
	})
	if err != nil {
		return 0, nil, err
	}

	activeConnections = activeBuffer.Connections()
	for i := range activeConnections {
		activeConnections[i].IPTranslation = t.conntracker.GetTranslationForConn(&activeConnections[i].ConnectionTuple)
		// do gateway resolution only on active connections outside
		// the map iteration loop to not add to connections while
		// iterating (leads to ever-increasing connections in the map,
		// since gateway resolution connects to the ec2 metadata
		// endpoint)
		t.connVia(&activeConnections[i])
		t.addProcessInfo(&activeConnections[i])
		t.evictedHandshakes.mark(&activeConnections[i])
	}
	t.evictedHandshakes.markSharedSockets(activeConnections)

	// get rid of stale process entries in the cache
	t.processCache.Trim()

	entryCount := len(activeConnections)
	if entryCount >= int(t.config.MaxTrackedConnections) {
		log.Errorf("connection tracking map size has reached the limit of %d. Accurate connection count and data volume metrics will be affected. Increase config value `system_probe_config.max_tracked_connections` to correct this.", t.config.MaxTrackedConnections)
	} else if (float64(entryCount) / float64(t.config.MaxTrackedConnections)) >= 0.9 {
		log.Warnf("connection tracking map size of %d is approaching the limit of %d. The config value `system_probe_config.max_tracked_connections` may be increased to avoid any accuracy problems.", entryCount, t.config.MaxTrackedConnections)
	}
	tracerTelemetry.connStatsMapSize.Set(float64(entryCount))

	// Remove expired entries
	t.removeEntries(expired)
	t.evictedHandshakes.prune()
	t.deleteClosedNATTranslations(activeConnections)

	// check for expired clients in the state
	t.state.RemoveExpiredClients(time.Now())

	latestTime, err = ddebpf.NowNanoseconds()
	if err != nil {
		return 0, nil, fmt.Errorf("error retrieving latest timestamp: %s", err)
	}
	return uint64(latestTime), activeConnections, nil
}

func (t *Tracer) removeEntries(entries []network.ConnectionStats) {
	now := time.Now()
	// Byte keys of the connections to remove
	toRemove := make([]*network.ConnectionStats, 0, len(entries))
	// Remove the entries from the eBPF Map
	for i := range entries {
		entry := &entries[i]
		err := t.ebpfTracer.Remove(entry)
		if err != nil {
			if !errors.Is(err, ebpf.ErrKeyNotExist) {
				log.Warnf("failed to remove entry from connections: %s", err)
			}
			continue
		}

		// Delete conntrack entry for this connection
		t.conntracker.DeleteTranslation(&entry.ConnectionTuple)

		// Append the connection key to the keys to remove from the userspace state
		toRemove = append(toRemove, entry)
	}

	t.state.RemoveConnections(toRemove)

	if log.ShouldLog(log.DebugLvl) {
		log.Debugf("Removed %d connection entries in %s", len(toRemove), time.Since(now))
	}
}

// deleteClosedNATTranslations deletes the translations of connections that closed before the previous call, except
// those whose tuple an active connection reuses.
func (t *Tracer) deleteClosedNATTranslations(active []network.ConnectionStats) {
	ready := t.closedNATTranslations.rotate()
	if len(ready) == 0 {
		return
	}
	// whether an active connection reuses the tuple
	reused := make(map[translationKey]bool, len(ready))
	for i := range ready {
		reused[newTranslationKey(&ready[i])] = false
	}
	for i := range active {
		k := newTranslationKey(&active[i].ConnectionTuple)
		if _, ok := reused[k]; ok {
			reused[k] = true
		}
	}
	for i := range ready {
		if !reused[newTranslationKey(&ready[i])] {
			t.conntracker.DeleteTranslation(&ready[i])
		}
	}
}

// deferredTranslationDeletes holds closed NAT'd connections whose conntrack entries are deleted one getConnections
// later. The peer of a NAT'd connection with both ends on this host looks the entry up when it closes, which is often
// after userspace sees the first end's close. A nil deferredTranslationDeletes defers nothing.
type deferredTranslationDeletes struct {
	mu      sync.Mutex
	max     int
	pending []network.ConnectionTuple
	ready   []network.ConnectionTuple
}

func newDeferredTranslationDeletes(maxPending int) *deferredTranslationDeletes {
	return &deferredTranslationDeletes{max: maxPending}
}

// add queues t, and returns false when the caller must delete it now.
func (d *deferredTranslationDeletes) add(t network.ConnectionTuple) bool {
	if d == nil {
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.pending) >= d.max {
		return false
	}
	d.pending = append(d.pending, t)
	return true
}

// rotate returns the tuples queued before the previous rotate.
func (d *deferredTranslationDeletes) rotate() []network.ConnectionTuple {
	if d == nil {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	ready := d.ready
	d.ready, d.pending = d.pending, nil
	return ready
}

// translationKey identifies the conntrack entry of a connection, which doesn't depend on its pid or direction.
type translationKey struct {
	src, dst     util.Address
	sport, dport uint16
	netns        uint32
	typ          network.ConnectionType
}

func newTranslationKey(c *network.ConnectionTuple) translationKey {
	return translationKey{src: c.Source, dst: c.Dest, sport: c.SPort, dport: c.DPort, netns: c.NetNS, typ: c.Type}
}

func (t *Tracer) timeoutForConn(c *network.ConnectionStats) uint64 {
	if c.Type == network.TCP {
		return uint64(t.config.TCPConnTimeout.Nanoseconds())
	}

	return t.udpConnTimeout(c.IsAssured)
}

func (t *Tracer) udpConnTimeout(isAssured bool) uint64 {
	if isAssured {
		if v, err := t.sysctlUDPConnStreamTimeout.Get(); err == nil {
			return uint64(time.Duration(v) * time.Second)
		}

	} else {
		if v, err := t.sysctlUDPConnTimeout.Get(); err == nil {
			return uint64(time.Duration(v) * time.Second)
		}
	}

	return defaultUDPConnTimeoutNanoSeconds
}

func (t *Tracer) getStats() (map[string]any, error) {
	if t.state == nil {
		return nil, errors.New("internal state not yet initialized")
	}

	return map[string]any{
		"state": t.state.GetStats()["telemetry"],
		"tracer": map[string]any{
			"last_check": t.lastCheck.Load(),
			"runtime":    runtime.Tracer.GetTelemetry(),
		},
		"universal_service_monitoring": t.usmMonitor.GetUSMStats(),
	}, nil
}

// GetStats returns a map of statistics about the current tracer's internal state
func (t *Tracer) GetStats() (map[string]any, error) {
	return map[string]any{
		"tracer": map[string]any{
			"last_check": t.lastCheck.Load(),
		},
		"universal_service_monitoring": t.usmMonitor.GetUSMStats(),
	}, nil
}

// DebugNetworkState returns a map with the current tracer's internal state, for debugging
func (t *Tracer) DebugNetworkState(clientID string) (map[string]interface{}, error) {
	if t.state == nil {
		return nil, errors.New("internal state not yet initialized")
	}
	return t.state.DumpState(clientID), nil
}

// DebugNetworkMaps returns all connections stored in the BPF maps without modifications from network state
func (t *Tracer) DebugNetworkMaps() (*network.Connections, error) {
	activeBuffer := network.NewConnectionBuffer(512, 512)
	_, connections, err := t.getConnections(activeBuffer)
	if err != nil {
		return nil, fmt.Errorf("error retrieving connections: %s", err)
	}
	return &network.Connections{
		BufferedData: network.BufferedData{
			Conns: connections,
		},
	}, nil

}

// DebugEBPFMaps returns all maps registered in the eBPF manager
func (t *Tracer) DebugEBPFMaps(w io.Writer, maps ...string) error {
	io.WriteString(w, "tracer:\n")
	err := t.ebpfTracer.DumpMaps(w, maps...)
	if err != nil {
		return err
	}

	if t.usmMonitor != nil {
		io.WriteString(w, "usm_monitor:\n")
		err := t.usmMonitor.DumpMaps(w, maps...)
		if err != nil {
			return err
		}
	}

	return nil
}

// connectionExpired returns true if the passed in connection has expired
//
// expiry is handled differently for UDP and TCP. For TCP where conntrack TTL is very long, we use a short expiry for userspace tracking
// but use conntrack as a source of truth to keep long-lived idle TCP conns in the userspace state, while evicting closed TCP connections.
// for UDP, the conntrack TTL is lower (two minutes), so the userspace and conntrack expiry are synced to avoid touching conntrack for
// UDP expires
func (t *Tracer) connectionExpired(conn *network.ConnectionStats, latestTime uint64, ctr *cachedConntrack) bool {
	timeout := t.timeoutForConn(conn)
	if !conn.IsExpired(latestTime, timeout) {
		return false
	}

	// skip connection check for udp connections or if
	// the pid for the connection is dead
	// conn.Pid can be 0 when ebpf-less tracer is running
	if conn.Type == network.UDP || (conn.Pid > 0 && !os.PidExists(int(conn.Pid))) {
		return true
	}

	exists, err := ctr.Exists(conn)
	if err != nil {
		log.Warnf("error checking conntrack for connection %s: %s", conn.String(), err)
	}
	if !exists {
		exists, err = ctr.ExistsInRootNS(conn)
		if err != nil {
			log.Warnf("error checking conntrack for connection in root ns %s: %s", conn.String(), err)
		}
	}

	return !exists
}

func (t *Tracer) connVia(cs *network.ConnectionStats) {
	if t.gwLookup == nil {
		return // gateway lookup is not enabled
	}

	cs.Via = t.gwLookup.Lookup(cs)
}

// DebugCachedConntrack dumps the cached NAT conntrack data
func (t *Tracer) DebugCachedConntrack(ctx context.Context) (*DebugConntrackTable, error) {
	ns, err := t.config.GetRootNetNs()
	if err != nil {
		return nil, err
	}
	defer ns.Close()

	rootNS, err := netnsutil.GetInoForNs(ns)
	if err != nil {
		return nil, err
	}
	table, err := t.conntracker.DumpCachedTable(ctx)
	if err != nil {
		return nil, err
	}

	return &DebugConntrackTable{
		Kind:    "cached-" + t.conntracker.GetType(),
		RootNS:  rootNS,
		Entries: table,
	}, nil
}

// DebugHostConntrack dumps the NAT conntrack data obtained from the host via netlink.
func (t *Tracer) DebugHostConntrack(ctx context.Context) (*DebugConntrackTable, error) {
	ns, err := t.config.GetRootNetNs()
	if err != nil {
		return nil, err
	}
	defer ns.Close()

	rootNS, err := netnsutil.GetInoForNs(ns)
	if err != nil {
		return nil, err
	}
	table, err := netlink.DumpHostTable(ctx, t.config, t.telemetryComp)
	if err != nil {
		return nil, err
	}

	// some clients have tens of thousands of connections and we need to stop early
	// if netlink takes too long. we indicate this behavior occurred early with IsTruncated
	isTruncated := errors.Is(ctx.Err(), context.DeadlineExceeded)

	return &DebugConntrackTable{
		Kind:        "host-nat",
		RootNS:      rootNS,
		Entries:     table,
		IsTruncated: isTruncated,
	}, nil
}

// DebugDumpProcessCache dumps the process cache
func (t *Tracer) DebugDumpProcessCache(_ context.Context) (interface{}, error) {
	if t.processCache != nil {
		return t.processCache.Dump()
	}

	return nil, nil
}

func newUSMMonitor(c *config.Config, tracer connection.Tracer, statsd statsd.ClientInterface) *usm.Monitor {
	if !usmconfig.IsUSMSupportedAndEnabled(c) {
		// If USM is not supported, or if USM is not enabled, we should not start the USM monitor.
		return nil
	}

	// Shared map between NPM and USM
	connectionProtocolMap, err := tracer.GetMap(probes.ConnectionProtocolMap)
	if err != nil {
		log.Warnf("couldn't get %q map: %s", probes.ConnectionProtocolMap, err)
	}

	monitor, err := usm.NewMonitor(c, connectionProtocolMap, statsd)
	if err != nil {
		log.Errorf("usm initialization failed: %s", err)
		return nil
	}

	if err := monitor.Start(); err != nil {
		log.Errorf("usm startup failed: %s", err)
		return nil
	}

	return monitor
}

const connProtoTTL = 3 * time.Minute
const connProtoCleaningInterval = 65 * time.Second // slight jitter to avoid all maps cleaning at the same time

// setupConnectionProtocolMapCleaner sets up a map cleaner for the connectionProtocolMap.
// It will run every connProtoCleaningInterval and delete entries older than connProtoTTL.
func setupConnectionProtocolMapCleaner(connectionProtocolMap *ebpf.Map, name string) (*ddebpf.MapCleaner[netebpf.ConnTuple, netebpf.ProtocolStackWrapper], error) {
	mapCleaner, err := ddebpf.NewMapCleaner[netebpf.ConnTuple, netebpf.ProtocolStackWrapper](connectionProtocolMap, 1, name, "npm_tracer")
	if err != nil {
		return nil, err
	}

	ttl := connProtoTTL.Nanoseconds()
	mapCleaner.Start(connProtoCleaningInterval, nil, nil, func(now int64, _ netebpf.ConnTuple, val netebpf.ProtocolStackWrapper) bool {
		return (now - int64(val.Updated)) > ttl
	})

	return mapCleaner, nil
}
