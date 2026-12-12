// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && nvml

package nvidia

import (
	"testing"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/gpu/testutil"
	"github.com/DataDog/datadog-agent/pkg/metrics"
)

func TestNVLinkFieldsCollectorQueriesAllConfiguredPorts(t *testing.T) {
	var requests [][]nvml.FieldValue
	device := setupMockDevice(t, testutil.WithCustomHook(func(d *testutil.MockDevice) {
		d.GetFieldValuesFunc = func(fv []nvml.FieldValue) nvml.Return {
			require.NotEmpty(t, fv)
			for i := range fv {
				if fv[i].FieldId == nvml.FI_DEV_NVLINK_LINK_COUNT {
					testutil.ApplyMockFieldValue(&fv[i], testutil.NewFieldValue(3))
					continue
				}
				testutil.ApplyMockFieldValue(&fv[i], testutil.DefaultFieldValues[fv[i].FieldId])
			}
			if fv[0].FieldId != nvml.FI_DEV_NVLINK_LINK_COUNT && fv[0].FieldId != nvml.FI_DEV_C2C_LINK_COUNT {
				requests = append(requests, append([]nvml.FieldValue(nil), fv...))
			}
			return nvml.SUCCESS
		}
	}), testutil.WithNVLinkLinkCount(3))

	collector, err := newNVLinkFieldsCollectorWithMetrics(device, map[uint32]nvlinkFieldValueMetric{
		nvml.FI_DEV_NVLINK_COUNT_XMIT_DISCARDS: {
			name:         "nvlink.tx.discards",
			fieldValueID: nvml.FI_DEV_NVLINK_COUNT_XMIT_DISCARDS,
			metricType:   metrics.GaugeType,
		},
		nvml.FI_DEV_NVLINK_COUNT_RCV_ERRORS: {
			name:         "nvlink.errors.rx",
			fieldValueID: nvml.FI_DEV_NVLINK_COUNT_RCV_ERRORS,
			metricType:   metrics.GaugeType,
		},
	})
	require.NoError(t, err)
	_, err = collector.Collect()
	require.NoError(t, err)

	require.Len(t, requests, 4, "one initialization request per port plus one batched collection request")
	var requestedFieldsAndScopes [][2]uint32
	for _, request := range requests[3] {
		requestedFieldsAndScopes = append(requestedFieldsAndScopes, [2]uint32{request.FieldId, request.ScopeId})
	}
	require.ElementsMatch(t, [][2]uint32{
		{nvml.FI_DEV_NVLINK_COUNT_XMIT_DISCARDS, 0},
		{nvml.FI_DEV_NVLINK_COUNT_XMIT_DISCARDS, 1},
		{nvml.FI_DEV_NVLINK_COUNT_XMIT_DISCARDS, 2},
		{nvml.FI_DEV_NVLINK_COUNT_RCV_ERRORS, 0},
		{nvml.FI_DEV_NVLINK_COUNT_RCV_ERRORS, 1},
		{nvml.FI_DEV_NVLINK_COUNT_RCV_ERRORS, 2},
	}, requestedFieldsAndScopes)
}

