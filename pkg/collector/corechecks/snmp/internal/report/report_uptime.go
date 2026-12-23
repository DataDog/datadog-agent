// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package report

import (
	"math"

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
	// sysUpTimeWrapWindowCS is the boundary window (1 hour in centiseconds) used to distinguish
	// a natural 32-bit sysUpTime rollover (prev near 2^32, curr near 0) from a real device reboot.
	sysUpTimeWrapWindowCS = 360000.0
)

// UptimeState tracks per-device sysUpTime progression and inferred 32-bit TimeTicks wrap offset
// so uptime remains monotonic across an SNMP engine restart after sysUpTime has wrapped.
type UptimeState struct {
	hasLastSysUpTime bool
	lastSysUpTimeCS  float64
	wrapOffsetCS     float64
}

// NewUptimeState returns a new UptimeState.
func NewUptimeState() *UptimeState {
	return &UptimeState{}
}

func isSysUpTimeWrap(prevCS, currCS float64) bool {
	return prevCS >= sysUpTimeWrapPeriodCS-sysUpTimeWrapWindowCS && currCS < sysUpTimeWrapWindowCS
}

func effectiveSysUpTime(sysUpTimeCS float64, state *UptimeState) (effectiveCS float64, nextWrapOffsetCS float64) {
	if state == nil || state.wrapOffsetCS == 0 {
		return sysUpTimeCS, 0
	}
	if !state.hasLastSysUpTime || sysUpTimeCS >= state.lastSysUpTimeCS {
		return state.wrapOffsetCS + sysUpTimeCS, state.wrapOffsetCS
	}
	if isSysUpTimeWrap(state.lastSysUpTimeCS, sysUpTimeCS) {
		nextOffset := state.wrapOffsetCS + sysUpTimeWrapPeriodCS
		return nextOffset + sysUpTimeCS, nextOffset
	}
	// sysUpTime dropped well below lastSysUpTimeCS without being near the 2^32 boundary:
	// treat as a real hardware reboot and clear the wrap offset.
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

func selectBestUptime(values *valuestore.ResultValueStore, state *UptimeState) (float64, bool) {
	if values == nil {
		return 0, false
	}
	sysUpTimeCS, hasSysUpTime := readUptimeCandidate(values, checkconfig.SysUpTimeOID, 1)
	engineTimeCS, hasEngineTime := readUptimeCandidate(values, checkconfig.SnmpEngineTimeOID, snmpEngineTimeScaleFactor)

	if hasSysUpTime && hasEngineTime {
		effectiveCS, nextWrapOffsetCS := effectiveSysUpTime(sysUpTimeCS, state)
		if engineTimeCS > effectiveCS+uptimeComparisonToleranceCS {
			if state != nil {
				wraps := math.Floor((engineTimeCS - sysUpTimeCS + uptimeComparisonToleranceCS) / sysUpTimeWrapPeriodCS)
				state.wrapOffsetCS = wraps * sysUpTimeWrapPeriodCS
				state.lastSysUpTimeCS = sysUpTimeCS
				state.hasLastSysUpTime = true
			}
			return engineTimeCS, true
		}
		if state != nil {
			state.wrapOffsetCS = nextWrapOffsetCS
			state.lastSysUpTimeCS = sysUpTimeCS
			state.hasLastSysUpTime = true
		}
		return effectiveCS, true
	}
	if hasSysUpTime {
		effectiveCS, nextWrapOffsetCS := effectiveSysUpTime(sysUpTimeCS, state)
		if state != nil {
			state.wrapOffsetCS = nextWrapOffsetCS
			state.lastSysUpTimeCS = sysUpTimeCS
			state.hasLastSysUpTime = true
		}
		return effectiveCS, true
	}
	if hasEngineTime {
		return engineTimeCS, true
	}
	return 0, false
}

func (ms *MetricSender) reportUptime(values *valuestore.ResultValueStore, tags []string) {
	if ms.uptimeState == nil {
		ms.uptimeState = NewUptimeState()
	}
	uptimeCS, ok := selectBestUptime(values, ms.uptimeState)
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
