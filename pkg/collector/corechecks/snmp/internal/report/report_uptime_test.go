// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package report

import (
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"

	"github.com/DataDog/datadog-agent/pkg/aggregator/mocksender"
	"github.com/DataDog/datadog-agent/pkg/networkdevice/profile/profiledefinition"

	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/snmp/internal/checkconfig"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/snmp/internal/valuestore"
)

func TestSelectBestUptime(t *testing.T) {
	tests := []struct {
		name          string
		values        *valuestore.ResultValueStore
		expectedValue float64
		expectedOK    bool
	}{
		{
			name:          "nil value store",
			values:        nil,
			expectedValue: 0,
			expectedOK:    false,
		},
		{
			name: "neither candidate present",
			values: &valuestore.ResultValueStore{
				ScalarValues: valuestore.ScalarResultValuesType{},
			},
			expectedValue: 0,
			expectedOK:    false,
		},
		{
			name: "wrapped sysUpTime with larger snmpEngineTime (~1714 days IOS-XE)",
			values: &valuestore.ResultValueStore{
				ScalarValues: valuestore.ScalarResultValuesType{
					checkconfig.SysUpTimeOID:      {Value: float64(1924208100)}, // wrapped TimeTicks
					checkconfig.SnmpEngineTimeOID: {Value: float64(148089600)},  // ~1714 days in seconds
				},
			},
			expectedValue: 14808960000,
			expectedOK:    true,
		},
		{
			name: "wrap boundary at 2^32 - 1 cs",
			values: &valuestore.ResultValueStore{
				ScalarValues: valuestore.ScalarResultValuesType{
					checkconfig.SysUpTimeOID:      {Value: float64(0)},
					checkconfig.SnmpEngineTimeOID: {Value: float64(42949673)},
				},
			},
			expectedValue: 4294967300,
			expectedOK:    true,
		},
		{
			name: "snmpEngineTime strictly above 1s tolerance selects snmpEngineTime",
			values: &valuestore.ResultValueStore{
				ScalarValues: valuestore.ScalarResultValuesType{
					checkconfig.SysUpTimeOID:      {Value: float64(10000)},
					checkconfig.SnmpEngineTimeOID: {Value: float64(102)},
				},
			},
			expectedValue: 10200,
			expectedOK:    true,
		},
		{
			name: "SNMP engine restart (lower snmpEngineTime) keeps sysUpTime",
			values: &valuestore.ResultValueStore{
				ScalarValues: valuestore.ScalarResultValuesType{
					checkconfig.SysUpTimeOID:      {Value: float64(5000000)},
					checkconfig.SnmpEngineTimeOID: {Value: float64(300)},
				},
			},
			expectedValue: 5000000,
			expectedOK:    true,
		},
		{
			name: "SNMP engine restart with zero snmpEngineTime keeps sysUpTime",
			values: &valuestore.ResultValueStore{
				ScalarValues: valuestore.ScalarResultValuesType{
					checkconfig.SysUpTimeOID:      {Value: float64(5000000)},
					checkconfig.SnmpEngineTimeOID: {Value: float64(0)},
				},
			},
			expectedValue: 5000000,
			expectedOK:    true,
		},
		{
			name: "unwrapped exact agreement prefers sysUpTime",
			values: &valuestore.ResultValueStore{
				ScalarValues: valuestore.ScalarResultValuesType{
					checkconfig.SysUpTimeOID:      {Value: float64(10000)},
					checkconfig.SnmpEngineTimeOID: {Value: float64(100)},
				},
			},
			expectedValue: 10000,
			expectedOK:    true,
		},
		{
			name: "unwrapped agreement within 1s (+58 cs) preserves sysUpTime centiseconds",
			values: &valuestore.ResultValueStore{
				ScalarValues: valuestore.ScalarResultValuesType{
					checkconfig.SysUpTimeOID:      {Value: float64(10042)},
					checkconfig.SnmpEngineTimeOID: {Value: float64(101)},
				},
			},
			expectedValue: 10042,
			expectedOK:    true,
		},
		{
			name: "unwrapped agreement at exact +100 cs tolerance boundary prefers sysUpTime",
			values: &valuestore.ResultValueStore{
				ScalarValues: valuestore.ScalarResultValuesType{
					checkconfig.SysUpTimeOID:      {Value: float64(10000)},
					checkconfig.SnmpEngineTimeOID: {Value: float64(101)},
				},
			},
			expectedValue: 10000,
			expectedOK:    true,
		},
		{
			name: "unwrapped agreement within 1s (-42 cs) preserves sysUpTime centiseconds",
			values: &valuestore.ResultValueStore{
				ScalarValues: valuestore.ScalarResultValuesType{
					checkconfig.SysUpTimeOID:      {Value: float64(10042)},
					checkconfig.SnmpEngineTimeOID: {Value: float64(100)},
				},
			},
			expectedValue: 10042,
			expectedOK:    true,
		},
		{
			name: "only sysUpTime present",
			values: &valuestore.ResultValueStore{
				ScalarValues: valuestore.ScalarResultValuesType{
					checkconfig.SysUpTimeOID: {Value: float64(12345)},
				},
			},
			expectedValue: 12345,
			expectedOK:    true,
		},
		{
			name: "only sysUpTime zero present",
			values: &valuestore.ResultValueStore{
				ScalarValues: valuestore.ScalarResultValuesType{
					checkconfig.SysUpTimeOID: {Value: float64(0)},
				},
			},
			expectedValue: 0,
			expectedOK:    true,
		},
		{
			name: "only snmpEngineTime present",
			values: &valuestore.ResultValueStore{
				ScalarValues: valuestore.ScalarResultValuesType{
					checkconfig.SnmpEngineTimeOID: {Value: float64(600)},
				},
			},
			expectedValue: 60000,
			expectedOK:    true,
		},
		{
			name: "only snmpEngineTime zero present",
			values: &valuestore.ResultValueStore{
				ScalarValues: valuestore.ScalarResultValuesType{
					checkconfig.SnmpEngineTimeOID: {Value: float64(0)},
				},
			},
			expectedValue: 0,
			expectedOK:    true,
		},
		{
			name: "non-numeric snmpEngineTime falls back to sysUpTime",
			values: &valuestore.ResultValueStore{
				ScalarValues: valuestore.ScalarResultValuesType{
					checkconfig.SysUpTimeOID:      {Value: float64(4200)},
					checkconfig.SnmpEngineTimeOID: {Value: "not-a-number"},
				},
			},
			expectedValue: 4200,
			expectedOK:    true,
		},
		{
			name: "negative snmpEngineTime falls back to sysUpTime",
			values: &valuestore.ResultValueStore{
				ScalarValues: valuestore.ScalarResultValuesType{
					checkconfig.SysUpTimeOID:      {Value: float64(4200)},
					checkconfig.SnmpEngineTimeOID: {Value: float64(-1)},
				},
			},
			expectedValue: 4200,
			expectedOK:    true,
		},
		{
			name: "NaN and Inf snmpEngineTime fall back to sysUpTime",
			values: &valuestore.ResultValueStore{
				ScalarValues: valuestore.ScalarResultValuesType{
					checkconfig.SysUpTimeOID:      {Value: float64(4200)},
					checkconfig.SnmpEngineTimeOID: {Value: math.NaN()},
				},
			},
			expectedValue: 4200,
			expectedOK:    true,
		},
		{
			name: "overflowed scaled snmpEngineTime falls back to sysUpTime",
			values: &valuestore.ResultValueStore{
				ScalarValues: valuestore.ScalarResultValuesType{
					checkconfig.SysUpTimeOID:      {Value: float64(4200)},
					checkconfig.SnmpEngineTimeOID: {Value: math.MaxFloat64},
				},
			},
			expectedValue: 4200,
			expectedOK:    true,
		},
		{
			name: "invalid sysUpTime falls back to snmpEngineTime",
			values: &valuestore.ResultValueStore{
				ScalarValues: valuestore.ScalarResultValuesType{
					checkconfig.SysUpTimeOID:      {Value: float64(-5)},
					checkconfig.SnmpEngineTimeOID: {Value: float64(3600)},
				},
			},
			expectedValue: 360000,
			expectedOK:    true,
		},
		{
			name: "both candidates invalid",
			values: &valuestore.ResultValueStore{
				ScalarValues: valuestore.ScalarResultValuesType{
					checkconfig.SysUpTimeOID:      {Value: math.Inf(1)},
					checkconfig.SnmpEngineTimeOID: {Value: float64(-1)},
				},
			},
			expectedValue: 0,
			expectedOK:    false,
		},
	}

	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			val, ok := selectBestUptime(tt.values, nil, now)
			assert.Equal(t, tt.expectedOK, ok)
			assert.Equal(t, tt.expectedValue, val)
		})
	}
}