func TestNVLinkFieldsCollectorQueriesForcedScopeForEachPort(t *testing.T) {
	var requests [][]nvml.FieldValue
	device := setupMockDevice(t, testutil.WithCustomHook(func(d *testutil.MockDevice) {
		d.GetFieldValuesFunc = func(fv []nvml.FieldValue) nvml.Return {
			for i := range fv {
				if fv[i].FieldId == nvml.FI_DEV_NVLINK_LINK_COUNT {
					testutil.ApplyMockFieldValue(&fv[i], testutil.NewFieldValue(3))
					continue
				}
				testutil.ApplyMockFieldValue(&fv[i], testutil.DefaultFieldValues[fv[i].FieldId])
			}
			if fv[0].FieldId != nvml.FI_DEV_NVLINK_LINK_COUNT && fv[0].FieldId != nvml.FI_DEV_C2C_LINK_COUNT {
				requests = append(requests, append([]nvml.FieldValue(nil), fv...))
			}
			return nvml.SUCCESS
		}
	}), testutil.WithNVLinkLinkCount(3))

	scopeID := uint32(0)
	collector, err := newNVLinkFieldsCollectorWithMetrics(device, map[uint32]nvlinkFieldValueMetric{
		nvml.FI_DEV_NVLINK_SPEED_MBPS_COMMON: {
			name:              "nvlink.speed",
			fieldValueID:      nvml.FI_DEV_NVLINK_SPEED_MBPS_COMMON,
			forceScopeIDValue: &scopeID,
			metricType:        metrics.GaugeType,
		},
	})
	require.NoError(t, err)
	collected, err := collector.Collect()
	require.NoError(t, err)
	require.Len(t, requests, 4)

	var commonSpeedRequests []nvml.FieldValue
	for _, request := range requests[3] {
		if request.FieldId == nvml.FI_DEV_NVLINK_SPEED_MBPS_COMMON {
			commonSpeedRequests = append(commonSpeedRequests, request)
		}
	}
	require.Len(t, commonSpeedRequests, 1)
	for _, request := range commonSpeedRequests {
		require.Equal(t, uint32(0), request.ScopeId)
	}

	var speeds []*Metric
	for _, metric := range requireMetrics(t, collected) {
		if metric.Name == "nvlink.speed" {
			speeds = append(speeds, metric)
		}
	}
	require.Len(t, speeds, 3)
	require.ElementsMatch(t, []string{
		nvlinkPortTag(1),
		nvlinkPortTag(2),
		nvlinkPortTag(3),
	}, []string{
		speeds[0].Tags()[0],
		speeds[1].Tags()[0],
		speeds[2].Tags()[0],
	})
}

func TestNVLinkFieldsCollectorAddsTotals(t *testing.T) {
	values := map[uint32]map[uint32]testutil.MockFieldValue{
		nvml.FI_DEV_NVLINK_THROUGHPUT_DATA_RX: {
			0: testutil.NewFieldValue(10),
			1: testutil.NewFieldValue(20),
			2: testutil.NewFieldValue(30),
		},
		nvml.FI_DEV_NVLINK_THROUGHPUT_RAW_TX: {
			0: testutil.NewFieldValue(1),
			1: testutil.NewFieldValue(2),
			2: testutil.NewFieldValue(3),
		},
		nvml.FI_DEV_NVLINK_COUNT_XMIT_DISCARDS: {
			0: testutil.NewFieldValue(100),
			1: testutil.NewFieldValue(200),
			2: testutil.NewFieldValue(300),
		},
	}

	device := setupMockDevice(t, testutil.WithScopedFieldValues(values), testutil.WithNVLinkLinkCount(3))

	collector, err := newNVLinkFieldsCollectorWithMetrics(device, map[uint32]nvlinkFieldValueMetric{
		nvml.FI_DEV_NVLINK_THROUGHPUT_DATA_RX: {
			name:                "nvlink.throughput.data.rx",
			fieldValueID:        nvml.FI_DEV_NVLINK_THROUGHPUT_DATA_RX,
			addTotalMetric:      true,
			metricType:          metrics.GaugeType,
			rateCalculationMode: PerSecondRateCalculation,
		},
		nvml.FI_DEV_NVLINK_THROUGHPUT_RAW_TX: {
			name:                "nvlink.throughput.raw.tx",
			fieldValueID:        nvml.FI_DEV_NVLINK_THROUGHPUT_RAW_TX,
			addTotalMetric:      true,
			metricType:          metrics.GaugeType,
			rateCalculationMode: PerSecondRateCalculation,
		},
		nvml.FI_DEV_NVLINK_COUNT_XMIT_DISCARDS: {
			name:         "nvlink.tx.discards",
			fieldValueID: nvml.FI_DEV_NVLINK_COUNT_XMIT_DISCARDS,
			metricType:   metrics.GaugeType,
		},
	})
	require.NoError(t, err)
	collected, err := collector.Collect()
	require.NoError(t, err)

	var dataRXValues []float64
	var rawTXValues []float64
	var discardValues []float64
	var dataRXTotalCount int
	var rawTXTotalCount int
	for _, metric := range requireMetrics(t, collected) {
		switch metric.Name {
		case "nvlink.throughput.data.rx":
			dataRXValues = append(dataRXValues, metric.Value)
		case "nvlink.throughput.raw.tx":
			rawTXValues = append(rawTXValues, metric.Value)
		case "nvlink.tx.discards":
			discardValues = append(discardValues, metric.Value)
		case "nvlink.throughput.data.rx.total":
			dataRXTotalCount++
			require.Equal(t, 60.0, metric.Value)
			require.Equal(t, metrics.GaugeType, metric.Type)
			require.Equal(t, PerSecondRateCalculation, metric.RateCalculationMode)
		case "nvlink.throughput.raw.tx.total":
			rawTXTotalCount++
			require.Equal(t, 6.0, metric.Value)
			require.Equal(t, metrics.GaugeType, metric.Type)
			require.Equal(t, PerSecondRateCalculation, metric.RateCalculationMode)
		case "nvlink.tx.discards.total":
			t.Fatalf("non-total metric %s should not emit a total", metric.Name)
		}
	}

	require.ElementsMatch(t, []float64{10, 20, 30}, dataRXValues)
	require.ElementsMatch(t, []float64{1, 2, 3}, rawTXValues)
	require.ElementsMatch(t, []float64{100, 200, 300}, discardValues)
	require.Equal(t, 1, dataRXTotalCount, "expected exactly one data RX total metric")
	require.Equal(t, 1, rawTXTotalCount, "expected exactly one raw TX total metric")
}

