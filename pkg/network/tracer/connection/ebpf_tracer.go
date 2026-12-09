// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2024-present Datadog, Inc.

//go:build linux && bpf

// Package connection provides tracing for connections
package connection

import (
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"sync"
	"time"
	"unique"
	"unsafe"

	manager "github.com/DataDog/ebpf-manager"
	"github.com/DataDog/ebpf-manager/tracefs"
	"github.com/cilium/ebpf"

	"github.com/prometheus/client_golang/prometheus"
	"golang.org/x/sys/unix"

	telemetryComponent "github.com/DataDog/datadog-agent/comp/core/telemetry/def"
	telemetryimpl "github.com/DataDog/datadog-agent/comp/core/telemetry/impl"
	ddebpf "github.com/DataDog/datadog-agent/pkg/ebpf"
	"github.com/DataDog/datadog-agent/pkg/ebpf/maps"
	"github.com/DataDog/datadog-agent/pkg/ebpf/perf"
	ebpftelemetry "github.com/DataDog/datadog-agent/pkg/ebpf/telemetry"
	"github.com/DataDog/datadog-agent/pkg/network"
	"github.com/DataDog/datadog-agent/pkg/network/config"
	netebpf "github.com/DataDog/datadog-agent/pkg/network/ebpf"
	"github.com/DataDog/datadog-agent/pkg/network/ebpf/probes"
	"github.com/DataDog/datadog-agent/pkg/network/tracer/connection/fentry"
	"github.com/DataDog/datadog-agent/pkg/network/tracer/connection/kprobe"
	"github.com/DataDog/datadog-agent/pkg/network/tracer/connection/sk"
	ssluprobes "github.com/DataDog/datadog-agent/pkg/network/tracer/connection/ssl-uprobes"
	"github.com/DataDog/datadog-agent/pkg/network/tracer/connection/util"
	"github.com/DataDog/datadog-agent/pkg/util/kernel"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	ddslices "github.com/DataDog/datadog-agent/pkg/util/slices"
	ddsync "github.com/DataDog/datadog-agent/pkg/util/sync"
)

const (
	connTracerModuleName = "network_tracer__ebpf"
)

var tcpOngoingConnectMapTTL = 30 * time.Minute.Nanoseconds()
var tlsTagsMapTTL = 3 * time.Minute.Nanoseconds()

var (
	// these primarily exist for mocking out in tests
	fentryTracerLoader = fentry.LoadTracer
	kprobeTracerLoader = kprobe.LoadTracer
)

// EbpfTracerTelemetryData holds telemetry from the EBPF tracer
type EbpfTracerTelemetryData struct {
	connections       telemetryComponent.Gauge
	tcpSentMiscounts  *prometheus.Desc
	udpSendsProcessed *prometheus.Desc
	udpSendsMissed    *prometheus.Desc
	udpDroppedConns   *prometheus.Desc
	// tcpDoneMissingPid is a counter measuring the number of TCP connections with a PID mismatch between tcp_connect and tcp_done
	tcpDoneMissingPid           *prometheus.Desc
	tcpConnectFailedTuple       *prometheus.Desc
	tcpDoneFailedTuple          *prometheus.Desc
	tcpFinishConnectFailedTuple *prometheus.Desc
	tcpCloseTargetFailures      *prometheus.Desc
	tcpDoneConnectionFlush      *prometheus.Desc
	tcpCloseConnectionFlush     *prometheus.Desc
	tcpFailedConnections        *prometheus.Desc
	tcpSynRetransmit            *prometheus.Desc
	ongoingConnectPidCleaned    telemetryComponent.Counter
	tcpStatsFallbackExpired     telemetryComponent.Counter
	tcpStatsFallbackEntries     telemetryComponent.Gauge
	PidCollisions               *telemetryComponent.StatCounterWrapper
	iterationDups               telemetryComponent.Counter
	iterationAborts             telemetryComponent.Counter
	sslCertMissed               telemetryComponent.Counter
}

// EbpfTracerTelemetry holds telemetry from the EBPF tracer
var EbpfTracerTelemetry = EbpfTracerTelemetryData{
	telemetryimpl.GetCompatComponent().NewGauge(connTracerModuleName, "connections", []string{"ip_proto", "family"}, "Gauge measuring the number of active connections in the EBPF map"),
	prometheus.NewDesc(connTracerModuleName+"__tcp_sent_miscounts", "Counter measuring the number of miscounted tcp sends in the EBPF map", nil, nil),
	prometheus.NewDesc(connTracerModuleName+"__udp_sends_processed", "Counter measuring the number of processed UDP sends in EBPF", nil, nil),
	prometheus.NewDesc(connTracerModuleName+"__udp_sends_missed", "Counter measuring failures to process UDP sends in EBPF", nil, nil),
	prometheus.NewDesc(connTracerModuleName+"__udp_dropped_conns", "Counter measuring the number of dropped UDP connections in the EBPF map", nil, nil),
	prometheus.NewDesc(connTracerModuleName+"__tcp_done_missing_pid", "Counter measuring the number of TCP connections with a missing PID in tcp_done", nil, nil),
	prometheus.NewDesc(connTracerModuleName+"__tcp_connect_failed_tuple", "Counter measuring the number of failed TCP connections due to tuple collisions", nil, nil),
	prometheus.NewDesc(connTracerModuleName+"__tcp_done_failed_tuple", "Counter measuring the number of failed TCP connections due to tuple collisions", nil, nil),
	prometheus.NewDesc(connTracerModuleName+"__tcp_finish_connect_failed_tuple", "Counter measuring the number of failed TCP connections due to tuple collisions", nil, nil),
	prometheus.NewDesc(connTracerModuleName+"__tcp_close_target_failures", "Counter measuring the number of failed TCP connections in tcp_close", nil, nil),
	prometheus.NewDesc(connTracerModuleName+"__tcp_done_connection_flush", "Counter measuring the number of connection flushes performed in tcp_done", nil, nil),
	prometheus.NewDesc(connTracerModuleName+"__tcp_close_connection_flush", "Counter measuring the number of connection flushes performed in tcp_close", nil, nil),
	prometheus.NewDesc(connTracerModuleName+"__tcp_failed_connections", "Counter measuring the number of unsupported failed TCP connections", []string{"errno"}, nil),
	prometheus.NewDesc(connTracerModuleName+"__tcp_syn_retransmit", "Counter measuring the number of tcp retransmits of syn packets", nil, nil),
	telemetryimpl.GetCompatComponent().NewCounter(connTracerModuleName, "ongoing_connect_pid_cleaned", []string{}, "Counter measuring the number of tcp_ongoing_connect_pid entries cleaned in userspace"),
	telemetryimpl.GetCompatComponent().NewCounter(connTracerModuleName, "tcp_stats_fallback_expired", []string{}, "Counter measuring the number of idle tcp_stats_fallback entries deleted in userspace"),
	telemetryimpl.GetCompatComponent().NewGauge(connTracerModuleName, "tcp_stats_fallback_entries", []string{}, "Gauge measuring the number of tcp_stats_fallback entries in use, after idle ones are deleted"),
	telemetryComponent.NewStatCounterWrapper(telemetryimpl.GetCompatComponent(), connTracerModuleName, "pid_collisions", []string{}, "Counter measuring number of process collisions"),
	telemetryimpl.GetCompatComponent().NewCounter(connTracerModuleName, "iteration_dups", []string{}, "Counter measuring the number of connections iterated more than once"),
	telemetryimpl.GetCompatComponent().NewCounter(connTracerModuleName, "iteration_aborts", []string{}, "Counter measuring how many times ebpf iteration of connection map was aborted"),
	telemetryimpl.GetCompatComponent().NewCounter(connTracerModuleName, "__ssl_cert_missed", []string{}, "Counter measuring the number of times the agent tried to fetch a cert that was missing from the cert info map (probably because it was full)"),
}

