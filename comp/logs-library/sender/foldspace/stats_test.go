// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package foldspace

import (
	"encoding/json"
	"expvar"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/comp/logs-library/metrics"
)

// shortenStatsInterval makes the notification goroutine read the core's
// counters often enough for a test to wait on.
func shortenStatsInterval(t *testing.T) {
	t.Helper()
	prev := senderStatsInterval
	senderStatsInterval = 5 * time.Millisecond
	t.Cleanup(func() { senderStatsInterval = prev })
}

// A harness measuring compression reads what each sender put on the wire and
// what each pipeline's core holds, from the telemetry and from expvar alike.
func TestDriverExportsSenderAndCoreStats(t *testing.T) {
	shortenStatsInterval(t)
	// The pipeline index keeps this test's gauges apart from other tests'.
	const pipeline = 7
	sentRecords := metrics.TlmFoldspaceSentRecords.WithValues("0")
	sentBytes := metrics.TlmFoldspaceSentBytes.WithValues("0")
	retractions := metrics.TlmFoldspaceRetractions.WithValues()
	recordsBefore, bytesBefore, retractionsBefore := sentRecords.Get(), sentBytes.Get(), retractions.Get()

	core := NewFakeCore(FakeCoreConfig{Classes: []SenderClass{Reliable}})
	core.SetStats(CoreStats{
		PatternEntries:    3,
		PatternBytes:      300,
		DictionaryEntries: 5,
		DictionaryBytes:   50,
		StoreEntries:      8,
		RetiredEntries:    1,
		RetiredBytes:      10,
		Retractions:       2,
		OpenBuffers:       1,
	})
	budgets := StateBudgets{
		DictionaryBytes:   4 << 20,
		PatternBytes:      8 << 20,
		RetractionBytes:   2 << 20,
		MaxPayloadBytes:   1 << 20,
		StateRequestBytes: 20 << 20,
		PeakStateBytes:    13 << 20,
	}
	sink := newChannelSink()
	d := NewDriver(DriverOptions{
		Core:            core,
		Transport:       NewFakeTransport(1),
		Sink:            sink,
		PipelineMonitor: metrics.NewNoopPipelineMonitor("test"),
		ShutdownTimeout: 2 * time.Second,
		Pipeline:        pipeline,
		Budgets:         budgets,
	})
	d.Start()
	stopped := false
	t.Cleanup(func() {
		if !stopped {
			d.Stop()
		}
	})

	d.Offer(testMessage("twelve bytes"))
	waitPayloads(t, sink, 1)

	// One reading adds the counters and sets the gauges in turn, and the record
	// may be acknowledged before or after the first, so wait for all of it.
	openBuffers := metrics.TlmFoldspaceOpenBuffers.WithValues("7")
	require.Eventually(t, func() bool {
		return sentRecords.Get() == recordsBefore+1 &&
			sentBytes.Get() == bytesBefore+float64(len("twelve bytes")) &&
			retractions.Get() == retractionsBefore+2 &&
			openBuffers.Get() == 1
	}, 2*time.Second, 5*time.Millisecond)
	assert.Equal(t, 3.0, metrics.TlmFoldspacePatternEntries.WithValues("7").Get())
	assert.Equal(t, 300.0, metrics.TlmFoldspacePatternBytes.WithValues("7").Get())
	assert.Equal(t, 5.0, metrics.TlmFoldspaceDictionaryEntries.WithValues("7").Get())
	assert.Equal(t, 50.0, metrics.TlmFoldspaceDictionaryBytes.WithValues("7").Get())
	assert.Equal(t, 8.0, metrics.TlmFoldspaceStoreEntries.WithValues("7").Get())
	assert.Equal(t, 10.0, metrics.TlmFoldspaceRetiredBytes.WithValues("7").Get())

	stats := pipelineStats(t, pipeline)
	require.NotNil(t, stats, "a running driver is published in expvar")
	assert.Equal(t, uint64(3), stats.Core.PatternEntries)
	assert.Equal(t, uint64(10), stats.Core.RetiredBytes)
	require.Len(t, stats.Senders, 1)
	assert.Equal(t, SenderCounts{SentRecords: 1, SentBytes: uint64(len("twelve bytes"))}, stats.Senders[0])
	assert.Equal(t, budgets, stats.Budgets, "the pipeline reports the budgets its core runs with")

	// The expvar is what a harness scrapes from /debug/vars.
	var published Stats
	require.NoError(t, json.Unmarshal([]byte(expvar.Get("logs-foldspace").String()), &published))
	assert.Condition(t, func() bool {
		for _, p := range published.Pipelines {
			if p.Pipeline == pipeline {
				return p.Budgets == budgets
			}
		}
		return false
	}, "the logs-foldspace expvar carries the running pipeline and its budgets")

	d.Stop()
	stopped = true
	assert.Nil(t, pipelineStats(t, pipeline), "a stopped driver is no longer published")
}

