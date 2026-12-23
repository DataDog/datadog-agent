// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package eventsample

import (
	"errors"
	"slices"
	"testing"

	"github.com/DataDog/datadog-go/v5/statsd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/security/ebpf"
	"github.com/DataDog/datadog-agent/pkg/security/metrics"
	"github.com/DataDog/datadog-agent/pkg/security/probe/erpc"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
)

type fakeStatsMap struct {
	entries map[uint32][]Stats
	iterErr error
	stopAt  int
}

func newFakeStatsMap() *fakeStatsMap {
	return &fakeStatsMap{entries: make(map[uint32][]Stats), stopAt: -1}
}

func (m *fakeStatsMap) Put(key, value any) error {
	k := key.(uint32)
	v := value.([]Stats)
	m.entries[k] = slices.Clone(v)
	return nil
}

func (m *fakeStatsMap) Iterate() statsIterator {
	keys := make([]uint32, 0, len(m.entries))
	for k := range m.entries {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return &fakeStatsIterator{m: m, keys: keys, err: m.iterErr, stopAt: m.stopAt}
}

type fakeStatsIterator struct {
	m      *fakeStatsMap
	keys   []uint32
	idx    int
	stopAt int
	err    error
}

func (it *fakeStatsIterator) Next(keyOut, valueOut any) bool {
	if it.idx >= len(it.keys) || (it.stopAt >= 0 && it.idx >= it.stopAt) {
		return false
	}
	k := it.keys[it.idx]
	it.idx++
	*(keyOut.(*uint32)) = k
	dst := *(valueOut.(*[]Stats))
	copy(dst, it.m.entries[k])
	return true
}

func (it *fakeStatsIterator) Err() error {
	return it.err
}

type fakeSelectorMap struct {
	selected map[any]uint32
}

func (m *fakeSelectorMap) Put(key, value any) error {
	m.selected[key] = value.(uint32)
	return nil
}

type fakeRingbufUsageMap struct {
	usage uint64
}

func (m *fakeRingbufUsageMap) Lookup(_, valueOut any) error {
	*(valueOut.(*uint64)) = m.usage
	return nil
}

type fakeERPC struct {
	calls  int
	err    error
	onCall func()
}

func (f *fakeERPC) Request(req *erpc.Request) error {
	if req.OP == erpc.GetRingbufUsageOp {
		f.calls++
		if f.err != nil {
			return f.err
		}
		if f.onCall != nil {
			f.onCall()
		}
	}
	return nil
}

type metricSample struct {
	name  string
	value float64
	tags  []string
}

type recordingStatsdClient struct {
	statsd.NoOpClient
	gauges []metricSample
	counts []metricSample
}

func (c *recordingStatsdClient) Gauge(name string, value float64, tags []string, _ float64) error {
	c.gauges = append(c.gauges, metricSample{name: name, value: value, tags: slices.Clone(tags)})
	return nil
}

func (c *recordingStatsdClient) Count(name string, value int64, tags []string, _ float64) error {
	c.counts = append(c.counts, metricSample{name: name, value: float64(value), tags: slices.Clone(tags)})
	return nil
}

func TestSendStatsReadsActiveBufferWithoutOneTickLag(t *testing.T) {
	fb := newFakeStatsMap()
	bb := newFakeStatsMap()
	selector := &fakeSelectorMap{selected: map[any]uint32{ebpf.BufferSelectorSampleMonitorKey: 0}}
	ringUsage := &fakeRingbufUsageMap{usage: 160}
	client := &recordingStatsdClient{}

	m := &Monitor{
		statsdClient:       client,
		stats:              [2]statsMap{fb, bb},
		bufferSelector:     selector,
		ringBufferStats:    ringUsage,
		ringBufferCapacity: 1000,
		statsZero:          make([]Stats, 2),
		numCPU:             2,
	}

	openKey := uint32(model.FileOpenEventType)
	require.NoError(t, fb.Put(openKey, []Stats{
		{EventsTotal: 100, EventsSampled: 20, MaxPressure: 42, SentBelowThreshold: 15, DroppedBelowThreshold: 30, AllowedBetween: 5, DroppedBetween: 10, DroppedAboveCritical: 25},
		{EventsTotal: 50, EventsSampled: 10, MaxPressure: 38, SentBelowThreshold: 10, DroppedBelowThreshold: 15},
	}))

	require.NoError(t, m.SendStats())

	assert.Equal(t, uint32(1), selector.selected[ebpf.BufferSelectorSampleMonitorKey])
	assert.Equal(t, []Stats{{}, {}}, fb.entries[openKey])
	require.Len(t, client.gauges, 1)
	assert.Equal(t, metricSample{name: metrics.MetricSamplingPressureLevel, value: 42, tags: []string{}}, client.gauges[0])

	openTags := []string{"event_type:open"}
	assert.ElementsMatch(t, []metricSample{
		{name: metrics.MetricEventSampleTotal, value: 150, tags: openTags},
		{name: metrics.MetricEventSampleSampled, value: 30, tags: openTags},
		{name: metrics.MetricEventSampleSentBelowThreshold, value: 25, tags: openTags},
		{name: metrics.MetricEventSampleDroppedBelowThreshold, value: 45, tags: openTags},
		{name: metrics.MetricEventSampleAllowedBetween, value: 5, tags: openTags},
		{name: metrics.MetricEventSampleDroppedBetween, value: 10, tags: openTags},
		{name: metrics.MetricEventSampleDroppedAboveCritical, value: 25, tags: openTags},
	}, client.counts)

	client.gauges = nil
	client.counts = nil
	connectKey := uint32(model.ConnectEventType)
	require.NoError(t, bb.Put(connectKey, []Stats{
		{EventsTotal: 12, EventsSampled: 4, MaxPressure: 55, AllowedBetween: 4, DroppedBetween: 8},
		{},
	}))

	require.NoError(t, m.SendStats())
	assert.Equal(t, uint32(0), selector.selected[ebpf.BufferSelectorSampleMonitorKey])
	assert.Equal(t, []Stats{{}, {}}, bb.entries[connectKey])
	require.Len(t, client.gauges, 1)
	assert.Equal(t, float64(55), client.gauges[0].value)
}

func TestSendStatsPressureFallsBackToLiveRingbufOccupancy(t *testing.T) {
	fb := newFakeStatsMap()
	bb := newFakeStatsMap()
	selector := &fakeSelectorMap{selected: map[any]uint32{ebpf.BufferSelectorSampleMonitorKey: 0}}
	ringUsage := &fakeRingbufUsageMap{}
	fakeRPC := &fakeERPC{
		onCall: func() {
			ringUsage.usage = 980
		},
	}
	client := &recordingStatsdClient{}

	m := &Monitor{
		statsdClient:       client,
		stats:              [2]statsMap{fb, bb},
		bufferSelector:     selector,
		ringBufferStats:    ringUsage,
		ringBufferCapacity: 1000,
		eRPC:               fakeRPC,
		statsZero:          make([]Stats, 2),
		numCPU:             2,
	}

	require.NoError(t, m.SendStats())
	assert.Equal(t, 1, fakeRPC.calls)
	require.Len(t, client.gauges, 1)
	assert.Equal(t, float64(98), client.gauges[0].value)

	client.gauges = nil
	fakeRPC.onCall = func() {
		ringUsage.usage = 996
	}
	require.NoError(t, m.SendStats())
	require.Len(t, client.gauges, 1)
	assert.Equal(t, float64(100), client.gauges[0].value)

	client.gauges = nil
	fakeRPC.onCall = func() {
		ringUsage.usage = 1200
	}
	require.NoError(t, m.SendStats())
	require.Len(t, client.gauges, 1)
	assert.Equal(t, float64(100), client.gauges[0].value)

	client.gauges = nil
	fakeRPC.err = errors.New("erpc failed")
	require.NoError(t, m.SendStats())
	require.Len(t, client.gauges, 1)
	assert.Equal(t, float64(0), client.gauges[0].value)
}

func TestSendStatsSkipsPressureMetricWithoutRingBuffers(t *testing.T) {
	fb := newFakeStatsMap()
	bb := newFakeStatsMap()
	selector := &fakeSelectorMap{selected: map[any]uint32{ebpf.BufferSelectorSampleMonitorKey: 0}}
	client := &recordingStatsdClient{}

	m := &Monitor{
		statsdClient:   client,
		stats:          [2]statsMap{fb, bb},
		bufferSelector: selector,
		statsZero:      make([]Stats, 1),
		numCPU:         1,
	}

	require.NoError(t, m.SendStats())
	assert.Empty(t, client.gauges)
}

func TestSendStatsZerosInactiveBufferOnIteratorError(t *testing.T) {
	fb := newFakeStatsMap()
	bb := newFakeStatsMap()
	selector := &fakeSelectorMap{selected: map[any]uint32{ebpf.BufferSelectorSampleMonitorKey: 0}}
	client := &recordingStatsdClient{}

	m := &Monitor{
		statsdClient:   client,
		stats:          [2]statsMap{fb, bb},
		bufferSelector: selector,
		statsZero:      make([]Stats, 2),
		numCPU:         2,
	}

	openKey := uint32(model.FileOpenEventType)
	bindKey := uint32(model.BindEventType)
	fb.entries[openKey] = []Stats{{EventsTotal: 10, EventsSampled: 2}, {}}
	fb.entries[bindKey] = []Stats{{EventsTotal: 7, EventsSampled: 3, MaxPressure: 45}, {}}
	fb.stopAt = 1
	fb.iterErr = errors.New("map iteration interrupted")

	require.Error(t, m.SendStats())
	assert.Equal(t, uint32(1), selector.selected[ebpf.BufferSelectorSampleMonitorKey])
	assert.Empty(t, client.counts)
	assert.Equal(t, []Stats{{}, {}}, fb.entries[openKey])
	assert.Equal(t, []Stats{{}, {}}, fb.entries[bindKey])

	fb.stopAt = -1
	fb.iterErr = nil
	require.NoError(t, m.SendStats())
	require.NoError(t, m.SendStats())
	assert.Empty(t, client.counts)
}