type ebpfTracer struct {
	m *ddebpf.Manager

	sslProgram *ssluprobes.SSLCertsProgram

	conns                   *maps.GenericMap[netebpf.ConnTuple, netebpf.ConnStatsEntry]
	tcpNoPIDStats           *maps.GenericMap[netebpf.ConnTuple, netebpf.TCPNoPIDStats]
	ebpfTelemetryMap        *maps.GenericMap[uint32, netebpf.Telemetry]
	tcpFailuresTelemetryMap *maps.GenericMap[int32, uint64]
	sslCertInfoMap          *maps.GenericMap[uint32, netebpf.CertItem]
	config                  *config.Config

	// tcp_close events
	closeConsumer *tcpCloseConsumer

	// periodically clean the ongoing connection pid map
	ongoingConnectCleaner *ddebpf.MapCleaner[netebpf.SkpConn, netebpf.PidTs]
	// periodically clean the enhanced TLS tags map
	TLSTagsCleaner *ddebpf.MapCleaner[netebpf.ConnTuple, netebpf.TLSTagsWrapper]
	// stops the periodic expiry of idle tcp_stats_fallback entries
	stopTCPStatsFallbackReconciler func()

	removeTuple *netebpf.ConnTuple

	closeTracer func()
	stopOnce    sync.Once

	ebpfTracerType TracerType

	ch *cookieHasher

	socketDumpIter         *manager.Probe
	initialSocketIter      *manager.Probe
	initialPortBindingIter *manager.Probe
}

// loadFentryOrKprobeTracer attempts to load the fentry tracer, falling back to the kprobe
// tracer if it fails to load and config.AllowKprobeFallback allows it. This includes a
// verifier error: verifier rejections have been observed to be kernel-version or
// compiler-dependent rather than evidence of a broken program, so they're treated the same
// as any other load failure rather than exempted from the fallback setting.
// The returned TracerType is only meaningful when the error is nil.
func loadFentryOrKprobeTracer(config *config.Config, mgrOptions manager.Options, connCloseEventHandler *perf.EventHandler) (*ddebpf.Manager, func(), TracerType, error) {
	m, closeTracerFn, err := loadUnsharingOnFailure(config, &mgrOptions, "fentry", func(o manager.Options) (*ddebpf.Manager, func(), error) {
		return fentryTracerLoader(config, o, connCloseEventHandler)
	})
	if err == nil {
		log.Info("fentry tracer loaded successfully")
		return m, closeTracerFn, TracerTypeFentry, nil
	}

	var fentryErr error
	if !errors.Is(err, fentry.ErrorDisabled) {
		if !config.AllowKprobeFallback {
			return nil, nil, 0, fmt.Errorf("fentry tracer failed to load: %w", err)
		}
		// unsupported is an expected, known kernel limitation (e.g. the tasks_rcu_exit_srcu
		// deadlock), not a load error
		if errors.Is(err, fentry.ErrorUnsupported) {
			log.Infof("fentry network tracer unavailable, falling back to kprobe: %s", err)
		} else {
			log.Warnf("error loading fentry network tracer, falling back to kprobe: %s", err)
		}
		fentryErr = err
	}

	var kprobeTracerType kprobe.TracerType
	m, closeTracerFn, err = loadUnsharingOnFailure(config, &mgrOptions, "kprobe", func(o manager.Options) (*ddebpf.Manager, func(), error) {
		var m *ddebpf.Manager
		var closeFn func()
		var err error
		m, closeFn, kprobeTracerType, err = kprobeTracerLoader(config, o, connCloseEventHandler)
		return m, closeFn, err
	})
	if err != nil {
		if fentryErr != nil {
			return nil, nil, 0, fmt.Errorf("kprobe tracer failed to load: %w (after fentry tracer failed to load: %w)", err, fentryErr)
		}
		return nil, nil, 0, fmt.Errorf("kprobe tracer failed to load: %w", err)
	}
	log.Info("kprobe tracer loaded successfully")
	return m, closeTracerFn, TracerType(kprobeTracerType), nil
}

// shareConntrackNATMap makes the tracer use the eBPF conntracker's map of NAT'd connections in place of its
// placeholder, which also leaves the net_dev_queue probe unattached.
func shareConntrackNATMap(o *manager.Options, m *ebpf.Map) {
	if o.MapEditors == nil {
		o.MapEditors = make(map[string]*ebpf.Map)
	}
	o.MapEditors[probes.ConntrackMap] = m
	setNATLookupMode(o, natLookupConntrack)
	// a replacement must match the placeholder's spec
	o.MapSpecEditors[probes.ConntrackMap] = manager.MapSpecEditor{
		Type:       m.Type(),
		MaxEntries: m.MaxEntries(),
		Flags:      m.Flags(),
		EditorFlag: manager.EditType | manager.EditMaxEntries | manager.EditFlags,
	}
	// only net_dev_queue fills it, and that isn't attached
	o.MapSpecEditors[probes.ConnectionTupleToSocketSKBConnMap] = manager.MapSpecEditor{MaxEntries: 1, EditorFlag: manager.EditMaxEntries}
}

// loadUnsharingOnFailure runs load, and if that fails while the eBPF conntracker's map is shared, unshares it and
// runs load again. If the retry succeeds, unsharing persists in o, so a later fallback to another tracer doesn't
// share the map either; if it fails too, the map wasn't the cause, so o shares it again.
func loadUnsharingOnFailure(config *config.Config, o *manager.Options, name string, load func(manager.Options) (*ddebpf.Manager, func(), error)) (*ddebpf.Manager, func(), error) {
	shared := o.MapEditors[probes.ConntrackMap]
	m, closeFn, err := load(*o)
	if err == nil || shared == nil || errors.Is(err, fentry.ErrorDisabled) || errors.Is(err, fentry.ErrorUnsupported) {
		return m, closeFn, err
	}
	log.Warnf("%s tracer failed to load with the eBPF conntracker's map, retrying without it: %s", name, err)
	unshareConntrackNATMap(o, config)
	m, closeFn, err = load(*o)
	if err != nil {
		shareConntrackNATMap(o, shared)
	}
	return m, closeFn, err
}

