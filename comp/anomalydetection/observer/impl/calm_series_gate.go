// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package observerimpl

import (
	"errors"
	"fmt"
	"math"
	"sync/atomic"

	observer "github.com/DataDog/datadog-agent/comp/anomalydetection/observer/def"
)

// Default gate thresholds and numerical floors matching ScanMW scale handling.
const (
	defaultCalmGateTTL           = 40
	defaultCalmGateMADMultiplier = 2.0
	defaultCalmGateMaxCalmZ      = 3.5

	calmGateRelBoxEpsilon = 1e-9
	calmGateScaleFloor    = 1e-6
	calmGateRelativeFloor = 0.01
	calmGateMADFloor      = 1e-10
)

type calmSleepMode uint8

const (
	calmModeNone calmSleepMode = iota
	calmConst
	calmRelBox
	calmMAD
)

type calmWakeReason uint8

const (
	calmWakeNone calmWakeReason = iota
	calmWakeBound
	calmWakeTTL
	calmWakeMissing
)

// CalmSeriesGateConfig configures hibernation for calm STABLE ScanMW series.
type CalmSeriesGateConfig struct {
	Enabled       *bool   `json:"enabled,omitempty"`
	TTL           int     `json:"ttl"`
	MADMultiplier float64 `json:"mad_multiplier"`
	MaxCalmZ      float64 `json:"max_calm_z"`
	TailLen       int     `json:"tail_len"`
}

// DefaultCalmSeriesGateConfig returns the default CalmSeriesGate configuration.
func DefaultCalmSeriesGateConfig() *CalmSeriesGateConfig {
	enabled := true
	return &CalmSeriesGateConfig{
		Enabled:       &enabled,
		TTL:           defaultCalmGateTTL,
		MADMultiplier: defaultCalmGateMADMultiplier,
		MaxCalmZ:      defaultCalmGateMaxCalmZ,
		TailLen:       0,
	}
}

func (cfg *CalmSeriesGateConfig) isEnabled() bool {
	if cfg == nil || cfg.Enabled == nil {
		return true
	}
	return *cfg.Enabled
}

func normalizeCalmSeriesGateConfig(cfg *CalmSeriesGateConfig, minSegment int) CalmSeriesGateConfig {
	defaults := DefaultCalmSeriesGateConfig()
	enabled := true
	if minSegment <= 0 {
		minSegment = DefaultScanMWConfig().MinSegment
	}
	out := CalmSeriesGateConfig{
		Enabled:       &enabled,
		TTL:           defaults.TTL,
		MADMultiplier: defaults.MADMultiplier,
		MaxCalmZ:      defaults.MaxCalmZ,
		TailLen:       minSegment,
	}
	if cfg == nil {
		return out
	}
	if cfg.Enabled != nil {
		enabledVal := *cfg.Enabled
		out.Enabled = &enabledVal
	}
	if cfg.TTL > 0 {
		out.TTL = cfg.TTL
	}
	if cfg.MADMultiplier > 0 {
		out.MADMultiplier = cfg.MADMultiplier
	}
	if cfg.MaxCalmZ > 0 {
		out.MaxCalmZ = cfg.MaxCalmZ
	}
	if cfg.TailLen > 0 {
		out.TailLen = cfg.TailLen
	}
	return out
}

func validateCalmSeriesGateConfig(cfg *CalmSeriesGateConfig) error {
	if cfg == nil {
		return nil
	}
	if cfg.TTL < 0 {
		return fmt.Errorf("calm_series_gate.ttl must be >= 0, got %d", cfg.TTL)
	}
	if math.IsNaN(cfg.MADMultiplier) || math.IsInf(cfg.MADMultiplier, 0) || cfg.MADMultiplier < 0 {
		return errors.New("calm_series_gate.mad_multiplier must be finite and >= 0")
	}
	if math.IsNaN(cfg.MaxCalmZ) || math.IsInf(cfg.MaxCalmZ, 0) || cfg.MaxCalmZ < 0 {
		return errors.New("calm_series_gate.max_calm_z must be finite and >= 0")
	}
	if cfg.TailLen < 0 {
		return fmt.Errorf("calm_series_gate.tail_len must be >= 0, got %d", cfg.TailLen)
	}
	return nil
}

