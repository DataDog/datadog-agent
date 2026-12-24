// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package report

import (
	"math"
	"time"

	"github.com/DataDog/datadog-agent/pkg/networkdevice/profile/profiledefinition"
	"github.com/DataDog/datadog-agent/pkg/util/log"

	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/snmp/internal/valuestore"
)

const (
	// uint32WrapPeriod is the wrap period of an unsigned 32-bit counter (2^32).
	uint32WrapPeriod = 4294967296.0
	// rolloverWrapBaseToleranceSteps is the minimum tolerance (in comparisonTolerance units) when
	// validating a candidate 2^32 rollover against secondary progression or observed rate.
	rolloverWrapBaseToleranceSteps = 10.0
	// rolloverAdvanceBaseToleranceSteps is the minimum tolerance (in comparisonTolerance units)
	// when validating that primary advanced plausibly during a secondary counter reset.
	rolloverAdvanceBaseToleranceSteps = 5.0
	// rolloverDriftFraction is the relative clock/rate drift tolerance (10%) for longer intervals.
	rolloverDriftFraction = 0.1
	// maxSecondaryOnlySuppressionPolls bounds how many consecutive secondary-only polls suppress a
	// known-behind secondary before falling back to emitting it.
	maxSecondaryOnlySuppressionPolls = 3
)

type selectionStateKey struct {
	metricName string
	rowIndex   string
}

type secondaryCandidateBaseline struct {
	lastValue         float64
	hasValueAtPrimary bool
	valueAtPrimary    float64
}

type rolloverState struct {
	hasLastPrimary          bool
	lastPrimary             float64
	lastPrimaryAt           time.Time
	hasObservedRate         bool
	observedRatePerSec      float64
	secondaries             map[int]secondaryCandidateBaseline
	pendingSecondaryReset   bool
	consecutiveSecOnlyPolls int
	offset                  float64
	lastUpdated             time.Time
}

// MetricSelectionState holds stateful multi-OID selection state across check runs for a device.
type MetricSelectionState struct {
	rollover map[selectionStateKey]*rolloverState
}

// NewMetricSelectionState returns a new MetricSelectionState.
func NewMetricSelectionState() *MetricSelectionState {
	return &MetricSelectionState{
		rollover: make(map[selectionStateKey]*rolloverState),
	}
}

func (s *MetricSelectionState) getOrCreateRolloverState(key selectionStateKey) *rolloverState {
	if s == nil {
		return nil
	}
	if s.rollover == nil {
		s.rollover = make(map[selectionStateKey]*rolloverState)
	}
	st, ok := s.rollover[key]
	if !ok {
		st = &rolloverState{}
		s.rollover[key] = st
	}
	return st
}

// RemoveExpiredRowStates prunes table-row rollover states (non-empty rowIndex) that have not been
// updated since expireBefore. Scalar states (empty rowIndex) are retained across transient outages.
func (s *MetricSelectionState) RemoveExpiredRowStates(expireBefore time.Time) {
	if s == nil {
		return
	}
	for k, st := range s.rollover {
		if k.rowIndex != "" && st.lastUpdated.Before(expireBefore) {
			delete(s.rollover, k)
		}
	}
}

func effectiveCandidateSymbol(parent profiledefinition.SymbolConfig, candidate profiledefinition.SymbolConfig) profiledefinition.SymbolConfig {
	effective := candidate
	effective.Name = parent.Name
	effective.Candidates = nil
	effective.SelectionStrategy = ""
	if effective.MetricType == "" {
		effective.MetricType = parent.MetricType
	}
	return effective
}

func candidateScale(candidate profiledefinition.SymbolConfig) float64 {
	if candidate.ScaleFactor == 0 {
		return 1.0
	}
	return candidate.ScaleFactor
}

func effectiveForcedType(effectiveSym profiledefinition.SymbolConfig, metricForcedType profiledefinition.ProfileMetricType) profiledefinition.ProfileMetricType {
	if effectiveSym.MetricType != "" {
		return effectiveSym.MetricType
	}
	return metricForcedType
}

