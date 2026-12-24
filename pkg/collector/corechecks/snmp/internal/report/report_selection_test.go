// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package report

import (
	"math"
	"regexp"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/aggregator/mocksender"
	"github.com/DataDog/datadog-agent/pkg/networkdevice/profile/profiledefinition"
	"github.com/DataDog/datadog-agent/pkg/snmp/snmpintegration"

	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/snmp/internal/checkconfig"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/snmp/internal/valuestore"
)

const (
	testSysUpTimeOID      = "1.3.6.1.2.1.1.3.0"
	testSnmpEngineTimeOID = "1.3.6.1.6.3.10.2.1.3.0"
)

func uptimeRolloverSymbol() profiledefinition.SymbolConfig {
	return profiledefinition.SymbolConfig{
		Name:              checkconfig.UptimeMetricName,
		MetricType:        profiledefinition.ProfileMetricTypeGauge,
		SelectionStrategy: profiledefinition.MetricSelectionStrategyRolloverSafe,
		Candidates: []profiledefinition.SymbolConfig{
			{OID: testSysUpTimeOID, Name: "sysUpTime"},
			{OID: testSnmpEngineTimeOID, Name: "snmpEngineTime", ScaleFactor: 100},
		},
	}
}

func selectUptimeForTest(values *valuestore.ResultValueStore, state *MetricSelectionState, now time.Time) (float64, bool) {
	if values == nil {
		return 0, false
	}
	sym := uptimeRolloverSymbol()
	valuesByIndex := make(map[int]valuestore.ResultValue)
	for i, c := range sym.Candidates {
		if v, err := getScalarValueFromSymbol(values, c); err == nil {
			valuesByIndex[i] = v
		}
	}
	val, _, ok := selectCandidate(sym, "", profiledefinition.MetricsConfigOption{}, valuesByIndex, state, selectionStateKey{metricName: sym.Name}, now)
	if !ok {
		return 0, false
	}
	f, err := val.ToFloat64()
	if err != nil {
		return 0, false
	}
	return f, true
}

