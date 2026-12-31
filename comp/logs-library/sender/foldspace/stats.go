// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package foldspace

import (
	"expvar"
	"slices"
	"strconv"
	"sync"

	"github.com/DataDog/datadog-agent/comp/logs-library/metrics"
)

// driverStats is one driver's reading of its core's counters.
type driverStats struct {
	senders []SenderCounts
	core    CoreStats
}

// recordStats reads the core's sender and state counters, adds what the
// cumulative ones gained since the last read to the foldspace telemetry, sets
// the state gauges, and keeps the reading for expvar.
//
// It runs on the notification goroutine, which is the only caller, so the
// previous reading cannot move underneath it; statsMu is for expvar.
func (d *Driver) recordStats() {
	senders := make([]SenderCounts, d.core.SenderCount())
	for i := range senders {
		senders[i] = d.core.SenderStats(SenderID(i))
	}
	core := d.core.Stats()

	d.statsMu.Lock()
	prev := d.stats
	d.stats = driverStats{senders: senders, core: core}
	d.statsMu.Unlock()

	for i, now := range senders {
		var was SenderCounts
		if i < len(prev.senders) {
			was = prev.senders[i]
		}
		sender := strconv.Itoa(i)
		addGrowth(metrics.TlmFoldspaceDropped.Add, was.DroppedRecords, now.DroppedRecords)
		addGrowth(metrics.TlmFoldspaceDroppedBytes.Add, was.DroppedBytes, now.DroppedBytes, sender)
		addGrowth(metrics.TlmFoldspaceSentRecords.Add, was.SentRecords, now.SentRecords, sender)
		addGrowth(metrics.TlmFoldspaceSentBytes.Add, was.SentBytes, now.SentBytes, sender)
	}
	addGrowth(metrics.TlmFoldspaceRetractions.Add, prev.core.Retractions, core.Retractions)
	addGrowth(metrics.TlmFoldspaceMaskEvictions.Add, prev.core.MaskEvictions, core.MaskEvictions)

	pipeline := d.pipelineTag
	metrics.TlmFoldspacePatternEntries.Set(float64(core.PatternEntries), pipeline)
	metrics.TlmFoldspacePatternBytes.Set(float64(core.PatternBytes), pipeline)
	metrics.TlmFoldspaceDictionaryEntries.Set(float64(core.DictionaryEntries), pipeline)
	metrics.TlmFoldspaceDictionaryBytes.Set(float64(core.DictionaryBytes), pipeline)
	metrics.TlmFoldspaceStoreEntries.Set(float64(core.StoreEntries), pipeline)
	metrics.TlmFoldspaceRetiredEntries.Set(float64(core.RetiredEntries), pipeline)
	metrics.TlmFoldspaceRetiredBytes.Set(float64(core.RetiredBytes), pipeline)
	metrics.TlmFoldspaceOpenBuffers.Set(float64(core.OpenBuffers), pipeline)
}

// addGrowth adds what a cumulative counter gained since it was last read. The
// library's counters never fall, so a lower reading adds nothing.
func addGrowth(add func(float64, ...string), was, now uint64, tags ...string) {
	if now > was {
		add(float64(now-was), tags...)
	}
}

// deleteStateGauges drops the driver's state gauges, so a stopped pipeline's
// last reading does not outlive it.
func (d *Driver) deleteStateGauges() {
	pipeline := d.pipelineTag
	metrics.TlmFoldspacePatternEntries.Delete(pipeline)
	metrics.TlmFoldspacePatternBytes.Delete(pipeline)
	metrics.TlmFoldspaceDictionaryEntries.Delete(pipeline)
	metrics.TlmFoldspaceDictionaryBytes.Delete(pipeline)
	metrics.TlmFoldspaceStoreEntries.Delete(pipeline)
	metrics.TlmFoldspaceRetiredEntries.Delete(pipeline)
	metrics.TlmFoldspaceRetiredBytes.Delete(pipeline)
	metrics.TlmFoldspaceOpenBuffers.Delete(pipeline)
}

// PipelineStats is one driver's last reading, as expvar reports it, beside
// the state budgets its core runs with.
type PipelineStats struct {
	Pipeline int
	Core     CoreStats
	Senders  []SenderCounts
	Budgets  StateBudgets
}