func TestNVLinkFieldsCollectorSkipsUnsupportedFieldEnrollment(t *testing.T) {
	var requestedFieldsByScope = make(map[uint32][]uint32)
	device := setupMockDevice(t, testutil.WithCustomHook(func(d *testutil.MockDevice) {
		d.GetFieldValuesFunc = func(fv []nvml.FieldValue) nvml.Return {
			for i := range fv {
				requestedFieldsByScope[fv[i].ScopeId] = append(requestedFieldsByScope[fv[i].ScopeId], fv[i].FieldId)
				if fv[i].FieldId == nvml.FI_DEV_NVLINK_LINK_COUNT {
					testutil.ApplyMockFieldValue(&fv[i], testutil.NewFieldValue(2))
					continue
				}
				if fv[i].FieldId == nvml.FI_DEV_NVLINK_COUNT_XMIT_DISCARDS {
					fv[i].NvmlReturn = uint32(nvml.ERROR_NOT_SUPPORTED)
					continue
				}

				testutil.ApplyMockFieldValue(&fv[i], testutil.NewFieldValue(uint64(fv[i].ScopeId+1)))
			}
			return nvml.SUCCESS
		}
	}), testutil.WithNVLinkLinkCount(2))

	collector, err := newNVLinkFieldsCollectorWithMetrics(device, map[uint32]nvlinkFieldValueMetric{
		nvml.FI_DEV_NVLINK_THROUGHPUT_DATA_RX: {
			name:                "nvlink.throughput.data.rx",
			fieldValueID:        nvml.FI_DEV_NVLINK_THROUGHPUT_DATA_RX,
			addTotalMetric:      true,
			metricType:          metrics.GaugeType,
			rateCalculationMode: PerSecondRateCalculation,
		},
		nvml.FI_DEV_NVLINK_COUNT_XMIT_DISCARDS: {
			name:         "nvlink.tx.discards",
			fieldValueID: nvml.FI_DEV_NVLINK_COUNT_XMIT_DISCARDS,
			metricType:   metrics.GaugeType,
		},
	})
	require.NoError(t, err)

	for _, request := range collector.requests {
		require.NotEqual(t, uint32(nvml.FI_DEV_NVLINK_COUNT_XMIT_DISCARDS), request.field.FieldId,
			"unsupported fields should not be enrolled")
	}

	collected, err := collector.Collect()
	require.NoError(t, err)

	for _, metric := range requireMetrics(t, collected) {
		require.NotEqual(t, "nvlink.tx.discards", metric.Name)
	}

	require.Contains(t, requestedFieldsByScope[0], uint32(nvml.FI_DEV_NVLINK_COUNT_XMIT_DISCARDS))
	require.Contains(t, requestedFieldsByScope[1], uint32(nvml.FI_DEV_NVLINK_COUNT_XMIT_DISCARDS))
}