// unshareConntrackNATMap undoes shareConntrackNATMap.
func unshareConntrackNATMap(o *manager.Options, config *config.Config) {
	delete(o.MapEditors, probes.ConntrackMap)
	delete(o.MapSpecEditors, probes.ConntrackMap)
	o.MapSpecEditors[probes.ConnectionTupleToSocketSKBConnMap] = manager.MapSpecEditor{MaxEntries: config.MaxTrackedConnections, EditorFlag: manager.EditMaxEntries}
	setNATLookupMode(o, natLookupSKBCache)
}

// nat_lookup_mode values, matching NAT_LOOKUP_* in tracer/nat.h
const (
	natLookupConntrack uint64 = 1
	natLookupSKBCache  uint64 = 2
)

// setNATLookupMode tells the tracer which map holds the NAT'd tuples, so it skips the lookup in the other one.
func setNATLookupMode(o *manager.Options, mode uint64) {
	o.ConstantEditors = slices.DeleteFunc(o.ConstantEditors, func(c manager.ConstantEditor) bool { return c.Name == "nat_lookup_mode" })
	o.ConstantEditors = append(o.ConstantEditors, manager.ConstantEditor{Name: "nat_lookup_mode", Value: mode})
}

// newEbpfTracer creates a new tracer
func newEbpfTracer(config *config.Config, _ telemetryComponent.Component, opts options) (Tracer, error) {
	if _, err := tracefs.Root(); err != nil {
		return nil, fmt.Errorf("eBPF based network tracer unsupported: %s", err)
	}

	mgrOptions := manager.Options{
		RemoveRlimit:   true,
		MapSpecEditors: map[string]manager.MapSpecEditor{},
		ConstantEditors: []manager.ConstantEditor{
			boolConst("tcpv4_enabled", config.CollectTCPv4Conns),
			boolConst("udpv4_enabled", config.CollectUDPv4Conns),
			boolConst("tcpv6_enabled", config.CollectTCPv6Conns),
			boolConst("udpv6_enabled", config.CollectUDPv6Conns),
		},
		DefaultKProbeMaxActive: maxActive,
		BypassEnabled:          config.BypassEnabled,
	}

	if config.EnableCertCollection {
		if err := ssluprobes.ValidateSupported(); err != nil {
			log.Warnf("TLS certificate collection is not supported on this kernel. Disabling. Details: %v", err)
			config.EnableCertCollection = false
		}
	}

	err := ssluprobes.ConfigureOptions(&mgrOptions, config)
	if err != nil {
		return nil, fmt.Errorf("failed to configure ssluprobes options: %w", err)
	}

	begin, end := network.EphemeralRange()
	mgrOptions.ConstantEditors = append(mgrOptions.ConstantEditors,
		manager.ConstantEditor{Name: "ephemeral_range_begin", Value: uint64(begin)},
		manager.ConstantEditor{Name: "ephemeral_range_end", Value: uint64(end)})

	connPool := ddsync.NewDefaultTypedPool[network.ConnectionStats]()

	tr := &ebpfTracer{
		removeTuple: &netebpf.ConnTuple{},
		ch:          newCookieHasher(),
	}

	connCloseEventHandler, err := initClosedConnEventHandler(config, tr.getSSLCertInfo, tr.closedPerfCallback, connPool)
	if err != nil {
		return nil, err
	}

	var m *ddebpf.Manager
	var tracerType = TracerTypeSK
	var closeTracerFn func()

	mgrOptions.MapSpecEditors[probes.PortBindingsMap] = manager.MapSpecEditor{MaxEntries: config.MaxTrackedConnections, EditorFlag: manager.EditMaxEntries}
	mgrOptions.MapSpecEditors[probes.UDPPortBindingsMap] = manager.MapSpecEditor{MaxEntries: config.MaxTrackedConnections, EditorFlag: manager.EditMaxEntries}

	m, closeTracerFn, err = sk.LoadTracer(config, mgrOptions, connCloseEventHandler)
	if err == nil {
		log.Info("sk tracer loaded successfully")
	} else if !errors.Is(err, sk.ErrorDisabled) {
		return nil, fmt.Errorf("sk tracer failed to load: %w", err)
	}

	if err != nil {
		mgrOptions.MapSpecEditors[probes.ConnMap] = manager.MapSpecEditor{MaxEntries: config.MaxTrackedConnections, EditorFlag: manager.EditMaxEntries}
		// tcp_stats_fallback holds the TCP connections conn_stats has no room for, so tcp_close can still report
		// them. When conn_stats is full, nearly every live TCP connection that isn't in it can need an entry, so a
		// smaller map would lose closed connections at high connection rates.
		mgrOptions.MapSpecEditors[probes.TCPStatsFallbackMap] = manager.MapSpecEditor{MaxEntries: config.MaxTrackedConnections, EditorFlag: manager.EditMaxEntries}
		// tcp_nopid_stats holds both retransmit and event counters. Every RTO and fast recovery also retransmits
		// on the same key, so the two key sets overlap almost entirely; only zero-window-probe-only sockets (never
		// on prebuilt, which has no event hooks) add keys. The 1/8 margin keeps those from crowding out
		// MaxTrackedConnections retransmit entries.
		mgrOptions.MapSpecEditors[probes.TCPNoPIDStatsMap] = manager.MapSpecEditor{MaxEntries: config.MaxTrackedConnections + config.MaxTrackedConnections/8, EditorFlag: manager.EditMaxEntries}
		mgrOptions.MapSpecEditors[probes.ConnectionProtocolMap] = manager.MapSpecEditor{MaxEntries: config.MaxTrackedConnections, EditorFlag: manager.EditMaxEntries}
		mgrOptions.MapSpecEditors[probes.EnhancedTLSTagsMap] = manager.MapSpecEditor{MaxEntries: config.MaxTrackedConnections, EditorFlag: manager.EditMaxEntries}
		mgrOptions.MapSpecEditors[probes.ConnectionTupleToSocketSKBConnMap] = manager.MapSpecEditor{MaxEntries: config.MaxTrackedConnections, EditorFlag: manager.EditMaxEntries}
		mgrOptions.MapSpecEditors[probes.TCPOngoingConnectPid] = manager.MapSpecEditor{MaxEntries: config.MaxTrackedConnections, EditorFlag: manager.EditMaxEntries}
		mgrOptions.MapSpecEditors[probes.TCPRecvMsgArgsMap] = manager.MapSpecEditor{MaxEntries: config.MaxTrackedConnections / 32, EditorFlag: manager.EditMaxEntries}
		setNATLookupMode(&mgrOptions, natLookupSKBCache)
		if opts.conntrackNATMap != nil {
			shareConntrackNATMap(&mgrOptions, opts.conntrackNATMap)
		}
		m, closeTracerFn, tracerType, err = loadFentryOrKprobeTracer(config, mgrOptions, connCloseEventHandler)
		if err != nil {
			return nil, err
		}
	}
	m.DumpHandler = dumpMapsHandler
	ddebpf.AddNameMappings(m.Manager, "npm_tracer")

	tr.closeConsumer = newTCPCloseConsumer(connCloseEventHandler, connPool)

	if tracerType == TracerTypeKProbePrebuilt {
		// Failed connections are not supported on prebuilt
		if config.TCPFailedConnectionsEnabled {
			log.Warn("Failed TCP connections are not supported with the prebuilt kprobe tracer. Disabling.")
		}
		config.TCPFailedConnectionsEnabled = false

		// TLS certificate collection is not supported on prebuilt
		if config.EnableCertCollection {
			log.Warn("TLS certificate collection is not supported with the prebuilt kprobe tracer. Disabling.")
			config.EnableCertCollection = false
		}
	}

	if config.EnableCertCollection {
		program, err := ssluprobes.NewSSLCertsProgram(m.Manager, config)
		if err != nil {
			return nil, fmt.Errorf("failed to create SSL uprobe attacher: %w", err)
		}
		tr.sslProgram = program
	}

	tr.m = m
	tr.config = config
	tr.closeTracer = closeTracerFn
	tr.ebpfTracerType = tracerType

	tr.setupMapCleaners(m.Manager)

	if tracerType == TracerTypeSK {
		var ok bool
		tr.socketDumpIter, ok = m.Manager.GetProbe(manager.ProbeIdentificationPair{
			EBPFFuncName: "bpf_iter__task_file_socket",
			UID:          "net",
		})
		if !ok {
			tr.Stop()
			return nil, errors.New("error retrieving socket dump iter")
		}

		tr.initialSocketIter, ok = m.Manager.GetProbe(manager.ProbeIdentificationPair{
			EBPFFuncName: "bpf_iter__task_file_initial_sockets",
			UID:          "net",
		})
		if !ok {
			tr.Stop()
			return nil, errors.New("error retrieving initial socket iter")
		}

		tr.initialPortBindingIter, ok = m.Manager.GetProbe(manager.ProbeIdentificationPair{
			EBPFFuncName: "bpf_iter__task_file_port_bindings",
			UID:          "net",
		})
		if !ok {
			tr.Stop()
			return nil, errors.New("error retrieving port bindings iter")
		}
	} else {
		tr.conns, err = maps.GetMap[netebpf.ConnTuple, netebpf.ConnStatsEntry](m.Manager, probes.ConnMap)
		if err != nil {
			tr.Stop()
			return nil, fmt.Errorf("error retrieving the bpf %s map: %s", probes.ConnMap, err)
		}

		if tr.tcpNoPIDStats, err = maps.GetMap[netebpf.ConnTuple, netebpf.TCPNoPIDStats](m.Manager, probes.TCPNoPIDStatsMap); err != nil {
			tr.Stop()
			return nil, fmt.Errorf("error retrieving the bpf %s map: %s", probes.TCPNoPIDStatsMap, err)
		}

		tr.ebpfTelemetryMap, err = maps.GetMap[uint32, netebpf.Telemetry](m.Manager, probes.TelemetryMap)
		if err != nil {
			log.Warnf("error retrieving telemetry map: %s", err)
		}

		tr.tcpFailuresTelemetryMap, err = maps.GetMap[int32, uint64](m.Manager, probes.TCPFailureTelemetry)
		if err != nil {
			log.Warnf("error retrieving tcp failure telemetry map: %s", err)
		}

		tr.sslCertInfoMap, err = maps.GetMap[uint32, netebpf.CertItem](m.Manager, probes.SSLCertInfoMap)
		if err != nil {
			log.Warnf("error retrieving ssl cert info map: %s", err)
		}
	}

	return tr, nil
}