// Stats is what the running foldspace drivers last read from their cores,
// published as the logs-foldspace expvar. Senders and Core sum the pipelines;
// Senders is indexed by sender, the logs endpoint's index.
type Stats struct {
	Senders   []SenderCounts
	Core      CoreStats
	Pipelines []PipelineStats
}

// liveDrivers holds the started drivers expvar reports. Expvar reads only the
// readings each driver stores, never a core, so a read cannot race a core
// being freed.
var liveDrivers = struct {
	sync.Mutex
	drivers map[*Driver]struct{}
}{drivers: map[*Driver]struct{}{}}

// publishStats publishes the logs-foldspace expvar when the first driver
// starts, so an Agent that never runs foldspace serves and flares no entry
// for it.
var publishStats sync.Once

func registerDriverStats(d *Driver) {
	publishStats.Do(func() {
		expvar.Publish("logs-foldspace", expvar.Func(func() any { return CurrentStats() }))
	})
	liveDrivers.Lock()
	defer liveDrivers.Unlock()
	liveDrivers.drivers[d] = struct{}{}
}

// unregisterDriverStats stops reporting d once its notification goroutine,
// and with it its final reading, is done.
func unregisterDriverStats(d *Driver) {
	liveDrivers.Lock()
	delete(liveDrivers.drivers, d)
	liveDrivers.Unlock()
	d.deleteStateGauges()
}

// CurrentStats sums what every running driver last read.
func CurrentStats() Stats {
	liveDrivers.Lock()
	drivers := make([]*Driver, 0, len(liveDrivers.drivers))
	for d := range liveDrivers.drivers {
		drivers = append(drivers, d)
	}
	liveDrivers.Unlock()

	out := Stats{Pipelines: make([]PipelineStats, 0, len(drivers))}
	for _, d := range drivers {
		d.statsMu.Lock()
		reading := d.stats
		d.statsMu.Unlock()
		out.Pipelines = append(out.Pipelines, PipelineStats{
			Pipeline: d.pipeline,
			Core:     reading.core,
			Senders:  reading.senders,
			Budgets:  d.budgets,
		})
		out.Core = out.Core.plus(reading.core)
		for i, s := range reading.senders {
			if i >= len(out.Senders) {
				out.Senders = append(out.Senders, make([]SenderCounts, i+1-len(out.Senders))...)
			}
			out.Senders[i] = out.Senders[i].plus(s)
		}
	}
	slices.SortFunc(out.Pipelines, func(a, b PipelineStats) int { return a.Pipeline - b.Pipeline })
	return out
}

func (c SenderCounts) plus(o SenderCounts) SenderCounts {
	return SenderCounts{
		SentRecords:    c.SentRecords + o.SentRecords,
		SentBytes:      c.SentBytes + o.SentBytes,
		DroppedRecords: c.DroppedRecords + o.DroppedRecords,
		DroppedBytes:   c.DroppedBytes + o.DroppedBytes,
	}
}

func (c CoreStats) plus(o CoreStats) CoreStats {
	return CoreStats{
		MaskEvictions:              c.MaskEvictions + o.MaskEvictions,
		OpenBuffers:                c.OpenBuffers + o.OpenBuffers,
		OldestOpenBufferIdlePushes: max(c.OldestOpenBufferIdlePushes, o.OldestOpenBufferIdlePushes),
		StoreEntries:               c.StoreEntries + o.StoreEntries,
		RetiredEntries:             c.RetiredEntries + o.RetiredEntries,
		RetiredBytes:               c.RetiredBytes + o.RetiredBytes,
		SentEntries:                c.SentEntries + o.SentEntries,
		Retractions:                c.Retractions + o.Retractions,
		PatternEntries:             c.PatternEntries + o.PatternEntries,
		PatternBytes:               c.PatternBytes + o.PatternBytes,
		PatternCandidates:          c.PatternCandidates + o.PatternCandidates,
		PatternCandidateBytes:      c.PatternCandidateBytes + o.PatternCandidateBytes,
		DictionaryEntries:          c.DictionaryEntries + o.DictionaryEntries,
		DictionaryBytes:            c.DictionaryBytes + o.DictionaryBytes,
		DictionaryCandidates:       c.DictionaryCandidates + o.DictionaryCandidates,
		DictionaryCandidateBytes:   c.DictionaryCandidateBytes + o.DictionaryCandidateBytes,
	}
}