func TestSelectBestUptime_PreservesExactClockOffsetOnEngineRestart(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	state := NewUptimeState()

	// Poll 1: snmpEngineTime is 300s (30,000 cs) ahead of 3*2^32 + sysUpTime due to clock skew.
	// 3*2^32 + 1924058112 = 14808960000 cs; + 300s = 14808990000 cs (148089900 s).
	val, ok := selectBestUptime(&valuestore.ResultValueStore{
		ScalarValues: valuestore.ScalarResultValuesType{
			checkconfig.SysUpTimeOID:      {Value: float64(1924058112)},
			checkconfig.SnmpEngineTimeOID: {Value: float64(148089900)},
		},
	}, state, t0)
	assert.True(t, ok)
	assert.Equal(t, float64(14808990000), val)
	assert.Equal(t, 3*sysUpTimeWrapPeriodCS+30000, state.offsetCS)

	// Poll 2 (15s later): SNMP engine restarts to 5s while sysUpTime advances by 15s (1500 cs).
	// Reported uptime must advance by exactly 15s with zero drop.
	val, ok = selectBestUptime(&valuestore.ResultValueStore{
		ScalarValues: valuestore.ScalarResultValuesType{
			checkconfig.SysUpTimeOID:      {Value: float64(1924059612)},
			checkconfig.SnmpEngineTimeOID: {Value: float64(5)},
		},
	}, state, t0.Add(15*time.Second))
	assert.True(t, ok)
	assert.Equal(t, float64(14808991500), val)
}

