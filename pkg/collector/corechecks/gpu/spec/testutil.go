// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && nvml && test

package spec

import (
	"slices"
	"testing"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/gpu/testutil"
)

var nvmlFieldNameToFieldID = map[string]uint32{
	"FI_DEV_MEMORY_TEMP":                                  nvml.FI_DEV_MEMORY_TEMP,
	"FI_DEV_NVLINK_LINK_COUNT":                            nvml.FI_DEV_NVLINK_LINK_COUNT,
	"FI_DEV_NVLINK_THROUGHPUT_DATA_RX":                    nvml.FI_DEV_NVLINK_THROUGHPUT_DATA_RX,
	"FI_DEV_NVLINK_THROUGHPUT_DATA_TX":                    nvml.FI_DEV_NVLINK_THROUGHPUT_DATA_TX,
	"FI_DEV_NVLINK_THROUGHPUT_RAW_RX":                     nvml.FI_DEV_NVLINK_THROUGHPUT_RAW_RX,
	"FI_DEV_NVLINK_THROUGHPUT_RAW_TX":                     nvml.FI_DEV_NVLINK_THROUGHPUT_RAW_TX,
	"FI_DEV_NVLINK_SPEED_MBPS_COMMON":                     nvml.FI_DEV_NVLINK_SPEED_MBPS_COMMON,
	"FI_DEV_NVLINK_GET_SPEED":                             nvml.FI_DEV_NVLINK_GET_SPEED,
	"FI_DEV_NVSWITCH_CONNECTED_LINK_COUNT":                nvml.FI_DEV_NVSWITCH_CONNECTED_LINK_COUNT,
	"FI_DEV_NVLINK_CRC_DATA_ERROR_COUNT_TOTAL":            nvml.FI_DEV_NVLINK_CRC_DATA_ERROR_COUNT_TOTAL,
	"FI_DEV_NVLINK_CRC_FLIT_ERROR_COUNT_TOTAL":            nvml.FI_DEV_NVLINK_CRC_FLIT_ERROR_COUNT_TOTAL,
	"FI_DEV_NVLINK_ECC_DATA_ERROR_COUNT_TOTAL":            nvml.FI_DEV_NVLINK_ECC_DATA_ERROR_COUNT_TOTAL,
	"FI_DEV_NVLINK_RECOVERY_ERROR_COUNT_TOTAL":            nvml.FI_DEV_NVLINK_RECOVERY_ERROR_COUNT_TOTAL,
	"FI_DEV_NVLINK_REPLAY_ERROR_COUNT_TOTAL":              nvml.FI_DEV_NVLINK_REPLAY_ERROR_COUNT_TOTAL,
	"FI_DEV_NVLINK_ERROR_DL_REPLAY":                       nvml.FI_DEV_NVLINK_ERROR_DL_REPLAY,
	"FI_DEV_NVLINK_ERROR_DL_RECOVERY":                     nvml.FI_DEV_NVLINK_ERROR_DL_RECOVERY,
	"FI_DEV_NVLINK_ERROR_DL_CRC":                          nvml.FI_DEV_NVLINK_ERROR_DL_CRC,
	"FI_DEV_NVLINK_COUNT_XMIT_PACKETS":                    nvml.FI_DEV_NVLINK_COUNT_XMIT_PACKETS,
	"FI_DEV_NVLINK_COUNT_RCV_PACKETS":                     nvml.FI_DEV_NVLINK_COUNT_RCV_PACKETS,
	"FI_DEV_NVLINK_COUNT_XMIT_DISCARDS":                   nvml.FI_DEV_NVLINK_COUNT_XMIT_DISCARDS,
	"FI_DEV_NVLINK_COUNT_MALFORMED_PACKET_ERRORS":         nvml.FI_DEV_NVLINK_COUNT_MALFORMED_PACKET_ERRORS,
	"FI_DEV_NVLINK_COUNT_BUFFER_OVERRUN_ERRORS":           nvml.FI_DEV_NVLINK_COUNT_BUFFER_OVERRUN_ERRORS,
	"FI_DEV_NVLINK_COUNT_RCV_ERRORS":                      nvml.FI_DEV_NVLINK_COUNT_RCV_ERRORS,
	"FI_DEV_NVLINK_COUNT_RCV_REMOTE_ERRORS":               nvml.FI_DEV_NVLINK_COUNT_RCV_REMOTE_ERRORS,
	"FI_DEV_NVLINK_COUNT_RCV_GENERAL_ERRORS":              nvml.FI_DEV_NVLINK_COUNT_RCV_GENERAL_ERRORS,
	"FI_DEV_NVLINK_COUNT_LOCAL_LINK_INTEGRITY_ERRORS":     nvml.FI_DEV_NVLINK_COUNT_LOCAL_LINK_INTEGRITY_ERRORS,
	"FI_DEV_NVLINK_COUNT_LINK_RECOVERY_EVENTS":            nvml.FI_DEV_NVLINK_COUNT_LINK_RECOVERY_EVENTS,
	"FI_DEV_NVLINK_COUNT_LINK_RECOVERY_SUCCESSFUL_EVENTS": nvml.FI_DEV_NVLINK_COUNT_LINK_RECOVERY_SUCCESSFUL_EVENTS,
	"FI_DEV_NVLINK_COUNT_LINK_RECOVERY_FAILED_EVENTS":     nvml.FI_DEV_NVLINK_COUNT_LINK_RECOVERY_FAILED_EVENTS,
	"FI_DEV_NVLINK_COUNT_EFFECTIVE_ERRORS":                nvml.FI_DEV_NVLINK_COUNT_EFFECTIVE_ERRORS,
	"FI_DEV_NVLINK_COUNT_FEC_HISTORY_0":                   nvml.FI_DEV_NVLINK_COUNT_FEC_HISTORY_0,
	"FI_DEV_NVLINK_COUNT_FEC_HISTORY_1":                   nvml.FI_DEV_NVLINK_COUNT_FEC_HISTORY_1,
	"FI_DEV_NVLINK_COUNT_FEC_HISTORY_2":                   nvml.FI_DEV_NVLINK_COUNT_FEC_HISTORY_2,
	"FI_DEV_NVLINK_COUNT_FEC_HISTORY_3":                   nvml.FI_DEV_NVLINK_COUNT_FEC_HISTORY_3,
	"FI_DEV_NVLINK_COUNT_FEC_HISTORY_4":                   nvml.FI_DEV_NVLINK_COUNT_FEC_HISTORY_4,
	"FI_DEV_NVLINK_COUNT_FEC_HISTORY_5":                   nvml.FI_DEV_NVLINK_COUNT_FEC_HISTORY_5,
	"FI_DEV_NVLINK_COUNT_FEC_HISTORY_6":                   nvml.FI_DEV_NVLINK_COUNT_FEC_HISTORY_6,
	"FI_DEV_NVLINK_COUNT_FEC_HISTORY_7":                   nvml.FI_DEV_NVLINK_COUNT_FEC_HISTORY_7,
	"FI_DEV_NVLINK_COUNT_FEC_HISTORY_8":                   nvml.FI_DEV_NVLINK_COUNT_FEC_HISTORY_8,
	"FI_DEV_NVLINK_COUNT_FEC_HISTORY_9":                   nvml.FI_DEV_NVLINK_COUNT_FEC_HISTORY_9,
	"FI_DEV_NVLINK_COUNT_FEC_HISTORY_10":                  nvml.FI_DEV_NVLINK_COUNT_FEC_HISTORY_10,
	"FI_DEV_NVLINK_COUNT_FEC_HISTORY_11":                  nvml.FI_DEV_NVLINK_COUNT_FEC_HISTORY_11,
	"FI_DEV_NVLINK_COUNT_FEC_HISTORY_12":                  nvml.FI_DEV_NVLINK_COUNT_FEC_HISTORY_12,
	"FI_DEV_NVLINK_COUNT_FEC_HISTORY_13":                  nvml.FI_DEV_NVLINK_COUNT_FEC_HISTORY_13,
	"FI_DEV_NVLINK_COUNT_FEC_HISTORY_14":                  nvml.FI_DEV_NVLINK_COUNT_FEC_HISTORY_14,
	"FI_DEV_NVLINK_COUNT_FEC_HISTORY_15":                  nvml.FI_DEV_NVLINK_COUNT_FEC_HISTORY_15,
	"FI_DEV_NVLINK_COUNT_EFFECTIVE_BER":                   nvml.FI_DEV_NVLINK_COUNT_EFFECTIVE_BER,
	"FI_DEV_NVLINK_COUNT_SYMBOL_ERRORS":                   nvml.FI_DEV_NVLINK_COUNT_SYMBOL_ERRORS,
	"FI_DEV_NVLINK_COUNT_SYMBOL_BER":                      nvml.FI_DEV_NVLINK_COUNT_SYMBOL_BER,
	"FI_DEV_C2C_LINK_ERROR_INTR":                          nvml.FI_DEV_C2C_LINK_ERROR_INTR,
	"FI_DEV_C2C_LINK_ERROR_REPLAY":                        nvml.FI_DEV_C2C_LINK_ERROR_REPLAY,
	"FI_DEV_C2C_LINK_ERROR_REPLAY_B2B":                    nvml.FI_DEV_C2C_LINK_ERROR_REPLAY_B2B,
	"FI_DEV_PCIE_REPLAY_COUNTER":                          nvml.FI_DEV_PCIE_REPLAY_COUNTER,
	"FI_DEV_PERF_POLICY_THERMAL":                          nvml.FI_DEV_PERF_POLICY_THERMAL,
	"FI_DEV_GET_GPU_RECOVERY_ACTION":                      nvml.FI_DEV_GET_GPU_RECOVERY_ACTION,
}