type calmSleepBounds struct {
	low  float64
	high float64
	ttl  int
	mode calmSleepMode
}

type calmSleepEntry struct {
	ref           observer.SeriesRef
	low           float64
	high          float64
	lastCheckedTS int64
	sleepPoints   int
	ttl           int
	mode          calmSleepMode
	wakeReason    calmWakeReason
}

type calmGateTelemetrySnapshot struct {
	sleepingSeries int64
	skippedUpdates uint64
	entriesConst   uint64
	entriesRelBox  uint64
	entriesMAD     uint64
	wakeupsBound   uint64
	wakeupsTTL     uint64
}

// CalmSeriesGate hibernates calm STABLE ScanMW series inside confidence bounds.
type CalmSeriesGate struct {
	enabled           bool
	ttl               int
	madMultiplier     float64
	maxCalmZ          float64
	tailLen           int
	minRelativeChange float64

	sleeping map[observer.SeriesRef]int
	entries  []calmSleepEntry

	sleepingGauge  atomic.Int64
	skippedUpdates atomic.Uint64
	entriesConst   atomic.Uint64
	entriesRelBox  atomic.Uint64
	entriesMAD     atomic.Uint64
	wakeupsBound   atomic.Uint64
	wakeupsTTL     atomic.Uint64
}

// NewCalmSeriesGate constructs a CalmSeriesGate for STABLE ScanMW detection.
func NewCalmSeriesGate(cfg *CalmSeriesGateConfig, minRelativeChange float64, minSegment int) *CalmSeriesGate {
	norm := normalizeCalmSeriesGateConfig(cfg, minSegment)
	if minRelativeChange < 0 || math.IsNaN(minRelativeChange) || math.IsInf(minRelativeChange, 0) {
		minRelativeChange = 0
	}
	return &CalmSeriesGate{
		enabled:           norm.isEnabled(),
		ttl:               norm.TTL,
		madMultiplier:     norm.MADMultiplier,
		maxCalmZ:          norm.MaxCalmZ,
		tailLen:           norm.TailLen,
		minRelativeChange: minRelativeChange,
		sleeping:          make(map[observer.SeriesRef]int),
	}
}

// IsEnabled reports whether CalmSeriesGate is active.
func (gate *CalmSeriesGate) IsEnabled() bool {
	return gate != nil && gate.enabled
}

// IsSleeping reports whether ref is currently hibernating.
func (gate *CalmSeriesGate) IsSleeping(ref observer.SeriesRef) bool {
	if gate == nil || !gate.enabled {
		return false
	}
	_, ok := gate.sleeping[ref]
	return ok
}

// computeBounds evaluates the 3-tier sleep rules on a non-firing ScanMW window.
func (gate *CalmSeriesGate) computeBounds(sorted []scanIndexedValue, rawValues []float64, bestZAbs float64) (calmSleepBounds, bool) {
	if gate == nil || !gate.enabled || len(sorted) == 0 {
		return calmSleepBounds{}, false
	}
	winMin := sorted[0].value
	winMax := sorted[len(sorted)-1].value
	if math.IsNaN(winMin) || math.IsNaN(winMax) || math.IsInf(winMin, 0) || math.IsInf(winMax, 0) {
		return calmSleepBounds{}, false
	}

	// Tier 1: exact constant window needs no TTL.
	if winMin == winMax {
		return calmSleepBounds{
			low:  winMin,
			high: winMax,
			ttl:  0,
			mode: calmConst,
		}, true
	}

	// Tier 2: window spread below min_relative_change cannot emit an anomaly.
	if gate.minRelativeChange > 0 && (winMin > 0 || winMax < 0) {
		absMin, absMax, sign := winMin, winMax, 1.0
		if winMax < 0 {
			absMin, absMax, sign = -winMax, -winMin, -1.0
		}
		factor := (1.0 + gate.minRelativeChange) * (1.0 - calmGateRelBoxEpsilon)
		if absMax < absMin*factor {
			center := math.Sqrt(absMin) * math.Sqrt(absMax)
			scale := math.Sqrt(factor)
			low, high := center/scale, center*scale
			if sign < 0 {
				low, high = -high, -low
			}
			return calmSleepBounds{low: low, high: high, ttl: 0, mode: calmRelBox}, true
		}
	}

	// Tier 3: calm MAD z-score bounds with tail check and bounded TTL.
	if math.IsNaN(bestZAbs) || bestZAbs > gate.maxCalmZ {
		return calmSleepBounds{}, false
	}
	med, mad := medianAndMADFromSorted(sorted)
	denom := mad
	if denom < calmGateMADFloor {
		denom = math.Max(math.Abs(med)*calmGateRelativeFloor, calmGateScaleFloor)
	}
	half := gate.madMultiplier * denom
	low := med - half
	high := med + half

	tailLen := gate.tailLen
	if tailLen <= 0 || tailLen > len(rawValues) {
		tailLen = len(rawValues)
	}
	tailStart := len(rawValues) - tailLen
	for _, val := range rawValues[tailStart:] {
		if val < low || val > high || math.IsNaN(val) {
			return calmSleepBounds{}, false
		}
	}

	return calmSleepBounds{
		low:  low,
		high: high,
		ttl:  gate.ttl,
		mode: calmMAD,
	}, true
}

