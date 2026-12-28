// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package cnm assembles Cloud Network Monitoring (CNM) connection payloads
// (CollectorConnections) from the network metrics of OpenTelemetry eBPF
// Instrumentation (OBI).
package cnm

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	model "github.com/DataDog/agent-payload/v5/process"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/pmetric"
	"go.uber.org/zap"
)

const (
	// localIPTTL is how long an address stays local after it was last attributed to this node.
	localIPTTL = 5 * time.Minute
	// seriesTTL is how long a cumulative series baseline survives without new points.
	seriesTTL = 10 * time.Minute
)

// Submitter sends encoded CNM payload messages to the process intake, adding the Agent's
// version and payload-source headers.
type Submitter interface {
	SubmitConnections(payloads [][]byte, headers http.Header) error
}

// ContainerResolver maps local endpoints to the containers that own them, and containers to
// their tags. DDOT's dogtel extension implements it from workloadmeta and the tagger.
type ContainerResolver interface {
	ContainerForEndpoint(netip.AddrPort) (string, bool)
	ContainerTags(containerID string) []string
}

// Settings configures an Assembler.
type Settings struct {
	Interval           time.Duration
	MaxConnsPerMessage int
	// Hostname returns the Agent hostname; the backend drops payloads for unknown hosts.
	Hostname  func(context.Context) (string, error)
	Submitter Submitter
	Logger    *zap.Logger
}

// Assembler accumulates OBI metrics into per-connection records and submits one
// CollectorConnections snapshot per interval.
type Assembler struct {
	set        Settings
	startTime  time.Time
	now        func() time.Time
	containers ContainerResolver // nil leaves container IDs empty

	mu       sync.Mutex
	window   *window
	deltas   *cumulativeTracker
	localIPs map[netip.Addr]time.Time
	groupID  int32

	started       atomic.Bool
	warnedMissing atomic.Bool // warned that OBI points lack needed attributes
	stopOnce      sync.Once
	stop          chan struct{}
	done          chan struct{}
}

// NewAssembler returns an Assembler. Call Start to begin periodic submission.
func NewAssembler(set Settings) (*Assembler, error) {
	if set.Submitter == nil {
		return nil, errors.New("cnm: no submitter")
	}
	if set.Hostname == nil {
		return nil, errors.New("cnm: no hostname provider")
	}
	if set.Interval <= 0 || set.MaxConnsPerMessage <= 0 {
		return nil, fmt.Errorf("cnm: invalid interval %s or max connections per message %d", set.Interval, set.MaxConnsPerMessage)
	}
	if set.Logger == nil {
		set.Logger = zap.NewNop()
	}
	start := time.Now()
	return &Assembler{
		set:       set,
		startTime: start,
		now:       time.Now,
		window:    newWindow(),
		deltas:    newCumulativeTracker(start),
		localIPs:  make(map[netip.Addr]time.Time),
		stop:      make(chan struct{}),
		done:      make(chan struct{}),
	}, nil
}

// SetContainerResolver sets how local endpoints map to containers. Call it before Start.
func (a *Assembler) SetContainerResolver(r ContainerResolver) {
	a.containers = r
}

// Start begins submitting a snapshot every interval.
func (a *Assembler) Start() {
	if !a.started.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer close(a.done)
		ticker := time.NewTicker(a.set.Interval)
		defer ticker.Stop()
		for {
			select {
			case <-a.stop:
				return
			case <-ticker.C:
				if err := a.Flush(context.Background()); err != nil {
					a.set.Logger.Warn("Failed to submit CNM connections", zap.Error(err))
				}
			}
		}
	}()
}