func TestSelectBestUptime_NearBoundaryRebootAndGenuineWrap(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	t.Run("real reboot 100s before 2^32 on 15s poll drops cleanly to post-reboot uptime", func(t *testing.T) {
		state := NewUptimeState()
		// Poll 1: 100s before 2^32 wrap on a wrapped device (3 wraps).
		prevSys := sysUpTimeWrapPeriodCS - 10000
		prevEngineSec := (3*sysUpTimeWrapPeriodCS + prevSys) / 100
		val, ok := selectBestUptime(&valuestore.ResultValueStore{
			ScalarValues: valuestore.ScalarResultValuesType{
				checkconfig.SysUpTimeOID:      {Value: prevSys},
				checkconfig.SnmpEngineTimeOID: {Value: prevEngineSec},
			},
		}, state, t0)
		assert.True(t, ok)
		assert.Equal(t, prevEngineSec*100, val)

		// Poll 2 (15s later): real hardware reboot; both counters return at 12s.
		val, ok = selectBestUptime(&valuestore.ResultValueStore{
			ScalarValues: valuestore.ScalarResultValuesType{
				checkconfig.SysUpTimeOID:      {Value: float64(1200)},
				checkconfig.SnmpEngineTimeOID: {Value: float64(12)},
			},
		}, state, t0.Add(15*time.Second))
		assert.True(t, ok)
		assert.Equal(t, float64(1200), val)
		assert.Equal(t, float64(0), state.offsetCS)
	})

	t.Run("real reboot 10s before 2^32 where both counters reset is detected as reboot", func(t *testing.T) {
		state := NewUptimeState()
		// Poll 1: 10s before 2^32 wrap (so wrapDeltaCS = 10s + 5s = 15s matches elapsed 15s).
		prevSys := sysUpTimeWrapPeriodCS - 1000
		prevEngineSec := (3*sysUpTimeWrapPeriodCS + prevSys) / 100
		val, ok := selectBestUptime(&valuestore.ResultValueStore{
			ScalarValues: valuestore.ScalarResultValuesType{
				checkconfig.SysUpTimeOID:      {Value: prevSys},
				checkconfig.SnmpEngineTimeOID: {Value: prevEngineSec},
			},
		}, state, t0)
		assert.True(t, ok)
		assert.Equal(t, prevEngineSec*100, val)

		// Poll 2 (15s later): both sysUpTime and snmpEngineTime reset to 5s -> real reboot.
		val, ok = selectBestUptime(&valuestore.ResultValueStore{
			ScalarValues: valuestore.ScalarResultValuesType{
				checkconfig.SysUpTimeOID:      {Value: float64(500)},
				checkconfig.SnmpEngineTimeOID: {Value: float64(5)},
			},
		}, state, t0.Add(15*time.Second))
		assert.True(t, ok)
		assert.Equal(t, float64(500), val)
		assert.Equal(t, float64(0), state.offsetCS)
	})

	t.Run("genuine rollover across 2^32 matching elapsed time preserves continuity", func(t *testing.T) {
		state := NewUptimeState()
		// Poll 1: wrapped device (~1,714 days).
		val, ok := selectBestUptime(&valuestore.ResultValueStore{
			ScalarValues: valuestore.ScalarResultValuesType{
				checkconfig.SysUpTimeOID:      {Value: float64(1924058112)},
				checkconfig.SnmpEngineTimeOID: {Value: float64(148089600)},
			},
		}, state, t0)
		assert.True(t, ok)
		assert.Equal(t, float64(14808960000), val)

		// Poll 2: SNMP engine restarted earlier; sysUpTime is 2.96s before 2^32.
		t1 := t0.Add(274 * 24 * time.Hour)
		val, ok = selectBestUptime(&valuestore.ResultValueStore{
			ScalarValues: valuestore.ScalarResultValuesType{
				checkconfig.SysUpTimeOID:      {Value: float64(4294967000)},
				checkconfig.SnmpEngineTimeOID: {Value: float64(100000)},
			},
		}, state, t1)
		assert.True(t, ok)
		assert.Equal(t, 3*sysUpTimeWrapPeriodCS+4294967000, val)

		// Poll 3 (15s later): sysUpTime naturally rolls over to 12.04s (2.96s + 12.04s = 15s)
		// while snmpEngineTime advances monotonically to 100015s.
		t2 := t1.Add(15 * time.Second)
		val, ok = selectBestUptime(&valuestore.ResultValueStore{
			ScalarValues: valuestore.ScalarResultValuesType{
				checkconfig.SysUpTimeOID:      {Value: float64(1204)},
				checkconfig.SnmpEngineTimeOID: {Value: float64(100015)},
			},
		}, state, t2)
		assert.True(t, ok)
		assert.Equal(t, 4*sysUpTimeWrapPeriodCS+1204, val)
		assert.Equal(t, 4*sysUpTimeWrapPeriodCS, state.offsetCS)

		// Poll 4 (15s later): sysUpTime continues ticking; snmpEngineTime is still behind true uptime.
		val, ok = selectBestUptime(&valuestore.ResultValueStore{
			ScalarValues: valuestore.ScalarResultValuesType{
				checkconfig.SysUpTimeOID:      {Value: float64(2704)},
				checkconfig.SnmpEngineTimeOID: {Value: float64(100030)},
			},
		}, state, t2.Add(15*time.Second))
		assert.True(t, ok)
		assert.Equal(t, 4*sysUpTimeWrapPeriodCS+2704, val)
	})
}