func TestNVLinkFieldsCollectorInactivePortsDoNotRemoveActivePortMetrics(t *testing.T) {
	device := setupMockDevice(t, testutil.WithCustomHook(func(d *testutil.MockDevice) {
		d.GetFieldValuesFunc = func(fv []nvml.FieldValue) nvml.Return {
			for i := range fv {
				if fv[i].FieldId == nvml.FI_DEV_NVLINK_LINK_COUNT {
					testutil.ApplyMockFieldValue(&fv[i], testutil.NewFieldValue(6))
					continue
				}
				if fv[i].ScopeId >= 4 {
					fv[i].NvmlReturn = uint32(nvml.ERROR_NOT_SUPPORTED)
					continue
				}
				testutil.ApplyMockFieldValue(&fv[i], testutil.DefaultFieldValues[fv[i].FieldId])
			}
			return nvml.SUCCESS
		}
	}), testutil.WithNVLinkLinkCount(6))

	collector, err := newNVLinkFieldsCollectorWithMetrics(device, map[uint32]nvlinkFieldValueMetric{
		nvml.FI_DEV_NVLINK_GET_SPEED: {
			name:         "nvlink.speed",
			fieldValueID: nvml.FI_DEV_NVLINK_GET_SPEED,
			priority:     MediumLow,
			metricType:   metrics.GaugeType,
		},
	})
	require.NoError(t, err)

	collected, err := collector.Collect()
	require.NoError(t, err)

	speedMetrics := 0
	for _, metric := range requireMetrics(t, collected) {
		if metric.Name == "nvlink.speed" {
			speedMetrics++
		}
	}
	require.Equal(t, 4, speedMetrics, "active NVLink ports should still emit nvlink.speed")
}

func TestNVLinkFieldsCollectorEnrollsFieldsDespiteTransientDiscoveryErrors(t *testing.T) {
	device := setupMockDevice(t, testutil.WithCustomHook(func(d *testutil.MockDevice) {
		d.GetFieldValuesFunc = func(fv []nvml.FieldValue) nvml.Return {
			for i := range fv {
				if fv[i].FieldId == nvml.FI_DEV_NVLINK_LINK_COUNT {
					testutil.ApplyMockFieldValue(&fv[i], testutil.NewFieldValue(2))
					continue
				}
				if fv[i].ScopeId == 1 && fv[i].FieldId == nvml.FI_DEV_NVLINK_GET_SPEED {
					fv[i].NvmlReturn = uint32(nvml.ERROR_UNKNOWN)
					continue
				}
				testutil.ApplyMockFieldValue(&fv[i], testutil.DefaultFieldValues[fv[i].FieldId])
			}
			return nvml.SUCCESS
		}
	}), testutil.WithNVLinkLinkCount(2))

	collector, err := newNVLinkFieldsCollectorWithMetrics(device, map[uint32]nvlinkFieldValueMetric{
		nvml.FI_DEV_NVLINK_GET_SPEED: {
			name:         "nvlink.speed",
			fieldValueID: nvml.FI_DEV_NVLINK_GET_SPEED,
			priority:     MediumLow,
			metricType:   metrics.GaugeType,
		},
	})
	require.NoError(t, err)

	var enrolledPort2Speed bool
	for _, request := range collector.requests {
		if request.field.FieldId == nvml.FI_DEV_NVLINK_GET_SPEED && request.field.ScopeId == 1 {
			enrolledPort2Speed = true
			require.Contains(t, request.ports, 2)
		}
	}
	require.True(t, enrolledPort2Speed, "port 2 speed should be enrolled despite transient discovery error")

	_, err = collector.Collect()
	require.Error(t, err)
	require.ErrorContains(t, err, nvml.ErrorString(nvml.ERROR_UNKNOWN))
}