func isValidCandidateForFirstAvailable(
	val valuestore.ResultValue,
	effectiveSym profiledefinition.SymbolConfig,
	metricForcedType profiledefinition.ProfileMetricType,
	options profiledefinition.MetricsConfigOption,
) bool {
	if effectiveForcedType(effectiveSym, metricForcedType) == profiledefinition.ProfileMetricTypeFlagStream {
		strValue, err := val.ToString()
		if err != nil {
			log.Debugf("candidate OID %s for metric %q: failed to convert flag_stream value (%#v) to string: %v", effectiveSym.OID, effectiveSym.Name, val.Value, err)
			return false
		}
		if _, err := getFlagStreamValue(options.Placement, strValue); err != nil {
			log.Debugf("candidate OID %s for metric %q: failed to get flag_stream value: %v", effectiveSym.OID, effectiveSym.Name, err)
			return false
		}
		return true
	}
	floatVal, err := val.ToFloat64()
	if err != nil {
		log.Debugf("candidate OID %s for metric %q: failed to convert value (%#v) to float64: %v", effectiveSym.OID, effectiveSym.Name, val.Value, err)
		return false
	}
	if math.IsNaN(floatVal) || math.IsInf(floatVal, 0) {
		log.Debugf("candidate OID %s for metric %q: ignoring non-finite value %v", effectiveSym.OID, effectiveSym.Name, floatVal)
		return false
	}
	if effectiveSym.ScaleFactor != 0 {
		scaled := floatVal * effectiveSym.ScaleFactor
		if math.IsNaN(scaled) || math.IsInf(scaled, 0) {
			log.Debugf("candidate OID %s for metric %q: ignoring non-finite scaled value %v", effectiveSym.OID, effectiveSym.Name, scaled)
			return false
		}
	}
	return true
}

func readScaledFloat(val valuestore.ResultValue, candidate profiledefinition.SymbolConfig, metricName string, requireNonNegative bool) (float64, bool) {
	floatVal, err := val.ToFloat64()
	if err != nil {
		log.Debugf("candidate OID %s for metric %q: failed to convert value (%#v) to float64: %v", candidate.OID, metricName, val.Value, err)
		return 0, false
	}
	if math.IsNaN(floatVal) || math.IsInf(floatVal, 0) {
		log.Debugf("candidate OID %s for metric %q: ignoring non-finite value %v", candidate.OID, metricName, floatVal)
		return 0, false
	}
	if requireNonNegative && floatVal < 0 {
		log.Debugf("candidate OID %s for metric %q: ignoring negative value %v", candidate.OID, metricName, floatVal)
		return 0, false
	}
	scaled := floatVal * candidateScale(candidate)
	if math.IsNaN(scaled) || math.IsInf(scaled, 0) {
		log.Debugf("candidate OID %s for metric %q: ignoring overflowed scaled value %v", candidate.OID, metricName, scaled)
		return 0, false
	}
	if requireNonNegative && scaled < 0 {
		log.Debugf("candidate OID %s for metric %q: ignoring negative scaled value %v", candidate.OID, metricName, scaled)
		return 0, false
	}
	return scaled, true
}

