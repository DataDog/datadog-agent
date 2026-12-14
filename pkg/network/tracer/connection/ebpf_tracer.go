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
	"github.com/DataDog/datadog-agent/pkg/network/protocols/quic"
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

// A TLS handshake parse that continues in a later segment ends within a few round trips, so one that has gone on
// this long missed its end.
var tlsHandshakeContinuationTTL = time.Minute.Nanoseconds()

var (
	// these primarily exist for mocking out in tests
	skTracerLoader     = sk.LoadTracer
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
	tlsHelloParsed              *prometheus.Desc
	tlsHelloMultiMessage        *prometheus.Desc
	tlsHelloRecordLongerThanSkb *prometheus.Desc
	tlsHelloTruncated           *prometheus.Desc
	tlsHelloExtensionLimit      *prometheus.Desc
	tlsHelloMalformed           *prometheus.Desc
	tlsAlertBeforeServerHello   *prometheus.Desc
	tlsAlertAfterServerHello    *prometheus.Desc
	tlsHelloContinued           *prometheus.Desc
	tlsSKEParsed                *prometheus.Desc
	tlsSKEAbsent                *prometheus.Desc
	tlsSKETruncated             *prometheus.Desc
	tlsSKELimit                 *prometheus.Desc
	tlsSKEMalformed             *prometheus.Desc
	tlsServerFlightContinued    *prometheus.Desc
	tlsContinuationInsertFailed *prometheus.Desc
	ongoingConnectPidCleaned    telemetryComponent.Counter
	PidCollisions               *telemetryComponent.StatCounterWrapper
	iterationDups               telemetryComponent.Counter
	iterationAborts             telemetryComponent.Counter
	sslCertMissed               telemetryComponent.Counter
	tlsCertInfoUpdateFailed     *prometheus.Desc
	tlsCertHandshakeUpdateFail  *prometheus.Desc
	tlsPeerCertFlights          *prometheus.Desc
	tlsPeerCertInfoUpdateFailed *prometheus.Desc
	tlsPeerCertHandshakeFailed  *prometheus.Desc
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
	prometheus.NewDesc(connTracerModuleName+"__tls_hello_parsed", "Counter measuring the number of TLS Client/Server Hellos the socket filter parsed without error", nil, nil),
	prometheus.NewDesc(connTracerModuleName+"__tls_hello_multi_message", "Counter measuring the number of TLS hellos sharing their handshake record with other handshake messages", nil, nil),
	prometheus.NewDesc(connTracerModuleName+"__tls_hello_record_longer_than_skb", "Counter measuring the number of TLS hellos whose handshake record continues past the end of the packet", nil, nil),
	prometheus.NewDesc(connTracerModuleName+"__tls_hello_truncated", "Counter measuring the number of TLS hellos that continue in a later packet before the socket filter could read their versions", nil, nil),
	prometheus.NewDesc(connTracerModuleName+"__tls_hello_extension_limit", "Counter measuring the number of TLS hellos with too many extensions before supported_versions, whose versions were not read, or with too many supported versions, whose versions read may be incomplete", nil, nil),
	prometheus.NewDesc(connTracerModuleName+"__tls_hello_malformed", "Counter measuring the number of TLS hellos with inconsistent length fields", nil, nil),
	prometheus.NewDesc(connTracerModuleName+"__tls_alert_before_server_hello", "Counter measuring the number of fatal TLS alerts seen before a ServerHello, i.e. rejected handshakes", nil, nil),
	prometheus.NewDesc(connTracerModuleName+"__tls_alert_after_server_hello", "Counter measuring the number of plaintext fatal TLS alerts seen after a ServerHello, such as a rejected client certificate", nil, nil),
	prometheus.NewDesc(connTracerModuleName+"__tls_hello_continued", "Counter measuring the number of TLS Client/Server Hellos whose parse continued in a later segment; the outcome is counted once it ends", nil, nil),
	prometheus.NewDesc(connTracerModuleName+"__tls_ske_parsed", "Counter measuring the number of TLS 1.2 ServerKeyExchange messages whose ECDHE curve or DHE prime size was read", nil, nil),
	prometheus.NewDesc(connTracerModuleName+"__tls_ske_absent", "Counter measuring the number of TLS 1.2 (EC)DHE server flights that ended without a ServerKeyExchange, such as resumed sessions", nil, nil),
	prometheus.NewDesc(connTracerModuleName+"__tls_ske_truncated", "Counter measuring the number of TLS 1.2 server flight walks abandoned on a missing segment", nil, nil),
	prometheus.NewDesc(connTracerModuleName+"__tls_ske_limit", "Counter measuring the number of TLS 1.2 server flight walks abandoned after too many steps, bytes or segments", nil, nil),
	prometheus.NewDesc(connTracerModuleName+"__tls_ske_malformed", "Counter measuring the number of TLS 1.2 server flights with inconsistent record, handshake or ServerKeyExchange fields", nil, nil),
	prometheus.NewDesc(connTracerModuleName+"__tls_server_flight_continued", "Counter measuring the number of TLS 1.2 server flight walks that went on past the ServerHello's segment", nil, nil),
	prometheus.NewDesc(connTracerModuleName+"__tls_continuation_insert_failed", "Counter measuring the number of TLS handshake parses that couldn't continue in a later segment because the continuation map update failed", nil, nil),
	telemetryimpl.GetCompatComponent().NewCounter(connTracerModuleName, "ongoing_connect_pid_cleaned", []string{}, "Counter measuring the number of tcp_ongoing_connect_pid entries cleaned in userspace"),
	telemetryComponent.NewStatCounterWrapper(telemetryimpl.GetCompatComponent(), connTracerModuleName, "pid_collisions", []string{}, "Counter measuring number of process collisions"),
	telemetryimpl.GetCompatComponent().NewCounter(connTracerModuleName, "iteration_dups", []string{}, "Counter measuring the number of connections iterated more than once"),
	telemetryimpl.GetCompatComponent().NewCounter(connTracerModuleName, "iteration_aborts", []string{}, "Counter measuring how many times ebpf iteration of connection map was aborted"),
	telemetryimpl.GetCompatComponent().NewCounter(connTracerModuleName, "__ssl_cert_missed", []string{}, "Counter measuring the number of times the agent tried to fetch a cert that was missing from the cert info map (probably because it was full)"),
	prometheus.NewDesc(connTracerModuleName+"__tls_cert_info_update_failed", "Counter measuring the number of TLS certificates that could not be stored in the cert info map (probably because it was full), and so were not reported", nil, nil),
	prometheus.NewDesc(connTracerModuleName+"__tls_cert_handshake_update_failed", "Counter measuring the number of TLS certificate flights that could not be tracked in the handshake state map (probably because it was full)", nil, nil),
	prometheus.NewDesc(connTracerModuleName+"__tls_peer_cert_flights", "Counter measuring the number of TLS certificate flights received from peers and stored in the peer maps, which evict their least recently used entries when full", nil, nil),
	prometheus.NewDesc(connTracerModuleName+"__tls_peer_cert_info_update_failed", "Counter measuring the number of TLS certificates received from peers that could not be stored in the peer cert info map", nil, nil),
	prometheus.NewDesc(connTracerModuleName+"__tls_peer_cert_handshake_update_failed", "Counter measuring the number of TLS certificate flights received from peers that could not be tracked in the peer handshake state map", nil, nil),
}