func TestNVLinkFieldsCollectorReturnsErrorsForUnsupportedCollectedFields(t *testing.T) {
	collecting := false
	device := setupMockDevice(t, testutil.WithCustomHook(func(d *testutil.MockDevice) {
		d.GetFieldValuesFunc = func(fv []nvml.FieldValue) nvml.Return {
			if len(fv) == 0 {
				panic("GetFieldValues called with empty fields")
			}
			for i := range fv {
				if fv[i].FieldId == nvml.FI_DEV_NVLINK_LINK_COUNT {
					testutil.ApplyMockFieldValue(&fv[i], testutil.NewFieldValue(2))
					continue
				}
				if collecting {
					fv[i].NvmlReturn = uint32(nvml.ERROR_NOT_SUPPORTED)
					continue
				}
				testutil.ApplyMockFieldValue(&fv[i], testutil.DefaultFieldValues[fv[i].FieldId])
			}
			return nvml.SUCCESS
		}
	}), testutil.WithNVLinkLinkCount(2))

	collector, err := newNVLinkFieldsCollectorWithMetrics(device, map[uint32]nvlinkFieldValueMetric{
		nvml.FI_DEV_NVLINK_COUNT_XMIT_DISCARDS: {
			name:         "nvlink.tx.discards",
			fieldValueID: nvml.FI_DEV_NVLINK_COUNT_XMIT_DISCARDS,
			metricType:   metrics.GaugeType,
		},
	})
	require.NoError(t, err)
	collecting = true

	var collected []Sample
	var collectErr error
	require.NotPanics(t, func() {
		collected, collectErr = collector.Collect()
	})
	require.Empty(t, collected)
	require.ErrorContains(t, collectErr, "failed to get field value nvlink.tx.discards for ports [1]")
	require.ErrorContains(t, collectErr, "failed to get field value nvlink.tx.discards for ports [2]")
}

func TestFieldsCollector_NvlinkSpeedPriority(t *testing.T) {
	tests := []struct {
		name             string
		unsupportedField uint32 // field ID to mark as unsupported; 0 means all supported
		expectPriority   MetricPriority
		expectValue      float64
	}{
		{
			name:           "both supported, newer wins after dedup",
			expectPriority: MediumLow,
			expectValue:    float64(testutil.DefaultFieldValues[nvml.FI_DEV_NVLINK_GET_SPEED].Value),
		},
		{
			name:             "newer unsupported, legacy selected",
			unsupportedField: nvml.FI_DEV_NVLINK_GET_SPEED,
			expectPriority:   Low,
			expectValue:      float64(testutil.DefaultFieldValues[nvml.FI_DEV_NVLINK_SPEED_MBPS_COMMON].Value),
		},
		{
			name:             "legacy unsupported, newer selected",
			unsupportedField: nvml.FI_DEV_NVLINK_SPEED_MBPS_COMMON,
			expectPriority:   MediumLow,
			expectValue:      float64(testutil.DefaultFieldValues[nvml.FI_DEV_NVLINK_GET_SPEED].Value),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			opts := []testutil.NvmlMockOption{testutil.WithNVLinkLinkCount(1)}
			if tt.unsupportedField != 0 {
				opts = append(opts, testutil.WithUnsupportedFields(tt.unsupportedField))
			}
			device := setupMockDevice(t, opts...)

			collector, err := newNVLinkFieldsCollector(device, &CollectorDependencies{})
			require.NoError(t, err)

			collected, err := collector.Collect()
			require.NoError(t, err)

			// Run through RemoveDuplicateSamples, same as the real check
			deduped := requireMetrics(t, RemoveDuplicateSamples(map[CollectorName][]Sample{
				nvlinkFields: collected,
			}))

			var nvlinkSpeed []*Metric
			for _, m := range deduped {
				if m.Name == "nvlink.speed" {
					nvlinkSpeed = append(nvlinkSpeed, m)
				}
			}

			require.Len(t, nvlinkSpeed, 1, "exactly one nvlink.speed metric should survive dedup")
			require.Equal(t, tt.expectPriority, nvlinkSpeed[0].Priority())
			require.Equal(t, tt.expectValue, nvlinkSpeed[0].Value)
		})
	}
}

