// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && nvml

package prm

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/gpu/model"
	"github.com/DataDog/datadog-agent/pkg/gpu/safenvml"
)

const testGPUUUID = "GPU-00000000-1234-1234-1234-123456789012"

func TestPRMMetricsEndpoint(t *testing.T) {
	t.Run("happy path", func(t *testing.T) {
		handler, uuid := setupHandler(nvml.DEVICE_ARCH_BLACKWELL, func(device *testDevice) {
			device.readWritePRM = func(buffer *nvml.PRMTLV_v1) error {
				port := int(binary.BigEndian.Uint32(buffer.InData[20:24]) >> 16)
				copy(buffer.InData[:], makePLRResponseBytes(uint64(port*100)))
				return nil
			}
		})

		response := performRequest(t, handler, []model.PRMRequest{
			{DeviceUUID: uuid, Port: 1, Group: PPCNTGroupPLR},
			{DeviceUUID: uuid, Port: 2, Group: PPCNTGroupPLR},
		})

		require.Len(t, response, 2)
		require.Empty(t, response[0].Error)
		require.Empty(t, response[1].Error)
		require.Equal(t, uint64(100), response[0].Counters[PLRCounterFields[0]])
		require.Equal(t, uint64(200), response[1].Counters[PLRCounterFields[0]])
	})

	t.Run("unknown device", func(t *testing.T) {
		handler, _ := setupHandler(nvml.DEVICE_ARCH_BLACKWELL, nil)

		response := performRequest(t, handler, []model.PRMRequest{
			{DeviceUUID: "GPU-missing", Port: 1, Group: PPCNTGroupPLR},
		})

		require.Len(t, response, 1)
		require.Empty(t, response[0].Counters)
		require.Contains(t, response[0].Error, "get device GPU-missing")
	})

	t.Run("partial failure", func(t *testing.T) {
		handler, uuid := setupHandler(nvml.DEVICE_ARCH_BLACKWELL, func(device *testDevice) {
			device.readWritePRM = func(buffer *nvml.PRMTLV_v1) error {
				port := int(binary.BigEndian.Uint32(buffer.InData[20:24]) >> 16)
				if port == 2 {
					return nvml.ERROR_NOT_SUPPORTED
				}
				copy(buffer.InData[:], makePLRResponseBytes(123))
				return nil
			}
		})

		response := performRequest(t, handler, []model.PRMRequest{
			{DeviceUUID: uuid, Port: 1, Group: PPCNTGroupPLR},
			{DeviceUUID: uuid, Port: 2, Group: PPCNTGroupPLR},
		})

		require.Len(t, response, 2)
		require.Empty(t, response[0].Error)
		require.NotEmpty(t, response[1].Error)
		require.Empty(t, response[1].Counters)
	})

	t.Run("typed counters", func(t *testing.T) {
		handler, uuid := setupHandler(nvml.DEVICE_ARCH_BLACKWELL, func(device *testDevice) {
			device.readCounters = func(ids []nvml.PRMCounterId, port int) ([]nvml.PRMCounter_v1, error) {
				require.ElementsMatch(t, []nvml.PRMCounterId{
					nvml.PRM_COUNTER_ID_PPCNT_RECOVERY_CTRS_TIME_SINCE_LAST_RECOVERY,
					nvml.PRM_COUNTER_ID_PPCNT_RECOVERY_CTRS_TIME_BETWEEN_LAST_TWO_RECOVERIES,
				}, ids)
				out := make([]nvml.PRMCounter_v1, len(ids))
				for i, id := range ids {
					out[i].CounterId = uint32(id)
					out[i].InData.LocalPort = uint32(port)
					out[i].CounterValue = makeULLValue(uint64(port*1000) + uint64(id))
				}
				return out, nil
			}
		})

		response := performRequest(t, handler, []model.PRMRequest{
			{DeviceUUID: uuid, Port: 3, Group: PPCNTGroupRecovery},
		})

		require.Len(t, response, 1)
		require.Empty(t, response[0].Error)
		require.Equal(t, map[string]uint64{
			"nvlink.recovery.time_since_last":       3102,
			"nvlink.recovery.time_between_last_two": 3103,
		}, response[0].Counters)
	})

	for _, ret := range []nvml.Return{nvml.ERROR_NOT_SUPPORTED, nvml.ERROR_FUNCTION_NOT_FOUND, nvml.ERROR_NO_PERMISSION, nvml.ERROR_UNKNOWN} {
		t.Run(fmt.Sprintf("typed counters call returns %d", ret), func(t *testing.T) {
			handler, uuid := setupHandler(nvml.DEVICE_ARCH_BLACKWELL, func(device *testDevice) {
				device.readCounters = func([]nvml.PRMCounterId, int) ([]nvml.PRMCounter_v1, error) {
					return nil, safenvml.NewNvmlAPIErrorOrNil("ReadPRMCounters_v1", ret)
				}
			})
			response := performRequest(t, handler, []model.PRMRequest{
				{DeviceUUID: uuid, Port: 1, Group: PPCNTGroupRecovery},
			})

			require.Len(t, response, 1)
			if ret == nvml.ERROR_NO_PERMISSION || ret == nvml.ERROR_UNKNOWN {
				require.NotEmpty(t, response[0].Error)
			} else {
				require.Empty(t, response[0].Error)
			}
			require.Empty(t, response[0].Counters)
		})
	}

	t.Run("typed counters pre blackwell", func(t *testing.T) {
		handler, uuid := setupHandler(nvml.DEVICE_ARCH_HOPPER, nil)
		response := performRequest(t, handler, []model.PRMRequest{
			{DeviceUUID: uuid, Port: 1, Group: PPCNTGroupRecovery},
		})
		require.Len(t, response, 1)
		require.Contains(t, response[0].Error, "unsupported architecture")
	})

	t.Run("empty request list", func(t *testing.T) {
		handler, _ := setupHandler(nvml.DEVICE_ARCH_BLACKWELL, nil)
		response := performRequest(t, handler, []model.PRMRequest{})
		require.Empty(t, response)
	})

	t.Run("malformed json", func(t *testing.T) {
		handler, _ := setupHandler(nvml.DEVICE_ARCH_BLACKWELL, nil)
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/gpu/prm-metrics", bytes.NewBufferString("{"))
		handler.HandlePRMMetrics(rec, req)
		require.Equal(t, http.StatusBadRequest, rec.Code)
	})

	t.Run("pre blackwell architecture", func(t *testing.T) {
		handler, uuid := setupHandler(nvml.DEVICE_ARCH_HOPPER, nil)

		response := performRequest(t, handler, []model.PRMRequest{
			{DeviceUUID: uuid, Port: 1, Group: PPCNTGroupPLR},
		})

		require.Len(t, response, 1)
		require.Contains(t, response[0].Error, "unsupported architecture")
	})
}

func performRequest(t *testing.T, handler *Handler, requests []model.PRMRequest) []model.PRMResponse {
	t.Helper()

	body, err := json.Marshal(requests)
	require.NoError(t, err)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/gpu/prm-metrics", bytes.NewReader(body))
	handler.HandlePRMMetrics(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)

	var response []model.PRMResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &response))
	return response
}

func setupHandler(arch nvml.DeviceArchitecture, customize func(device *testDevice)) (*Handler, string) {
	device := &testDevice{arch: arch}
	if customize != nil {
		customize(device)
	}

	return NewHandler(func(uuid string) (Device, error) {
		if uuid != testGPUUUID {
			return nil, errDeviceNotFound
		}
		return device, nil
	}), testGPUUUID
}

func makeULLValue(v uint64) nvml.PRMCounterValue_v1 {
	out := nvml.PRMCounterValue_v1{Status: uint32(nvml.SUCCESS), OutputType: uint32(nvml.VALUE_TYPE_UNSIGNED_LONG_LONG)}
	binary.NativeEndian.PutUint64(out.OutputValue[:], v)
	return out
}