type ebpfTracer struct {
	m *ddebpf.Manager

	sslProgram *ssluprobes.SSLCertsProgram

	conns                   *maps.GenericMap[netebpf.ConnTuple, netebpf.ConnStats]
	tcpStats                *maps.GenericMap[netebpf.ConnTuple, netebpf.TCPStats]
	tcpRetransmits          *maps.GenericMap[netebpf.ConnTuple, uint32]
	tcpEventStats           *maps.GenericMap[netebpf.ConnTuple, netebpf.TCPEventStats]
	ebpfTelemetryMap        *maps.GenericMap[uint32, netebpf.Telemetry]
	tcpFailuresTelemetryMap *maps.GenericMap[int32, uint64]
	sslCertInfoMap          *maps.GenericMap[uint64, netebpf.CertItem]
	sslCertLastSeenMap      *maps.GenericMap[uint64, uint64]
	sslPeerCertInfoMap      *maps.GenericMap[uint64, netebpf.CertItem]
	sslPeerCertLastSeenMap  *maps.GenericMap[uint64, uint64]
	config                  *config.Config

	// tcp_close events
	closeConsumer *tcpCloseConsumer

	// periodically clean the ongoing connection pid map
	ongoingConnectCleaner *ddebpf.MapCleaner[netebpf.SkpConn, netebpf.PidTs]
	// periodically clean the enhanced TLS tags map
	TLSTagsCleaner *ddebpf.MapCleaner[netebpf.ConnTuple, netebpf.TLSTagsWrapper]
	// TLSContinuationCleaner removes TLS handshake parses that never ended, such as on a connection that was never
	// seen closing
	TLSContinuationCleaner *ddebpf.MapCleaner[netebpf.ConnTuple, netebpf.TLSHandshakeContinuation]

	quicMonitor *quic.Monitor

	removeTuple *netebpf.ConnTuple

	closeTracer func()
	stopOnce    sync.Once

	ebpfTracerType TracerType

	ch *cookieHasher

	socketDumpIter         *manager.Probe
	initialSocketIter      *manager.Probe
	initialPortBindingIter *manager.Probe
}