type lookupCertCb = func(certID uint32, refreshTimestamp bool) unique.Handle[network.CertInfo]

func initClosedConnEventHandler(config *config.Config, lookupCert lookupCertCb, closedCallback func(*network.ConnectionStats), pool ddsync.Pool[network.ConnectionStats]) (*perf.EventHandler, error) {
	connHasher := newCookieHasher()

	handler := func(buf []byte) {
		if len(buf) == 0 {
			closedCallback(nil)
			return
		}
		c := pool.Get()

		if len(buf) < netebpf.SizeofConn {
			log.Debugf("'Conn' binary data too small, received %d but expected %d bytes", len(buf), netebpf.SizeofConn)
			pool.Put(c)
			return
		}

		ct := (*netebpf.Conn)(unsafe.Pointer(&buf[0]))
		c.FromConn(ct)

		c.CertInfo = lookupCert(ct.Conn_stats.Cert_id, false)
		connHasher.Hash(c)
		closedCallback(c)
	}

	perfMode := perf.WakeupEvents(config.ClosedBufferWakeupCount)
	chanSize := config.ClosedChannelSize * config.ClosedBufferWakeupCount

	perfBufferSize := util.ComputeDefaultClosedConnPerfBufferSize()
	mode := perf.UsePerfBuffers(perfBufferSize, chanSize, perfMode)
	if config.RingBufferSupportedNPM() {
		mode = perf.UpgradePerfBuffers(perfBufferSize, chanSize, perfMode, util.ComputeDefaultClosedConnRingBufferSize())
	}

	return perf.NewEventHandler(probes.ConnCloseEventMap, handler, mode,
		perf.SendTelemetry(config.InternalTelemetryEnabled),
		perf.RingBufferEnabledConstantName("ringbuffers_enabled"),
		perf.RingBufferWakeupSize("ringbuffer_wakeup_size", uint64(config.ClosedBufferWakeupCount*(netebpf.SizeofConn+unix.BPF_RINGBUF_HDR_SZ))))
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

func (t *ebpfTracer) closedPerfCallback(c *network.ConnectionStats) {
	t.closeConsumer.Callback(c)
}

func (t *ebpfTracer) Start(callback func(*network.ConnectionStats)) (err error) {
	defer func() {
		if err != nil {
			t.Stop()
		}
	}()

	err = t.initializeSocketCounters()
	if err != nil {
		return fmt.Errorf("error initializing TCP socket counters: %s", err)
	}

	err = t.initializePortBindingMaps()
	if err != nil {
		return fmt.Errorf("error initializing port binding maps: %s", err)
	}

	t.closeConsumer.Start(callback)

	if err := t.m.Start(); err != nil {
		t.closeConsumer.Stop()
		if classifierAttachENOMEM(t.m.Manager) {
			// Attaching a socket filter charges the program's size after verification (and JIT constant blinding,
			// if net.core.bpf_jit_harden is set) against net.core.optmem_max, and fails with ENOMEM if it doesn't fit.
			return fmt.Errorf("could not start ebpf manager: %w: not enough memory to attach protocol classification ebpf socket filter. please consider raising the limit via sysctl -w net.core.optmem_max=<LIMIT>, or disabling protocol classification (network_config.enable_protocol_classification: false / DD_ENABLE_PROTOCOL_CLASSIFICATION=false)", err)
		}
		return fmt.Errorf("could not start ebpf manager: %s", err)
	}
	if t.sslProgram != nil {
		err := t.sslProgram.Start()
		if err != nil {
			t.closeConsumer.Stop()
			return fmt.Errorf("could not start sslProgram: %w", err)
		}
	}

	ddebpf.AddProbeFDMappings(t.m.Manager)

	return nil
}

// classifierAttachENOMEM reports whether the protocol classification socket filter failed to attach for lack of
// memory. The manager's error joins every failed probe's error, so check the classifier probe itself rather than
// matching ENOMEM anywhere in it.
func classifierAttachENOMEM(m *manager.Manager) bool {
	for _, p := range m.Probes {
		//nolint:forbidigo // ebpf-manager's Probe.GetLastError (the probe's recorded attach error), not the Windows syscall
		if p.EBPFFuncName == string(probes.ProtocolClassifierEntrySocketFilter) && errors.Is(p.GetLastError(), unix.ENOMEM) {
			return true
		}
	}
	return false
}

func (t *ebpfTracer) Pause() error {
	// add small delay for socket filters to properly detach
	time.Sleep(1 * time.Millisecond)
	return t.m.Pause()
}

func (t *ebpfTracer) Resume() error {
	err := t.m.Resume()
	// add small delay for socket filters to properly attach
	time.Sleep(1 * time.Millisecond)
	return err
}

func (t *ebpfTracer) FlushPending() {
	t.closeConsumer.FlushPending()
}

func (t *ebpfTracer) Stop() {
	t.stopOnce.Do(func() {
		ddebpf.RemoveNameMappings(t.m.Manager)
		ebpftelemetry.UnregisterTelemetry(t.m.Manager)
		if t.sslProgram != nil {
			t.sslProgram.Stop()
		}
		_ = t.m.Stop(manager.CleanAll)
		t.closeConsumer.Stop()
		t.ongoingConnectCleaner.Stop()
		t.TLSTagsCleaner.Stop()
		if t.stopTCPStatsFallbackReconciler != nil {
			t.stopTCPStatsFallbackReconciler()
		}
		if t.closeTracer != nil {
			t.closeTracer()
		}
	})
}

func (t *ebpfTracer) GetMap(name string) (*ebpf.Map, error) {
	m, _, err := t.m.GetMap(name)
	if err != nil {
		return nil, fmt.Errorf("error getting map %s: %w", name, err)
	}
	return m, nil
}

func (t *ebpfTracer) GetConnections(buffer *network.ConnectionBuffer, filter func(*network.ConnectionStats) bool) error {
	if t.ebpfTracerType == TracerTypeSK {
		return t.getConnectionsIterator(buffer, filter)
	}
	return t.getConnectionsHashmap(buffer, filter)
}

func (t *ebpfTracer) getConnectionsIterator(buffer *network.ConnectionBuffer, filter func(*network.ConnectionStats) bool) error {
	if t.socketDumpIter == nil {
		return nil
	}

	connIter, err := t.socketDumpIter.Iterator()
	if err != nil {
		return err
	}
	defer connIter.Close()

	var tcp4, tcp6, udp4, udp6 float64
	conn := new(network.ConnectionStats)
	buf := make([]byte, netebpf.SizeofConn)
	for {
		_, err := io.ReadFull(connIter, buf)
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return fmt.Errorf("error reading data from iterator: %s", err)
		}

		if err := conn.UnmarshalBinary(buf); err != nil {
			return fmt.Errorf("error unmarshal connection stats: %s", err)
		}
		t.ch.Hash(conn)
		isTCP := conn.Type == network.TCP
		switch conn.Family {
		case network.AFINET6:
			if isTCP {
				tcp6++
			} else {
				udp6++
			}
		case network.AFINET:
			if isTCP {
				tcp4++
			} else {
				udp4++
			}
		}

		if filter != nil && !filter(conn) {
			continue
		}
		*buffer.Next() = *conn
	}

	EbpfTracerTelemetry.connections.Set(tcp4, "tcp", "v4")
	EbpfTracerTelemetry.connections.Set(tcp6, "tcp", "v6")
	EbpfTracerTelemetry.connections.Set(udp4, "udp", "v4")
	EbpfTracerTelemetry.connections.Set(udp6, "udp", "v6")
	return nil
}

