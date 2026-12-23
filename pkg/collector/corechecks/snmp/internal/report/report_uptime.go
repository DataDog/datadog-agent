// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package report

import (
	"math"
	"time"

	"github.com/DataDog/datadog-agent/pkg/networkdevice/profile/profiledefinition"
	"github.com/DataDog/datadog-agent/pkg/networkdevice/utils"
	"github.com/DataDog/datadog-agent/pkg/util/log"

	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/snmp/internal/checkconfig"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/snmp/internal/valuestore"
)

const (
	// snmpEngineTimeScaleFactor converts snmpEngineTime (seconds) to centiseconds to match sysUpTime.
	snmpEngineTimeScaleFactor = 100.0
	// uptimeComparisonToleranceCS is the 1-second tolerance (in centiseconds) within which sysUpTime
	// is preferred over snmpEngineTime to preserve centisecond precision on unwrapped devices.
	uptimeComparisonToleranceCS = 100.0
	// sysUpTimeWrapPeriodCS is the 32-bit TimeTicks wrap period (2^32 centiseconds, ~497.1 days).
	sysUpTimeWrapPeriodCS = 4294967296.0
	// sysUpTimeWrapBaseToleranceCS is the minimum tolerance (10 seconds in centiseconds) when
	// validating a candidate 2^32 rollover against wall-clock elapsed time.
	sysUpTimeWrapBaseToleranceCS = 1000.0
	// sysUpTimeAdvanceBaseToleranceCS is the minimum tolerance (5 seconds in centiseconds) when
	// validating that sysUpTime advanced plausibly during an snmpEngineTime reset.
	sysUpTimeAdvanceBaseToleranceCS = 500.0
	// sysUpTimeWrapDriftFraction is the relative clock-drift tolerance (10%) for longer poll intervals.
	sysUpTimeWrapDriftFraction = 0.1
	// maxEngineOnlySuppressionPolls bounds how many consecutive engine-only polls suppress a
	// known-behind snmpEngineTime before clearing stale sysUpTime state and recovering.
	maxEngineOnlySuppressionPolls = 3
)

// UptimeState tracks per-device sysUpTime and snmpEngineTime progression plus the exact clock
// offset between them so uptime remains monotonic across an SNMP engine restart while real
// hardware reboots are still detected accurately even near the 2^32 TimeTicks boundary.
type UptimeState struct {
	hasLastSysUpTime           bool
	lastSysUpTimeCS            float64
	lastSysUpTimeAt            time.Time
	hasLastEngineTime          bool
	lastEngineTimeCS           float64
	pendingEngineReset         bool
	consecutiveEngineOnlyPolls int
	offsetCS                   float64
}

// NewUptimeState returns a new UptimeState.
func NewUptimeState() *UptimeState {
	return &UptimeState{}
}

func hasEngineReset(state *UptimeState, engineTimeCS float64, hasEngineTime bool) bool {
	if state == nil {
		return false
	}
	return state.pendingEngineReset || (hasEngineTime && state.hasLastEngineTime && engineTimeCS < state.lastEngineTimeCS)
}

func isPlausibleSysUpTimeWrap(state *UptimeState, sysUpTimeCS float64, engineTimeCS float64, hasEngineTime bool, now time.Time) bool {
	if state == nil || !state.hasLastSysUpTime || state.lastSysUpTimeAt.IsZero() {
		return false
	}
	// If both sysUpTime and snmpEngineTime dropped (including an engine reset seen on an
	// intervening engine-only poll), treat it as a real hardware reboot.
	if hasEngineReset(state, engineTimeCS, hasEngineTime) {
		return false
	}
	elapsedCS := now.Sub(state.lastSysUpTimeAt).Seconds() * 100.0
	if elapsedCS <= 0 {
		return false
	}
	wrapDeltaCS := (sysUpTimeWrapPeriodCS - state.lastSysUpTimeCS) + sysUpTimeCS
	toleranceCS := math.Max(sysUpTimeWrapBaseToleranceCS, elapsedCS*sysUpTimeWrapDriftFraction)
	return math.Abs(wrapDeltaCS-elapsedCS) <= toleranceCS
}

func effectiveSysUpTime(sysUpTimeCS float64, engineTimeCS float64, hasEngineTime bool, state *UptimeState, now time.Time) (effectiveCS float64, nextOffsetCS float64) {
	if state == nil {
		return sysUpTimeCS, 0
	}
	if !state.hasLastSysUpTime || sysUpTimeCS >= state.lastSysUpTimeCS {
		if state.offsetCS > 0 && hasEngineReset(state, engineTimeCS, hasEngineTime) &&
			state.hasLastSysUpTime && !state.lastSysUpTimeAt.IsZero() {
			elapsedCS := now.Sub(state.lastSysUpTimeAt).Seconds() * 100.0
			if elapsedCS > 0 {
				advanceCS := sysUpTimeCS - state.lastSysUpTimeCS
				toleranceCS := math.Max(sysUpTimeAdvanceBaseToleranceCS, elapsedCS*sysUpTimeWrapDriftFraction)
				if math.Abs(advanceCS-elapsedCS) > toleranceCS {
					// snmpEngineTime reset and sysUpTime did not advance in line with elapsed time:
					// treat as a real reboot (e.g., reboot shortly after a 2^32 wrap) rather than
					// an SNMP engine-only restart.
					return sysUpTimeCS, 0
				}
			}
		}
		return state.offsetCS + sysUpTimeCS, state.offsetCS
	}
	if isPlausibleSysUpTimeWrap(state, sysUpTimeCS, engineTimeCS, hasEngineTime, now) {
		nextOffset := state.offsetCS + sysUpTimeWrapPeriodCS
		return nextOffset + sysUpTimeCS, nextOffset
	}
	// sysUpTime dropped and did not match a plausible 2^32 rollover: treat as a real reboot.
	return sysUpTimeCS, 0
}