// loadSKOrFallbackTracer loads the SK tracer, falling back to the fentry or kprobe tracer when
// it is disabled or unsupported on this kernel. sk.ErrorDisabled means the tracer is off;
// sk.ErrorUnsupported is a known kernel limitation (e.g. an inet_csk_accept signature with no
// matching fexit variant), not a load error, so it falls back logged at info, same as fentry.
// Any other SK load failure is returned as a hard error, so an unexpected failure doesn't leave
// a silently degraded tracer.
func loadSKOrFallbackTracer(config *config.Config, mgrOptions manager.Options, connCloseEventHandler *perf.EventHandler, opts options) (*ddebpf.Manager, func(), TracerType, error) {
	mgrOptions.MapSpecEditors[probes.PortBindingsMap] = manager.MapSpecEditor{MaxEntries: config.MaxTrackedConnections, EditorFlag: manager.EditMaxEntries}
	mgrOptions.MapSpecEditors[probes.UDPPortBindingsMap] = manager.MapSpecEditor{MaxEntries: config.MaxTrackedConnections, EditorFlag: manager.EditMaxEntries}

	m, closeTracerFn, err := skTracerLoader(config, mgrOptions, connCloseEventHandler)
	if err == nil {
		log.Info("sk tracer loaded successfully")
		return m, closeTracerFn, TracerTypeSK, nil
	}
	if errors.Is(err, sk.ErrorUnsupported) {
		log.Infof("sk network tracer unavailable, falling back to the fentry or kprobe tracer: %s", err)
	} else if !errors.Is(err, sk.ErrorDisabled) {
		return nil, nil, 0, fmt.Errorf("sk tracer failed to load: %w", err)
	}

	// the fallback tracers keep their connection state in maps, unlike the SK tracer
	mgrOptions.MapSpecEditors[probes.ConnMap] = manager.MapSpecEditor{MaxEntries: config.MaxTrackedConnections, EditorFlag: manager.EditMaxEntries}
	mgrOptions.MapSpecEditors[probes.TCPStatsMap] = manager.MapSpecEditor{MaxEntries: config.MaxTrackedConnections, EditorFlag: manager.EditMaxEntries}
	mgrOptions.MapSpecEditors[probes.TCPRetransmitsMap] = manager.MapSpecEditor{MaxEntries: config.MaxTrackedConnections, EditorFlag: manager.EditMaxEntries}
	mgrOptions.MapSpecEditors[probes.TCPEventStatsMap] = manager.MapSpecEditor{MaxEntries: config.MaxTrackedConnections, EditorFlag: manager.EditMaxEntries}
	mgrOptions.MapSpecEditors[probes.ConnectionProtocolMap] = manager.MapSpecEditor{MaxEntries: config.MaxTrackedConnections, EditorFlag: manager.EditMaxEntries}
	mgrOptions.MapSpecEditors[probes.EnhancedTLSTagsMap] = manager.MapSpecEditor{MaxEntries: config.MaxTrackedConnections, EditorFlag: manager.EditMaxEntries}
	mgrOptions.MapSpecEditors[probes.ConnectionTupleToSocketSKBConnMap] = manager.MapSpecEditor{MaxEntries: config.MaxTrackedConnections, EditorFlag: manager.EditMaxEntries}
	mgrOptions.MapSpecEditors[probes.TCPOngoingConnectPid] = manager.MapSpecEditor{MaxEntries: config.MaxTrackedConnections, EditorFlag: manager.EditMaxEntries}
	mgrOptions.MapSpecEditors[probes.TCPRecvMsgArgsMap] = manager.MapSpecEditor{MaxEntries: config.MaxTrackedConnections / 32, EditorFlag: manager.EditMaxEntries}
	setNATLookupMode(&mgrOptions, natLookupSKBCache)
	if opts.conntrackNATMap != nil {
		shareConntrackNATMap(&mgrOptions, opts.conntrackNATMap)
	}
	m, closeTracerFn, tracerType, err := loadFentryOrKprobeTracer(config, mgrOptions, connCloseEventHandler)
	if err != nil {
		return nil, nil, 0, err
	}
	return m, closeTracerFn, tracerType, nil
}

