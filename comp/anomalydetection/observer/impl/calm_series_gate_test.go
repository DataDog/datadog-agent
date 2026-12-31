// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package observerimpl

import (
	"math"
	"sort"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	observer "github.com/DataDog/datadog-agent/comp/anomalydetection/observer/def"
	"github.com/DataDog/datadog-agent/pkg/metrics"
	"github.com/DataDog/datadog-agent/pkg/tagset"
)

func makeSortedScanValues(values []float64) []scanIndexedValue {
	indexed := make([]scanIndexedValue, len(values))
	for idx, val := range values {
		indexed[idx] = scanIndexedValue{value: val, index: idx}
	}
	sort.Slice(indexed, func(left, right int) bool {
		return indexed[left].value < indexed[right].value
	})
	return indexed
}

func bruteForceMedianAndMAD(values []float64) (float64, float64) {
	sorted := append([]float64(nil), values...)
	sort.Float64s(sorted)
	count := len(sorted)
	if count == 0 {
		return 0, 0
	}
	var med float64
	if count%2 == 1 {
		med = sorted[count/2]
	} else {
		med = 0.5 * (sorted[count/2-1] + sorted[count/2])
	}
	devs := make([]float64, count)
	for idx, val := range sorted {
		devs[idx] = math.Abs(val - med)
	}
	sort.Float64s(devs)
	if count%2 == 1 {
		return med, devs[count/2]
	}
	return med, 0.5 * (devs[count/2-1] + devs[count/2])
}

func TestCalmSeriesGateConfig(t *testing.T) {
	def := DefaultCalmSeriesGateConfig()
	require.NotNil(t, def.Enabled)
	assert.True(t, *def.Enabled)
	assert.Equal(t, 40, def.TTL)
	assert.Equal(t, 2.0, def.MADMultiplier)
	assert.Equal(t, 3.5, def.MaxCalmZ)
	assert.Equal(t, 0, def.TailLen)

	norm := normalizeCalmSeriesGateConfig(nil, 12)
	require.NotNil(t, norm.Enabled)
	assert.True(t, *norm.Enabled)
	assert.Equal(t, 40, norm.TTL)
	assert.Equal(t, 2.0, norm.MADMultiplier)
	assert.Equal(t, 3.5, norm.MaxCalmZ)
	assert.Equal(t, 12, norm.TailLen)

	disabled := false
	partial := &CalmSeriesGateConfig{
		Enabled: &disabled,
		TTL:     25,
	}
	normPartial := normalizeCalmSeriesGateConfig(partial, 15)
	require.NotNil(t, normPartial.Enabled)
	assert.False(t, *normPartial.Enabled)
	assert.Equal(t, 25, normPartial.TTL)
	assert.Equal(t, 2.0, normPartial.MADMultiplier)
	assert.Equal(t, 3.5, normPartial.MaxCalmZ)
	assert.Equal(t, 15, normPartial.TailLen)

	require.NoError(t, validateCalmSeriesGateConfig(nil))
	require.NoError(t, validateCalmSeriesGateConfig(def))
	require.Error(t, validateCalmSeriesGateConfig(&CalmSeriesGateConfig{TTL: -1}))
	require.Error(t, validateCalmSeriesGateConfig(&CalmSeriesGateConfig{MADMultiplier: -0.1}))
	require.Error(t, validateCalmSeriesGateConfig(&CalmSeriesGateConfig{MADMultiplier: math.NaN()}))
	require.Error(t, validateCalmSeriesGateConfig(&CalmSeriesGateConfig{MaxCalmZ: -1}))
	require.Error(t, validateCalmSeriesGateConfig(&CalmSeriesGateConfig{MaxCalmZ: math.Inf(1)}))
	require.Error(t, validateCalmSeriesGateConfig(&CalmSeriesGateConfig{TailLen: -1}))
}

func TestMedianAndMADFromSorted(t *testing.T) {
	cases := [][]float64{
		{5},
		{1, 5},
		{1, 2, 10},
		{1, 2, 4, 10},
		{40, 42, 41, 40, 41},
		{-10, -10, -5, 0, 5, 10, 10},
		{3, 3, 3, 3, 3, 3},
	}
	for _, raw := range cases {
		sorted := makeSortedScanValues(raw)
		gotMed, gotMAD := medianAndMADFromSorted(sorted)
		wantMed, wantMAD := bruteForceMedianAndMAD(raw)
		assert.InDelta(t, wantMed, gotMed, 1e-12)
		assert.InDelta(t, wantMAD, gotMAD, 1e-12)
	}

	for length := 1; length <= 120; length++ {
		raw := make([]float64, length)
		for idx := range raw {
			raw[idx] = float64((idx*17)%29-14) * 0.5
		}
		sorted := makeSortedScanValues(raw)
		gotMed, gotMAD := medianAndMADFromSorted(sorted)
		wantMed, wantMAD := bruteForceMedianAndMAD(raw)
		assert.InDelta(t, wantMed, gotMed, 1e-12, "length=%d", length)
		assert.InDelta(t, wantMAD, gotMAD, 1e-12, "length=%d", length)
	}
}

