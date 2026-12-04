// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && nvml

package prm

import (
	"encoding/binary"
	"fmt"
	"math"
	"strconv"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
)

// Device is the minimal GPU device interface needed for PRM queries.
type Device interface {
	GetArchitecture() (nvml.DeviceArchitecture, error)
	//nolint:revive // Maintaining consistency with go-nvml API naming
	ReadWritePRM_v1(buffer *nvml.PRMTLV_v1) error
	//nolint:revive // Maintaining consistency with go-nvml API naming
	ReadPRMCounters_v1(counters []nvml.PRMCounterId, localPort int) ([]nvml.PRMCounter_v1, error)
}

// CounterKey returns the key under which a typed counter is stored in PRMResponse.Counters.
func CounterKey(counterID int) string {
	return strconv.Itoa(counterID)
}

// QueryTypedCounters reads typed PRM counters for a port. Counters whose individual status is not
// success, or whose value cannot be decoded as a non-negative integer, are omitted from the result so
// that one unsupported counter does not hide the others. An error is only returned when the whole
// call fails (for instance NOT_SUPPORTED or NO_PERMISSION).
func QueryTypedCounters(device Device, counterIDs []int, port int) (map[string]uint64, error) {
	ids := make([]nvml.PRMCounterId, len(counterIDs))
	for i, id := range counterIDs {
		ids[i] = nvml.PRMCounterId(id)
	}

	counters, err := device.ReadPRMCounters_v1(ids, port)
	if err != nil {
		return nil, fmt.Errorf("issue typed PRM query: %w", err)
	}

	result := make(map[string]uint64, len(counters))
	for _, counter := range counters {
		if nvml.Return(counter.CounterValue.Status) != nvml.SUCCESS {
			continue
		}
		value, ok := decodeCounterValue(counter.CounterValue)
		if !ok {
			continue
		}
		result[CounterKey(int(counter.CounterId))] = value
	}
	return result, nil
}

// decodeCounterValue decodes the nvmlValue_t union (native byte order) according to its type tag.
func decodeCounterValue(v nvml.PRMCounterValue_v1) (uint64, bool) {
	raw := v.OutputValue[:]
	switch nvml.ValueType(v.OutputType) {
	case nvml.VALUE_TYPE_UNSIGNED_SHORT:
		return uint64(binary.NativeEndian.Uint16(raw)), true
	case nvml.VALUE_TYPE_UNSIGNED_INT:
		return uint64(binary.NativeEndian.Uint32(raw)), true
	case nvml.VALUE_TYPE_UNSIGNED_LONG, nvml.VALUE_TYPE_UNSIGNED_LONG_LONG:
		return binary.NativeEndian.Uint64(raw), true
	case nvml.VALUE_TYPE_SIGNED_INT:
		n := int32(binary.NativeEndian.Uint32(raw))
		return uint64(n), n >= 0
	case nvml.VALUE_TYPE_SIGNED_LONG_LONG:
		n := int64(binary.NativeEndian.Uint64(raw))
		return uint64(n), n >= 0
	case nvml.VALUE_TYPE_DOUBLE:
		f := math.Float64frombits(binary.NativeEndian.Uint64(raw))
		return uint64(f), f >= 0 && !math.IsInf(f, 0) && !math.IsNaN(f) && f < math.MaxUint64
	}
	return 0, false
}

// QueryPortCounters issues a raw PRM query for a device/port/group and returns the decoded counters.
func QueryPortCounters(device Device, group int, port int) (map[string]uint64, error) {
	tlvBytes := PackPPCNTTLV(uint32(group), uint32(port))
	var prm nvml.PRMTLV_v1
	if len(tlvBytes) > len(prm.InData) {
		return nil, fmt.Errorf("PPCNT TLV payload too large: %d", len(tlvBytes))
	}

	prm.DataSize = uint32(len(tlvBytes))
	copy(prm.InData[:], tlvBytes)

	if err := device.ReadWritePRM_v1(&prm); err != nil {
		return nil, fmt.Errorf("issue raw PRM query: %w", err)
	}

	return UnpackTLV(prm.InData[:])
}