func TestSelectBestUptime_RealRebootAfterWrapResetsOffset(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	state := NewUptimeState()

	// Poll 1: wrapped device (~1,714 days).
	val, ok := selectBestUptime(&valuestore.ResultValueStore{
		ScalarValues: valuestore.ScalarResultValuesType{
			checkconfig.SysUpTimeOID:      {Value: float64(1924058112)},
			checkconfig.SnmpEngineTimeOID: {Value: float64(148089600)},
		},
	}, state, t0)
	assert.True(t, ok)
	assert.Equal(t, float64(14808960000), val)
	assert.Equal(t, 3*sysUpTimeWrapPeriodCS, state.offsetCS)

	// Poll 2: real hardware reboot; both sysUpTime and snmpEngineTime reset to 30s.
	val, ok = selectBestUptime(&valuestore.ResultValueStore{
		ScalarValues: valuestore.ScalarResultValuesType{
			checkconfig.SysUpTimeOID:      {Value: float64(3000)},
			checkconfig.SnmpEngineTimeOID: {Value: float64(30)},
		},
	}, state, t0.Add(15*time.Second))
	assert.True(t, ok)
	assert.Equal(t, float64(3000), val)
	assert.Equal(t, float64(0), state.offsetCS)

	// Poll 3: normal post-reboot progression.
	val, ok = selectBestUptime(&valuestore.ResultValueStore{
		ScalarValues: valuestore.ScalarResultValuesType{
			checkconfig.SysUpTimeOID:      {Value: float64(4500)},
			checkconfig.SnmpEngineTimeOID: {Value: float64(45)},
		},
	}, state, t0.Add(30*time.Second))
	assert.True(t, ok)
	assert.Equal(t, float64(4500), val)
}

func TestSelectBestUptime_RealRebootJustAfterWrapWithSlightlyHigherSysUpTime(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	state := NewUptimeState()

	// Poll 1: device is 5s past its third 2^32 wrap (~1,491 days).
	prevSys := float64(500)
	prevEngineSec := (3*sysUpTimeWrapPeriodCS + prevSys) / 100
	val, ok := selectBestUptime(&valuestore.ResultValueStore{
		ScalarValues: valuestore.ScalarResultValuesType{
			checkconfig.SysUpTimeOID:      {Value: prevSys},
			checkconfig.SnmpEngineTimeOID: {Value: prevEngineSec},
		},
	}, state, t0)
	assert.True(t, ok)
	assert.Equal(t, prevEngineSec*100, val)
	assert.Equal(t, 3*sysUpTimeWrapPeriodCS, state.offsetCS)

	// Poll 2 (15s later): device rebooted and has been back up for 6s.
	// Raw sysUpTime (600) is slightly higher than Poll 1 (500), but advanced only 1s over 15s
	// elapsed while snmpEngineTime reset -> must detect real reboot and emit 6s (600 cs).
	val, ok = selectBestUptime(&valuestore.ResultValueStore{
		ScalarValues: valuestore.ScalarResultValuesType{
			checkconfig.SysUpTimeOID:      {Value: float64(600)},
			checkconfig.SnmpEngineTimeOID: {Value: float64(6)},
		},
	}, state, t0.Add(15*time.Second))
	assert.True(t, ok)
	assert.Equal(t, float64(600), val)
	assert.Equal(t, float64(0), state.offsetCS)
}