func (t *ebpfTracer) getConnectionsHashmap(buffer *network.ConnectionBuffer, filter func(*network.ConnectionStats) bool) error {
	// Iterate through all key-value pairs in map
	key, entry := &netebpf.ConnTuple{}, &netebpf.ConnStatsEntry{}
	stats := &entry.Conn_stats
	seen := make(map[netebpf.ConnTuple]struct{})
	// connsByTuple is used to detect whether we are iterating over
	// a connection we have previously seen. This can happen when
	// ebpf maps are being iterated over and deleted at the same time.
	// The iteration can reset when that happens.
	// See https://justin.azoff.dev/blog/bpf_map_get_next_key-pitfalls/
	connsByTuple := make(map[netebpf.ConnTuple]uint32)

	// Cached objects
	conn := new(network.ConnectionStats)
	var noPID netebpf.TCPNoPIDStats

	var tcp4, tcp6, udp4, udp6 float64
	entries := t.conns.IterateWithBatchSize(1000)
	refreshedCertIDs := make(map[uint32]struct{})

	for entries.Next(key, entry) {
		// Duration 0 marks a TCP-only entry (see conn_stats_entry_t in tracer.h) with no connection stats yet;
		// skip it.
		if stats.Duration == 0 {
			continue
		}
		if cookie, exists := connsByTuple[*key]; exists && cookie == stats.Cookie {
			// already seen the connection in current batch processing,
			// due to race between the iterator and bpf_map_delete
			EbpfTracerTelemetry.iterationDups.Inc()
			continue
		}

		conn.FromTupleAndStats(key, stats)
		t.ch.Hash(conn)
		connsByTuple[*key] = stats.Cookie

		isTCP := conn.Type == network.TCP
		switch conn.Family {
		case network.AFINET6:
			if isTCP {
				tcp6++
			} else {
				udp6++
			}
		case network.AFINET:
			if isTCP {
				tcp4++
			} else {
				udp4++
			}
		}

		if filter != nil && !filter(conn) {
			continue
		}

		conn.FromTCPStats(&entry.Tcp_stats)
		if t.getTCPNoPIDStats(key, &noPID, seen) {
			conn.Monotonic.Retransmits = noPID.Retransmits
			conn.FromTCPEventStats(&noPID.Events)
		}

		// use a map to only refresh cert timestamps once per connections check
		_, refreshTimestamp := refreshedCertIDs[stats.Cert_id]
		if refreshTimestamp {
			refreshedCertIDs[stats.Cert_id] = struct{}{}
		}
		conn.CertInfo = t.getSSLCertInfo(stats.Cert_id, refreshTimestamp)

		*buffer.Next() = *conn
	}

	if err := entries.Err(); err != nil {
		if !errors.Is(err, ebpf.ErrIterationAborted) {
			return fmt.Errorf("unable to iterate connection map: %w", err)
		}

		log.Warn("eBPF conn_stats map iteration aborted. Some connections may not be reported")
		EbpfTracerTelemetry.iterationAborts.Inc()
	}

	updateTelemetry(tcp4, tcp6, udp4, udp6)

	return nil
}

func updateTelemetry(tcp4 float64, tcp6 float64, udp4 float64, udp6 float64) {
	EbpfTracerTelemetry.connections.Set(tcp4, "tcp", "v4")
	EbpfTracerTelemetry.connections.Set(tcp6, "tcp", "v6")
	EbpfTracerTelemetry.connections.Set(udp4, "udp", "v4")
	EbpfTracerTelemetry.connections.Set(udp6, "udp", "v6")
}

