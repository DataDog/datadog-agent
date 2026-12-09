// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && bpf

package quic

import (
	"errors"
	"fmt"
	"os"
	"sync"
	"time"
	"unsafe"

	manager "github.com/DataDog/ebpf-manager"
	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/asm"
	"github.com/cilium/ebpf/features"
	"github.com/cilium/ebpf/perf"

	telemetryimpl "github.com/DataDog/datadog-agent/comp/core/telemetry/impl"
	ddebpf "github.com/DataDog/datadog-agent/pkg/ebpf"
	"github.com/DataDog/datadog-agent/pkg/ebpf/maps"
	"github.com/DataDog/datadog-agent/pkg/network/config"
	netebpf "github.com/DataDog/datadog-agent/pkg/network/ebpf"
	"github.com/DataDog/datadog-agent/pkg/network/ebpf/probes"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

const (
	telemetryModule = "network_tracer__quic"
	// flowDone matches QUIC_FLOW_DONE: the kernel stops copying a flow's datagrams
	flowDone = 0xff
	// NewFlowsPerSecond is the host-wide limit on new QUIC flows copied to userspace, split across CPUs
	NewFlowsPerSecond = 1000
	// minNewFlowsPerCPU keeps a burst of handshakes from one CPU possible on hosts with many CPUs
	minNewFlowsPerCPU = 20
	maxFlows          = 1024
	flowIdle          = 30 * time.Second
	budgetTTL         = 3 * time.Minute
	// a finished flow's entry only needs to outlast the handshake's retransmitted Initials
	doneBudgetTTL     = 30 * time.Second
	perCPUBufferPages = 16
)

var (
	datagramsRead  = telemetryimpl.GetCompatComponent().NewCounter(telemetryModule, "datagrams", []string{}, "Counter measuring the QUIC datagrams copied to userspace")
	datagramsLost  = telemetryimpl.GetCompatComponent().NewCounter(telemetryModule, "datagrams_lost", []string{}, "Counter measuring the QUIC datagrams lost in the perf buffer")
	handshakesRead = telemetryimpl.GetCompatComponent().NewCounter(telemetryModule, "handshakes", []string{}, "Counter measuring the QUIC handshakes whose TLS tags were read")
	flowsEvicted   = telemetryimpl.GetCompatComponent().NewCounter(telemetryModule, "flows_evicted", []string{}, "Counter measuring the QUIC handshakes forgotten to make room for newer ones")
	mapErrors      = telemetryimpl.GetCompatComponent().NewCounter(telemetryModule, "map_errors", []string{"map"}, "Counter measuring failed writes to the QUIC tags and budget maps")

	supportedOnce sync.Once
	supportedErr  error
)

// Supported reports whether QUIC TLS tagging is enabled and the kernel lets socket filters copy packets with
// bpf_perf_event_output.
func Supported(c *config.Config) bool {
	if !c.EnableQUICTLSTags || !(c.CollectUDPv4Conns || c.CollectUDPv6Conns) {
		return false
	}
	supportedOnce.Do(func() {
		supportedErr = features.HaveProgramHelper(ebpf.SocketFilter, asm.FnPerfEventOutput)
		if supportedErr == nil {
			supportedErr = features.HaveMapType(ebpf.LRUHash)
		}
		if supportedErr != nil {
			log.Warnf("QUIC TLS tags are not supported on this kernel: %s", supportedErr)
		}
	})
	return supportedErr == nil
}

// AddConstants sets the eBPF constants the QUIC program reads.
func AddConstants(o *manager.Options) {
	o.ConstantEditors = append(o.ConstantEditors,
		manager.ConstantEditor{Name: "quic_new_flows_per_second", Value: newFlowsPerCPU()},
		manager.ConstantEditor{Name: "quic_tls_tags_enabled", Value: uint64(1)},
	)
}

// newFlowsPerCPU splits NewFlowsPerSecond across the CPUs, since the kernel counts new flows per CPU.
func newFlowsPerCPU() uint64 {
	cpus, err := ebpf.PossibleCPU()
	if err != nil || cpus < 1 {
		cpus = 1
	}
	return uint64(max(NewFlowsPerSecond/cpus, minNewFlowsPerCPU))
}

// ShrinkMaps sizes the QUIC maps down for a tracer that doesn't load the QUIC program. The budget map becomes a plain
// hash, because kernels before 4.10 can't create an LRU map and every map in the object is created.
func ShrinkMaps(o *manager.Options) {
	o.MapSpecEditors[probes.QUICFlowBudgetMap] = manager.MapSpecEditor{
		Type:       ebpf.Hash,
		MaxEntries: 1,
		EditorFlag: manager.EditType | manager.EditMaxEntries,
	}
}

// TailCall returns the classifier route to the QUIC program.
func TailCall(uid string) manager.TailCallRoute {
	return manager.TailCallRoute{
		ProgArrayName: probes.ClassificationProgsMap,
		Key:           netebpf.ClassificationQUIC,
		ProbeIdentificationPair: manager.ProbeIdentificationPair{
			EBPFFuncName: probes.ProtocolClassifierQUICSocketFilter,
			UID:          uid,
		},
	}
}

// Monitor reads the QUIC datagrams the kernel copies, and writes each flow's TLS tags to the map the connection
// stats read them from.
type Monitor struct {
	reader  *perf.Reader
	tags    *maps.GenericMap[netebpf.ConnTuple, netebpf.TLSTagsWrapper]
	budget  *maps.GenericMap[netebpf.ConnTuple, netebpf.QUICFlowBudget]
	cleaner *ddebpf.MapCleaner[netebpf.ConnTuple, netebpf.QUICFlowBudget]
	tracker *Tracker[netebpf.ConnTuple]
	wg      sync.WaitGroup
	started bool
}

// NewMonitor opens the QUIC perf buffer of a loaded tracer.
func NewMonitor(m *manager.Manager) (*Monitor, error) {
	events, ok, err := m.GetMap(probes.QUICInitialEventsMap)
	if err != nil || !ok {
		return nil, fmt.Errorf("getting %s: %v", probes.QUICInitialEventsMap, err)
	}
	tags, err := maps.GetMap[netebpf.ConnTuple, netebpf.TLSTagsWrapper](m, probes.EnhancedTLSTagsMap)
	if err != nil {
		return nil, err
	}
	budgetMap, ok, err := m.GetMap(probes.QUICFlowBudgetMap)
	if err != nil || !ok {
		return nil, fmt.Errorf("getting %s: %v", probes.QUICFlowBudgetMap, err)
	}
	budget, err := maps.Map[netebpf.ConnTuple, netebpf.QUICFlowBudget](budgetMap)
	if err != nil {
		return nil, err
	}
	cleaner, err := ddebpf.NewMapCleaner[netebpf.ConnTuple, netebpf.QUICFlowBudget](budgetMap, 1024, probes.QUICFlowBudgetMap, "npm_tracer")
	if err != nil {
		return nil, err
	}
	reader, err := perf.NewReader(events, perCPUBufferPages*os.Getpagesize())
	if err != nil {
		return nil, fmt.Errorf("opening QUIC perf reader: %w", err)
	}
	return &Monitor{
		reader:  reader,
		tags:    tags,
		budget:  budget,
		cleaner: cleaner,
		tracker: NewTracker[netebpf.ConnTuple](maxFlows, flowIdle),
	}, nil
}

// Start reads datagrams until Stop is called.
func (m *Monitor) Start() {
	m.cleaner.Start(10*time.Second, nil, nil, func(now int64, _ netebpf.ConnTuple, v netebpf.QUICFlowBudget) bool {
		ttl := budgetTTL
		if v.Client_count == flowDone && v.Server_count == flowDone {
			ttl = doneBudgetTTL
		}
		return now-int64(v.Updated) > ttl.Nanoseconds()
	})
	m.started = true
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		m.run()
	}()
}