func TestCalmSeriesGateComputeBounds(t *testing.T) {
	gate := NewCalmSeriesGate(DefaultCalmSeriesGateConfig(), 0.05, 4)

	// Tier 1: exact constant.
	constRaw := []float64{42, 42, 42, 42, 42, 42}
	bounds, ok := gate.computeBounds(makeSortedScanValues(constRaw), constRaw, 0)
	require.True(t, ok)
	assert.Equal(t, calmConst, bounds.mode)
	assert.Equal(t, 42.0, bounds.low)
	assert.Equal(t, 42.0, bounds.high)
	assert.Equal(t, 0, bounds.ttl)

	// Tier 2: positive relative box (spread < 5%).
	relPosRaw := []float64{100, 101, 102, 103, 101, 102}
	bounds, ok = gate.computeBounds(makeSortedScanValues(relPosRaw), relPosRaw, 5.0)
	require.True(t, ok)
	assert.Equal(t, calmRelBox, bounds.mode)
	assert.Equal(t, 0, bounds.ttl)
	assert.LessOrEqual(t, bounds.low, 100.0)
	assert.GreaterOrEqual(t, bounds.high, 103.0)
	assert.Less(t, bounds.high/bounds.low, 1.05)

	// Tier 2: negative relative box.
	relNegRaw := []float64{-103, -101, -100, -102, -101}
	bounds, ok = gate.computeBounds(makeSortedScanValues(relNegRaw), relNegRaw, 5.0)
	require.True(t, ok)
	assert.Equal(t, calmRelBox, bounds.mode)
	assert.Equal(t, 0, bounds.ttl)
	assert.LessOrEqual(t, bounds.low, -103.0)
	assert.GreaterOrEqual(t, bounds.high, -100.0)

	// Tier 2 skipped when zero-crossing, falls through to Tier 3 MAD.
	zeroCrossRaw := []float64{-1, 0, 1, 0, 1, 0, 1, 0}
	bounds, ok = gate.computeBounds(makeSortedScanValues(zeroCrossRaw), zeroCrossRaw, 1.5)
	require.True(t, ok)
	assert.Equal(t, calmMAD, bounds.mode)
	assert.Equal(t, 40, bounds.ttl)

	// Tier 3 rejected when bestZAbs exceeds MaxCalmZ.
	noisyRaw := []float64{10, 20, 10, 20, 10, 20}
	_, ok = gate.computeBounds(makeSortedScanValues(noisyRaw), noisyRaw, 3.6)
	assert.False(t, ok)

	// Tier 3 tail check rejects when a recent tail point is outside MAD bounds.
	tailOutRaw := []float64{40, 41, 40, 41, 40, 41, 40, 41, 40, 41, 40, 60}
	_, ok = gate.computeBounds(makeSortedScanValues(tailOutRaw), tailOutRaw, 1.0)
	assert.False(t, ok)

	// Tier 3 accepts when outlier is before the tail window.
	oldOutRaw := []float64{60, 40, 41, 40, 41, 40, 41, 40, 41, 40, 41, 40}
	bounds, ok = gate.computeBounds(makeSortedScanValues(oldOutRaw), oldOutRaw, 1.0)
	require.True(t, ok)
	assert.Equal(t, calmMAD, bounds.mode)
	assert.LessOrEqual(t, bounds.low, 40.0)
	assert.GreaterOrEqual(t, bounds.high, 41.0)
}