func removeConnectionFromTelemetry(conn *network.ConnectionStats) {
	isTCP := conn.Type == network.TCP
	switch conn.Family {
	case network.AFINET6:
		if isTCP {
			EbpfTracerTelemetry.connections.Dec("tcp", "v6")
		} else {
			EbpfTracerTelemetry.connections.Dec("udp", "v6")
		}
	case network.AFINET:
		if isTCP {
			EbpfTracerTelemetry.connections.Dec("tcp", "v4")
		} else {
			EbpfTracerTelemetry.connections.Dec("udp", "v4")
		}
	}
}

func (t *ebpfTracer) Remove(conn *network.ConnectionStats) error {
	if t.conns == nil {
		return nil
	}

	util.ConnTupleToEBPFTuple(&conn.ConnectionTuple, t.removeTuple)

	err := t.conns.Delete(t.removeTuple)
	if err != nil {
		// If this entry no longer exists in the eBPF map it means `tcp_close` has executed
		// during this function call. In that case state.StoreClosedConnection() was already called for this connection,
		// and we can't delete the corresponding client state, or we'll likely over-report the metric values.
		// By skipping to the next iteration and not calling state.RemoveConnections() we'll let
		// this connection expire "naturally" when either next connection check runs or the client itself expires.
		return err
	}

	removeConnectionFromTelemetry(conn)

	if conn.Type == network.TCP {
		// We remove the PID from the tuple as it is not used in the tcp_nopid_stats map
		pid := t.removeTuple.Pid
		t.removeTuple.Pid = 0
		_ = t.tcpNoPIDStats.Delete(t.removeTuple)
		t.removeTuple.Pid = pid
	}
	return nil
}

func (t *ebpfTracer) getEBPFTelemetry() *netebpf.Telemetry {
	if t.ebpfTelemetryMap == nil {
		return nil
	}

	var zero uint32
	tm := &netebpf.Telemetry{}
	if err := t.ebpfTelemetryMap.Lookup(&zero, tm); err != nil {
		// This can happen if we haven't initialized the telemetry object yet
		// so let's just use a trace log
		if log.ShouldLog(log.TraceLvl) {
			log.Tracef("error retrieving the telemetry struct: %s", err)
		}
		return nil
	}
	return tm
}

// getTCPFailureTelemetry returns the running total of unsupported TCP failures
// per errno since the tracer loaded.
func (t *ebpfTracer) getTCPFailureTelemetry() map[int32]uint64 {
	if t.tcpFailuresTelemetryMap == nil {
		return nil
	}

	it := t.tcpFailuresTelemetryMap.IterateWithBatchSize(100)
	var key int32
	var val uint64
	result := make(map[int32]uint64)
	for it.Next(&key, &val) {
		result[key] = val
	}
	if err := it.Err(); err != nil {
		log.Warnf("error retrieving tcp failure telemetry map: %s", err)
		return nil
	}
	return result
}

// Describe returns all descriptions of the collector
func (t *ebpfTracer) Describe(ch chan<- *prometheus.Desc) {
	ch <- EbpfTracerTelemetry.tcpSentMiscounts
	ch <- EbpfTracerTelemetry.udpSendsProcessed
	ch <- EbpfTracerTelemetry.udpSendsMissed
	ch <- EbpfTracerTelemetry.udpDroppedConns
	ch <- EbpfTracerTelemetry.tcpDoneMissingPid
	ch <- EbpfTracerTelemetry.tcpConnectFailedTuple
	ch <- EbpfTracerTelemetry.tcpDoneFailedTuple
	ch <- EbpfTracerTelemetry.tcpFinishConnectFailedTuple
	ch <- EbpfTracerTelemetry.tcpCloseTargetFailures
	ch <- EbpfTracerTelemetry.tcpDoneConnectionFlush
	ch <- EbpfTracerTelemetry.tcpCloseConnectionFlush
	ch <- EbpfTracerTelemetry.tcpSynRetransmit
	ch <- EbpfTracerTelemetry.tcpFailedConnections
}

// Collect returns the current state of all metrics of the collector.
//
// Every Gather of the telemetry registry calls Collect, not only scrapes of
// /telemetry, and gathers can overlap. So the eBPF telemetry values, which are
// running totals since the tracer loaded, are published as-is and Collect
// changes no state, so that no reader takes counts from another.
func (t *ebpfTracer) Collect(ch chan<- prometheus.Metric) {
	for k, v := range t.getTCPFailureTelemetry() {
		ch <- prometheus.MustNewConstMetric(EbpfTracerTelemetry.tcpFailedConnections, prometheus.CounterValue, float64(v), strconv.Itoa(int(k)))
	}

	ebpfTelemetry := t.getEBPFTelemetry()
	if ebpfTelemetry == nil {
		return
	}
	for _, c := range []struct {
		desc  *prometheus.Desc
		value uint64
	}{
		{EbpfTracerTelemetry.tcpSentMiscounts, ebpfTelemetry.Tcp_sent_miscounts},
		{EbpfTracerTelemetry.udpSendsProcessed, ebpfTelemetry.Udp_sends_processed},
		{EbpfTracerTelemetry.udpSendsMissed, ebpfTelemetry.Udp_sends_missed},
		{EbpfTracerTelemetry.udpDroppedConns, ebpfTelemetry.Udp_dropped_conns},
		{EbpfTracerTelemetry.tcpDoneMissingPid, ebpfTelemetry.Tcp_done_missing_pid},
		{EbpfTracerTelemetry.tcpConnectFailedTuple, ebpfTelemetry.Tcp_connect_failed_tuple},
		{EbpfTracerTelemetry.tcpDoneFailedTuple, ebpfTelemetry.Tcp_done_failed_tuple},
		{EbpfTracerTelemetry.tcpFinishConnectFailedTuple, ebpfTelemetry.Tcp_finish_connect_failed_tuple},
		{EbpfTracerTelemetry.tcpCloseTargetFailures, ebpfTelemetry.Tcp_close_target_failures},
		{EbpfTracerTelemetry.tcpDoneConnectionFlush, ebpfTelemetry.Tcp_done_connection_flush},
		{EbpfTracerTelemetry.tcpCloseConnectionFlush, ebpfTelemetry.Tcp_close_connection_flush},
		{EbpfTracerTelemetry.tcpSynRetransmit, ebpfTelemetry.Tcp_syn_retransmit},
	} {
		ch <- prometheus.MustNewConstMetric(c.desc, prometheus.CounterValue, float64(c.value))
	}
}

// DumpMaps (for debugging purpose) returns all maps content by default or selected maps from maps parameter.
func (t *ebpfTracer) DumpMaps(w io.Writer, maps ...string) error {
	return t.m.DumpMaps(w, maps...)
}

// Type returns the type of the underlying ebpf tracer that is currently loaded
func (t *ebpfTracer) Type() TracerType {
	return t.ebpfTracerType
}