// Stop closes the perf reader and waits for the reading goroutine to exit.
func (m *Monitor) Stop() {
	if m == nil {
		return
	}
	_ = m.reader.Close()
	m.wg.Wait()
	if m.started {
		// the cleaner's Stop blocks unless Start ran
		m.cleaner.Stop()
	}
}

func (m *Monitor) run() {
	lastExpire := time.Now()
	var rec perf.Record
	for {
		// the deadline wakes the reader so idle flows expire when no datagrams arrive
		m.reader.SetDeadline(lastExpire.Add(flowIdle))
		err := m.reader.ReadInto(&rec)
		now := time.Now()
		if now.Sub(lastExpire) >= flowIdle {
			m.tracker.Expire(now)
			lastExpire = now
		}
		if err != nil {
			if errors.Is(err, perf.ErrClosed) {
				return
			}
			if !errors.Is(err, os.ErrDeadlineExceeded) {
				log.Debugf("reading QUIC perf buffer: %s", err)
			}
			continue
		}
		if rec.LostSamples > 0 {
			datagramsLost.Add(float64(rec.LostSamples))
			continue
		}
		m.handle(rec.RawSample, now)
	}
}

func (m *Monitor) handle(sample []byte, now time.Time) {
	if len(sample) < netebpf.SizeofQUICInitialEvent {
		return
	}
	event := (*netebpf.QUICInitialEvent)(unsafe.Pointer(&sample[0]))
	data := sample[netebpf.SizeofQUICInitialEvent:]
	if event.Off > event.Len || int(event.Len) > len(data) {
		return
	}
	datagramsRead.Inc()
	key := event.Tup
	res := m.tracker.Datagram(key, event.Flipped == 0, data[event.Off:event.Len], now)
	if res.Evicted {
		flowsEvicted.Inc()
	}
	// Tags are written once both hellos were read, so datagrams from one side alone never write the map
	if !res.Done {
		return
	}
	handshakesRead.Inc()
	ts, err := ddebpf.NowNanoseconds()
	if err != nil {
		return
	}
	info := netebpf.TLSTags{
		Chosen_version:     res.Tags.ChosenVersion,
		Cipher_suite:       res.Tags.CipherSuite,
		Offered_versions:   res.Tags.OfferedVersions,
		Key_exchange_group: res.Tags.KeyExchangeGroup,
	}
	// a handshake read again, such as from a retransmitted ClientHello, only fills fields still missing
	var existing netebpf.TLSTagsWrapper
	if err := m.tags.Lookup(&key, &existing); err == nil {
		mergeTags(&info, &existing.Info)
	}
	wrapper := netebpf.TLSTagsWrapper{Updated: uint64(ts), Info: info}
	if err := m.tags.Put(&key, &wrapper); err != nil {
		mapErrors.Inc(probes.EnhancedTLSTagsMap)
		log.Debugf("writing QUIC TLS tags: %s", err)
		return
	}
	done := netebpf.QUICFlowBudget{Updated: uint64(ts), Client_count: flowDone, Server_count: flowDone}
	if err := m.budget.Put(&key, &done); err != nil {
		mapErrors.Inc(probes.QUICFlowBudgetMap)
		log.Debugf("marking QUIC flow done: %s", err)
	}
}

// mergeTags keeps the fields already in existing, and takes the rest from info.
func mergeTags(info, existing *netebpf.TLSTags) {
	if existing.Chosen_version != 0 {
		info.Chosen_version = existing.Chosen_version
	}
	if existing.Cipher_suite != 0 {
		info.Cipher_suite = existing.Cipher_suite
	}
	if existing.Offered_versions != 0 {
		info.Offered_versions = existing.Offered_versions
	}
	if existing.Key_exchange_group != 0 {
		info.Key_exchange_group = existing.Key_exchange_group
	}
	if existing.Alert_description != 0 {
		info.Alert_description = existing.Alert_description
	}
}