func TestSelectBestUptime_EngineOnlyPollSkipsBehindEngineAndPreservesWrapElapsed(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	state := NewUptimeState()

	// Establish wrapped offset (3 wraps) before an earlier SNMP engine restart.
	val, ok := selectBestUptime(&valuestore.ResultValueStore{
		ScalarValues: valuestore.ScalarResultValuesType{
			checkconfig.SysUpTimeOID:      {Value: sysUpTimeWrapPeriodCS - 3000},
			checkconfig.SnmpEngineTimeOID: {Value: (3*sysUpTimeWrapPeriodCS + sysUpTimeWrapPeriodCS - 3000) / 100},
		},
	}, state, t0.Add(-15*time.Second))
	assert.True(t, ok)
	assert.Equal(t, 3*sysUpTimeWrapPeriodCS+sysUpTimeWrapPeriodCS-3000, val)

	// Poll 1 (t0): 15s before 2^32 wrap with an already-restarted lower snmpEngineTime.
	val, ok = selectBestUptime(&valuestore.ResultValueStore{
		ScalarValues: valuestore.ScalarResultValuesType{
			checkconfig.SysUpTimeOID:      {Value: sysUpTimeWrapPeriodCS - 1500},
			checkconfig.SnmpEngineTimeOID: {Value: float64(100000)},
		},
	}, state, t0)
	assert.True(t, ok)
	assert.Equal(t, 3*sysUpTimeWrapPeriodCS+sysUpTimeWrapPeriodCS-1500, val)

	// Poll 2 (t0 + 15s): sysUpTime missing; only known-behind snmpEngineTime is returned.
	// Must NOT emit the lower engine clock and must NOT overwrite lastSysUpTimeAt.
	val, ok = selectBestUptime(&valuestore.ResultValueStore{
		ScalarValues: valuestore.ScalarResultValuesType{
			checkconfig.SnmpEngineTimeOID: {Value: float64(100015)},
		},
	}, state, t0.Add(15*time.Second))
	assert.False(t, ok)
	assert.Equal(t, float64(0), val)
	assert.Equal(t, t0, state.lastSysUpTimeAt)

	// Poll 3 (t0 + 30s): sysUpTime returns 15s past wrap (15s + 15s = 30s elapsed since Poll 1).
	// Must preserve wrap continuity across the 30s gap.
	val, ok = selectBestUptime(&valuestore.ResultValueStore{
		ScalarValues: valuestore.ScalarResultValuesType{
			checkconfig.SysUpTimeOID:      {Value: float64(1500)},
			checkconfig.SnmpEngineTimeOID: {Value: float64(100030)},
		},
	}, state, t0.Add(30*time.Second))
	assert.True(t, ok)
	assert.Equal(t, 4*sysUpTimeWrapPeriodCS+1500, val)
	assert.Equal(t, 4*sysUpTimeWrapPeriodCS, state.offsetCS)
}

func TestSelectBestUptime_PendingEngineResetDetectsPostWrapRebootAfterEngineOnlyPoll(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	state := NewUptimeState()

	// Poll 1 (t0): 5s past third 2^32 wrap (~1,491 days).
	prevSys := float64(500)
	prevEngineSec := (3*sysUpTimeWrapPeriodCS + prevSys) / 100
	val, ok := selectBestUptime(&valuestore.ResultValueStore{
		ScalarValues: valuestore.ScalarResultValuesType{
			checkconfig.SysUpTimeOID:      {Value: prevSys},
			checkconfig.SnmpEngineTimeOID: {Value: prevEngineSec},
		},
	}, state, t0)
	assert.True(t, ok)
	assert.Equal(t, prevEngineSec*100, val)
	assert.Equal(t, 3*sysUpTimeWrapPeriodCS, state.offsetCS)

	// Poll 2 (t0 + 15s): device rebooted; only snmpEngineTime = 6s is returned (sysUpTime missing).
	// Emission is suppressed, and pendingEngineReset retains the reset evidence.
	val, ok = selectBestUptime(&valuestore.ResultValueStore{
		ScalarValues: valuestore.ScalarResultValuesType{
			checkconfig.SnmpEngineTimeOID: {Value: float64(6)},
		},
	}, state, t0.Add(15*time.Second))
	assert.False(t, ok)
	assert.Equal(t, float64(0), val)
	assert.True(t, state.pendingEngineReset)

	// Poll 3 (t0 + 30s): both sysUpTime = 21s and snmpEngineTime = 21s return.
	// Although snmpEngineTime increased from Poll 2 (6s -> 21s), pendingEngineReset triggers the
	// elapsed-time advance check (16s advance vs 30s elapsed) -> real reboot detected, emits 21s.
	val, ok = selectBestUptime(&valuestore.ResultValueStore{
		ScalarValues: valuestore.ScalarResultValuesType{
			checkconfig.SysUpTimeOID:      {Value: float64(2100)},
			checkconfig.SnmpEngineTimeOID: {Value: float64(21)},
		},
	}, state, t0.Add(30*time.Second))
	assert.True(t, ok)
	assert.Equal(t, float64(2100), val)
	assert.Equal(t, float64(0), state.offsetCS)
	assert.False(t, state.pendingEngineReset)
}

func TestSelectBestUptime_FirstWrapPreservesContinuityWhenOffsetIsZero(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	state := NewUptimeState()

	// Poll 1 (t0): SNMP engine had restarted around day 400 so snmpEngineTime is ~97 days
	// while sysUpTime is 10s before its very first 2^32 rollover (offsetCS == 0).
	engineDay97Sec := float64(97 * 86400)
	val, ok := selectBestUptime(&valuestore.ResultValueStore{
		ScalarValues: valuestore.ScalarResultValuesType{
			checkconfig.SysUpTimeOID:      {Value: sysUpTimeWrapPeriodCS - 1000},
			checkconfig.SnmpEngineTimeOID: {Value: engineDay97Sec},
		},
	}, state, t0)
	assert.True(t, ok)
	assert.Equal(t, sysUpTimeWrapPeriodCS-1000, val)
	assert.Equal(t, float64(0), state.offsetCS)

	// Poll 2 (t0 + 15s): sysUpTime rolls over to 5s while snmpEngineTime advances +15s.
	// Must preserve continuity at 2^32 + 5s instead of dropping to ~97 days.
	val, ok = selectBestUptime(&valuestore.ResultValueStore{
		ScalarValues: valuestore.ScalarResultValuesType{
			checkconfig.SysUpTimeOID:      {Value: float64(500)},
			checkconfig.SnmpEngineTimeOID: {Value: engineDay97Sec + 15},
		},
	}, state, t0.Add(15*time.Second))
	assert.True(t, ok)
	assert.Equal(t, sysUpTimeWrapPeriodCS+500, val)
	assert.Equal(t, sysUpTimeWrapPeriodCS, state.offsetCS)
}