func TestCalmSeriesGateLifecycleAndCheckSleeping(t *testing.T) {
	storage := newTimeSeriesStorage()
	refA := storage.Add("ns", "metric.a", 40, 10, nil).Ref
	refB := storage.Add("ns", "metric.b", 100, 10, nil).Ref
	refC := storage.Add("ns", "metric.c", 50, 10, nil).Ref
	// Finalize bucket at t=10 by advancing to t=11.
	storage.Add("ns", "metric.a", 41, 11, nil)
	storage.Add("ns", "metric.b", 100, 11, nil)
	storage.Add("ns", "metric.c", 50, 11, nil)

	cfg := DefaultCalmSeriesGateConfig()
	cfg.TTL = 3
	gate := NewCalmSeriesGate(cfg, 0, 4)

	gate.PutToSleep(refA, calmSleepBounds{low: 38, high: 43, ttl: 3, mode: calmMAD}, 10)
	gate.PutToSleep(refB, calmSleepBounds{low: 100, high: 100, ttl: 0, mode: calmConst}, 10)
	gate.PutToSleep(refC, calmSleepBounds{low: 49, high: 51, ttl: 3, mode: calmMAD}, 10)

	assert.True(t, gate.IsSleeping(refA))
	assert.True(t, gate.IsSleeping(refB))
	assert.True(t, gate.IsSleeping(refC))

	// Check at t=11: metric.a=41 (ok, sleepPoints=1), metric.b=100 (ok), metric.c=50 (ok).
	storage.Add("ns", "metric.a", 41, 12, nil)
	storage.Add("ns", "metric.b", 105, 12, nil)
	storage.Add("ns", "metric.c", 50, 12, nil)
	gate.CheckSleeping(storage, 11)
	assert.True(t, gate.IsSleeping(refA))
	assert.True(t, gate.IsSleeping(refB))
	assert.True(t, gate.IsSleeping(refC))

	// Breach bound on metric.b at t=12; keep a and c calm.
	storage.Add("ns", "metric.a", 42, 13, nil)
	storage.Add("ns", "metric.b", 100, 13, nil)
	storage.Add("ns", "metric.c", 50, 13, nil)
	gate.CheckSleeping(storage, 12)
	assert.True(t, gate.IsSleeping(refA))
	assert.False(t, gate.IsSleeping(refB))
	assert.True(t, gate.IsSleeping(refC))

	// Third point on a and c hits TTL=3 at t=13.
	storage.Add("ns", "metric.a", 40, 14, nil)
	storage.Add("ns", "metric.c", 50, 14, nil)
	gate.CheckSleeping(storage, 13)
	assert.False(t, gate.IsSleeping(refA))
	assert.False(t, gate.IsSleeping(refC))

	snap := gate.drainTelemetry()
	assert.Equal(t, int64(0), snap.sleepingSeries)
	assert.Equal(t, uint64(1), snap.entriesConst)
	assert.Equal(t, uint64(2), snap.entriesMAD)
	assert.Equal(t, uint64(1), snap.wakeupsBound)
	assert.Equal(t, uint64(2), snap.wakeupsTTL)
	assert.Equal(t, uint64(5), snap.skippedUpdates)

	// Verify Wake, RemoveSeries, and Reset.
	gate.PutToSleep(refA, calmSleepBounds{low: 38, high: 43, ttl: 3, mode: calmMAD}, 14)
	gate.PutToSleep(refB, calmSleepBounds{low: 100, high: 100, ttl: 0, mode: calmConst}, 14)
	gate.PutToSleep(refC, calmSleepBounds{low: 49, high: 51, ttl: 3, mode: calmMAD}, 14)
	gate.Wake(refA)
	assert.False(t, gate.IsSleeping(refA))
	assert.True(t, gate.IsSleeping(refB))
	assert.True(t, gate.IsSleeping(refC))
	gate.RemoveSeries([]observer.SeriesRef{refB})
	assert.False(t, gate.IsSleeping(refB))
	assert.True(t, gate.IsSleeping(refC))
	gate.Reset()
	assert.False(t, gate.IsSleeping(refC))
	assert.Equal(t, calmGateTelemetrySnapshot{}, gate.drainTelemetry())
}

type fallbackOnlyStorageReader struct {
	observer.StorageReader
}

func TestTimeSeriesStorage_CheckCalmBounds_MultiSampleCounter(t *testing.T) {
	storage := newTimeSeriesStorage()
	key := uint64(4242)
	res := storage.AddWithKeyAndHostComposite("test", "cnt.metric", "", 10.0, 10, tagset.CompositeTags{}, key, metrics.CountType)
	ref := res.Ref

	// First sample in t=11 is 5 (below bound [8, 12]); second sample brings sum to 10 (inside).
	storage.AddWithKeyAndHostComposite("test", "cnt.metric", "", 5.0, 11, tagset.CompositeTags{}, key, metrics.CountType)
	entries := []calmSleepEntry{{
		ref:           ref,
		low:           8,
		high:          12,
		lastCheckedTS: 10,
		ttl:           10,
		mode:          calmMAD,
	}}
	// Advance at dataTime=10: t=11 is not visible yet, so partial sample 5 must not wake.
	assert.Equal(t, 0, storage.CheckCalmBounds(entries, 10))
	assert.Equal(t, calmWakeNone, entries[0].wakeReason)

	storage.AddWithKeyAndHostComposite("test", "cnt.metric", "", 5.0, 11, tagset.CompositeTags{}, key, metrics.CountType)
	storage.AddWithKeyAndHostComposite("test", "cnt.metric", "", 15.0, 12, tagset.CompositeTags{}, key, metrics.CountType)

	// At dataTime=11, counter sum is 10 -> stays asleep.
	assert.Equal(t, 0, storage.CheckCalmBounds(entries, 11))
	assert.Equal(t, calmWakeNone, entries[0].wakeReason)
	assert.Equal(t, int64(11), entries[0].lastCheckedTS)
	assert.Equal(t, 1, entries[0].sleepPoints)

	// At dataTime=12, counter sum is 15 -> wakes on bound.
	assert.Equal(t, 1, storage.CheckCalmBounds(entries, 12))
	assert.Equal(t, calmWakeBound, entries[0].wakeReason)
}