// PutToSleep places ref into hibernation with the given bounds starting after atTimestamp.
func (gate *CalmSeriesGate) PutToSleep(ref observer.SeriesRef, bounds calmSleepBounds, atTimestamp int64) {
	if gate == nil || !gate.enabled || bounds.mode == calmModeNone {
		return
	}
	if idx, exists := gate.sleeping[ref]; exists {
		gate.entries[idx] = calmSleepEntry{
			ref:           ref,
			low:           bounds.low,
			high:          bounds.high,
			lastCheckedTS: atTimestamp,
			ttl:           bounds.ttl,
			mode:          bounds.mode,
		}
	} else {
		idx = len(gate.entries)
		gate.entries = append(gate.entries, calmSleepEntry{
			ref:           ref,
			low:           bounds.low,
			high:          bounds.high,
			lastCheckedTS: atTimestamp,
			ttl:           bounds.ttl,
			mode:          bounds.mode,
		})
		gate.sleeping[ref] = idx
	}
	gate.recordEntry(bounds.mode)
	gate.sleepingGauge.Store(int64(len(gate.entries)))
}

// Wake removes ref from hibernation if present.
func (gate *CalmSeriesGate) Wake(ref observer.SeriesRef) {
	if gate == nil || len(gate.entries) == 0 {
		return
	}
	idx, exists := gate.sleeping[ref]
	if !exists {
		return
	}
	gate.removeAtIndex(idx)
}

// RemoveSeries drops evicted series from hibernation.
func (gate *CalmSeriesGate) RemoveSeries(refs []observer.SeriesRef) {
	if gate == nil || len(gate.entries) == 0 {
		return
	}
	for _, ref := range refs {
		if idx, exists := gate.sleeping[ref]; exists {
			gate.removeAtIndex(idx)
		}
	}
}

// Reset clears all hibernating series while preserving gate configuration.
func (gate *CalmSeriesGate) Reset() {
	if gate == nil {
		return
	}
	clear(gate.sleeping)
	gate.entries = gate.entries[:0]
	gate.sleepingGauge.Store(0)
	gate.skippedUpdates.Store(0)
	gate.entriesConst.Store(0)
	gate.entriesRelBox.Store(0)
	gate.entriesMAD.Store(0)
	gate.wakeupsBound.Store(0)
	gate.wakeupsTTL.Store(0)
}