func TestSelectBestUptime_BehindEngineSuppressedAtZeroOffsetAcrossFirstWrap(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	state := NewUptimeState()

	// Poll 1 (t0): sysUpTime is 10s before its first wrap (offsetCS == 0) while an
	// already-restarted snmpEngineTime is at 97 days.
	engineDay97Sec := float64(97 * 86400)
	val, ok := selectBestUptime(&valuestore.ResultValueStore{
		ScalarValues: valuestore.ScalarResultValuesType{
			checkconfig.SysUpTimeOID:      {Value: sysUpTimeWrapPeriodCS - 1000},
			checkconfig.SnmpEngineTimeOID: {Value: engineDay97Sec},
		},
	}, state, t0)
	assert.True(t, ok)
	assert.Equal(t, sysUpTimeWrapPeriodCS-1000, val)
	assert.Equal(t, float64(0), state.offsetCS)

	// Poll 2 (t0 + 15s): engine-only poll returns only snmpEngineTime (97 days + 15s).
	// Must be suppressed rather than emitting a false drop to 97 days.
	val, ok = selectBestUptime(&valuestore.ResultValueStore{
		ScalarValues: valuestore.ScalarResultValuesType{
			checkconfig.SnmpEngineTimeOID: {Value: engineDay97Sec + 15},
		},
	}, state, t0.Add(15*time.Second))
	assert.False(t, ok)
	assert.Equal(t, float64(0), val)

	// Poll 3 (t0 + 30s): sysUpTime returns wrapped to 20s alongside snmpEngineTime.
	// Restores 497-day continuity without ever emitting a false drop.
	val, ok = selectBestUptime(&valuestore.ResultValueStore{
		ScalarValues: valuestore.ScalarResultValuesType{
			checkconfig.SysUpTimeOID:      {Value: float64(2000)},
			checkconfig.SnmpEngineTimeOID: {Value: engineDay97Sec + 30},
		},
	}, state, t0.Add(30*time.Second))
	assert.True(t, ok)
	assert.Equal(t, sysUpTimeWrapPeriodCS+2000, val)
	assert.Equal(t, sysUpTimeWrapPeriodCS, state.offsetCS)
}