func readUptimeCandidate(values *valuestore.ResultValueStore, oid string, scaleFactor float64) (float64, bool) {
	if values == nil {
		return 0, false
	}
	rawVal, err := values.GetScalarValue(oid)
	if err != nil {
		return 0, false
	}
	floatVal, err := rawVal.ToFloat64()
	if err != nil {
		log.Debugf("uptime candidate OID %s: failed to convert value (%#v) to float64: %v", oid, rawVal.Value, err)
		return 0, false
	}
	if math.IsNaN(floatVal) || math.IsInf(floatVal, 0) || floatVal < 0 {
		log.Debugf("uptime candidate OID %s: ignoring invalid value %v", oid, floatVal)
		return 0, false
	}
	scaled := floatVal * scaleFactor
	if math.IsInf(scaled, 0) {
		log.Debugf("uptime candidate OID %s: ignoring overflowed scaled value %v", oid, scaled)
		return 0, false
	}
	return scaled, true
}

func selectBestUptime(values *valuestore.ResultValueStore, state *UptimeState, now time.Time) (float64, bool) {
	if values == nil {
		return 0, false
	}
	sysUpTimeCS, hasSysUpTime := readUptimeCandidate(values, checkconfig.SysUpTimeOID, 1)
	engineTimeCS, hasEngineTime := readUptimeCandidate(values, checkconfig.SnmpEngineTimeOID, snmpEngineTimeScaleFactor)

	if hasSysUpTime && hasEngineTime {
		effectiveCS, nextOffsetCS := effectiveSysUpTime(sysUpTimeCS, engineTimeCS, true, state, now)
		if engineTimeCS > effectiveCS+uptimeComparisonToleranceCS {
			if state != nil {
				state.offsetCS = engineTimeCS - sysUpTimeCS
				state.lastSysUpTimeCS = sysUpTimeCS
				state.hasLastSysUpTime = true
				state.lastSysUpTimeAt = now
				state.lastEngineTimeCS = engineTimeCS
				state.hasLastEngineTime = true
				state.pendingEngineReset = false
				state.consecutiveEngineOnlyPolls = 0
			}
			return engineTimeCS, true
		}
		if state != nil {
			state.offsetCS = nextOffsetCS
			state.lastSysUpTimeCS = sysUpTimeCS
			state.hasLastSysUpTime = true
			state.lastSysUpTimeAt = now
			state.lastEngineTimeCS = engineTimeCS
			state.hasLastEngineTime = true
			state.pendingEngineReset = false
			state.consecutiveEngineOnlyPolls = 0
		}
		return effectiveCS, true
	}
	if hasSysUpTime {
		effectiveCS, nextOffsetCS := effectiveSysUpTime(sysUpTimeCS, 0, false, state, now)
		if state != nil {
			state.offsetCS = nextOffsetCS
			state.lastSysUpTimeCS = sysUpTimeCS
			state.hasLastSysUpTime = true
			state.lastSysUpTimeAt = now
			state.hasLastEngineTime = false
			state.pendingEngineReset = false
			state.consecutiveEngineOnlyPolls = 0
		}
		return effectiveCS, true
	}
	if hasEngineTime {
		if state != nil {
			if state.hasLastEngineTime && engineTimeCS < state.lastEngineTimeCS {
				state.pendingEngineReset = true
			}
			state.lastEngineTimeCS = engineTimeCS
			state.hasLastEngineTime = true
			if state.hasLastSysUpTime && state.offsetCS > 0 &&
				engineTimeCS < state.offsetCS+state.lastSysUpTimeCS-uptimeComparisonToleranceCS {
				state.consecutiveEngineOnlyPolls++
				if state.consecutiveEngineOnlyPolls <= maxEngineOnlySuppressionPolls {
					return 0, false
				}
				// Sustained missing sysUpTime (e.g., OID became unavailable or pruned): clear
				// stale sysUpTime state and recover to engine-only reporting.
				state.hasLastSysUpTime = false
				state.lastSysUpTimeCS = 0
				state.lastSysUpTimeAt = time.Time{}
				state.offsetCS = 0
				state.pendingEngineReset = false
				state.consecutiveEngineOnlyPolls = 0
			} else {
				state.consecutiveEngineOnlyPolls = 0
			}
		}
		return engineTimeCS, true
	}
	return 0, false
}

func (ms *MetricSender) reportUptime(values *valuestore.ResultValueStore, tags []string) {
	if ms.uptimeState == nil {
		ms.uptimeState = NewUptimeState()
	}
	uptimeCS, ok := selectBestUptime(values, ms.uptimeState, TimeNow())
	if !ok {
		return
	}
	sample := MetricSample{
		value:      valuestore.ResultValue{Value: uptimeCS},
		tags:       utils.CopyStrings(tags),
		symbol:     profiledefinition.SymbolConfig{Name: checkconfig.UptimeMetricName},
		forcedType: profiledefinition.ProfileMetricTypeGauge,
	}
	ms.sendMetric(sample)
}