func unsupportedFieldIDsFromNames(t *testing.T, names []string) []uint32 {
	t.Helper()

	ids := make([]uint32, 0, len(names))
	for _, name := range names {
		id, found := nvmlFieldNameToFieldID[name]
		require.True(t, found, "unknown NVML field in architectures capabilities: %s", name)
		ids = append(ids, id)
	}
	return ids
}

// UnsupportedFieldIDsForConfig computes unsupported NVML field IDs for an architecture+mode.
func UnsupportedFieldIDsForConfig(t *testing.T, archSpecs *ArchitecturesSpec, archSpec ArchitectureSpec, mode DeviceMode) []uint32 {
	t.Helper()

	return unsupportedFieldIDsFromNames(t, archSpec.UnsupportedFieldsForMode(mode, archSpecs))
}

// UnsupportedFieldIDsForMode computes unsupported NVML field IDs for an architecture+mode.
func UnsupportedFieldIDsForMode(t *testing.T, archSpec ArchitectureSpec, mode DeviceMode) []uint32 {
	t.Helper()

	return unsupportedFieldIDsFromNames(t, archSpec.UnsupportedFieldsForMode(mode, nil))
}

// BuildMockOptionsForArchAndMode creates canonical NVML mock options from spec capabilities.
func BuildMockOptionsForConfig(t *testing.T, config GPUConfig, archSpecs *ArchitecturesSpec, archSpec ArchitectureSpec) []testutil.NvmlMockOption {
	t.Helper()

	testMode := testutil.DeviceFeatureMode(config.DeviceMode)
	if config.DeviceMode == DeviceModeMIGParent {
		// A MIG parent is a physical GPU with MIG enabled; the mock exposes it together with its MIG child.
		testMode = testutil.DeviceFeatureMIG
	}
	caps := testutil.Capabilities{
		GPM:                       archSpec.EffectiveCapabilities(config.DeviceMode).GPM,
		NvLinkGenerationSupported: config.Capabilities.NVLink,
		NvLinkLinkCount:           config.NVLinkLinkCount,
		C2C:                       config.Capabilities.C2C,
		UnsupportedFields:         UnsupportedFieldIDsForConfig(t, archSpecs, archSpec, config.DeviceMode),
	}
	opts := []testutil.NvmlMockOption{
		testutil.WithArchitecture(config.Architecture),
		testutil.WithCapabilities(caps),
		testutil.WithMockAllFunctions(),
		testutil.WithDeviceCount(1),
		testutil.WithDeviceFeatureMode(testMode),
	}

	if config.DeviceMode == DeviceModeMIG || config.DeviceMode == DeviceModeMIGParent {
		opts = append(opts, testutil.WithDeviceOptions(0,
			testutil.WithMIGChildUUIDs(map[int]string{0: testutil.MIGUUIDs[0]}),
		))
	}

	return opts
}

// AllConfiguredNVMLFieldValues returns all field IDs configured in the test mapping.
func AllConfiguredNVMLFieldValues() []nvml.FieldValue {
	ids := make([]uint32, 0, len(nvmlFieldNameToFieldID))
	for _, id := range nvmlFieldNameToFieldID {
		ids = append(ids, id)
	}
	slices.Sort(ids)

	values := make([]nvml.FieldValue, len(ids))
	for i, id := range ids {
		values[i] = nvml.FieldValue{FieldId: id}
	}
	return values
}