// selectCandidate picks one candidate value and effective SymbolConfig according to parent.EffectiveSelectionStrategy().
// valuesByIndex maps candidate index (0..len(parent.Candidates)-1) to its processed ResultValue for the current metric/row.
func selectCandidate(
	parent profiledefinition.SymbolConfig,
	metricForcedType profiledefinition.ProfileMetricType,
	options profiledefinition.MetricsConfigOption,
	valuesByIndex map[int]valuestore.ResultValue,
	selectionState *MetricSelectionState,
	stateKey selectionStateKey,
	now time.Time,
) (valuestore.ResultValue, profiledefinition.SymbolConfig, bool) {
	if len(parent.Candidates) == 0 || len(valuesByIndex) == 0 {
		return valuestore.ResultValue{}, profiledefinition.SymbolConfig{}, false
	}

	switch parent.EffectiveSelectionStrategy() {
	case profiledefinition.MetricSelectionStrategyFirstAvailable:
		return selectFirstAvailable(parent, metricForcedType, options, valuesByIndex)
	case profiledefinition.MetricSelectionStrategyMax:
		return selectMax(parent, valuesByIndex)
	case profiledefinition.MetricSelectionStrategyRolloverSafe:
		var st *rolloverState
		if selectionState != nil {
			st = selectionState.getOrCreateRolloverState(stateKey)
		}
		return selectRolloverSafe(parent, valuesByIndex, st, now)
	default:
		log.Debugf("metric %q: unsupported selection_strategy %q", parent.Name, parent.SelectionStrategy)
		return valuestore.ResultValue{}, profiledefinition.SymbolConfig{}, false
	}
}

func selectFirstAvailable(
	parent profiledefinition.SymbolConfig,
	metricForcedType profiledefinition.ProfileMetricType,
	options profiledefinition.MetricsConfigOption,
	valuesByIndex map[int]valuestore.ResultValue,
) (valuestore.ResultValue, profiledefinition.SymbolConfig, bool) {
	for i, candidate := range parent.Candidates {
		val, ok := valuesByIndex[i]
		if !ok {
			continue
		}
		effectiveSym := effectiveCandidateSymbol(parent, candidate)
		if isValidCandidateForFirstAvailable(val, effectiveSym, metricForcedType, options) {
			return val, effectiveSym, true
		}
	}
	return valuestore.ResultValue{}, profiledefinition.SymbolConfig{}, false
}

func selectMax(
	parent profiledefinition.SymbolConfig,
	valuesByIndex map[int]valuestore.ResultValue,
) (valuestore.ResultValue, profiledefinition.SymbolConfig, bool) {
	var bestVal valuestore.ResultValue
	var bestSym profiledefinition.SymbolConfig
	var bestScaled float64
	found := false

	for i, candidate := range parent.Candidates {
		val, ok := valuesByIndex[i]
		if !ok {
			continue
		}
		scaled, valid := readScaledFloat(val, candidate, parent.Name, false)
		if !valid {
			continue
		}
		if !found || scaled > bestScaled {
			found = true
			bestScaled = scaled
			bestVal = val
			bestSym = effectiveCandidateSymbol(parent, candidate)
		}
	}
	if !found {
		return valuestore.ResultValue{}, profiledefinition.SymbolConfig{}, false
	}
	return bestVal, bestSym, true
}

func hasSecondaryReset(state *rolloverState, validSecondaries map[int]float64) bool {
	if state == nil {
		return false
	}
	if state.pendingSecondaryReset {
		return true
	}
	for idx, val := range validSecondaries {
		if prev, ok := state.secondaries[idx]; ok && val < prev.lastValue {
			return true
		}
	}
	return false
}

func secondaryDeltaForWrap(state *rolloverState, validSecondaries map[int]float64, bestSecIdx int, candidateCount int) (float64, bool) {
	if state == nil || len(validSecondaries) == 0 {
		return 0, false
	}
	if bestVal, ok := validSecondaries[bestSecIdx]; ok {
		if prev, hasPrev := state.secondaries[bestSecIdx]; hasPrev && prev.hasValueAtPrimary {
			return bestVal - prev.valueAtPrimary, true
		}
	}
	for idx := 1; idx < candidateCount; idx++ {
		if idx == bestSecIdx {
			continue
		}
		val, ok := validSecondaries[idx]
		if !ok {
			continue
		}
		if prev, hasPrev := state.secondaries[idx]; hasPrev && prev.hasValueAtPrimary {
			return val - prev.valueAtPrimary, true
		}
	}
	return 0, false
}