// Shutdown stops the periodic submission and flushes the current window.
func (a *Assembler) Shutdown(ctx context.Context) error {
	a.stopOnce.Do(func() { close(a.stop) })
	if a.started.Load() {
		select {
		case <-a.done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return a.Flush(ctx)
}

// ConsumeMetrics folds the CNM metrics of md into the current window. Other metrics are ignored.
func (a *Assembler) ConsumeMetrics(md pmetric.Metrics) {
	now := a.now()
	a.mu.Lock()
	defer a.mu.Unlock()
	rms := md.ResourceMetrics()
	// Learn local addresses before attributing flows, so a batch's own OBI-IP and node-IP
	// attributes count for the flows in the same batch.
	for i := 0; i < rms.Len(); i++ {
		a.forEachPoint(rms.At(i), func(m pmetric.Metric, attrs pcommon.Map) { a.learnLocal(m.Name(), attrs, now) })
	}
	for i := 0; i < rms.Len(); i++ {
		rm := rms.At(i)
		res := rm.Resource().Attributes()
		sms := rm.ScopeMetrics()
		for j := 0; j < sms.Len(); j++ {
			sm := sms.At(j)
			ms := sm.Metrics()
			var producer string
			var seen bool
			for k := 0; k < ms.Len(); k++ {
				m := ms.At(k)
				if !IsCNMMetric(m.Name()) {
					continue
				}
				if producer == "" {
					producer = producerKey(sm.Scope(), res)
					seen = a.deltas.seenProducer(producer, now)
				}
				a.consumeMetric(m, producer, seen, now)
			}
		}
	}
}

func (a *Assembler) forEachPoint(rm pmetric.ResourceMetrics, f func(pmetric.Metric, pcommon.Map)) {
	sms := rm.ScopeMetrics()
	for j := 0; j < sms.Len(); j++ {
		ms := sms.At(j).Metrics()
		for k := 0; k < ms.Len(); k++ {
			m := ms.At(k)
			if !IsCNMMetric(m.Name()) {
				continue
			}
			switch m.Type() {
			case pmetric.MetricTypeSum:
				dps := m.Sum().DataPoints()
				for l := 0; l < dps.Len(); l++ {
					f(m, dps.At(l).Attributes())
				}
			case pmetric.MetricTypeHistogram:
				dps := m.Histogram().DataPoints()
				for l := 0; l < dps.Len(); l++ {
					f(m, dps.At(l).Attributes())
				}
			}
		}
	}
}

// learnLocal records addresses that belong to this node: OBI's own IP, endpoints whose
// Kubernetes node IP is OBI's IP, and the source of TCP stats, which are socket-level.
func (a *Assembler) learnLocal(metric string, attrs pcommon.Map, now time.Time) {
	if strings.HasPrefix(metric, obiTCPStatMetricPrefix) {
		if src, ok := addrOf(attrs, attrSrcAddress); ok {
			a.localIPs[src] = now
		}
	}
	obiIP, hasOBI := addrOf(attrs, attrOBIIP)
	if hasOBI {
		a.localIPs[obiIP] = now
		if nodeIP, ok := addrOf(attrs, attrK8sSrcNodeIP); ok && nodeIP == obiIP {
			if src, ok := addrOf(attrs, attrSrcAddress); ok {
				a.localIPs[src] = now
			}
		}
		if nodeIP, ok := addrOf(attrs, attrK8sDstNodeIP); ok && nodeIP == obiIP {
			if dst, ok := addrOf(attrs, attrDstAddress); ok {
				a.localIPs[dst] = now
			}
		}
	}
}

func (a *Assembler) isLocal(addr netip.Addr) bool {
	if addr.IsLoopback() {
		return true
	}
	_, ok := a.localIPs[addr]
	return ok
}

func (a *Assembler) consumeMetric(m pmetric.Metric, producer string, seen bool, now time.Time) {
	name := m.Name()
	switch name {
	case metricFlowBytes, metricFlowPackets, metricTCPFailed, metricTCPRetransmits, metricTCPSuccessful, metricTCPIO:
		if m.Type() != pmetric.MetricTypeSum {
			return
		}
		sum := m.Sum()
		cumulative := sum.AggregationTemporality() == pmetric.AggregationTemporalityCumulative
		dps := sum.DataPoints()
		for i := 0; i < dps.Len(); i++ {
			dp := dps.At(i)
			v := pointValue(dp)
			if cumulative {
				v = a.deltas.delta(seriesKey(producer, name, "", dp.Attributes()), dp.StartTimestamp(), v, now, seen)
			}
			if v <= 0 {
				continue
			}
			a.consumeCounter(name, dp.Attributes(), toUint(v))
		}
	case metricTCPRTT:
		if m.Type() != pmetric.MetricTypeHistogram {
			return
		}
		h := m.Histogram()
		cumulative := h.AggregationTemporality() == pmetric.AggregationTemporalityCumulative
		dps := h.DataPoints()
		for i := 0; i < dps.Len(); i++ {
			dp := dps.At(i)
			sum, count := dp.Sum(), float64(dp.Count())
			if cumulative {
				sum = a.deltas.delta(seriesKey(producer, name, "sum", dp.Attributes()), dp.StartTimestamp(), sum, now, seen)
				count = a.deltas.delta(seriesKey(producer, name, "count", dp.Attributes()), dp.StartTimestamp(), count, now, seen)
			}
			if count <= 0 {
				continue
			}
			a.consumeRTT(dp.Attributes(), sum, toUint(count))
		}
	}
}

// consumeCounter attributes one counter delta to the connection records it belongs to.
func (a *Assembler) consumeCounter(name string, attrs pcommon.Map, v uint64) {
	a.noteMissing(name, attrs)
	proto, ok := transportOf(attrs)
	if !ok && name != metricFlowBytes && name != metricFlowPackets {
		// TCP stats carry no transport attribute.
		proto, ok = model.ConnectionType_tcp, true
	}
	if !ok {
		return
	}
	src, okSrc := addrPortOf(attrs, attrSrcAddress, attrSrcPort)
	dst, okDst := addrPortOf(attrs, attrDstAddress, attrDstPort)
	if !okSrc || !okDst {
		a.window.unattributed++
		return
	}

	switch name {
	case metricFlowBytes, metricFlowPackets:
		a.consumeFlow(name, proto, src, dst, attrs, v)
	default:
		// TCP stats are socket-level: src is the local socket. OBI reads them after the kernel
		// may have released its port (resets, failed connects).
		if src.Port() == 0 && !clientWithoutPort(dst.Port(), stringOf(attrs, attrRole)) {
			a.window.unattributed++
			return
		}
		c := a.window.conn(connKey{proto: proto, local: src, remote: dst})
		c.socket = true
		c.setRole(stringOf(attrs, attrRole))
		switch name {
		case metricTCPIO:
			// Socket payload bytes, as system-probe counts them; flow bytes include headers.
			switch stringOf(attrs, attrIODirection) {
			case ioTransmit:
				c.bytesSent += v
			case ioReceive:
				c.bytesRecv += v
			}
		case metricTCPRetransmits:
			c.retransmits = satAdd32(c.retransmits, v)
		case metricTCPSuccessful:
			c.established = satAdd32(c.established, v)
		case metricTCPFailed:
			if errno, ok := failureErrno[stringOf(attrs, attrReason)]; ok {
				if c.failures == nil {
					c.failures = make(map[uint32]uint32)
				}
				c.failures[errno] = satAdd32(c.failures[errno], v)
			}
		}
	}
}

// consumeFlow splits one directional OBI flow into the records of its local ends.
func (a *Assembler) consumeFlow(name string, proto model.ConnectionType, src, dst netip.AddrPort, attrs pcommon.Map, v uint64) {
	srcLocal, dstLocal := a.isLocal(src.Addr()), a.isLocal(dst.Addr())
	if !srcLocal && !dstLocal {
		a.window.unattributed++
		return
	}
	a.window.flowAddrs[src.Addr()] = struct{}{}
	a.window.flowAddrs[dst.Addr()] = struct{}{}
	// TCP bytes come from obi.stat.tcp.io; flow bytes count frame headers too.
	countBytes := name == metricFlowBytes && proto != model.ConnectionType_tcp
	direction := stringOf(attrs, attrDirection)
	if srcLocal {
		c := a.window.conn(connKey{proto: proto, local: src, remote: dst})
		c.flow = true
		c.intraHost = c.intraHost || dstLocal
		c.setFlowDirection(direction, true)
		if name == metricFlowPackets {
			c.packetsSent += v
		} else if countBytes {
			c.bytesSent += v
		}
	} else {
		a.window.addName(src.Addr(), attrs, attrSrcName, attrK8sSrcName)
	}
	if dstLocal {
		c := a.window.conn(connKey{proto: proto, local: dst, remote: src})
		c.flow = true
		c.intraHost = c.intraHost || srcLocal
		c.setFlowDirection(direction, false)
		if name == metricFlowPackets {
			c.packetsRecv += v
		} else if countBytes {
			c.bytesRecv += v
		}
	} else {
		a.window.addName(dst.Addr(), attrs, attrDstName, attrK8sDstName)
	}
}

func (a *Assembler) consumeRTT(attrs pcommon.Map, sumSeconds float64, count uint64) {
	a.noteMissing(metricTCPRTT, attrs)
	src, okSrc := addrPortOf(attrs, attrSrcAddress, attrSrcPort)
	dst, okDst := addrPortOf(attrs, attrDstAddress, attrDstPort)
	if !okSrc || !okDst || (src.Port() == 0 && !clientWithoutPort(dst.Port(), stringOf(attrs, attrRole))) {
		a.window.unattributed++
		return
	}
	c := a.window.conn(connKey{proto: model.ConnectionType_tcp, local: src, remote: dst})
	c.socket = true
	c.setRole(stringOf(attrs, attrRole))
	c.rttSumMicros += sumSeconds * 1e6
	c.rttCount += count
}

// noteMissing records the needed attributes a point lacks, until Flush has warned about them.
func (a *Assembler) noteMissing(metric string, attrs pcommon.Map) {
	if !a.warnedMissing.Load() {
		a.window.noteMissing(attrs, neededAttrs(metric)...)
	}
}

// Flush encodes and submits the current window as one snapshot.
func (a *Assembler) Flush(ctx context.Context) error {
	now := a.now()
	a.mu.Lock()
	w := a.window
	a.window = newWindow()
	for addr, seen := range a.localIPs {
		if now.Sub(seen) > localIPTTL {
			delete(a.localIPs, addr)
		}
	}
	a.deltas.prune(now.Add(-seriesTTL))
	a.mu.Unlock()

	if w.unattributed > 0 {
		a.set.Logger.Debug("Skipped OBI points with no local endpoint", zap.Int("points", w.unattributed))
	}
	// OBI leaves most of these attributes out by default, and without them no connection forms.
	if len(w.missingAttrs) > 0 && a.warnedMissing.CompareAndSwap(false, true) {
		a.set.Logger.Warn("OBI metrics lack attributes that CNM needs; configure OBI to report them (see the cnm config)",
			zap.Strings("attributes", slices.Sorted(maps.Keys(w.missingAttrs))))
	}
	w.pairNAT()
	records := w.records()
	if len(records) == 0 {
		return nil
	}
	hostname, err := a.set.Hostname(ctx)
	if err != nil {
		return fmt.Errorf("cnm: hostname: %w", err)
	}
	if hostname == "" {
		return errors.New("cnm: empty hostname")
	}
	a.mu.Lock()
	a.groupID++
	groupID := a.groupID
	a.mu.Unlock()
	payloads, err := encodeMessages(hostname, records, w.names, groupID, a.set.MaxConnsPerMessage, a.containers)
	if err != nil {
		return err
	}
	return a.set.Submitter.SubmitConnections(payloads, a.headers(hostname, now))
}

func pointValue(dp pmetric.NumberDataPoint) float64 {
	if dp.ValueType() == pmetric.NumberDataPointValueTypeInt {
		return float64(dp.IntValue())
	}
	return dp.DoubleValue()
}

func toUint(v float64) uint64 {
	if v <= 0 || math.IsNaN(v) {
		return 0
	}
	if v >= math.MaxUint64 {
		return math.MaxUint64
	}
	return uint64(math.Round(v))
}

func satAdd32(a uint32, b uint64) uint32 {
	if s := uint64(a) + b; s <= math.MaxUint32 {
		return uint32(s)
	}
	return math.MaxUint32
}