// CheckSleeping advances sleep checks up to dataTime and wakes series that breach bounds or TTL.
func (gate *CalmSeriesGate) CheckSleeping(storage observer.StorageReader, dataTime int64) {
	if gate == nil || !gate.enabled || len(gate.entries) == 0 {
		return
	}
	if checker, ok := storage.(calmBoundsChecker); ok {
		wokeCount := checker.CheckCalmBounds(gate.entries, dataTime)
		if wokeCount == 0 {
			gate.skippedUpdates.Add(uint64(len(gate.entries)))
			return
		}
		for idx := 0; idx < len(gate.entries); {
			reason := gate.entries[idx].wakeReason
			if reason != calmWakeNone {
				gate.recordWakeup(reason)
				gate.removeAtIndex(idx)
				continue
			}
			gate.skippedUpdates.Add(1)
			idx++
		}
		return
	}
	for idx := 0; idx < len(gate.entries); {
		entry := &gate.entries[idx]
		woke := false
		ok := storage.ForEachPoint(entry.ref, entry.lastCheckedTS, dataTime, func(_ *observer.Series, pt observer.Point) {
			if woke {
				return
			}
			entry.lastCheckedTS = pt.Timestamp
			entry.sleepPoints++
			if pt.Value < entry.low || pt.Value > entry.high || math.IsNaN(pt.Value) {
				entry.wakeReason = calmWakeBound
				woke = true
				return
			}
			if entry.ttl > 0 && entry.sleepPoints >= entry.ttl {
				entry.wakeReason = calmWakeTTL
				woke = true
				return
			}
		})
		if !ok {
			gate.removeAtIndex(idx)
			continue
		}
		if woke {
			gate.recordWakeup(entry.wakeReason)
			gate.removeAtIndex(idx)
			continue
		}
		gate.skippedUpdates.Add(1)
		idx++
	}
}

func (gate *CalmSeriesGate) removeAtIndex(idx int) {
	ref := gate.entries[idx].ref
	lastIdx := len(gate.entries) - 1
	if idx != lastIdx {
		moved := gate.entries[lastIdx]
		gate.entries[idx] = moved
		gate.sleeping[moved.ref] = idx
	}
	gate.entries = gate.entries[:lastIdx]
	delete(gate.sleeping, ref)
	gate.sleepingGauge.Store(int64(len(gate.entries)))
}

func (gate *CalmSeriesGate) recordEntry(mode calmSleepMode) {
	switch mode {
	case calmConst:
		gate.entriesConst.Add(1)
	case calmRelBox:
		gate.entriesRelBox.Add(1)
	case calmMAD:
		gate.entriesMAD.Add(1)
	}
}

func (gate *CalmSeriesGate) recordWakeup(reason calmWakeReason) {
	switch reason {
	case calmWakeBound:
		gate.wakeupsBound.Add(1)
	case calmWakeTTL:
		gate.wakeupsTTL.Add(1)
	}
}

func (gate *CalmSeriesGate) drainTelemetry() calmGateTelemetrySnapshot {
	if gate == nil {
		return calmGateTelemetrySnapshot{}
	}
	return calmGateTelemetrySnapshot{
		sleepingSeries: gate.sleepingGauge.Load(),
		skippedUpdates: gate.skippedUpdates.Swap(0),
		entriesConst:   gate.entriesConst.Swap(0),
		entriesRelBox:  gate.entriesRelBox.Swap(0),
		entriesMAD:     gate.entriesMAD.Swap(0),
		wakeupsBound:   gate.wakeupsBound.Swap(0),
		wakeupsTTL:     gate.wakeupsTTL.Swap(0),
	}
}

// medianAndMADFromSorted computes exact median and MAD in O(n/2) from an already-sorted slice.
func medianAndMADFromSorted(sorted []scanIndexedValue) (float64, float64) {
	count := len(sorted)
	if count == 0 {
		return 0, 0
	}
	if count == 1 {
		return sorted[0].value, 0
	}

	mid := count / 2
	if count%2 == 1 {
		med := sorted[mid].value
		left := mid - 1
		right := mid + 1
		var picked float64
		for step := 1; step <= mid; step++ {
			if left >= 0 && (right >= count || (med-sorted[left].value) <= (sorted[right].value-med)) {
				picked = med - sorted[left].value
				left--
			} else {
				picked = sorted[right].value - med
				right++
			}
		}
		return med, picked
	}

	med := 0.5 * (sorted[mid-1].value + sorted[mid].value)
	left := mid - 1
	right := mid
	var prevDev, currDev float64
	for step := 0; step <= mid; step++ {
		prevDev = currDev
		if left >= 0 && (right >= count || (med-sorted[left].value) <= (sorted[right].value-med)) {
			currDev = med - sorted[left].value
			left--
		} else {
			currDev = sorted[right].value - med
			right++
		}
	}
	return med, 0.5 * (prevDev + currDev)
}