func isPlausiblePrimaryWrap(
	state *rolloverState,
	primary float64,
	wrapPeriod float64,
	validSecondaries map[int]float64,
	bestSecIdx int,
	candidateCount int,
	comparisonTolerance float64,
	now time.Time,
) bool {
	if state == nil || !state.hasLastPrimary {
		return false
	}
	if hasSecondaryReset(state, validSecondaries) {
		return false
	}
	wrapDelta := (wrapPeriod - state.lastPrimary) + primary
	if wrapDelta < 0 {
		return false
	}

	// Prefer validating wrapDelta directly against progression of the same secondary candidate
	// seen on the last primary poll; this is unit-agnostic and immune to wall-clock jitter.
	if secondaryDelta, ok := secondaryDeltaForWrap(state, validSecondaries, bestSecIdx, candidateCount); ok {
		if secondaryDelta < 0 {
			return false
		}
		tolerance := math.Max(rolloverWrapBaseToleranceSteps*comparisonTolerance, secondaryDelta*rolloverDriftFraction)
		return math.Abs(wrapDelta-secondaryDelta) <= tolerance
	}

	// Fall back to observed primary tick rate when no matching secondary baseline exists.
	if state.hasObservedRate && !state.lastPrimaryAt.IsZero() {
		elapsed := now.Sub(state.lastPrimaryAt).Seconds()
		if elapsed <= 0 {
			return false
		}
		expectedDelta := state.observedRatePerSec * elapsed
		tolerance := math.Max(rolloverWrapBaseToleranceSteps*comparisonTolerance, expectedDelta*rolloverDriftFraction)
		return math.Abs(wrapDelta-expectedDelta) <= tolerance
	}

	return false
}

func effectivePrimaryValue(
	primary float64,
	wrapPeriod float64,
	bestSecScaled float64,
	bestSecIdx int,
	validSecondaries map[int]float64,
	candidateCount int,
	comparisonTolerance float64,
	state *rolloverState,
	now time.Time,
) (effective float64, nextOffset float64, primaryDelta float64, resetDetected bool) {
	if state == nil {
		return primary, 0, 0, false
	}
	if !state.hasLastPrimary {
		return primary, state.offset, 0, false
	}
	if primary >= state.lastPrimary {
		advance := primary - state.lastPrimary
		if state.offset > 0 && hasSecondaryReset(state, validSecondaries) {
			if state.hasObservedRate && !state.lastPrimaryAt.IsZero() {
				elapsed := now.Sub(state.lastPrimaryAt).Seconds()
				if elapsed > 0 {
					expectedAdvance := state.observedRatePerSec * elapsed
					tolerance := math.Max(rolloverAdvanceBaseToleranceSteps*comparisonTolerance, expectedAdvance*rolloverDriftFraction)
					if math.Abs(advance-expectedAdvance) > tolerance {
						// Secondary reset and primary advance diverges from observed rate:
						// treat as a real reset/reboot (e.g. shortly after a 2^32 wrap).
						return primary, 0, 0, true
					}
					return state.offset + primary, state.offset, advance, false
				}
			}
			// Without prior rate history (or non-positive elapsed time), a real reset brings
			// primary and secondary back into agreement near zero, whereas a secondary-only
			// restart leaves primary far ahead of the freshly restarted secondary.
			if len(validSecondaries) > 0 && math.Abs(primary-bestSecScaled) <= 2*comparisonTolerance {
				return primary, 0, 0, true
			}
		}
		return state.offset + primary, state.offset, advance, false
	}
	if isPlausiblePrimaryWrap(state, primary, wrapPeriod, validSecondaries, bestSecIdx, candidateCount, comparisonTolerance, now) {
		nextOffset := state.offset + wrapPeriod
		wrapDelta := (wrapPeriod - state.lastPrimary) + primary
		return nextOffset + primary, nextOffset, wrapDelta, false
	}
	// Primary dropped and did not match a plausible 2^32 rollover: treat as a real reset/reboot.
	return primary, 0, 0, true
}