func TestSelectBestUptime_EngineOnlySuppressionBoundedAndRecovers(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	t.Run("transient engine-only polls up to bound preserve wrap continuity when sysUpTime returns", func(t *testing.T) {
		state := NewUptimeState()
		// Poll 1: wrapped device (~1,491 days, 3 wraps + 5s).
		prevSys := float64(500)
		prevEngineSec := (3*sysUpTimeWrapPeriodCS + prevSys) / 100
		val, ok := selectBestUptime(&valuestore.ResultValueStore{
			ScalarValues: valuestore.ScalarResultValuesType{
				checkconfig.SysUpTimeOID:      {Value: prevSys},
				checkconfig.SnmpEngineTimeOID: {Value: prevEngineSec},
			},
		}, state, t0)
		assert.True(t, ok)
		assert.Equal(t, prevEngineSec*100, val)

		// Polls 2..4 (3 consecutive engine-only polls after engine restart): all suppressed.
		for i := 1; i <= maxEngineOnlySuppressionPolls; i++ {
			val, ok = selectBestUptime(&valuestore.ResultValueStore{
				ScalarValues: valuestore.ScalarResultValuesType{
					checkconfig.SnmpEngineTimeOID: {Value: float64(10 + i*15)},
				},
			}, state, t0.Add(time.Duration(i*15)*time.Second))
			assert.False(t, ok)
			assert.Equal(t, float64(0), val)
		}

		// Poll 5 (60s after Poll 1): sysUpTime returns (+60s) -> continuity preserved and counter reset.
		val, ok = selectBestUptime(&valuestore.ResultValueStore{
			ScalarValues: valuestore.ScalarResultValuesType{
				checkconfig.SysUpTimeOID:      {Value: prevSys + 6000},
				checkconfig.SnmpEngineTimeOID: {Value: float64(70)},
			},
		}, state, t0.Add(60*time.Second))
		assert.True(t, ok)
		assert.Equal(t, 3*sysUpTimeWrapPeriodCS+prevSys+6000, val)
		assert.Equal(t, 0, state.consecutiveEngineOnlyPolls)
	})

	t.Run("sustained missing sysUpTime past bound recovers to engine-only reporting", func(t *testing.T) {
		state := NewUptimeState()
		// Poll 1: wrapped device (~1,491 days, 3 wraps + 5s).
		prevSys := float64(500)
		prevEngineSec := (3*sysUpTimeWrapPeriodCS + prevSys) / 100
		val, ok := selectBestUptime(&valuestore.ResultValueStore{
			ScalarValues: valuestore.ScalarResultValuesType{
				checkconfig.SysUpTimeOID:      {Value: prevSys},
				checkconfig.SnmpEngineTimeOID: {Value: prevEngineSec},
			},
		}, state, t0)
		assert.True(t, ok)
		assert.Equal(t, prevEngineSec*100, val)

		// First 3 engine-only polls after engine reset are suppressed.
		for i := 1; i <= maxEngineOnlySuppressionPolls; i++ {
			val, ok = selectBestUptime(&valuestore.ResultValueStore{
				ScalarValues: valuestore.ScalarResultValuesType{
					checkconfig.SnmpEngineTimeOID: {Value: float64(6 + (i-1)*15)},
				},
			}, state, t0.Add(time.Duration(i*15)*time.Second))
			assert.False(t, ok)
			assert.Equal(t, float64(0), val)
		}

		// 4th consecutive engine-only poll resumes emitting snmpEngineTime * 100 while retaining
		// sysUpTime wrap/reboot history.
		val, ok = selectBestUptime(&valuestore.ResultValueStore{
			ScalarValues: valuestore.ScalarResultValuesType{
				checkconfig.SnmpEngineTimeOID: {Value: float64(51)},
			},
		}, state, t0.Add(60*time.Second))
		assert.True(t, ok)
		assert.Equal(t, float64(5100), val)
		assert.True(t, state.hasLastSysUpTime)
		assert.Equal(t, 3*sysUpTimeWrapPeriodCS, state.offsetCS)
		assert.True(t, state.pendingEngineReset)

		// Subsequent engine-only polls continue reporting cleanly.
		val, ok = selectBestUptime(&valuestore.ResultValueStore{
			ScalarValues: valuestore.ScalarResultValuesType{
				checkconfig.SnmpEngineTimeOID: {Value: float64(66)},
			},
		}, state, t0.Add(75*time.Second))
		assert.True(t, ok)
		assert.Equal(t, float64(6600), val)
	})

	t.Run("sysUpTime returning after engine-only fallback restores full ~1714-day continuity", func(t *testing.T) {
		state := NewUptimeState()
		// Poll 1: ~1,714-day device (3 wraps + ~223 days).
		sysDay223CS := float64(223 * 86400 * 100)
		fullUptimeCS := 3*sysUpTimeWrapPeriodCS + sysDay223CS
		val, ok := selectBestUptime(&valuestore.ResultValueStore{
			ScalarValues: valuestore.ScalarResultValuesType{
				checkconfig.SysUpTimeOID:      {Value: sysDay223CS},
				checkconfig.SnmpEngineTimeOID: {Value: fullUptimeCS / 100},
			},
		}, state, t0)
		assert.True(t, ok)
		assert.Equal(t, fullUptimeCS, val)

		// Polls 2..4 (3 consecutive engine-only polls after engine restart): suppressed.
		for i := 1; i <= maxEngineOnlySuppressionPolls; i++ {
			val, ok = selectBestUptime(&valuestore.ResultValueStore{
				ScalarValues: valuestore.ScalarResultValuesType{
					checkconfig.SnmpEngineTimeOID: {Value: float64(6 + (i-1)*15)},
				},
			}, state, t0.Add(time.Duration(i*15)*time.Second))
			assert.False(t, ok)
			assert.Equal(t, float64(0), val)
		}

		// Poll 5 (4th engine-only poll): falls back to emitting snmpEngineTime * 100.
		val, ok = selectBestUptime(&valuestore.ResultValueStore{
			ScalarValues: valuestore.ScalarResultValuesType{
				checkconfig.SnmpEngineTimeOID: {Value: float64(51)},
			},
		}, state, t0.Add(60*time.Second))
		assert.True(t, ok)
		assert.Equal(t, float64(5100), val)

		// Poll 6 (75s after Poll 1): sysUpTime returns having advanced plausibly by +75s.
		// Retained wrap history restores full ~1,714-day continuity rather than dropping to ~223 days.
		val, ok = selectBestUptime(&valuestore.ResultValueStore{
			ScalarValues: valuestore.ScalarResultValuesType{
				checkconfig.SysUpTimeOID:      {Value: sysDay223CS + 7500},
				checkconfig.SnmpEngineTimeOID: {Value: float64(66)},
			},
		}, state, t0.Add(75*time.Second))
		assert.True(t, ok)
		assert.Equal(t, fullUptimeCS+7500, val)
		assert.Equal(t, 3*sysUpTimeWrapPeriodCS, state.offsetCS)
		assert.False(t, state.pendingEngineReset)
		assert.Equal(t, 0, state.consecutiveEngineOnlyPolls)
	})
}