// The expvar sums sender counts and core state over the pipelines, each of
// which runs its own core.
func TestCurrentStatsSumsPipelines(t *testing.T) {
	a := &Driver{pipeline: 11, pipelineTag: "11", stats: driverStats{
		senders: []SenderCounts{{SentRecords: 1, SentBytes: 10}, {DroppedRecords: 2, DroppedBytes: 20}},
		core:    CoreStats{PatternEntries: 1, DictionaryBytes: 100, OldestOpenBufferIdlePushes: 4},
	}}
	b := &Driver{pipeline: 10, pipelineTag: "10", stats: driverStats{
		senders: []SenderCounts{{SentRecords: 3, SentBytes: 30}, {SentRecords: 1, SentBytes: 5}},
		core:    CoreStats{PatternEntries: 2, DictionaryBytes: 50, OldestOpenBufferIdlePushes: 9},
	}}
	for _, d := range []*Driver{a, b} {
		registerDriverStats(d)
		t.Cleanup(func() { unregisterDriverStats(d) })
	}

	stats := CurrentStats()
	var ours []PipelineStats
	for _, p := range stats.Pipelines {
		if p.Pipeline == 10 || p.Pipeline == 11 {
			ours = append(ours, p)
		}
	}
	require.Len(t, ours, 2)
	assert.Equal(t, 10, ours[0].Pipeline, "pipelines are reported in order")
	assert.Equal(t, 11, ours[1].Pipeline)

	require.Len(t, stats.Pipelines, 2, "no other driver is running")
	assert.Equal(t, []SenderCounts{
		{SentRecords: 4, SentBytes: 40},
		{SentRecords: 1, SentBytes: 5, DroppedRecords: 2, DroppedBytes: 20},
	}, stats.Senders)
	assert.Equal(t, CoreStats{PatternEntries: 3, DictionaryBytes: 150, OldestOpenBufferIdlePushes: 9}, stats.Core)
}

// statsCore reports counters the test sets, standing in for the library's.
type statsCore struct {
	Core
	senders []SenderCounts
	core    CoreStats
}

func (c *statsCore) SenderStats(sender SenderID) SenderCounts { return c.senders[sender] }
func (c *statsCore) Stats() CoreStats                         { return c.core }

// The library's counters are cumulative, so each reading adds only what grew
// since the last one: reading twice must not count anything twice.
func TestRecordStatsAddsOnlyGrowth(t *testing.T) {
	core := &statsCore{
		Core:    NewFakeCore(FakeCoreConfig{Classes: []SenderClass{Reliable, Unreliable}}),
		senders: make([]SenderCounts, 2),
	}
	// Not started: recordStats is called here as the notification goroutine
	// would call it.
	d := NewDriver(DriverOptions{Core: core, Pipeline: 12})
	t.Cleanup(d.deleteStateGauges)

	sent := metrics.TlmFoldspaceSentBytes.WithValues("1")
	droppedBytes := metrics.TlmFoldspaceDroppedBytes.WithValues("1")
	dropped := metrics.TlmFoldspaceDropped.WithValues()
	evictions := metrics.TlmFoldspaceMaskEvictions.WithValues()
	sentBefore, droppedBytesBefore, droppedBefore, evictionsBefore := sent.Get(), droppedBytes.Get(), dropped.Get(), evictions.Get()

	core.senders[1] = SenderCounts{SentRecords: 2, SentBytes: 100, DroppedRecords: 1, DroppedBytes: 7}
	core.core = CoreStats{MaskEvictions: 3, PatternBytes: 64}
	d.recordStats()
	d.recordStats()
	assert.Equal(t, sentBefore+100, sent.Get())
	assert.Equal(t, droppedBytesBefore+7, droppedBytes.Get())
	assert.Equal(t, droppedBefore+1, dropped.Get())
	assert.Equal(t, evictionsBefore+3, evictions.Get())
	assert.Equal(t, 64.0, metrics.TlmFoldspacePatternBytes.WithValues("12").Get())

	core.senders[1].SentBytes = 150
	core.core = CoreStats{MaskEvictions: 3, PatternBytes: 32}
	d.recordStats()
	assert.Equal(t, sentBefore+150, sent.Get())
	assert.Equal(t, evictionsBefore+3, evictions.Get())
	assert.Equal(t, 32.0, metrics.TlmFoldspacePatternBytes.WithValues("12").Get(), "a gauge follows the table down")
}

func pipelineStats(t *testing.T, pipeline int) *PipelineStats {
	t.Helper()
	for _, p := range CurrentStats().Pipelines {
		if p.Pipeline == pipeline {
			return &p
		}
	}
	return nil
}