func recordSecondariesAtPrimary(state *rolloverState, validSecondaries map[int]float64) {
	if state == nil {
		return
	}
	if len(validSecondaries) > 0 && state.secondaries == nil {
		state.secondaries = make(map[int]secondaryCandidateBaseline, len(validSecondaries))
	}
	for idx, prev := range state.secondaries {
		if _, present := validSecondaries[idx]; !present {
			prev.hasValueAtPrimary = false
			state.secondaries[idx] = prev
		}
	}
	for idx, val := range validSecondaries {
		state.secondaries[idx] = secondaryCandidateBaseline{
			lastValue:         val,
			hasValueAtPrimary: true,
			valueAtPrimary:    val,
		}
	}
}

func recordSecondariesWithoutPrimary(state *rolloverState, validSecondaries map[int]float64) {
	if state == nil || len(validSecondaries) == 0 {
		return
	}
	if state.secondaries == nil {
		state.secondaries = make(map[int]secondaryCandidateBaseline, len(validSecondaries))
	}
	for idx, val := range validSecondaries {
		prev, ok := state.secondaries[idx]
		if ok && val < prev.lastValue {
			state.pendingSecondaryReset = true
		}
		prev.lastValue = val
		state.secondaries[idx] = prev
	}
}

func updateObservedRate(state *rolloverState, primaryDelta float64, resetDetected bool, now time.Time) {
	if state == nil || resetDetected || primaryDelta <= 0 || !state.hasLastPrimary || state.lastPrimaryAt.IsZero() {
		return
	}
	elapsed := now.Sub(state.lastPrimaryAt).Seconds()
	if elapsed <= 0 {
		return
	}
	state.observedRatePerSec = primaryDelta / elapsed
	state.hasObservedRate = true
}