func TestReportMetrics_AutoUptime(t *testing.T) {
	sender := mocksender.NewMockSender(t, "testID")
	sender.On("Gauge", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()

	ms := MetricSender{sender: sender}
	values := &valuestore.ResultValueStore{
		ScalarValues: valuestore.ScalarResultValuesType{
			checkconfig.SysUpTimeOID: {
				SubmissionType: profiledefinition.ProfileMetricTypeGauge,
				Value:          float64(1924208100),
			},
			// Non-standard BER submission type on snmpEngineTime must still emit as Gauge.
			checkconfig.SnmpEngineTimeOID: {
				SubmissionType: profiledefinition.ProfileMetricTypeCounter,
				Value:          float64(148089600),
			},
		},
	}

	tags := []string{"device_namespace:default", "snmp_device:1.2.3.4"}
	ms.ReportMetrics(nil, values, tags, "default:1.2.3.4")

	sender.AssertMetric(t, "Gauge", "snmp.sysUpTimeInstance", float64(14808960000), "", tags)
	sender.AssertNumberOfCalls(t, "Gauge", 1)
	assert.Equal(t, 1, ms.GetSubmittedMetrics())
}

func TestReportMetrics_ExplicitUptimeOverride(t *testing.T) {
	sender := mocksender.NewMockSender(t, "testID")
	sender.On("Gauge", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()

	ms := MetricSender{sender: sender}
	customOID := "1.3.6.1.4.1.9999.1.0"
	metrics := []profiledefinition.MetricsConfig{
		{
			Symbol: profiledefinition.SymbolConfig{
				OID:         customOID,
				Name:        checkconfig.UptimeMetricName,
				ScaleFactor: 100,
			},
			MetricType: profiledefinition.ProfileMetricTypeGauge,
			MetricTags: profiledefinition.MetricTagConfigList{
				{SymbolTag: "uptime_source:custom"},
			},
		},
	}
	values := &valuestore.ResultValueStore{
		ScalarValues: valuestore.ScalarResultValuesType{
			checkconfig.SysUpTimeOID:      {Value: float64(100)},
			checkconfig.SnmpEngineTimeOID: {Value: float64(999999)},
			customOID:                     {Value: float64(42)},
		},
	}

	baseTags := []string{"device_namespace:default"}
	ms.ReportMetrics(metrics, values, baseTags, "default:1.2.3.4")

	expectedTags := []string{"device_namespace:default", "uptime_source:custom"}
	sender.AssertMetric(t, "Gauge", "snmp.sysUpTimeInstance", float64(4200), "", expectedTags)
	sender.AssertNumberOfCalls(t, "Gauge", 1)
	assert.Equal(t, 1, ms.GetSubmittedMetrics())
}

func TestReportMetrics_DuplicateExplicitUptimeOverridesEmitOnce(t *testing.T) {
	firstOID := "1.3.6.1.4.1.9999.1.0"
	secondOID := "1.3.6.1.4.1.9999.2.0"
	metrics := []profiledefinition.MetricsConfig{
		{
			Symbol:     profiledefinition.SymbolConfig{OID: firstOID, Name: checkconfig.UptimeMetricName, ScaleFactor: 100},
			MetricType: profiledefinition.ProfileMetricTypeGauge,
		},
		{
			Symbol:     profiledefinition.SymbolConfig{OID: secondOID, Name: checkconfig.UptimeMetricName, ScaleFactor: 100},
			MetricType: profiledefinition.ProfileMetricTypeGauge,
		},
	}

	t.Run("first explicit override wins when both values are present", func(t *testing.T) {
		sender := mocksender.NewMockSender(t, "testID")
		sender.On("Gauge", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()
		ms := MetricSender{sender: sender}

		values := &valuestore.ResultValueStore{
			ScalarValues: valuestore.ScalarResultValuesType{
				checkconfig.SysUpTimeOID:      {Value: float64(100)},
				checkconfig.SnmpEngineTimeOID: {Value: float64(999999)},
				firstOID:                      {Value: float64(42)},
				secondOID:                     {Value: float64(99)},
			},
		}

		tags := []string{"device_namespace:default"}
		ms.ReportMetrics(metrics, values, tags, "default:1.2.3.4")

		sender.AssertMetric(t, "Gauge", "snmp.sysUpTimeInstance", float64(4200), "", tags)
		sender.AssertNumberOfCalls(t, "Gauge", 1)
		assert.Equal(t, 1, ms.GetSubmittedMetrics())
	})

	t.Run("missing first explicit override does not fall through to duplicate or auto uptime", func(t *testing.T) {
		sender := mocksender.NewMockSender(t, "testID")
		sender.On("Gauge", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()
		ms := MetricSender{sender: sender}

		values := &valuestore.ResultValueStore{
			ScalarValues: valuestore.ScalarResultValuesType{
				checkconfig.SysUpTimeOID: {Value: float64(100)},
				secondOID:                {Value: float64(99)},
			},
		}

		ms.ReportMetrics(metrics, values, []string{"device_namespace:default"}, "default:1.2.3.4")

		sender.AssertNotCalled(t, "Gauge", "snmp.sysUpTimeInstance", mock.Anything, mock.Anything, mock.Anything)
		assert.Equal(t, 0, ms.GetSubmittedMetrics())
	})
}