func (t *ebpfTracer) closeMap(name string) error {
	mp := ddslices.FirstFunc(t.m.Maps, func(m *manager.Map) bool {
		return m.Name == name
	})
	if mp == nil {
		return fmt.Errorf("find map %s", name)
	}
	if err := mp.Close(manager.CleanAll); err != nil {
		return fmt.Errorf("close map %s: %s", name, err)
	}
	t.m.Maps = slices.DeleteFunc(t.m.Maps, func(m *manager.Map) bool {
		return m.Name == name
	})
	return nil
}

func (t *ebpfTracer) initializeSocketCounters() error {
	if t.initialSocketIter == nil || t.initialPortBindingIter == nil {
		return nil
	}
	defer func() {
		if t.initialPortBindingIter.IsRunning() {
			if err := t.initialPortBindingIter.Detach(); err != nil {
				log.Warnf("error detaching %s: %s", t.initialPortBindingIter.EBPFFuncName, err)
			}
		}
		t.initialPortBindingIter = nil
		if t.initialSocketIter.IsRunning() {
			if err := t.initialSocketIter.Detach(); err != nil {
				log.Warnf("error detaching %s: %s", t.initialSocketIter.EBPFFuncName, err)
			}
		}
		t.initialSocketIter = nil
		if err := t.closeMap("udp_port_bindings"); err != nil {
			log.Warnf("error closing map: %s", err)
		}
		if err := t.closeMap("port_bindings"); err != nil {
			log.Warnf("error closing map: %s", err)
		}
	}()

	// we manually attach so we collect this data before any other ebpf programs are running
	if err := t.initialPortBindingIter.Attach(); err != nil {
		return err
	}
	if err := t.initialSocketIter.Attach(); err != nil {
		return err
	}

	// read port bindings first
	pbIter, err := t.initialPortBindingIter.Iterator()
	if err != nil {
		return err
	}
	defer pbIter.Close()
	_, err = io.ReadAll(pbIter)
	if err != nil {
		return err
	}

	// read existing sockets and use port bindings to help determine direction
	connIter, err := t.initialSocketIter.Iterator()
	if err != nil {
		return err
	}
	defer connIter.Close()
	_, err = io.ReadAll(connIter)
	return err
}

func (t *ebpfTracer) initializePortBindingMaps() error {
	if t.ebpfTracerType == TracerTypeSK {
		return nil
	}

	// Read tcp6 whenever the host has IPv6: dual-stack listeners accept IPv4 connections,
	// which are tracked even when TCPv6 collection is off
	tcpPorts, err := network.ReadListeningPorts(t.config.ProcRoot, network.TCP, t.config.CollectTCPv6Conns || kernel.IsIPv6Enabled())
	if err != nil {
		return fmt.Errorf("failed to read initial TCP pid->port mapping: %s", err)
	}

	tcpPortMap, err := maps.GetMap[netebpf.PortBinding, uint32](t.m.Manager, probes.PortBindingsMap)
	if err != nil {
		return fmt.Errorf("failed to get TCP port binding map: %w", err)
	}
	for p, count := range tcpPorts {
		log.Debugf("adding initial TCP port binding: netns: %d port: %d", p.Ino, p.Port)
		pb := netebpf.PortBinding{Netns: p.Ino, Port: p.Port}
		err = tcpPortMap.Update(&pb, &count, ebpf.UpdateNoExist)
		if err != nil && !errors.Is(err, ebpf.ErrKeyExist) {
			return fmt.Errorf("failed to update TCP port binding map: %w", err)
		}
	}

	udpPorts, err := network.ReadListeningPorts(t.config.ProcRoot, network.UDP, t.config.CollectUDPv6Conns)
	if err != nil {
		return fmt.Errorf("failed to read initial UDP pid->port mapping: %s", err)
	}

	udpPortMap, err := maps.GetMap[netebpf.PortBinding, uint32](t.m.Manager, probes.UDPPortBindingsMap)
	if err != nil {
		return fmt.Errorf("failed to get UDP port binding map: %w", err)
	}
	for p, count := range udpPorts {
		// ignore ephemeral port binds as they are more likely to be from
		// clients calling bind with port 0
		if network.IsPortInEphemeralRange(network.AFINET, network.UDP, p.Port) == network.EphemeralTrue {
			log.Debugf("ignoring initial ephemeral UDP port bind to %d", p)
			continue
		}

		log.Debugf("adding initial UDP port binding: netns: %d port: %d", p.Ino, p.Port)
		pb := netebpf.PortBinding{Netns: p.Ino, Port: p.Port}
		err = udpPortMap.Update(&pb, &count, ebpf.UpdateNoExist)
		if err != nil && !errors.Is(err, ebpf.ErrKeyExist) {
			return fmt.Errorf("failed to update UDP port binding map: %w", err)
		}
	}
	return nil
}

func (t *ebpfTracer) lookupSSLCertItem(certID uint32) (*netebpf.CertItem, error) {
	if t.sslCertInfoMap == nil {
		return nil, nil
	}
	if certID == 0 {
		return nil, nil
	}

	var certItem netebpf.CertItem
	if err := t.sslCertInfoMap.Lookup(&certID, &certItem); err != nil {
		if err == ebpf.ErrKeyNotExist {
			EbpfTracerTelemetry.sslCertMissed.Inc()
			return nil, nil
		}
		return nil, err
	}

	return &certItem, nil
}

func (t *ebpfTracer) refreshCertTimestamp(certID uint32, certItem *netebpf.CertItem) error {
	now, err := ddebpf.NowNanoseconds()
	if err != nil {
		return fmt.Errorf("refreshCert failed to get NowNanoseconds: %w", err)
	}

	certItem.Timestamp = uint64(now)
	err = t.sslCertInfoMap.Update(&certID, certItem, ebpf.UpdateExist)
	if err != nil {
		// the map cleaner swiped this key out from under us?
		if err == ebpf.ErrKeyNotExist {
			return fmt.Errorf("tried to refresh timestamp for certID=%d but it was already deleted", certID)
		}
		return fmt.Errorf("failed to refresh timestamp for certID=%d: %w", certID, err)
	}
	return nil
}

func (t *ebpfTracer) getSSLCertInfo(certID uint32, refreshTimestamp bool) unique.Handle[network.CertInfo] {
	certItem, err := t.lookupSSLCertItem(certID)
	if err != nil {
		log.Warnf("getSSLCertInfoAndRefresh failed to lookupSSLCertItem: %s", err)
		return unique.Handle[network.CertInfo]{}
	}
	if certItem == nil {
		return unique.Handle[network.CertInfo]{}
	}

	var certInfo network.CertInfo
	certInfo.FromCertItem(certItem)

	if refreshTimestamp {
		err := t.refreshCertTimestamp(certID, certItem)
		if err != nil {
			log.Warnf("getSSLCertInfoAndRefresh failed to refreshCert: %s", err)
		}
	}

	return unique.Make(certInfo)
}