func selectRolloverSafe(
	parent profiledefinition.SymbolConfig,
	valuesByIndex map[int]valuestore.ResultValue,
	state *rolloverState,
	now time.Time,
) (valuestore.ResultValue, profiledefinition.SymbolConfig, bool) {
	if len(parent.Candidates) < 2 {
		return valuestore.ResultValue{}, profiledefinition.SymbolConfig{}, false
	}

	primaryCandidate := parent.Candidates[0]
	primaryScale := candidateScale(primaryCandidate)
	wrapPeriod := uint32WrapPeriod * primaryScale

	var primaryVal valuestore.ResultValue
	primaryScaled, hasPrimary := 0.0, false
	if val, ok := valuesByIndex[0]; ok {
		if scaled, valid := readScaledFloat(val, primaryCandidate, parent.Name, true); valid {
			primaryVal = val
			primaryScaled = scaled
			hasPrimary = true
		}
	}

	var bestSecVal valuestore.ResultValue
	var bestSecCandidate profiledefinition.SymbolConfig
	bestSecIdx := -1
	bestSecScaled, hasSecondary := 0.0, false
	maxConfiguredSecScale := 0.0
	validSecondaries := make(map[int]float64)
	for i := 1; i < len(parent.Candidates); i++ {
		cand := parent.Candidates[i]
		scale := candidateScale(cand)
		if scale > maxConfiguredSecScale {
			maxConfiguredSecScale = scale
		}
		val, ok := valuesByIndex[i]
		if !ok {
			continue
		}
		scaled, valid := readScaledFloat(val, cand, parent.Name, true)
		if !valid {
			continue
		}
		validSecondaries[i] = scaled
		if !hasSecondary || scaled > bestSecScaled {
			hasSecondary = true
			bestSecIdx = i
			bestSecScaled = scaled
			bestSecVal = val
			bestSecCandidate = cand
		}
	}

	secondaryScale := maxConfiguredSecScale
	if hasSecondary {
		secondaryScale = candidateScale(bestSecCandidate)
	}
	comparisonTolerance := math.Max(primaryScale, secondaryScale)

	if hasPrimary && hasSecondary {
		effectivePrimary, nextOffset, primaryDelta, resetDetected := effectivePrimaryValue(
			primaryScaled, wrapPeriod, bestSecScaled, bestSecIdx, validSecondaries, len(parent.Candidates), comparisonTolerance, state, now,
		)
		if bestSecScaled > effectivePrimary+comparisonTolerance {
			if state != nil {
				updateObservedRate(state, primaryDelta, resetDetected, now)
				state.offset = bestSecScaled - primaryScaled
				state.lastPrimary = primaryScaled
				state.hasLastPrimary = true
				state.lastPrimaryAt = now
				recordSecondariesAtPrimary(state, validSecondaries)
				state.pendingSecondaryReset = false
				state.consecutiveSecOnlyPolls = 0
				state.lastUpdated = now
			}
			effSym := effectiveCandidateSymbol(parent, bestSecCandidate)
			effSym.ScaleFactor = 0 // Value is already scaled.
			return valuestore.ResultValue{Value: bestSecScaled, SubmissionType: bestSecVal.SubmissionType}, effSym, true
		}
		if state != nil {
			updateObservedRate(state, primaryDelta, resetDetected, now)
			state.offset = nextOffset
			state.lastPrimary = primaryScaled
			state.hasLastPrimary = true
			state.lastPrimaryAt = now
			recordSecondariesAtPrimary(state, validSecondaries)
			state.pendingSecondaryReset = false
			state.consecutiveSecOnlyPolls = 0
			state.lastUpdated = now
		}
		effSym := effectiveCandidateSymbol(parent, primaryCandidate)
		effSym.ScaleFactor = 0 // Value is already scaled.
		return valuestore.ResultValue{Value: effectivePrimary, SubmissionType: primaryVal.SubmissionType}, effSym, true
	}

	if hasPrimary {
		effectivePrimary, nextOffset, primaryDelta, resetDetected := effectivePrimaryValue(
			primaryScaled, wrapPeriod, 0, -1, nil, len(parent.Candidates), comparisonTolerance, state, now,
		)
		if state != nil {
			updateObservedRate(state, primaryDelta, resetDetected, now)
			state.offset = nextOffset
			state.lastPrimary = primaryScaled
			state.hasLastPrimary = true
			state.lastPrimaryAt = now
			recordSecondariesAtPrimary(state, nil)
			state.pendingSecondaryReset = false
			state.consecutiveSecOnlyPolls = 0
			state.lastUpdated = now
		}
		effSym := effectiveCandidateSymbol(parent, primaryCandidate)
		effSym.ScaleFactor = 0 // Value is already scaled.
		return valuestore.ResultValue{Value: effectivePrimary, SubmissionType: primaryVal.SubmissionType}, effSym, true
	}

	if hasSecondary {
		if state != nil {
			recordSecondariesWithoutPrimary(state, validSecondaries)
			state.lastUpdated = now
			if state.hasLastPrimary &&
				bestSecScaled < state.offset+state.lastPrimary-comparisonTolerance {
				if state.consecutiveSecOnlyPolls < maxSecondaryOnlySuppressionPolls {
					state.consecutiveSecOnlyPolls++
					return valuestore.ResultValue{}, profiledefinition.SymbolConfig{}, false
				}
				// Sustained missing primary: fall back to emitting secondary while retaining
				// primary rollover/reset history so continuity restores if primary returns.
			} else {
				state.consecutiveSecOnlyPolls = 0
			}
		}
		effSym := effectiveCandidateSymbol(parent, bestSecCandidate)
		effSym.ScaleFactor = 0 // Value is already scaled.
		return valuestore.ResultValue{Value: bestSecScaled, SubmissionType: bestSecVal.SubmissionType}, effSym, true
	}

	return valuestore.ResultValue{}, profiledefinition.SymbolConfig{}, false
}