// loadFentryOrKprobeTracer attempts to load the fentry tracer, falling back to the kprobe
// tracer if it fails to load and config.AllowKprobeFallback allows it. This includes a
// verifier error: verifier rejections have been observed to be kernel-version or
// compiler-dependent rather than evidence of a broken program, so they're treated the same
// as any other load failure rather than exempted from the fallback setting.
// The returned TracerType is only meaningful when the error is nil.
func loadFentryOrKprobeTracer(config *config.Config, mgrOptions manager.Options, connCloseEventHandler *perf.EventHandler) (*ddebpf.Manager, func(), TracerType, error) {
	m, closeTracerFn, err := loadUnsharingOnFailure(config, &mgrOptions, "fentry", func(o manager.Options) (*ddebpf.Manager, func(), error) {
		return quic.LoadFallingBack(config, "fentry", func() (*ddebpf.Manager, func(), error) {
			return fentryTracerLoader(config, o, connCloseEventHandler)
		}, fentry.ErrorDisabled, fentry.ErrorUnsupported)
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
	var tracerType TracerType
	var closeTracerFn func()

	m, closeTracerFn, tracerType, err = loadSKOrFallbackTracer(config, mgrOptions, connCloseEventHandler, opts)
	if err != nil {
		return nil, err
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

	if quicLoaded(tracerType, config) {
		if tr.quicMonitor, err = quic.NewMonitor(m.Manager, config); err != nil {
			log.Warnf("QUIC and DTLS TLS tags disabled: %s", err)
		}
	} else if quic.Enabled(config) {
		log.Warn("QUIC or DTLS TLS tags are enabled but not supported by this tracer or kernel, or UDP collection is off")
	}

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
		tr.conns, err = maps.GetMap[netebpf.ConnTuple, netebpf.ConnStats](m.Manager, probes.ConnMap)
		if err != nil {
			tr.Stop()
			return nil, fmt.Errorf("error retrieving the bpf %s map: %s", probes.ConnMap, err)
		}

		tr.tcpStats, err = maps.GetMap[netebpf.ConnTuple, netebpf.TCPStats](m.Manager, probes.TCPStatsMap)
		if err != nil {
			tr.Stop()
			return nil, fmt.Errorf("error retrieving the bpf %s map: %s", probes.TCPStatsMap, err)
		}

		if tr.tcpRetransmits, err = maps.GetMap[netebpf.ConnTuple, uint32](m.Manager, probes.TCPRetransmitsMap); err != nil {
			tr.Stop()
			return nil, fmt.Errorf("error retrieving the bpf %s map: %s", probes.TCPRetransmitsMap, err)
		}

		if tr.tcpEventStats, err = maps.GetMap[netebpf.ConnTuple, netebpf.TCPEventStats](m.Manager, probes.TCPEventStatsMap); err != nil {
			log.Warnf("error retrieving the bpf %s map: %s", probes.TCPEventStatsMap, err)
		}

		tr.ebpfTelemetryMap, err = maps.GetMap[uint32, netebpf.Telemetry](m.Manager, probes.TelemetryMap)
		if err != nil {
			log.Warnf("error retrieving telemetry map: %s", err)
		}

		tr.tcpFailuresTelemetryMap, err = maps.GetMap[int32, uint64](m.Manager, probes.TCPFailureTelemetry)
		if err != nil {
			log.Warnf("error retrieving tcp failure telemetry map: %s", err)
		}

		tr.sslCertInfoMap, err = maps.GetMap[uint64, netebpf.CertItem](m.Manager, probes.SSLCertInfoMap)
		if err != nil {
			log.Warnf("error retrieving ssl cert info map: %s", err)
		}
		tr.sslCertLastSeenMap, err = maps.GetMap[uint64, uint64](m.Manager, probes.SSLCertLastSeenMap)
		if err != nil {
			log.Warnf("error retrieving ssl cert last seen map: %s", err)
		}
		if config.EnablePeerCertCollection {
			tr.sslPeerCertInfoMap, err = maps.GetMap[uint64, netebpf.CertItem](m.Manager, probes.SSLPeerCertInfoMap)
			if err != nil {
				log.Warnf("error retrieving ssl peer cert info map: %s", err)
			}
			tr.sslPeerCertLastSeenMap, err = maps.GetMap[uint64, uint64](m.Manager, probes.SSLPeerCertLastSeenMap)
			if err != nil {
				log.Warnf("error retrieving ssl peer cert last seen map: %s", err)
			}
		}
	}

	return tr, nil
}

type lookupCertCb = func(certID uint64, peer bool, refreshTimestamp bool) unique.Handle[network.CertInfo]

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

		c.CertInfo = lookupCert(ct.Conn_stats.Cert_id, false, false)
		c.PeerCertInfo = lookupCert(ct.Conn_stats.Peer_cert_id, true, false)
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
			var quicHint string
			if quicLoaded(t.ebpfTracerType, t.config) {
				quicHint = ". QUIC and DTLS TLS tags add to the socket filter's size, so disabling them (network_config.enable_quic_tls_tags and network_config.enable_dtls_tls_tags: false) may also help"
			}
			return fmt.Errorf("could not start ebpf manager: %w: not enough memory to attach protocol classification ebpf socket filter. please consider raising the limit via sysctl -w net.core.optmem_max=<LIMIT>, or disabling protocol classification (network_config.enable_protocol_classification: false / DD_ENABLE_PROTOCOL_CLASSIFICATION=false)%s", err, quicHint)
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

	if t.quicMonitor != nil {
		t.quicMonitor.Start()
	} else if quicLoaded(t.ebpfTracerType, t.config) {
		// the monitor failed to open, so nothing would read what the QUIC program copies
		if err := quic.RemoveTailCall(t.m.Manager); err != nil {
			log.Warnf("removing the QUIC tail call: %s", err)
		}
	}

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
		// the QUIC monitor writes to the manager's maps, so it stops first
		t.quicMonitor.Stop()
		_ = t.m.Stop(manager.CleanAll)
		t.closeConsumer.Stop()
		t.ongoingConnectCleaner.Stop()
		t.TLSTagsCleaner.Stop()
		t.TLSContinuationCleaner.Stop()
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
	key, stats := &netebpf.ConnTuple{}, &netebpf.ConnStats{}
	seen := make(map[netebpf.ConnTuple]struct{})
	seenEvents := make(map[netebpf.ConnTuple]struct{})
	// connsByTuple is used to detect whether we are iterating over
	// a connection we have previously seen. This can happen when
	// ebpf maps are being iterated over and deleted at the same time.
	// The iteration can reset when that happens.
	// See https://justin.azoff.dev/blog/bpf_map_get_next_key-pitfalls/
	connsByTuple := make(map[netebpf.ConnTuple]uint32)

	// Cached objects
	conn := new(network.ConnectionStats)
	tcp := new(netebpf.TCPStats)
	var tcpEvents netebpf.TCPEventStats

	var tcp4, tcp6, udp4, udp6 float64
	entries := t.conns.IterateWithBatchSize(1000)
	// the two sides' flights are in separate maps, so the same ID can be in both
	refreshedCertIDs := make(map[uint64]struct{})
	refreshedPeerCertIDs := make(map[uint64]struct{})

	for entries.Next(key, stats) {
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

		if t.getTCPStats(tcp, key) {
			conn.FromTCPStats(tcp)
		}
		if retrans, ok := t.getTCPRetransmits(key, seen); ok && conn.Type == network.TCP {
			conn.Monotonic.Retransmits = retrans
		}
		if t.getTCPEventStats(key, &tcpEvents, seenEvents) {
			conn.FromTCPEventStats(&tcpEvents)
		}

		conn.CertInfo = t.getSSLCertInfoOnce(stats.Cert_id, false, refreshedCertIDs)
		conn.PeerCertInfo = t.getSSLCertInfoOnce(stats.Peer_cert_id, true, refreshedPeerCertIDs)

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
		// We can ignore the error for this map since it will not always contain the entry
		_ = t.tcpStats.Delete(t.removeTuple)
		// We remove the PID from the tuple as it is not used in the retransmits map
		pid := t.removeTuple.Pid
		t.removeTuple.Pid = 0
		_ = t.tcpRetransmits.Delete(t.removeTuple)
		// tcp_event_stats map is also keyed by zero-PID tuple like tcp_retransmits
		if t.tcpEventStats != nil {
			_ = t.tcpEventStats.Delete(t.removeTuple)
		}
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
	ch <- EbpfTracerTelemetry.tlsHelloParsed
	ch <- EbpfTracerTelemetry.tlsHelloMultiMessage
	ch <- EbpfTracerTelemetry.tlsHelloRecordLongerThanSkb
	ch <- EbpfTracerTelemetry.tlsHelloTruncated
	ch <- EbpfTracerTelemetry.tlsHelloExtensionLimit
	ch <- EbpfTracerTelemetry.tlsHelloMalformed
	ch <- EbpfTracerTelemetry.tlsAlertBeforeServerHello
	ch <- EbpfTracerTelemetry.tlsAlertAfterServerHello
	ch <- EbpfTracerTelemetry.tlsHelloContinued
	ch <- EbpfTracerTelemetry.tlsSKEParsed
	ch <- EbpfTracerTelemetry.tlsSKEAbsent
	ch <- EbpfTracerTelemetry.tlsSKETruncated
	ch <- EbpfTracerTelemetry.tlsSKELimit
	ch <- EbpfTracerTelemetry.tlsSKEMalformed
	ch <- EbpfTracerTelemetry.tlsServerFlightContinued
	ch <- EbpfTracerTelemetry.tlsContinuationInsertFailed
	ch <- EbpfTracerTelemetry.tlsCertInfoUpdateFailed
	ch <- EbpfTracerTelemetry.tlsCertHandshakeUpdateFail
	ch <- EbpfTracerTelemetry.tlsPeerCertFlights
	ch <- EbpfTracerTelemetry.tlsPeerCertInfoUpdateFailed
	ch <- EbpfTracerTelemetry.tlsPeerCertHandshakeFailed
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
		{EbpfTracerTelemetry.tlsHelloParsed, ebpfTelemetry.Tls_hello_parsed},
		{EbpfTracerTelemetry.tlsHelloMultiMessage, ebpfTelemetry.Tls_hello_multi_message},
		{EbpfTracerTelemetry.tlsHelloRecordLongerThanSkb, ebpfTelemetry.Tls_hello_record_longer_than_skb},
		{EbpfTracerTelemetry.tlsHelloTruncated, ebpfTelemetry.Tls_hello_truncated},
		{EbpfTracerTelemetry.tlsHelloExtensionLimit, ebpfTelemetry.Tls_hello_extension_limit},
		{EbpfTracerTelemetry.tlsHelloMalformed, ebpfTelemetry.Tls_hello_malformed},
		{EbpfTracerTelemetry.tlsAlertBeforeServerHello, ebpfTelemetry.Tls_alert_before_server_hello},
		{EbpfTracerTelemetry.tlsAlertAfterServerHello, ebpfTelemetry.Tls_alert_after_server_hello},
		{EbpfTracerTelemetry.tlsHelloContinued, ebpfTelemetry.Tls_hello_continued},
		{EbpfTracerTelemetry.tlsSKEParsed, ebpfTelemetry.Tls_ske_parsed},
		{EbpfTracerTelemetry.tlsSKEAbsent, ebpfTelemetry.Tls_ske_absent},
		{EbpfTracerTelemetry.tlsSKETruncated, ebpfTelemetry.Tls_ske_truncated},
		{EbpfTracerTelemetry.tlsSKELimit, ebpfTelemetry.Tls_ske_limit},
		{EbpfTracerTelemetry.tlsSKEMalformed, ebpfTelemetry.Tls_ske_malformed},
		{EbpfTracerTelemetry.tlsServerFlightContinued, ebpfTelemetry.Tls_server_flight_continued},
		{EbpfTracerTelemetry.tlsContinuationInsertFailed, ebpfTelemetry.Tls_continuation_insert_failed},
		{EbpfTracerTelemetry.tlsCertInfoUpdateFailed, ebpfTelemetry.Tls_cert_info_update_failed},
		{EbpfTracerTelemetry.tlsCertHandshakeUpdateFail, ebpfTelemetry.Tls_cert_handshake_update_failed},
		{EbpfTracerTelemetry.tlsPeerCertFlights, ebpfTelemetry.Tls_peer_cert_flights},
		{EbpfTracerTelemetry.tlsPeerCertInfoUpdateFailed, ebpfTelemetry.Tls_peer_cert_info_update_failed},
		{EbpfTracerTelemetry.tlsPeerCertHandshakeFailed, ebpfTelemetry.Tls_peer_cert_handshake_update_failed},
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

func (t *ebpfTracer) getTCPRetransmits(tuple *netebpf.ConnTuple, seen map[netebpf.ConnTuple]struct{}) (uint32, bool) {
	if tuple.Type() != netebpf.TCP {
		return 0, false
	}

	// The PID isn't used as a key in the stats map, we will temporarily set it to 0 here and reset it when we're done
	pid := tuple.Pid
	tuple.Pid = 0

	var retransmits uint32
	if err := t.tcpRetransmits.Lookup(tuple, &retransmits); err == nil {
		// This is required to avoid (over)reporting retransmits for connections sharing the same socket.
		if _, reported := seen[*tuple]; reported {
			EbpfTracerTelemetry.PidCollisions.Inc()
			retransmits = 0
		} else {
			seen[*tuple] = struct{}{}
		}
	}

	tuple.Pid = pid
	return retransmits, true
}

// certRefreshLogLimiter limits the warnings for refresh failures, which repeat every check while
// the last-seen map is full
var certRefreshLogLimiter = log.NewLogLimit(10, 10*time.Minute)

// getSSLCertInfoOnce looks up a cert of one side, refreshing it only the first time it is seen in
// a connections check
func (t *ebpfTracer) getSSLCertInfoOnce(certID uint64, peer bool, refreshed map[uint64]struct{}) unique.Handle[network.CertInfo] {
	return lookupCertOnce(certID, refreshed, func(certID uint64, refreshTimestamp bool) unique.Handle[network.CertInfo] {
		return t.getSSLCertInfo(certID, peer, refreshTimestamp)
	})
}

// lookupCertOnce calls lookup for a nonzero cert ID, asking it to refresh the cert only the first
// time the ID is in refreshed
func lookupCertOnce(certID uint64, refreshed map[uint64]struct{}, lookup func(certID uint64, refreshTimestamp bool) unique.Handle[network.CertInfo]) unique.Handle[network.CertInfo] {
	if certID == 0 {
		return unique.Handle[network.CertInfo]{}
	}
	_, seen := refreshed[certID]
	if !seen {
		refreshed[certID] = struct{}{}
	}
	return lookup(certID, !seen)
}

// certInfoMap returns the cert info map of the flights this host sent, or received when peer is set
func (t *ebpfTracer) certInfoMap(peer bool) *maps.GenericMap[uint64, netebpf.CertItem] {
	if peer {
		return t.sslPeerCertInfoMap
	}
	return t.sslCertInfoMap
}

func (t *ebpfTracer) lookupSSLCertItem(certID uint64, peer bool) (*netebpf.CertItem, error) {
	certMap := t.certInfoMap(peer)
	if certMap == nil {
		return nil, nil
	}
	if certID == 0 {
		return nil, nil
	}

	var certItem netebpf.CertItem
	if err := certMap.Lookup(&certID, &certItem); err != nil {
		if err == ebpf.ErrKeyNotExist {
			EbpfTracerTelemetry.sslCertMissed.Inc()
			return nil, nil
		}
		return nil, err
	}

	return &certItem, nil
}

// refreshCertTimestamp marks the cert as seen now, so the map cleaner keeps it. It never writes
// the cert info map, which the uprobes may be republishing at the same time.
func (t *ebpfTracer) refreshCertTimestamp(certID uint64, peer bool) error {
	lastSeenMap := t.sslCertLastSeenMap
	if peer {
		lastSeenMap = t.sslPeerCertLastSeenMap
	}
	if lastSeenMap == nil {
		return nil
	}
	now, err := ddebpf.NowNanoseconds()
	if err != nil {
		return fmt.Errorf("refreshCert failed to get NowNanoseconds: %w", err)
	}

	lastSeen := uint64(now)
	if err := lastSeenMap.Update(&certID, &lastSeen, ebpf.UpdateAny); err != nil {
		return fmt.Errorf("failed to refresh timestamp for certID=%d: %w", certID, err)
	}
	return nil
}

func (t *ebpfTracer) getSSLCertInfo(certID uint64, peer bool, refreshTimestamp bool) unique.Handle[network.CertInfo] {
	certItem, err := t.lookupSSLCertItem(certID, peer)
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
		err := t.refreshCertTimestamp(certID, peer)
		if err != nil && certRefreshLogLimiter.ShouldLog() {
			log.Warnf("getSSLCertInfoAndRefresh failed to refreshCert: %s", err)
		}
	}

	return unique.Make(certInfo)
}

// getTCPStats reads tcp related stats for the given ConnTuple
func (t *ebpfTracer) getTCPStats(stats *netebpf.TCPStats, tuple *netebpf.ConnTuple) bool {
	if tuple.Type() != netebpf.TCP {
		return false
	}

	return t.tcpStats.Lookup(tuple, stats) == nil
}

func (t *ebpfTracer) getTCPEventStats(tuple *netebpf.ConnTuple, stats *netebpf.TCPEventStats, seen map[netebpf.ConnTuple]struct{}) bool {
	if t.tcpEventStats == nil || tuple.Type() != netebpf.TCP {
		return false
	}
	// The PID isn't used as a key in the event stats map, we will temporarily set it to 0 here and reset it when we're done
	pid := tuple.Pid
	tuple.Pid = 0

	found := false
	if err := t.tcpEventStats.Lookup(tuple, stats); err == nil {
		if _, reported := seen[*tuple]; reported {
			EbpfTracerTelemetry.PidCollisions.Inc()
			*stats = netebpf.TCPEventStats{}
		} else {
			seen[*tuple] = struct{}{}
		}
		found = true
	}

	tuple.Pid = pid
	return found
}

// setupMapCleaners sets up the map cleaners for the eBPF maps
func (t *ebpfTracer) setupMapCleaners(m *manager.Manager) {
	t.setupOngoingConnectMapCleaner(m)
	t.setupTLSTagsMapCleaner(m)
	t.setupTLSContinuationMapCleaner(m)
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

// quicLoaded reports whether the tracer loaded the QUIC program, which rides on protocol classification.
func quicLoaded(tracerType TracerType, config *config.Config) bool {
	switch tracerType {
	case TracerTypeSK:
		return false
	case TracerTypeFentry:
		return fentry.ClassificationSupported(config) && quic.Supported(config)
	default:
		return kprobe.ClassificationSupported(config) && quic.Supported(config)
	}
}

// setupTLSContinuationMapCleaner sets up a map cleaner for the tls_handshake_continuation map
func (t *ebpfTracer) setupTLSContinuationMapCleaner(m *manager.Manager) {
	continuationMap, ok, err := m.GetMap(probes.TLSHandshakeContinuationMap)
	if err != nil {
		log.Errorf("error getting %v map: %s", probes.TLSHandshakeContinuationMap, err)
		return
	}
	if !ok {
		return
	}

	cleaner, err := ddebpf.NewMapCleaner[netebpf.ConnTuple, netebpf.TLSHandshakeContinuation](continuationMap, 1024, probes.TLSHandshakeContinuationMap, "npm_tracer")
	if err != nil {
		log.Errorf("error creating map cleaner: %s", err)
		return
	}
	cleaner.Start(time.Second*31, nil, nil, func(now int64, _ netebpf.ConnTuple, val netebpf.TLSHandshakeContinuation) bool {
		return tlsContinuationExpired(now, val)
	})

	t.TLSContinuationCleaner = cleaner
}

// tlsContinuationExpired reports whether a TLS handshake continuation, at monotonic time now, started longer than
// the TTL ago. An entry without a start time is left to the connection close.
func tlsContinuationExpired(now int64, val netebpf.TLSHandshakeContinuation) bool {
	started := int64(val.Started)
	return started > 0 && now-started > tlsHandshakeContinuationTTL
}
