// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && nvml

package prm

import (
	"encoding/binary"
	"math"
	"testing"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/stretchr/testify/require"
)

func TestPackUnpackTLVRoundTrip(t *testing.T) {
	expected := make(map[string]uint64, len(PLRCounterFields))
	payload := make([]byte, ppcntSizeBytes)
	binary.BigEndian.PutUint32(payload[0:4], PPCNTGroupPLR)

	offset := 8
	for i, field := range PLRCounterFields {
		value := uint64(i+1)<<32 | uint64(100+i)
		expected[field] = value
		binary.BigEndian.PutUint32(payload[offset:offset+4], uint32(value>>32))
		offset += 4
		binary.BigEndian.PutUint32(payload[offset:offset+4], uint32(value))
		offset += 4
	}

	packet := packTLV(ppcntRegID, ppcntSizeBytes, payload)
	metrics, err := UnpackTLV(packet)
	require.NoError(t, err)
	require.Equal(t, expected, metrics)
}

func TestQueryPortCounters(t *testing.T) {
	mockDevice := setupMockDevice(func(device *testDevice) {
		device.readWritePRM = func(buffer *nvml.PRMTLV_v1) error {
			port := int(binary.BigEndian.Uint32(buffer.InData[20:24]) >> 16)
			response := makePLRResponseBytes(uint64(port * 100))
			copy(buffer.InData[:], response)
			return nil
		}
	})

	counters, err := QueryPortCounters(mockDevice, PPCNTGroupPLR, 2)
	require.NoError(t, err)
	require.Len(t, counters, len(PLRCounterFields))
	require.Equal(t, uint64(200), counters[PLRCounterFields[0]])
}

func TestQueryPortCountersError(t *testing.T) {
	mockDevice := setupMockDevice(func(device *testDevice) {
		device.readWritePRM = func(_ *nvml.PRMTLV_v1) error {
			return nvml.ERROR_UNKNOWN
		}
	})

	_, err := QueryPortCounters(mockDevice, PPCNTGroupPLR, 1)
	require.Error(t, err)
	require.ErrorContains(t, err, "issue raw PRM query")
}

func makePLRResponseBytes(seed uint64) []byte {
	payload := make([]byte, ppcntSizeBytes)
	binary.BigEndian.PutUint32(payload[0:4], PPCNTGroupPLR)
	offset := 8
	for i := range PLRCounterFields {
		value := seed + uint64(i)
		binary.BigEndian.PutUint32(payload[offset:offset+4], uint32(value>>32))
		offset += 4
		binary.BigEndian.PutUint32(payload[offset:offset+4], uint32(value))
		offset += 4
	}
	return packTLV(ppcntRegID, ppcntSizeBytes, payload)
}

func setupMockDevice(customize func(device *testDevice)) Device {
	device := &testDevice{arch: nvml.DEVICE_ARCH_BLACKWELL}
	if customize != nil {
		customize(device)
	}
	return device
}

func TestDecodeCounterValue(t *testing.T) {
	tests := []struct {
		name  string
		typ   nvml.ValueType
		put   func(b []byte)
		want  uint64
		wantO bool
	}{
		{"ushort", nvml.VALUE_TYPE_UNSIGNED_SHORT, func(b []byte) { binary.NativeEndian.PutUint16(b, 65535) }, 65535, true},
		{"uint", nvml.VALUE_TYPE_UNSIGNED_INT, func(b []byte) { binary.NativeEndian.PutUint32(b, 70000) }, 70000, true},
		{"ull", nvml.VALUE_TYPE_UNSIGNED_LONG_LONG, func(b []byte) { binary.NativeEndian.PutUint64(b, 1<<40) }, 1 << 40, true},
		{"negative int", nvml.VALUE_TYPE_SIGNED_INT, func(b []byte) { binary.NativeEndian.PutUint32(b, 0xFFFFFFFF) }, 0, false},
		{"double", nvml.VALUE_TYPE_DOUBLE, func(b []byte) { binary.NativeEndian.PutUint64(b, math.Float64bits(12.0)) }, 12, true},
		{"unknown type", nvml.ValueType(99), func([]byte) {}, 0, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			v := nvml.PRMCounterValue_v1{OutputType: uint32(tt.typ)}
			tt.put(v.OutputValue[:])
			got, ok := decodeCounterValue(v)
			require.Equal(t, tt.wantO, ok)
			if ok {
				require.Equal(t, tt.want, got)
			}
		})
	}
}

func TestQueryTypedCountersErrorAndStatus(t *testing.T) {
	_, err := queryTypedCounters(&testDevice{}, recoveryCounterNames, 1)
	require.ErrorIs(t, err, nvml.ERROR_NOT_SUPPORTED)

	dev := &testDevice{readCounters: func(_ []nvml.PRMCounterId, _ int) ([]nvml.PRMCounter_v1, error) {
		return []nvml.PRMCounter_v1{
			{CounterId: uint32(nvml.PRM_COUNTER_ID_PPCNT_RECOVERY_CTRS_TIME_SINCE_LAST_RECOVERY), CounterValue: makeULLValue(5)},
			{CounterId: uint32(nvml.PRM_COUNTER_ID_PPCNT_RECOVERY_CTRS_TIME_BETWEEN_LAST_TWO_RECOVERIES), CounterValue: nvml.PRMCounterValue_v1{Status: uint32(nvml.ERROR_NO_PERMISSION)}},
			{CounterId: uint32(nvml.PRM_COUNTER_ID_NONE), CounterValue: makeULLValue(7)},
		}, nil
	}}
	got, err := queryTypedCounters(dev, recoveryCounterNames, 1)
	require.NoError(t, err)
	require.Equal(t, map[string]uint64{RecoveryTimeSinceLastMetric: 5}, got)
}