func TestTimeSeriesStorage_CheckCalmBounds_MultiSampleGauge(t *testing.T) {
	storage := newTimeSeriesStorage()
	key := uint64(4343)
	res := storage.AddWithKeyAndHostComposite("test", "gauge.metric", "", 100.0, 10, tagset.CompositeTags{}, key, metrics.GaugeType)
	ref := res.Ref

	// Transient spike 200 + 0 in t=11 averages to 100 (inside [95, 105]).
	storage.AddWithKeyAndHostComposite("test", "gauge.metric", "", 200.0, 11, tagset.CompositeTags{}, key, metrics.GaugeType)
	storage.AddWithKeyAndHostComposite("test", "gauge.metric", "", 0.0, 11, tagset.CompositeTags{}, key, metrics.GaugeType)
	entries := []calmSleepEntry{{
		ref:           ref,
		low:           95,
		high:          105,
		lastCheckedTS: 10,
		ttl:           10,
		mode:          calmMAD,
	}}
	assert.Equal(t, 0, storage.CheckCalmBounds(entries, 11))
	assert.Equal(t, calmWakeNone, entries[0].wakeReason)
	assert.Equal(t, int64(11), entries[0].lastCheckedTS)
	assert.Equal(t, 1, entries[0].sleepPoints)
}

func TestTimeSeriesStorage_CheckCalmBounds_ReplayPreloaded(t *testing.T) {
	storage := newTimeSeriesStorage()
	var ref observer.SeriesRef
	for ts := int64(10); ts <= 15; ts++ {
		val := 50.0
		if ts == 13 {
			val = 80.0
		}
		ref = storage.Add("ns", "replay.metric", val, ts, nil).Ref
	}

	entries := []calmSleepEntry{{
		ref:           ref,
		low:           45,
		high:          55,
		lastCheckedTS: 10,
		ttl:           40,
		mode:          calmMAD,
	}}

	assert.Equal(t, 0, storage.CheckCalmBounds(entries, 11))
	assert.Equal(t, 0, storage.CheckCalmBounds(entries, 12))
	assert.Equal(t, 1, storage.CheckCalmBounds(entries, 13))
	assert.Equal(t, calmWakeBound, entries[0].wakeReason)
	assert.Equal(t, int64(13), entries[0].lastCheckedTS)
}

func TestTimeSeriesStorage_CheckCalmBounds_FallbackParity(t *testing.T) {
	storage := newTimeSeriesStorage()
	var refCalm, refBound, refTTL observer.SeriesRef
	for ts := int64(10); ts <= 16; ts++ {
		refCalm = storage.Add("ns", "parity.calm", 100, ts, nil).Ref
		boundVal := 100.0
		if ts == 14 {
			boundVal = 120.0
		}
		refBound = storage.Add("ns", "parity.bound", boundVal, ts, nil).Ref
		refTTL = storage.Add("ns", "parity.ttl", 50, ts, nil).Ref
	}

	cfg := DefaultCalmSeriesGateConfig()
	cfg.TTL = 3
	fastGate := NewCalmSeriesGate(cfg, 0, 4)
	fallbackGate := NewCalmSeriesGate(cfg, 0, 4)
	fallbackReader := fallbackOnlyStorageReader{StorageReader: storage}

	for _, gate := range []*CalmSeriesGate{fastGate, fallbackGate} {
		gate.PutToSleep(refCalm, calmSleepBounds{low: 100, high: 100, ttl: 0, mode: calmConst}, 10)
		gate.PutToSleep(refBound, calmSleepBounds{low: 95, high: 105, ttl: 10, mode: calmMAD}, 10)
		gate.PutToSleep(refTTL, calmSleepBounds{low: 45, high: 55, ttl: 3, mode: calmMAD}, 10)
	}

	for ts := int64(11); ts <= 16; ts++ {
		fastGate.CheckSleeping(storage, ts)
		fallbackGate.CheckSleeping(fallbackReader, ts)
		assert.Equal(t, fallbackGate.IsSleeping(refCalm), fastGate.IsSleeping(refCalm), "ts=%d", ts)
		assert.Equal(t, fallbackGate.IsSleeping(refBound), fastGate.IsSleeping(refBound), "ts=%d", ts)
		assert.Equal(t, fallbackGate.IsSleeping(refTTL), fastGate.IsSleeping(refTTL), "ts=%d", ts)
	}

	assert.Equal(t, fallbackGate.drainTelemetry(), fastGate.drainTelemetry())
}
