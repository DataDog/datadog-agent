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
	// NewFlowsPerSecond is the default per-CPU limit on new QUIC flows copied to userspace
	NewFlowsPerSecond = 200
	maxFlows          = 4096
	flowIdle          = 30 * time.Second
	budgetTTL         = 3 * time.Minute
	perCPUBufferPages = 64
)

var (
	datagramsRead  = telemetryimpl.GetCompatComponent().NewCounter(telemetryModule, "datagrams", []string{}, "Counter measuring the QUIC datagrams copied to userspace")
	datagramsLost  = telemetryimpl.GetCompatComponent().NewCounter(telemetryModule, "datagrams_lost", []string{}, "Counter measuring the QUIC datagrams lost in the perf buffer")
	handshakesRead = telemetryimpl.GetCompatComponent().NewCounter(telemetryModule, "handshakes", []string{}, "Counter measuring the QUIC handshakes whose TLS tags were read")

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
		if supportedErr != nil {
			log.Warnf("QUIC TLS tags are not supported on this kernel: %s", supportedErr)
		}
	})
	return supportedErr == nil
}

// AddConstants sets the eBPF constants the QUIC program reads.
func AddConstants(o *manager.Options) {
	o.ConstantEditors = append(o.ConstantEditors, manager.ConstantEditor{Name: "quic_new_flows_per_second", Value: uint64(NewFlowsPerSecond)})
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
	m.cleaner.Start(time.Minute, nil, nil, func(now int64, _ netebpf.ConnTuple, v netebpf.QUICFlowBudget) bool {
		return now-int64(v.Updated) > budgetTTL.Nanoseconds()
	})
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
	m.cleaner.Stop()
}

func (m *Monitor) run() {
	lastExpire := time.Now()
	var rec perf.Record
	for {
		if err := m.reader.ReadInto(&rec); err != nil {
			if errors.Is(err, perf.ErrClosed) {
				return
			}
			log.Debugf("reading QUIC perf buffer: %s", err)
			continue
		}
		if rec.LostSamples > 0 {
			datagramsLost.Add(float64(rec.LostSamples))
			continue
		}
		now := time.Now()
		m.handle(rec.RawSample, now)
		if now.Sub(lastExpire) > flowIdle {
			m.tracker.Expire(now)
			lastExpire = now
		}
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
	if !res.Updated {
		return
	}
	ts, err := ddebpf.NowNanoseconds()
	if err != nil {
		return
	}
	wrapper := netebpf.TLSTagsWrapper{
		Updated: uint64(ts),
		Info: netebpf.TLSTags{
			Chosen_version:     res.Tags.ChosenVersion,
			Cipher_suite:       res.Tags.CipherSuite,
			Offered_versions:   res.Tags.OfferedVersions,
			Key_exchange_group: res.Tags.KeyExchangeGroup,
		},
	}
	if err := m.tags.Put(&key, &wrapper); err != nil {
		log.Debugf("writing QUIC TLS tags: %s", err)
		return
	}
	if res.Done {
		handshakesRead.Inc()
		done := netebpf.QUICFlowBudget{Updated: uint64(ts), Client_count: flowDone, Server_count: flowDone}
		_ = m.budget.Put(&key, &done)
	}
}