func TestSelectFirstAvailable_Scalar(t *testing.T) {
	t.Run("picks first available candidate in priority order with candidate transforms and scaling", func(t *testing.T) {
		sender := mocksender.NewMockSender(t, "123")
		sender.On("Gauge", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()
		ms := NewMetricSender(sender, "", nil, MakeInterfaceBandwidthState())

		metrics := []profiledefinition.MetricsConfig{
			{
				Symbol: profiledefinition.SymbolConfig{
					Name: "cpuLoad",
					Candidates: []profiledefinition.SymbolConfig{
						{OID: "1.2.3.1.0", Name: "primaryCPU", ScaleFactor: 0.1},
						{
							OID:                  "1.2.3.2.0",
							Name:                 "fallbackCPU",
							ExtractValue:         `(\d+)%`,
							ExtractValueCompiled: regexp.MustCompile(`(\d+)%`),
							ScaleFactor:          2,
							MetricType:           profiledefinition.ProfileMetricTypeGauge,
						},
					},
				},
			},
		}

		// Only second candidate present -> extracts "42" and scales x2 = 84.
		values := &valuestore.ResultValueStore{
			ScalarValues: valuestore.ScalarResultValuesType{
				"1.2.3.2.0": {Value: "load=42%"},
			},
		}
		ms.ReportMetrics(metrics, values, []string{"env:test"}, "default:1.2.3.4")
		sender.AssertMetric(t, "Gauge", "snmp.cpuLoad", float64(84), "", []string{"env:test"})
		sender.AssertNumberOfCalls(t, "Gauge", 1)

		// Both candidates present -> first candidate wins (150 * 0.1 = 15).
		sender.ResetCalls()
		values.ScalarValues["1.2.3.1.0"] = valuestore.ResultValue{Value: float64(150)}
		ms.ReportMetrics(metrics, values, []string{"env:test"}, "default:1.2.3.4")
		sender.AssertMetric(t, "Gauge", "snmp.cpuLoad", float64(15), "", []string{"env:test"})
		sender.AssertNumberOfCalls(t, "Gauge", 1)
	})

	t.Run("skips non-numeric first candidate and falls back to match_pattern candidate", func(t *testing.T) {
		sender := mocksender.NewMockSender(t, "123")
		sender.On("Rate", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()
		ms := NewMetricSender(sender, "", nil, MakeInterfaceBandwidthState())

		metrics := []profiledefinition.MetricsConfig{
			{
				Symbol: profiledefinition.SymbolConfig{
					Name:       "customMetric",
					MetricType: profiledefinition.ProfileMetricTypeRate,
					Candidates: []profiledefinition.SymbolConfig{
						{OID: "1.2.3.1.0"},
						{
							OID:                  "1.2.3.2.0",
							MatchPattern:         `val=(\d+)`,
							MatchValue:           "$1",
							MatchPatternCompiled: regexp.MustCompile(`val=(\d+)`),
						},
					},
				},
			},
		}

		values := &valuestore.ResultValueStore{
			ScalarValues: valuestore.ScalarResultValuesType{
				"1.2.3.1.0": {Value: "not-a-number"},
				"1.2.3.2.0": {Value: "val=99"},
			},
		}
		ms.ReportMetrics(metrics, values, []string{"env:test"}, "default:1.2.3.4")
		sender.AssertMetric(t, "Rate", "snmp.customMetric", float64(99), "", []string{"env:test"})
	})

	t.Run("supports flag_stream with first_available", func(t *testing.T) {
		sender := mocksender.NewMockSender(t, "123")
		sender.On("Gauge", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()
		ms := NewMetricSender(sender, "", nil, MakeInterfaceBandwidthState())

		metrics := []profiledefinition.MetricsConfig{
			{
				Options: profiledefinition.MetricsConfigOption{
					Placement:    3,
					MetricSuffix: "flag_three",
				},
				Symbol: profiledefinition.SymbolConfig{
					Name:       "statusFlags",
					MetricType: profiledefinition.ProfileMetricTypeFlagStream,
					Candidates: []profiledefinition.SymbolConfig{
						{OID: "1.2.3.1.0"}, // too short for placement 3 -> skipped
						{OID: "1.2.3.2.0"}, // valid flag stream
					},
				},
			},
		}

		values := &valuestore.ResultValueStore{
			ScalarValues: valuestore.ScalarResultValuesType{
				"1.2.3.1.0": {Value: "10"},
				"1.2.3.2.0": {Value: "0010"},
			},
		}
		ms.ReportMetrics(metrics, values, []string{"env:test"}, "default:1.2.3.4")
		sender.AssertMetric(t, "Gauge", "snmp.statusFlags.flag_three", float64(1), "", []string{"env:test"})
		sender.AssertNumberOfCalls(t, "Gauge", 1)
	})

	t.Run("supports derived memory.usage from multi-OID scalar memory metrics with non-unit scale_factor", func(t *testing.T) {
		sender := mocksender.NewMockSender(t, "123")
		sender.On("Gauge", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()
		ms := NewMetricSender(sender, "", nil, MakeInterfaceBandwidthState())

		metrics := []profiledefinition.MetricsConfig{
			{
				Symbol: profiledefinition.SymbolConfig{
					Name: "memory.used",
					Candidates: []profiledefinition.SymbolConfig{
						{OID: "1.2.3.1.0"},
						{OID: "1.2.3.2.0", ScaleFactor: 1024}, // KiB -> bytes
					},
				},
			},
			{
				Symbol: profiledefinition.SymbolConfig{
					Name: "memory.total",
					Candidates: []profiledefinition.SymbolConfig{
						{OID: "1.2.3.3.0"},
						{OID: "1.2.3.4.0"}, // already in bytes
					},
				},
			},
		}

		values := &valuestore.ResultValueStore{
			ScalarValues: valuestore.ScalarResultValuesType{
				"1.2.3.2.0": {Value: float64(512)},     // 512 KiB = 524,288 bytes
				"1.2.3.4.0": {Value: float64(1048576)}, // 1 MiB = 1,048,576 bytes
			},
		}
		ms.ReportMetrics(metrics, values, []string{"env:test"}, "default:1.2.3.4")
		sender.AssertMetric(t, "Gauge", "snmp.memory.used", float64(524288), "", []string{"env:test"})
		sender.AssertMetric(t, "Gauge", "snmp.memory.total", float64(1048576), "", []string{"env:test"})
		sender.AssertMetric(t, "Gauge", "snmp.memory.usage", float64(50), "", []string{"env:test"})
	})
}

func TestSelectMax_Scalar(t *testing.T) {
	sender := mocksender.NewMockSender(t, "123")
	sender.On("Gauge", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()
	sender.On("Rate", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()
	ms := NewMetricSender(sender, "", nil, MakeInterfaceBandwidthState())

	metrics := []profiledefinition.MetricsConfig{
		{
			Symbol: profiledefinition.SymbolConfig{
				Name:              "maxScaled",
				SelectionStrategy: profiledefinition.MetricSelectionStrategyMax,
				Candidates: []profiledefinition.SymbolConfig{
					{OID: "1.2.3.1.0", ScaleFactor: 1, MetricType: profiledefinition.ProfileMetricTypeGauge},
					{OID: "1.2.3.2.0", ScaleFactor: 100, MetricType: profiledefinition.ProfileMetricTypeRate},
					{OID: "1.2.3.3.0", ScaleFactor: 10, MetricType: profiledefinition.ProfileMetricTypeGauge},
				},
			},
		},
	}

	// Candidate 1 (50 * 100 = 5000) beats candidate 0 (4000) and invalid NaN candidate 2.
	values := &valuestore.ResultValueStore{
		ScalarValues: valuestore.ScalarResultValuesType{
			"1.2.3.1.0": {Value: float64(4000)},
			"1.2.3.2.0": {Value: float64(50)},
			"1.2.3.3.0": {Value: math.NaN()},
		},
	}
	ms.ReportMetrics(metrics, values, []string{"env:test"}, "default:1.2.3.4")
	sender.AssertMetric(t, "Rate", "snmp.maxScaled", float64(5000), "", []string{"env:test"})
	sender.AssertNumberOfCalls(t, "Rate", 1)
	sender.AssertNumberOfCalls(t, "Gauge", 0)

	// Tie-breaking: candidate 0 (1000 * 1 = 1000, gauge) ties candidate 1 (10 * 100 = 1000, rate) -> candidate 0 wins.
	sender.ResetCalls()
	values = &valuestore.ResultValueStore{
		ScalarValues: valuestore.ScalarResultValuesType{
			"1.2.3.1.0": {Value: float64(1000)},
			"1.2.3.2.0": {Value: float64(10)},
			"1.2.3.3.0": {Value: float64(-50)},
		},
	}
	ms.ReportMetrics(metrics, values, []string{"env:test"}, "default:1.2.3.4")
	sender.AssertMetric(t, "Gauge", "snmp.maxScaled", float64(1000), "", []string{"env:test"})
	sender.AssertNumberOfCalls(t, "Gauge", 1)
	sender.AssertNumberOfCalls(t, "Rate", 0)
}

func TestSelectColumnCandidates(t *testing.T) {
	t.Run("first_available across sparse cross-table rows with IF-MIB interface tags and bandwidth metrics", func(t *testing.T) {
		origTimeNow := TimeNow
		t.Cleanup(func() { TimeNow = origTimeNow })
		now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		TimeNow = func() time.Time { return now }

		sender := mocksender.NewMockSender(t, "123")
		sender.SetupAcceptAll()
		bwState := MakeInterfaceBandwidthState()
		ms := NewMetricSender(sender, "", []snmpintegration.InterfaceConfig{
			{MatchField: "name", MatchValue: "eth2", Disabled: true},
		}, bwState)

		metrics := []profiledefinition.MetricsConfig{
			{
				MIB:   "IF-MIB",
				Table: profiledefinition.SymbolConfig{OID: "1.3.6.1.2.1.2.2", Name: "ifTable"},
				Symbols: []profiledefinition.SymbolConfig{
					{
						Name: "ifHCInOctets",
						Candidates: []profiledefinition.SymbolConfig{
							{OID: "1.3.6.1.2.1.31.1.1.1.6", Name: "ifHCInOctets"},
							{OID: "1.3.6.1.2.1.2.2.1.10", Name: "ifInOctets"},
						},
					},
					{
						Name: "ifRowPresent",
						Candidates: []profiledefinition.SymbolConfig{
							{OID: "1.3.6.1.2.1.31.1.1.1.99"},
							{ConstantValueOne: true},
						},
					},
				},
				MetricTags: profiledefinition.MetricTagConfigList{
					{
						Tag:    "interface",
						Symbol: profiledefinition.SymbolConfigCompat{OID: "1.3.6.1.2.1.31.1.1.1.1", Name: "ifName"},
					},
				},
			},
		}

		// Row 1 has both 64-bit ifHCInOctets and 32-bit ifInOctets -> 64-bit wins.
		// Row 2 is disabled via interface_configs -> skipped.
		// Row 3 has only 32-bit ifInOctets -> 32-bit fallback wins.
		values := &valuestore.ResultValueStore{
			ColumnValues: valuestore.ColumnResultValuesType{
				"1.3.6.1.2.1.31.1.1.1.1": {
					"1": {Value: "eth1"},
					"2": {Value: "eth2"},
					"3": {Value: "eth3"},
				},
				"1.3.6.1.2.1.31.1.1.1.15": { // ifHighSpeed (Mbps)
					"1": {Value: float64(1000)},
					"3": {Value: float64(100)},
				},
				"1.3.6.1.2.1.31.1.1.1.6": {
					"1": {Value: float64(10000), SubmissionType: profiledefinition.ProfileMetricTypeRate},
					"2": {Value: float64(20000), SubmissionType: profiledefinition.ProfileMetricTypeRate},
				},
				"1.3.6.1.2.1.2.2.1.10": {
					"1": {Value: float64(500), SubmissionType: profiledefinition.ProfileMetricTypeRate},
					"2": {Value: float64(600), SubmissionType: profiledefinition.ProfileMetricTypeRate},
					"3": {Value: float64(7000), SubmissionType: profiledefinition.ProfileMetricTypeRate},
				},
			},
		}

		// Poll 1: records initial octets and emits ifHCInOctets + ifRowPresent + ifInSpeed/ifOutSpeed.
		ms.ReportMetrics(metrics, values, []string{"env:test"}, "default:1.2.3.4")

		row1Tags := []string{"env:test", "interface:eth1", "dd.internal.resource:ndm_interface:default:1.2.3.4:1"}
		row3Tags := []string{"env:test", "interface:eth3", "dd.internal.resource:ndm_interface:default:1.2.3.4:3"}
		sender.AssertMetric(t, "Rate", "snmp.ifHCInOctets", float64(10000), "", row1Tags)
		sender.AssertMetric(t, "Rate", "snmp.ifHCInOctets", float64(7000), "", row3Tags)
		sender.AssertMetricNotTaggedWith(t, "Rate", "snmp.ifHCInOctets", []string{"interface:eth2"})
		// ConstantValueOne fallback candidate emits 1 for enabled rows and skips disabled eth2.
		sender.AssertMetric(t, "Gauge", "snmp.ifRowPresent", float64(1), "", row1Tags)
		sender.AssertMetric(t, "Gauge", "snmp.ifRowPresent", float64(1), "", row3Tags)
		sender.AssertMetricNotTaggedWith(t, "Gauge", "snmp.ifRowPresent", []string{"interface:eth2"})

		// Poll 2 (10s later): bandwidth usage rate is emitted for both row 1 (64-bit) and row 3 (32-bit fallback).
		now = now.Add(10 * time.Second)
		values.ColumnValues["1.3.6.1.2.1.31.1.1.1.6"]["1"] = valuestore.ResultValue{Value: float64(135000), SubmissionType: profiledefinition.ProfileMetricTypeRate}
		values.ColumnValues["1.3.6.1.2.1.2.2.1.10"]["3"] = valuestore.ResultValue{Value: float64(19500), SubmissionType: profiledefinition.ProfileMetricTypeRate}
		sender.ResetCalls()
		ms.ReportMetrics(metrics, values, []string{"env:test"}, "default:1.2.3.4")

		// Row 1: delta = 125000 bytes * 8 / 1e9 bps * 100 / 10s = 0.01%
		// Row 3: delta = 12500 bytes * 8 / 1e8 bps * 100 / 10s = 0.01%
		sender.AssertMetric(t, "Gauge", "snmp.ifBandwidthInUsage.rate", float64(0.01), "", row1Tags)
		sender.AssertMetric(t, "Gauge", "snmp.ifBandwidthInUsage.rate", float64(0.01), "", row3Tags)
	})

	t.Run("disabled interface row is skipped even when constant_value_one candidate is the sole symbol", func(t *testing.T) {
		sender := mocksender.NewMockSender(t, "123")
		sender.SetupAcceptAll()
		ms := NewMetricSender(sender, "", []snmpintegration.InterfaceConfig{
			{MatchField: "name", MatchValue: "eth2", Disabled: true},
		}, MakeInterfaceBandwidthState())

		metrics := []profiledefinition.MetricsConfig{
			{
				MIB:   "IF-MIB",
				Table: profiledefinition.SymbolConfig{OID: "1.3.6.1.2.1.2.2", Name: "ifTable"},
				Symbols: []profiledefinition.SymbolConfig{
					{
						Name: "ifRowPresent",
						Candidates: []profiledefinition.SymbolConfig{
							{OID: "1.3.6.1.2.1.31.1.1.1.99"},
							{ConstantValueOne: true},
						},
					},
				},
				MetricTags: profiledefinition.MetricTagConfigList{
					{
						Tag:    "interface",
						Symbol: profiledefinition.SymbolConfigCompat{OID: "1.3.6.1.2.1.31.1.1.1.1", Name: "ifName"},
					},
				},
			},
		}

		values := &valuestore.ResultValueStore{
			ColumnValues: valuestore.ColumnResultValuesType{
				"1.3.6.1.2.1.31.1.1.1.1": {
					"1": {Value: "eth1"},
					"2": {Value: "eth2"},
				},
			},
		}
		ms.ReportMetrics(metrics, values, []string{"env:test"}, "default:1.2.3.4")
		sender.AssertMetric(t, "Gauge", "snmp.ifRowPresent", float64(1), "", []string{"env:test", "interface:eth1", "dd.internal.resource:ndm_interface:default:1.2.3.4:1"})
		sender.AssertMetricNotTaggedWith(t, "Gauge", "snmp.ifRowPresent", []string{"interface:eth2"})
		sender.AssertNumberOfCalls(t, "Gauge", 1)
	})

	t.Run("derived interface bandwidth metric applies candidate scale_factor without double-scaling emitted octets", func(t *testing.T) {
		origTimeNow := TimeNow
		t.Cleanup(func() { TimeNow = origTimeNow })
		now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		TimeNow = func() time.Time { return now }

		sender := mocksender.NewMockSender(t, "123")
		sender.SetupAcceptAll()
		ms := NewMetricSender(sender, "", nil, MakeInterfaceBandwidthState())

		metrics := []profiledefinition.MetricsConfig{
			{
				MIB:   "IF-MIB",
				Table: profiledefinition.SymbolConfig{OID: "1.3.6.1.2.1.2.2", Name: "ifTable"},
				Symbols: []profiledefinition.SymbolConfig{
					{
						Name: "ifHCInOctets",
						Candidates: []profiledefinition.SymbolConfig{
							{OID: "1.3.6.1.2.1.31.1.1.1.6", Name: "ifHCInOctets"},
							// Fallback reports 1000-byte units -> scaled x1000 to bytes.
							{OID: "1.3.6.1.2.1.2.2.1.10", Name: "ifInKiloOctets", ScaleFactor: 1000},
						},
					},
				},
				MetricTags: profiledefinition.MetricTagConfigList{
					{
						Tag:    "interface",
						Symbol: profiledefinition.SymbolConfigCompat{OID: "1.3.6.1.2.1.31.1.1.1.1", Name: "ifName"},
					},
				},
			},
		}

		values := &valuestore.ResultValueStore{
			ColumnValues: valuestore.ColumnResultValuesType{
				"1.3.6.1.2.1.31.1.1.1.1":  {"1": {Value: "eth1"}},
				"1.3.6.1.2.1.31.1.1.1.15": {"1": {Value: float64(1000)}}, // 1000 Mbps
				"1.3.6.1.2.1.2.2.1.10":    {"1": {Value: float64(1250), SubmissionType: profiledefinition.ProfileMetricTypeRate}},
			},
		}
		rowTags := []string{"env:test", "interface:eth1", "dd.internal.resource:ndm_interface:default:1.2.3.4:1"}

		// Poll 1: emitted ifHCInOctets is scaled once (1250 * 1000 = 1,250,000 bytes -> 1.0% cumulative).
		ms.ReportMetrics(metrics, values, []string{"env:test"}, "default:1.2.3.4")
		sender.AssertMetric(t, "Rate", "snmp.ifHCInOctets", float64(1250000), "", rowTags)

		// Poll 2 (+10s): raw delta = 1250 -> scaled delta = 1,250,000 bytes -> (2.0% - 1.0%) / 10s = 0.1%/s.
		now = now.Add(10 * time.Second)
		values.ColumnValues["1.3.6.1.2.1.2.2.1.10"]["1"] = valuestore.ResultValue{Value: float64(2500), SubmissionType: profiledefinition.ProfileMetricTypeRate}
		sender.ResetCalls()
		ms.ReportMetrics(metrics, values, []string{"env:test"}, "default:1.2.3.4")
		sender.AssertMetric(t, "Rate", "snmp.ifHCInOctets", float64(2500000), "", rowTags)
		sender.AssertMetric(t, "Gauge", "snmp.ifBandwidthInUsage.rate", float64(0.1), "", rowTags)
	})

	t.Run("max strategy across column candidates per row", func(t *testing.T) {
		sender := mocksender.NewMockSender(t, "123")
		sender.On("Gauge", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()
		ms := NewMetricSender(sender, "", nil, MakeInterfaceBandwidthState())

		metrics := []profiledefinition.MetricsConfig{
			{
				Table: profiledefinition.SymbolConfig{OID: "1.3.6.1.4.1.9999.1", Name: "sensorTable"},
				Symbols: []profiledefinition.SymbolConfig{
					{
						Name:              "sensorTemp",
						SelectionStrategy: profiledefinition.MetricSelectionStrategyMax,
						Candidates: []profiledefinition.SymbolConfig{
							{OID: "1.3.6.1.4.1.9999.1.1.1", ScaleFactor: 1},
							{OID: "1.3.6.1.4.1.9999.1.1.2", ScaleFactor: 10},
						},
					},
				},
				MetricTags: profiledefinition.MetricTagConfigList{
					{Tag: "sensor_idx", Index: 1},
				},
			},
		}

		values := &valuestore.ResultValueStore{
			ColumnValues: valuestore.ColumnResultValuesType{
				"1.3.6.1.4.1.9999.1.1.1": {"1": {Value: float64(50)}, "2": {Value: float64(80)}},
				"1.3.6.1.4.1.9999.1.1.2": {"1": {Value: float64(6)}, "2": {Value: float64(5)}},
			},
		}

		ms.ReportMetrics(metrics, values, []string{"env:test"}, "default:1.2.3.4")
		sender.AssertMetric(t, "Gauge", "snmp.sensorTemp", float64(60), "", []string{"env:test", "sensor_idx:1"})
		sender.AssertMetric(t, "Gauge", "snmp.sensorTemp", float64(80), "", []string{"env:test", "sensor_idx:2"})
	})

	t.Run("rollover_safe per table row with independent state and TTL expiration", func(t *testing.T) {
		origTimeNow := TimeNow
		t.Cleanup(func() { TimeNow = origTimeNow })
		t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		now := t0
		TimeNow = func() time.Time { return now }

		sender := mocksender.NewMockSender(t, "123")
		sender.On("Gauge", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()
		selState := NewMetricSelectionState()
		ms := NewMetricSender(sender, "", nil, MakeInterfaceBandwidthState())
		ms.SetMetricSelectionState(selState)

		metrics := []profiledefinition.MetricsConfig{
			{
				Symbol: uptimeRolloverSymbol(),
			},
			{
				Table: profiledefinition.SymbolConfig{OID: "1.3.6.1.4.1.9999.2", Name: "chassisTable"},
				Symbols: []profiledefinition.SymbolConfig{
					{
						Name:              "chassisUptime",
						MetricType:        profiledefinition.ProfileMetricTypeGauge,
						SelectionStrategy: profiledefinition.MetricSelectionStrategyRolloverSafe,
						Candidates: []profiledefinition.SymbolConfig{
							{OID: "1.3.6.1.4.1.9999.2.1.1"},
							{OID: "1.3.6.1.4.1.9999.2.1.2", ScaleFactor: 100},
						},
					},
				},
				MetricTags: profiledefinition.MetricTagConfigList{
					{Tag: "slot", Index: 1},
				},
			},
		}

		// Poll 1 (t0): scalar wrapped (3 wraps); row 1 wrapped (2 wraps), row 2 unwrapped.
		values := &valuestore.ResultValueStore{
			ScalarValues: valuestore.ScalarResultValuesType{
				testSysUpTimeOID:      {Value: float64(5000)},
				testSnmpEngineTimeOID: {Value: (3*uint32WrapPeriod + 5000) / 100},
			},
			ColumnValues: valuestore.ColumnResultValuesType{
				"1.3.6.1.4.1.9999.2.1.1": {"1": {Value: float64(10000)}, "2": {Value: float64(4000)}},
				"1.3.6.1.4.1.9999.2.1.2": {"1": {Value: (2*uint32WrapPeriod + 10000) / 100}, "2": {Value: float64(40)}},
			},
		}
		ms.ReportMetrics(metrics, values, []string{"env:test"}, "default:1.2.3.4")
		sender.AssertMetric(t, "Gauge", "snmp.chassisUptime", 2*uint32WrapPeriod+10000, "", []string{"env:test", "slot:1"})
		sender.AssertMetric(t, "Gauge", "snmp.chassisUptime", float64(4000), "", []string{"env:test", "slot:2"})

		// Poll 2 (t0 + 15s): row 1 secondary restarts (offset preserved); row 2 absent.
		now = t0.Add(15 * time.Second)
		sender.ResetCalls()
		values2 := &valuestore.ResultValueStore{
			ColumnValues: valuestore.ColumnResultValuesType{
				"1.3.6.1.4.1.9999.2.1.1": {"1": {Value: float64(11500)}},
				"1.3.6.1.4.1.9999.2.1.2": {"1": {Value: float64(5)}},
			},
		}
		ms.ReportMetrics(metrics, values2, []string{"env:test"}, "default:1.2.3.4")
		sender.AssertMetric(t, "Gauge", "snmp.chassisUptime", 2*uint32WrapPeriod+11500, "", []string{"env:test", "slot:1"})

		// Expire states older than t0 + 10s: row 2 (updated at t0) is pruned, row 1 (t0+15s) and scalar (t0) stay.
		selState.RemoveExpiredRowStates(t0.Add(10 * time.Second))
		_, hasScalar := selState.rollover[selectionStateKey{metricName: checkconfig.UptimeMetricName}]
		_, hasRow1 := selState.rollover[selectionStateKey{metricName: "chassisUptime", rowIndex: "1"}]
		_, hasRow2 := selState.rollover[selectionStateKey{metricName: "chassisUptime", rowIndex: "2"}]
		assert.True(t, hasScalar, "scalar rollover state should be retained across outages")
		assert.True(t, hasRow1, "recently updated row state should be retained")
		assert.False(t, hasRow2, "expired row state should be pruned")
	})
}

func TestSelectRolloverSafe_Stateless(t *testing.T) {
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
					testSysUpTimeOID:      {Value: float64(1924208100)},
					testSnmpEngineTimeOID: {Value: float64(148089600)},
				},
			},
			expectedValue: 14808960000,
			expectedOK:    true,
		},
		{
			name: "wrap boundary at 2^32 - 1 cs",
			values: &valuestore.ResultValueStore{
				ScalarValues: valuestore.ScalarResultValuesType{
					testSysUpTimeOID:      {Value: float64(0)},
					testSnmpEngineTimeOID: {Value: float64(42949673)},
				},
			},
			expectedValue: 4294967300,
			expectedOK:    true,
		},
		{
			name: "snmpEngineTime strictly above 1s tolerance selects snmpEngineTime",
			values: &valuestore.ResultValueStore{
				ScalarValues: valuestore.ScalarResultValuesType{
					testSysUpTimeOID:      {Value: float64(10000)},
					testSnmpEngineTimeOID: {Value: float64(102)},
				},
			},
			expectedValue: 10200,
			expectedOK:    true,
		},
		{
			name: "SNMP engine restart (lower snmpEngineTime) keeps sysUpTime",
			values: &valuestore.ResultValueStore{
				ScalarValues: valuestore.ScalarResultValuesType{
					testSysUpTimeOID:      {Value: float64(5000000)},
					testSnmpEngineTimeOID: {Value: float64(300)},
				},
			},
			expectedValue: 5000000,
			expectedOK:    true,
		},
		{
			name: "unwrapped agreement within 1s (+58 cs) preserves sysUpTime centiseconds",
			values: &valuestore.ResultValueStore{
				ScalarValues: valuestore.ScalarResultValuesType{
					testSysUpTimeOID:      {Value: float64(10042)},
					testSnmpEngineTimeOID: {Value: float64(101)},
				},
			},
			expectedValue: 10042,
			expectedOK:    true,
		},
		{
			name: "unwrapped agreement at exact +100 cs tolerance boundary prefers sysUpTime",
			values: &valuestore.ResultValueStore{
				ScalarValues: valuestore.ScalarResultValuesType{
					testSysUpTimeOID:      {Value: float64(10000)},
					testSnmpEngineTimeOID: {Value: float64(101)},
				},
			},
			expectedValue: 10000,
			expectedOK:    true,
		},
		{
			name: "only sysUpTime present",
			values: &valuestore.ResultValueStore{
				ScalarValues: valuestore.ScalarResultValuesType{
					testSysUpTimeOID: {Value: float64(12345)},
				},
			},
			expectedValue: 12345,
			expectedOK:    true,
		},
		{
			name: "only snmpEngineTime present",
			values: &valuestore.ResultValueStore{
				ScalarValues: valuestore.ScalarResultValuesType{
					testSnmpEngineTimeOID: {Value: float64(600)},
				},
			},
			expectedValue: 60000,
			expectedOK:    true,
		},
		{
			name: "overflowed secondary falls back to primary",
			values: &valuestore.ResultValueStore{
				ScalarValues: valuestore.ScalarResultValuesType{
					testSysUpTimeOID:      {Value: float64(4200)},
					testSnmpEngineTimeOID: {Value: math.MaxFloat64},
				},
			},
			expectedValue: 4200,
			expectedOK:    true,
		},
		{
			name: "invalid primary falls back to secondary",
			values: &valuestore.ResultValueStore{
				ScalarValues: valuestore.ScalarResultValuesType{
					testSysUpTimeOID:      {Value: float64(-5)},
					testSnmpEngineTimeOID: {Value: float64(3600)},
				},
			},
			expectedValue: 360000,
			expectedOK:    true,
		},
		{
			name: "both candidates invalid",
			values: &valuestore.ResultValueStore{
				ScalarValues: valuestore.ScalarResultValuesType{
					testSysUpTimeOID:      {Value: math.Inf(1)},
					testSnmpEngineTimeOID: {Value: float64(-1)},
				},
			},
			expectedValue: 0,
			expectedOK:    false,
		},
	}

	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			val, ok := selectUptimeForTest(tt.values, nil, now)
			assert.Equal(t, tt.expectedOK, ok)
			assert.Equal(t, tt.expectedValue, val)
		})
	}
}

func TestSelectRolloverSafe_StatefulContinuityAndReboots(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	t.Run("preserves exact clock offset on SNMP engine restart", func(t *testing.T) {
		state := NewMetricSelectionState()

		val, ok := selectUptimeForTest(&valuestore.ResultValueStore{
			ScalarValues: valuestore.ScalarResultValuesType{
				testSysUpTimeOID:      {Value: float64(1924058112)},
				testSnmpEngineTimeOID: {Value: float64(148089900)},
			},
		}, state, t0)
		require.True(t, ok)
		assert.Equal(t, float64(14808990000), val)

		val, ok = selectUptimeForTest(&valuestore.ResultValueStore{
			ScalarValues: valuestore.ScalarResultValuesType{
				testSysUpTimeOID:      {Value: float64(1924059612)},
				testSnmpEngineTimeOID: {Value: float64(5)},
			},
		}, state, t0.Add(15*time.Second))
		require.True(t, ok)
		assert.Equal(t, float64(14808991500), val)
	})

	t.Run("real reboot 10s before 2^32 where both counters reset is detected as reboot", func(t *testing.T) {
		state := NewMetricSelectionState()
		prevSys := uint32WrapPeriod - 1000
		prevEngineSec := (3*uint32WrapPeriod + prevSys) / 100

		val, ok := selectUptimeForTest(&valuestore.ResultValueStore{
			ScalarValues: valuestore.ScalarResultValuesType{
				testSysUpTimeOID:      {Value: prevSys},
				testSnmpEngineTimeOID: {Value: prevEngineSec},
			},
		}, state, t0)
		require.True(t, ok)
		assert.Equal(t, prevEngineSec*100, val)

		val, ok = selectUptimeForTest(&valuestore.ResultValueStore{
			ScalarValues: valuestore.ScalarResultValuesType{
				testSysUpTimeOID:      {Value: float64(500)},
				testSnmpEngineTimeOID: {Value: float64(5)},
			},
		}, state, t0.Add(15*time.Second))
		require.True(t, ok)
		assert.Equal(t, float64(500), val)
		assert.Equal(t, float64(0), state.rollover[selectionStateKey{metricName: checkconfig.UptimeMetricName}].offset)
	})

	t.Run("genuine rollover across 2^32 preserves continuity after earlier engine restart", func(t *testing.T) {
		state := NewMetricSelectionState()

		val, ok := selectUptimeForTest(&valuestore.ResultValueStore{
			ScalarValues: valuestore.ScalarResultValuesType{
				testSysUpTimeOID:      {Value: float64(1924058112)},
				testSnmpEngineTimeOID: {Value: float64(148089600)},
			},
		}, state, t0)
		require.True(t, ok)
		assert.Equal(t, float64(14808960000), val)

		t1 := t0.Add(274 * 24 * time.Hour)
		val, ok = selectUptimeForTest(&valuestore.ResultValueStore{
			ScalarValues: valuestore.ScalarResultValuesType{
				testSysUpTimeOID:      {Value: float64(4294967000)},
				testSnmpEngineTimeOID: {Value: float64(100000)},
			},
		}, state, t1)
		require.True(t, ok)
		assert.Equal(t, 3*uint32WrapPeriod+4294967000, val)

		t2 := t1.Add(15 * time.Second)
		val, ok = selectUptimeForTest(&valuestore.ResultValueStore{
			ScalarValues: valuestore.ScalarResultValuesType{
				testSysUpTimeOID:      {Value: float64(1204)},
				testSnmpEngineTimeOID: {Value: float64(100015)},
			},
		}, state, t2)
		require.True(t, ok)
		assert.Equal(t, 4*uint32WrapPeriod+1204, val)

		val, ok = selectUptimeForTest(&valuestore.ResultValueStore{
			ScalarValues: valuestore.ScalarResultValuesType{
				testSysUpTimeOID:      {Value: float64(2704)},
				testSnmpEngineTimeOID: {Value: float64(100030)},
			},
		}, state, t2.Add(15*time.Second))
		require.True(t, ok)
		assert.Equal(t, 4*uint32WrapPeriod+2704, val)
	})

	t.Run("real reboot just after wrap with slightly higher raw primary (with and without rate history)", func(t *testing.T) {
		stateA := NewMetricSelectionState()
		prevSys := float64(500)
		prevEngineSec := (3*uint32WrapPeriod + prevSys) / 100
		_, ok := selectUptimeForTest(&valuestore.ResultValueStore{
			ScalarValues: valuestore.ScalarResultValuesType{
				testSysUpTimeOID:      {Value: prevSys},
				testSnmpEngineTimeOID: {Value: prevEngineSec},
			},
		}, stateA, t0)
		require.True(t, ok)

		val, ok := selectUptimeForTest(&valuestore.ResultValueStore{
			ScalarValues: valuestore.ScalarResultValuesType{
				testSysUpTimeOID:      {Value: float64(600)},
				testSnmpEngineTimeOID: {Value: float64(6)},
			},
		}, stateA, t0.Add(15*time.Second))
		require.True(t, ok)
		assert.Equal(t, float64(600), val)
		assert.Equal(t, float64(0), stateA.rollover[selectionStateKey{metricName: checkconfig.UptimeMetricName}].offset)

		stateB := NewMetricSelectionState()
		_, ok = selectUptimeForTest(&valuestore.ResultValueStore{
			ScalarValues: valuestore.ScalarResultValuesType{
				testSysUpTimeOID:      {Value: float64(500)},
				testSnmpEngineTimeOID: {Value: (3*uint32WrapPeriod + 500) / 100},
			},
		}, stateB, t0)
		require.True(t, ok)
		_, ok = selectUptimeForTest(&valuestore.ResultValueStore{
			ScalarValues: valuestore.ScalarResultValuesType{
				testSysUpTimeOID:      {Value: float64(2000)},
				testSnmpEngineTimeOID: {Value: (3*uint32WrapPeriod + 2000) / 100},
			},
		}, stateB, t0.Add(15*time.Second))
		require.True(t, ok)

		val, ok = selectUptimeForTest(&valuestore.ResultValueStore{
			ScalarValues: valuestore.ScalarResultValuesType{
				testSysUpTimeOID:      {Value: float64(2100)},
				testSnmpEngineTimeOID: {Value: float64(21)},
			},
		}, stateB, t0.Add(75*time.Second))
		require.True(t, ok)
		assert.Equal(t, float64(2100), val)
		assert.Equal(t, float64(0), stateB.rollover[selectionStateKey{metricName: checkconfig.UptimeMetricName}].offset)
	})

	t.Run("secondary-only poll skips behind secondary, preserves wrap continuity, and retains pendingSecondaryReset", func(t *testing.T) {
		state := NewMetricSelectionState()
		engineDay97Sec := float64(97 * 86400)

		val, ok := selectUptimeForTest(&valuestore.ResultValueStore{
			ScalarValues: valuestore.ScalarResultValuesType{
				testSysUpTimeOID:      {Value: uint32WrapPeriod - 1000},
				testSnmpEngineTimeOID: {Value: engineDay97Sec},
			},
		}, state, t0)
		require.True(t, ok)
		assert.Equal(t, uint32WrapPeriod-1000, val)

		val, ok = selectUptimeForTest(&valuestore.ResultValueStore{
			ScalarValues: valuestore.ScalarResultValuesType{
				testSnmpEngineTimeOID: {Value: engineDay97Sec + 15},
			},
		}, state, t0.Add(15*time.Second))
		assert.False(t, ok)
		assert.Equal(t, float64(0), val)

		val, ok = selectUptimeForTest(&valuestore.ResultValueStore{
			ScalarValues: valuestore.ScalarResultValuesType{
				testSysUpTimeOID:      {Value: float64(2000)},
				testSnmpEngineTimeOID: {Value: engineDay97Sec + 30},
			},
		}, state, t0.Add(30*time.Second))
		require.True(t, ok)
		assert.Equal(t, uint32WrapPeriod+2000, val)

		_, ok = selectUptimeForTest(&valuestore.ResultValueStore{
			ScalarValues: valuestore.ScalarResultValuesType{
				testSnmpEngineTimeOID: {Value: float64(6)},
			},
		}, state, t0.Add(45*time.Second))
		assert.False(t, ok)
		assert.True(t, state.rollover[selectionStateKey{metricName: checkconfig.UptimeMetricName}].secondaries[1].pendingReset)

		val, ok = selectUptimeForTest(&valuestore.ResultValueStore{
			ScalarValues: valuestore.ScalarResultValuesType{
				testSysUpTimeOID:      {Value: float64(2100)},
				testSnmpEngineTimeOID: {Value: float64(21)},
			},
		}, state, t0.Add(60*time.Second))
		require.True(t, ok)
		assert.Equal(t, float64(2100), val)
		assert.Equal(t, float64(0), state.rollover[selectionStateKey{metricName: checkconfig.UptimeMetricName}].offset)
	})

	t.Run("secondary-only suppression is bounded to 3 polls and restores full continuity when primary returns", func(t *testing.T) {
		state := NewMetricSelectionState()
		sysDay223CS := float64(223 * 86400 * 100)
		fullUptimeCS := 3*uint32WrapPeriod + sysDay223CS

		val, ok := selectUptimeForTest(&valuestore.ResultValueStore{
			ScalarValues: valuestore.ScalarResultValuesType{
				testSysUpTimeOID:      {Value: sysDay223CS},
				testSnmpEngineTimeOID: {Value: fullUptimeCS / 100},
			},
		}, state, t0)
		require.True(t, ok)
		assert.Equal(t, fullUptimeCS, val)

		for i := 1; i <= maxSecondaryOnlySuppressionPolls; i++ {
			val, ok = selectUptimeForTest(&valuestore.ResultValueStore{
				ScalarValues: valuestore.ScalarResultValuesType{
					testSnmpEngineTimeOID: {Value: float64(6 + (i-1)*15)},
				},
			}, state, t0.Add(time.Duration(i*15)*time.Second))
			assert.False(t, ok)
			assert.Equal(t, float64(0), val)
		}

		val, ok = selectUptimeForTest(&valuestore.ResultValueStore{
			ScalarValues: valuestore.ScalarResultValuesType{
				testSnmpEngineTimeOID: {Value: float64(51)},
			},
		}, state, t0.Add(60*time.Second))
		require.True(t, ok)
		assert.Equal(t, float64(5100), val)

		val, ok = selectUptimeForTest(&valuestore.ResultValueStore{
			ScalarValues: valuestore.ScalarResultValuesType{
				testSysUpTimeOID:      {Value: sysDay223CS + 7500},
				testSnmpEngineTimeOID: {Value: float64(66)},
			},
		}, state, t0.Add(75*time.Second))
		require.True(t, ok)
		assert.Equal(t, fullUptimeCS+7500, val)
	})

	t.Run("unit-independent rollover_safe scaled to seconds and primary-only wrap via observed rate", func(t *testing.T) {
		state := NewMetricSelectionState()
		sym := profiledefinition.SymbolConfig{
			Name:              "uptimeSeconds",
			MetricType:        profiledefinition.ProfileMetricTypeGauge,
			SelectionStrategy: profiledefinition.MetricSelectionStrategyRolloverSafe,
			Candidates: []profiledefinition.SymbolConfig{
				{OID: testSysUpTimeOID, ScaleFactor: 0.01},
				{OID: testSnmpEngineTimeOID, ScaleFactor: 1},
			},
		}
		wrapSec := uint32WrapPeriod * 0.01

		v, effSym, ok := selectCandidate(sym, "", profiledefinition.MetricsConfigOption{}, map[int]valuestore.ResultValue{
			0: {Value: float64(10042)},
			1: {Value: float64(101)},
		}, state, selectionStateKey{metricName: sym.Name}, t0)
		require.True(t, ok)
		assert.Equal(t, float64(0), effSym.ScaleFactor)
		assert.InDelta(t, 100.42, v.Value.(float64), 1e-9)

		v, _, ok = selectCandidate(sym, "", profiledefinition.MetricsConfigOption{}, map[int]valuestore.ResultValue{
			0: {Value: uint32WrapPeriod - 1000},
		}, state, selectionStateKey{metricName: sym.Name}, t0.Add(time.Duration(wrapSec-10-100.42)*time.Second))
		require.True(t, ok)
		assert.InDelta(t, wrapSec-10, v.Value.(float64), 1e-6)

		v, _, ok = selectCandidate(sym, "", profiledefinition.MetricsConfigOption{}, map[int]valuestore.ResultValue{
			0: {Value: float64(500)},
		}, state, selectionStateKey{metricName: sym.Name}, t0.Add(time.Duration(wrapSec+5-100.42)*time.Second))
		require.True(t, ok)
		assert.InDelta(t, wrapSec+5, v.Value.(float64), 1e-6)
	})

	t.Run("rollover_safe with multiple secondary candidates picks max valid secondary", func(t *testing.T) {
		state := NewMetricSelectionState()
		sym := profiledefinition.SymbolConfig{
			Name:              checkconfig.UptimeMetricName,
			MetricType:        profiledefinition.ProfileMetricTypeGauge,
			SelectionStrategy: profiledefinition.MetricSelectionStrategyRolloverSafe,
			Candidates: []profiledefinition.SymbolConfig{
				{OID: testSysUpTimeOID},
				{OID: "1.3.6.1.2.1.25.1.1.0"},
				{OID: testSnmpEngineTimeOID, ScaleFactor: 100},
			},
		}

		v, _, ok := selectCandidate(sym, "", profiledefinition.MetricsConfigOption{}, map[int]valuestore.ResultValue{
			0: {Value: float64(1000)},
			1: {Value: float64(50000)},
			2: {Value: float64(148089600)},
		}, state, selectionStateKey{metricName: sym.Name}, t0)
		require.True(t, ok)
		assert.Equal(t, float64(14808960000), v.Value.(float64))
	})

	t.Run("rollover_safe secondary candidate switch at primary 2^32 wrap boundary does not trigger false reset", func(t *testing.T) {
		sym := profiledefinition.SymbolConfig{
			Name:              checkconfig.UptimeMetricName,
			MetricType:        profiledefinition.ProfileMetricTypeGauge,
			SelectionStrategy: profiledefinition.MetricSelectionStrategyRolloverSafe,
			Candidates: []profiledefinition.SymbolConfig{
				{OID: testSysUpTimeOID},
				{OID: "1.3.6.1.2.1.25.1.1.0"},                  // secondary 1 (centiseconds)
				{OID: testSnmpEngineTimeOID, ScaleFactor: 100}, // secondary 2 (seconds -> cs)
			},
		}

		// Subcase A: secondary 2 was the winner on Poll 1 and disappears at the wrap boundary,
		// leaving lower secondary 1 which was also observed on Poll 1 and advanced monotonically.
		stateA := NewMetricSelectionState()
		prevPrimary := uint32WrapPeriod - 1000 // 10s before 4th wrap
		sec2Poll1Sec := (3*uint32WrapPeriod + prevPrimary) / 100
		sec1Poll1CS := float64(500000)

		v, _, ok := selectCandidate(sym, "", profiledefinition.MetricsConfigOption{}, map[int]valuestore.ResultValue{
			0: {Value: prevPrimary},
			1: {Value: sec1Poll1CS},
			2: {Value: sec2Poll1Sec},
		}, stateA, selectionStateKey{metricName: sym.Name}, t0)
		require.True(t, ok)
		assert.Equal(t, 3*uint32WrapPeriod+prevPrimary, v.Value.(float64))

		// Poll 2 (+15s): secondary 2 disappears, primary wraps to 500, secondary 1 advances +1500.
		// Must NOT treat switch from sec2 -> lower sec1 as a reset; preserves wrap continuity at 4*2^32 + 500.
		v, _, ok = selectCandidate(sym, "", profiledefinition.MetricsConfigOption{}, map[int]valuestore.ResultValue{
			0: {Value: float64(500)},
			1: {Value: sec1Poll1CS + 1500},
		}, stateA, selectionStateKey{metricName: sym.Name}, t0.Add(15*time.Second))
		require.True(t, ok)
		assert.Equal(t, 4*uint32WrapPeriod+500, v.Value.(float64))

		// Subcase B: secondary 2 disappears at wrap and a previously unseen lower secondary 1 appears
		// (rate history was established on prior polls).
		stateB := NewMetricSelectionState()
		p0 := uint32WrapPeriod - 2500
		p1 := uint32WrapPeriod - 1000
		_, _, ok = selectCandidate(sym, "", profiledefinition.MetricsConfigOption{}, map[int]valuestore.ResultValue{
			0: {Value: p0},
			2: {Value: (3*uint32WrapPeriod + p0) / 100},
		}, stateB, selectionStateKey{metricName: sym.Name}, t0)
		require.True(t, ok)
		_, _, ok = selectCandidate(sym, "", profiledefinition.MetricsConfigOption{}, map[int]valuestore.ResultValue{
			0: {Value: p1},
			2: {Value: (3*uint32WrapPeriod + p1) / 100},
		}, stateB, selectionStateKey{metricName: sym.Name}, t0.Add(15*time.Second))
		require.True(t, ok)

		// Poll 3 (+15s): secondary 2 disappears, unseen lower secondary 1 appears, primary wraps to 500.
		v, _, ok = selectCandidate(sym, "", profiledefinition.MetricsConfigOption{}, map[int]valuestore.ResultValue{
			0: {Value: float64(500)},
			1: {Value: float64(123456)},
		}, stateB, selectionStateKey{metricName: sym.Name}, t0.Add(30*time.Second))
		require.True(t, ok)
		assert.Equal(t, 4*uint32WrapPeriod+500, v.Value.(float64))
	})

	t.Run("rollover_safe preserves wrap continuity when one secondary resets while another advances continuously", func(t *testing.T) {
		sym := profiledefinition.SymbolConfig{
			Name:              checkconfig.UptimeMetricName,
			MetricType:        profiledefinition.ProfileMetricTypeGauge,
			SelectionStrategy: profiledefinition.MetricSelectionStrategyRolloverSafe,
			Candidates: []profiledefinition.SymbolConfig{
				{OID: testSysUpTimeOID},
				{OID: "1.3.6.1.2.1.25.1.1.0"},                  // secondary 1 (centiseconds)
				{OID: testSnmpEngineTimeOID, ScaleFactor: 100}, // secondary 2 (seconds -> cs)
			},
		}

		state := NewMetricSelectionState()
		prevPrimary := uint32WrapPeriod - 1000 // 10s before 4th wrap
		sec2Poll1Sec := (3*uint32WrapPeriod + prevPrimary) / 100
		sec1Poll1CS := float64(500000)

		// Poll 1: establish 3-wrap offset with both secondaries present.
		v, _, ok := selectCandidate(sym, "", profiledefinition.MetricsConfigOption{}, map[int]valuestore.ResultValue{
			0: {Value: prevPrimary},
			1: {Value: sec1Poll1CS},
			2: {Value: sec2Poll1Sec},
		}, state, selectionStateKey{metricName: sym.Name}, t0)
		require.True(t, ok)
		assert.Equal(t, 3*uint32WrapPeriod+prevPrimary, v.Value.(float64))

		// Poll 2 (+15s): secondary 2 resets (e.g., SNMP engine restart to 5s = 500cs) right at
		// primary's 2^32 wrap to 500cs, while secondary 1 advances continuously by +1500cs.
		// Wrap must still be validated via continuous secondary 1 -> 4*2^32 + 500.
		v, _, ok = selectCandidate(sym, "", profiledefinition.MetricsConfigOption{}, map[int]valuestore.ResultValue{
			0: {Value: float64(500)},
			1: {Value: sec1Poll1CS + 1500},
			2: {Value: float64(5)},
		}, state, selectionStateKey{metricName: sym.Name}, t0.Add(15*time.Second))
		require.True(t, ok)
		assert.Equal(t, 4*uint32WrapPeriod+500, v.Value.(float64))
	})
}

func TestReportMetrics_UptimeEmitsOnceAndDoesNotAutoProbe(t *testing.T) {
	t.Run("without sysUpTimeInstance in metrics list, nothing is emitted automatically", func(t *testing.T) {
		sender := mocksender.NewMockSender(t, "123")
		sender.On("Gauge", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()
		ms := NewMetricSender(sender, "", nil, MakeInterfaceBandwidthState())

		values := &valuestore.ResultValueStore{
			ScalarValues: valuestore.ScalarResultValuesType{
				testSysUpTimeOID:      {Value: float64(1000)},
				testSnmpEngineTimeOID: {Value: float64(5000)},
			},
		}
		ms.ReportMetrics(nil, values, []string{"env:test"}, "default:1.2.3.4")
		sender.AssertNotCalled(t, "Gauge", "snmp.sysUpTimeInstance", mock.Anything, mock.Anything, mock.Anything)
	})

	t.Run("defensive single-emission guard deduplicates duplicate sysUpTimeInstance definitions", func(t *testing.T) {
		sender := mocksender.NewMockSender(t, "123")
		sender.On("Gauge", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return()
		ms := NewMetricSender(sender, "", nil, MakeInterfaceBandwidthState())

		metrics := []profiledefinition.MetricsConfig{
			{Symbol: profiledefinition.SymbolConfig{OID: "1.3.6.1.4.1.9999.1.0", Name: checkconfig.UptimeMetricName, ScaleFactor: 100}},
			{Symbol: profiledefinition.SymbolConfig{OID: testSysUpTimeOID, Name: checkconfig.UptimeMetricName}},
		}
		values := &valuestore.ResultValueStore{
			ScalarValues: valuestore.ScalarResultValuesType{
				"1.3.6.1.4.1.9999.1.0": {Value: float64(777)},
				testSysUpTimeOID:       {Value: float64(12345)},
			},
		}
		ms.ReportMetrics(metrics, values, []string{"env:test"}, "default:1.2.3.4")
		sender.AssertMetric(t, "Gauge", "snmp.sysUpTimeInstance", float64(77700), "", []string{"env:test"})
		sender.AssertNumberOfCalls(t, "Gauge", 1)
	})
}