func TestFieldsCollector_NvlinkErrorCounterPriority(t *testing.T) {
	tests := []struct {
		name             string
		metricName       string
		unsupportedField uint32
		expectPriority   MetricPriority
		expectValue      float64
	}{
		{
			name:           "replay newer wins after dedup",
			metricName:     "nvlink.errors.replay",
			expectPriority: MediumLow,
			expectValue:    float64(testutil.DefaultFieldValues[nvml.FI_DEV_NVLINK_ERROR_DL_REPLAY].Value),
		},
		{
			name:             "replay legacy selected when newer unsupported",
			metricName:       "nvlink.errors.replay",
			unsupportedField: nvml.FI_DEV_NVLINK_ERROR_DL_REPLAY,
			expectPriority:   Low,
			expectValue:      float64(testutil.DefaultFieldValues[nvml.FI_DEV_NVLINK_REPLAY_ERROR_COUNT_TOTAL].Value),
		},
		{
			name:           "crc.flit newer wins after dedup",
			metricName:     "nvlink.errors.crc.flit",
			expectPriority: MediumLow,
			expectValue:    float64(testutil.DefaultFieldValues[nvml.FI_DEV_NVLINK_ERROR_DL_CRC].Value),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			opts := []testutil.NvmlMockOption{testutil.WithNVLinkLinkCount(1)}
			if tt.unsupportedField != 0 {
				opts = append(opts, testutil.WithUnsupportedFields(tt.unsupportedField))
			}
			device := setupMockDevice(t, opts...)

			collector, err := newNVLinkFieldsCollector(device, nil)
			require.NoError(t, err)

			collected, err := collector.Collect()
			require.NoError(t, err)

			deduped := requireMetrics(t, RemoveDuplicateSamples(map[CollectorName][]Sample{
				nvlinkFields: collected,
			}))

			var matches []*Metric
			for _, m := range deduped {
				if m.Name == tt.metricName {
					matches = append(matches, m)
				}
			}

			require.Len(t, matches, 1, "exactly one %s metric should survive dedup", tt.metricName)
			require.Equal(t, tt.expectPriority, matches[0].Priority())
			require.Equal(t, tt.expectValue, matches[0].Value)
		})
	}
}

func TestNVlinkFieldsCollectorTreatsInvalidArgumentAsUnsupportedOnlyWhenConfigured(t *testing.T) {
	device := setupMockDevice(t, testutil.WithInvalidArgumentFields(nvml.FI_DEV_NVLINK_COUNT_EFFECTIVE_ERRORS), testutil.WithNVLinkLinkCount(1))

	collector, err := newNVLinkFieldsCollector(device, &CollectorDependencies{})
	require.NoError(t, err)

	fc, ok := collector.(*nvlinkFieldsCollector)
	require.True(t, ok, "expected *nvlinkFieldsCollector")
	require.NotEmpty(t, fc.requests)

	for _, request := range fc.requests {
		require.NotEqual(t, uint32(nvml.FI_DEV_NVLINK_COUNT_EFFECTIVE_ERRORS), request.field.FieldId,
			"nvlink.errors.effective should not be enrolled when INVALID_ARGUMENT is mapped to unsupported")
	}
}

