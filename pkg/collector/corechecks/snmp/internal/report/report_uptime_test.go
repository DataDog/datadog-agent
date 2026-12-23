// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package report

import (
	"math"
	"testing"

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

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			val, ok := selectBestUptime(tt.values)
			assert.Equal(t, tt.expectedOK, ok)
			assert.Equal(t, tt.expectedValue, val)
		})
	}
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