// getTCPNoPIDStats reads the zero-PID keyed TCP counters (retransmits and RTO/recovery/zero-window-probe
// events) for a TCP tuple into stats. It returns true for every TCP tuple, with zeroed stats when there is
// no entry. Connections sharing a socket share one entry, so only the first one seen in this iteration
// gets the counters; the others get zeroes, to avoid over-reporting.
func (t *ebpfTracer) getTCPNoPIDStats(tuple *netebpf.ConnTuple, stats *netebpf.TCPNoPIDStats, seen map[netebpf.ConnTuple]struct{}) bool {
	*stats = netebpf.TCPNoPIDStats{}
	if tuple.Type() != netebpf.TCP {
		return false
	}

	// The PID isn't used as a key in the map, we will temporarily set it to 0 here and reset it when we're done
	pid := tuple.Pid
	tuple.Pid = 0

	if err := t.tcpNoPIDStats.Lookup(tuple, stats); err == nil {
		if _, reported := seen[*tuple]; reported {
			EbpfTracerTelemetry.PidCollisions.Inc()
			*stats = netebpf.TCPNoPIDStats{}
		} else {
			seen[*tuple] = struct{}{}
		}
	}

	tuple.Pid = pid
	return true
}

// setupMapCleaners sets up the map cleaners for the eBPF maps
func (t *ebpfTracer) setupMapCleaners(m *manager.Manager) {
	t.setupOngoingConnectMapCleaner(m)
	t.setupTLSTagsMapCleaner(m)
	t.setupTCPStatsFallbackReconciler(m)
}

// tcpStatsFallbackReconcileInterval is how often idle tcp_stats_fallback entries are expired
const tcpStatsFallbackReconcileInterval = time.Minute

// setupTCPStatsFallbackReconciler periodically expires idle tcp_stats_fallback entries; see reconcileTCPStatsFallback.
func (t *ebpfTracer) setupTCPStatsFallbackReconciler(m *manager.Manager) {
	fallback, ok, err := m.GetMap(probes.TCPStatsFallbackMap)
	if err != nil || !ok {
		if err != nil {
			log.Errorf("error getting %v map: %s", probes.TCPStatsFallbackMap, err)
		}
		return
	}
	fallbackLen, ok, err := m.GetMap(probes.TCPStatsFallbackLenMap)
	if err != nil || !ok {
		if err != nil {
			log.Errorf("error getting %v map: %s", probes.TCPStatsFallbackLenMap, err)
		}
		return
	}

	ttl := t.config.TCPConnTimeout
	done := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		ticker := time.NewTicker(tcpStatsFallbackReconcileInterval)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				expired, entries, err := reconcileTCPStatsFallback(fallback, fallbackLen, ttl)
				if err != nil {
					log.Debugf("error expiring %v entries: %s", probes.TCPStatsFallbackMap, err)
				} else {
					EbpfTracerTelemetry.tcpStatsFallbackEntries.Set(float64(entries))
				}
				EbpfTracerTelemetry.tcpStatsFallbackExpired.Add(float64(expired))
			}
		}
	}()
	t.stopTCPStatsFallbackReconciler = func() {
		close(done)
		<-stopped
	}
}

// reconcileTCPStatsFallback deletes the tcp_stats_fallback entries not written for ttl, whose close eBPF never
// matched (e.g. the connection closed under another PID), and adds the deletions to tcp_stats_fallback_len[1], the
// count only userspace writes. eBPF's count, [0], minus that one is the number of entries, which eBPF gates on, so
// stranded entries stop keeping the eBPF paths checking tcp_stats_fallback once they are deleted. It returns the
// number of entries it deleted and the number it left.
func reconcileTCPStatsFallback(fallback, fallbackLen *ebpf.Map, ttl time.Duration) (deleted int, left int64, err error) {
	now, err := ddebpf.NowNanoseconds()
	if err != nil {
		return 0, 0, err
	}

	var key netebpf.ConnTuple
	var val netebpf.TCPStatsFallback
	var idle []netebpf.ConnTuple
	it := fallback.Iterate()
	for it.Next(&key, &val) {
		if now-int64(val.Updated) > ttl.Nanoseconds() {
			idle = append(idle, key)
		} else {
			left++
		}
	}
	if err := it.Err(); err != nil {
		return 0, 0, err
	}

	for i := range idle {
		err := fallback.Delete(&idle[i])
		switch {
		case err == nil:
			deleted++
		case !errors.Is(err, ebpf.ErrKeyNotExist):
			left++
		}
	}
	if deleted == 0 {
		return 0, left, nil
	}

	// Only this function writes [1], so a read-modify-write can't lose an update.
	userIdx := uint32(1)
	var userDeleted int64
	if err := fallbackLen.Lookup(&userIdx, &userDeleted); err != nil {
		return deleted, left, err
	}
	userDeleted += int64(deleted)
	if err := fallbackLen.Update(&userIdx, &userDeleted, ebpf.UpdateAny); err != nil {
		return deleted, left, err
	}
	return deleted, left, nil
}

// setupOngoingConnectMapCleaner sets up a map cleaner for the tcp_ongoing_connect_pid map
func (t *ebpfTracer) setupOngoingConnectMapCleaner(m *manager.Manager) {
	tcpOngoingConnectPidMap, ok, err := m.GetMap(probes.TCPOngoingConnectPid)
	if err != nil {
		log.Errorf("error getting %v map: %s", probes.TCPOngoingConnectPid, err)
		return
	}
	if !ok {
		return
	}

	tcpOngoingConnectPidCleaner, err := ddebpf.NewMapCleaner[netebpf.SkpConn, netebpf.PidTs](tcpOngoingConnectPidMap, 1024, probes.TCPOngoingConnectPid, "npm_tracer")
	if err != nil {
		log.Errorf("error creating map cleaner: %s", err)
		return
	}
	tcpOngoingConnectPidCleaner.Start(time.Minute*5, nil, nil, func(now int64, _ netebpf.SkpConn, val netebpf.PidTs) bool {
		ts := int64(val.Timestamp)
		expired := ts > 0 && now-ts > tcpOngoingConnectMapTTL
		if expired {
			EbpfTracerTelemetry.ongoingConnectPidCleaned.Inc()
		}
		return expired
	})

	t.ongoingConnectCleaner = tcpOngoingConnectPidCleaner
}

// setupTLSTagsMapCleaner sets up a map cleaner for the tls_enhanced_tags map
func (t *ebpfTracer) setupTLSTagsMapCleaner(m *manager.Manager) {
	TLSTagsMap, ok, err := m.GetMap(probes.EnhancedTLSTagsMap)
	if err != nil {
		log.Errorf("error getting %v map: %s", probes.EnhancedTLSTagsMap, err)
		return
	}
	if !ok {
		return
	}

	TLSTagsMapCleaner, err := ddebpf.NewMapCleaner[netebpf.ConnTuple, netebpf.TLSTagsWrapper](TLSTagsMap, 1024, probes.EnhancedTLSTagsMap, "npm_tracer")
	if err != nil {
		log.Errorf("error creating map cleaner: %s", err)
		return
	}
	// slight jitter to avoid all maps being cleaned at the same time
	TLSTagsMapCleaner.Start(time.Second*70, nil, nil, func(now int64, _ netebpf.ConnTuple, val netebpf.TLSTagsWrapper) bool {
		ts := int64(val.Updated)
		return ts > 0 && now-ts > tlsTagsMapTTL
	})

	t.TLSTagsCleaner = TLSTagsMapCleaner
}