func TestDecodeNvlinkBER(t *testing.T) {
	tests := []struct {
		name      string
		raw       uint64
		valueType nvml.ValueType
		expected  float64
	}{
		{name: "healthy link sentinel 0xFFF", raw: 0xFFF, valueType: nvml.VALUE_TYPE_UNSIGNED_LONG_LONG, expected: 15e-255},
		{name: "zero", raw: 0, valueType: nvml.VALUE_TYPE_UNSIGNED_LONG_LONG, expected: 0},
		{name: "1.5e-12", raw: 15<<8 | 13, valueType: nvml.VALUE_TYPE_UNSIGNED_LONG_LONG, expected: 15e-13},
		{name: "exponent zero", raw: 3 << 8, valueType: nvml.VALUE_TYPE_UNSIGNED_LONG_LONG, expected: 3},
		{name: "ignores bits above mantissa", raw: 0xF000 | 2<<8 | 9, valueType: nvml.VALUE_TYPE_UNSIGNED_LONG_LONG, expected: 2e-9},
		{name: "unsigned int value type", raw: 7<<8 | 5, valueType: nvml.VALUE_TYPE_UNSIGNED_INT, expected: 7e-5},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var fv nvml.FieldValue
			testutil.ApplyMockFieldValue(&fv, testutil.MockFieldValue{Value: tt.raw, ValueType: tt.valueType, Return: nvml.SUCCESS})

			value, err := decodeNvlinkBER(nvml.ValueType(fv.ValueType), fv.Value)
			require.NoError(t, err)
			if tt.expected == 0 {
				require.Zero(t, value)
				return
			}
			// Use a relative tolerance: absolute deltas are meaningless at these magnitudes.
			require.InEpsilon(t, tt.expected, value, 1e-9)
		})
	}
}

func TestNVLinkFieldsCollectorDecodesBERFields(t *testing.T) {
	values := map[uint32]map[uint32]testutil.MockFieldValue{
		nvml.FI_DEV_NVLINK_COUNT_EFFECTIVE_BER: {
			0: testutil.NewFieldValue(0xFFF),
			1: testutil.NewFieldValue(15<<8 | 13),
		},
		nvml.FI_DEV_NVLINK_COUNT_SYMBOL_BER: {
			0: testutil.NewFieldValue(1<<8 | 20),
			1: testutil.NewFieldValue(9<<8 | 3),
		},
	}
	device := setupMockDevice(t, testutil.WithScopedFieldValues(values), testutil.WithNVLinkLinkCount(2))

	collector, err := newNVLinkFieldsCollectorWithMetrics(device, map[uint32]nvlinkFieldValueMetric{
		nvml.FI_DEV_NVLINK_COUNT_EFFECTIVE_BER: nvlinkFieldsMetrics[nvml.FI_DEV_NVLINK_COUNT_EFFECTIVE_BER],
		nvml.FI_DEV_NVLINK_COUNT_SYMBOL_BER:    nvlinkFieldsMetrics[nvml.FI_DEV_NVLINK_COUNT_SYMBOL_BER],
	})
	require.NoError(t, err)

	collected, err := collector.Collect()
	require.NoError(t, err)

	got := make(map[string]map[string]float64)
	for _, metric := range requireMetrics(t, collected) {
		require.Equal(t, metrics.GaugeType, metric.Type)
		if got[metric.Name] == nil {
			got[metric.Name] = make(map[string]float64)
		}
		require.Len(t, metric.Tags(), 1)
		got[metric.Name][metric.Tags()[0]] = metric.Value
	}

	expected := map[string]map[string]float64{
		"nvlink.ber.effective": {nvlinkPortTag(1): 15e-255, nvlinkPortTag(2): 15e-13},
		"nvlink.ber.symbol":    {nvlinkPortTag(1): 1e-20, nvlinkPortTag(2): 9e-3},
	}
	require.Len(t, got, len(expected))
	for name, byPort := range expected {
		require.Len(t, got[name], len(byPort), "metric %s", name)
		for port, value := range byPort {
			require.InEpsilon(t, value, got[name][port], 1e-9, "metric %s port %s", name, port)
		}
	}
}

func TestNVLinkRecoveryFieldsShareMetricName(t *testing.T) {
	// Blackwell reports recovery through field 215 (ERROR_DL_* is unsupported there),
	// older architectures through the legacy fields. They must map to the same metric
	// and not outrank the stateless collector (Medium).
	m, ok := nvlinkFieldsMetrics[nvml.FI_DEV_NVLINK_COUNT_LINK_RECOVERY_EVENTS]
	require.True(t, ok)
	require.Equal(t, "nvlink.errors.recovery", m.name)
	require.Equal(t, metrics.GaugeType, m.metricType)
	require.Equal(t, MediumLow, m.priority)
	require.Equal(t, nvlinkFieldsMetrics[nvml.FI_DEV_NVLINK_ERROR_DL_RECOVERY].name, m.name)
}
