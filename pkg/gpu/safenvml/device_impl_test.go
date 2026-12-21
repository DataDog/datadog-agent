// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

//go:build linux && nvml

package safenvml

import (
	"bufio"
	"bytes"
	"errors"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	nvmlmock "github.com/NVIDIA/go-nvml/pkg/nvml/mock"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/gpu/testutil"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

func TestNewDevice(t *testing.T) {
	// Create mock with all symbols available
	mockNvml := testutil.NewMockNVML(
		testutil.WithSymbolsMock(allSymbols),
	)

	// Use WithMockNVML to set the mock
	WithMockNVML(t, mockNvml)

	// Test device creation
	mockDevice := mockNvml.Device(0)
	device, err := NewPhysicalDevice(mockDevice)

	// Verify results
	require.NoError(t, err)
	require.NotNil(t, device)
	require.Equal(t, testutil.GPUUUIDs[0], device.UUID)
	require.Equal(t, testutil.GPUCores[0], device.CoreCount)
	require.Equal(t, 0, device.Index)
	require.Equal(t, testutil.DefaultTotalMemory, device.Memory)
	require.Equal(t, uint32(75), device.SMVersion) // 7*10 + 5
}

func TestNewDeviceNVLinkLinkCount(t *testing.T) {
	tests := []struct {
		name            string
		options         []testutil.NvmlMockOption
		expectedCount   int
		expectedVersion string
	}{
		{
			name: "links present",
			options: []testutil.NvmlMockOption{
				testutil.WithCapabilities(testutil.Capabilities{NvLinkGenerationSupported: 1, NvLinkLinkCount: 2}),
			},
			expectedCount:   2,
			expectedVersion: "1.0",
		},
		{
			name: "disabled link",
			options: []testutil.NvmlMockOption{
				testutil.WithCapabilities(testutil.Capabilities{NvLinkGenerationSupported: 1}),
				testutil.WithNVLinkStates([]nvml.EnableState{nvml.FEATURE_DISABLED}, nil),
			},
			expectedCount:   1,
			expectedVersion: "1.0",
		},
		{
			name:          "no links",
			options:       []testutil.NvmlMockOption{testutil.WithNVLinkLinkCount(0)},
			expectedCount: 0,
		},
		{
			name:          "unsupported link count field",
			options:       []testutil.NvmlMockOption{testutil.WithUnsupportedFields(nvml.FI_DEV_NVLINK_LINK_COUNT)},
			expectedCount: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockNvml := testutil.NewMockNVML(
				append(tt.options, testutil.WithSymbolsMock(allSymbols))...,
			)
			WithMockNVML(t, mockNvml)

			nvmlDev, ret := mockNvml.DeviceGetHandleByIndex(0)
			require.Equal(t, nvml.SUCCESS, ret)

			device, err := NewPhysicalDevice(nvmlDev)

			require.NoError(t, err)
			require.Equal(t, tt.expectedCount, device.NVLinkLinkCount)
			require.Equal(t, tt.expectedVersion, device.NVLinkVersion)
		})
	}
}

func TestNewDeviceLogsNVLinkWarningOncePerDevice(t *testing.T) {
	mockNvml := testutil.NewMockNVML(
		testutil.WithSymbolsMock(allSymbols),
		testutil.WithUnsupportedFields(nvml.FI_DEV_NVLINK_LINK_COUNT),
	)
	WithMockNVML(t, mockNvml)

	var logs bytes.Buffer
	writer := bufio.NewWriter(&logs)
	logger, err := log.LoggerFromWriterWithMinLevelAndLvlMsgFormat(writer, log.DebugLvl)
	require.NoError(t, err)
	t.Cleanup(func() { log.SetupLogger(log.Default(), "info") })
	log.SetupLogger(logger, "debug")

	oldLogLimiter := logLimiter
	logLimiter = log.NewLogLimit(10, time.Hour)
	t.Cleanup(func() { logLimiter = oldLogLimiter })

	_, err = NewPhysicalDevice(mockNvml.Device(0))
	require.NoError(t, err)
	_, err = NewPhysicalDevice(mockNvml.Device(0))
	require.NoError(t, err)

	require.NoError(t, writer.Flush())
	require.Equal(t, 1, strings.Count(logs.String(), "cannot get NVLink link count"))
}

func TestNewDeviceUUIDFailure(t *testing.T) {
	// Create mock with all symbols available
	mockNvml := testutil.NewMockNVML(
		testutil.WithSymbolsMock(allSymbols),
		testutil.WithDeviceOptions(0, testutil.WithCustomHook(func(device *testutil.MockDevice) {
			device.GetUUIDFunc = func() (string, nvml.Return) {
				return "", nvml.ERROR_INVALID_ARGUMENT
			}
		})),
	)

	// Use WithMockNVML to set the mock
	WithMockNVML(t, mockNvml)

	// Test device creation with failing UUID
	device, err := NewPhysicalDevice(mockNvml.Device(0))

	// Verify failure
	require.Error(t, err)
	require.Nil(t, device)

	// Check that it's the correct type of error using errors.As
	var nvmlErr *NvmlAPIError
	require.True(t, errors.As(err, &nvmlErr), "Expected error to be of type *NvmlAPIError")
	require.Equal(t, "GetUUID", nvmlErr.APIName)
	require.Equal(t, nvml.ERROR_INVALID_ARGUMENT, nvmlErr.NvmlErrorCode)
}

func TestNewDeviceMemoryInfoFailureLeavesMemoryUnset(t *testing.T) {
	mockNvml := testutil.NewMockNVML(
		testutil.WithSymbolsMock(allSymbols),
		testutil.WithDeviceOptions(0, testutil.WithCustomHook(func(device *testutil.MockDevice) {
			device.GetMemoryInfoFunc = func() (nvml.Memory, nvml.Return) {
				return nvml.Memory{}, nvml.ERROR_UNKNOWN
			}
		})),
	)
	WithMockNVML(t, mockNvml)

	device, err := NewPhysicalDevice(mockNvml.Device(0))

	require.NoError(t, err)
	require.Zero(t, device.Memory)
}

func TestDeviceWithMissingSymbol(t *testing.T) {
	// Create mock with MaxClockInfo symbol missing, not critical, should succeed
	symbols := defaultMockCapabilities()
	delete(symbols, toNativeName("GetMaxClockInfo"))

	mockNvml := testutil.NewMockNVML(
		testutil.WithSymbolsMock(symbols),
	)

	WithPartialMockNVML(t, mockNvml, symbols)

	// Create device
	mockDevice := mockNvml.Device(0)
	device, err := NewPhysicalDevice(mockDevice)
	require.NoError(t, err)
	require.NotNil(t, device)

	// Expect the cache fields to be populated correctly
	require.Equal(t, testutil.GPUUUIDs[0], device.UUID)

	// Test calling a method with a missing symbol
	_, err = device.GetMaxClockInfo(nvml.CLOCK_MEM)
	require.Error(t, err)

	// Check that it's the correct type of error using errors.As
	var nvmlErr *NvmlAPIError
	require.True(t, errors.As(err, &nvmlErr), "Expected error to be of type *NvmlAPIError")
	require.Equal(t, toNativeName("GetMaxClockInfo"), nvmlErr.APIName)
	require.Equal(t, nvml.ERROR_FUNCTION_NOT_FOUND, nvmlErr.NvmlErrorCode)
}

func TestGetRetiredPagesCountRequiresVersionedAPISymbol(t *testing.T) {
	// Simulate an NVML library that does not contain nvmlDeviceGetRetiredPages_v2.
	// The wrapper must return a function-not-found error without invoking the
	// underlying NVIDIA API.
	symbols := defaultMockCapabilities()
	delete(symbols, toNativeName("GetRetiredPages_v2"))

	mockNvml := testutil.NewMockNVML(
		testutil.WithSymbolsMock(symbols),
		testutil.WithDeviceOptions(0, testutil.WithCustomHook(func(device *testutil.MockDevice) {
			device.GetRetiredPages_v2Func = func(_ nvml.PageRetirementCause) ([]uint64, []uint64, nvml.Return) {
				t.Error("GetRetiredPages_v2 must not be called when the symbol is missing from the library")
				return nil, nil, nvml.ERROR_FUNCTION_NOT_FOUND
			}
		})),
	)

	WithPartialMockNVML(t, mockNvml, symbols)

	device, err := NewPhysicalDevice(mockNvml.Device(0))
	require.NoError(t, err)

	count, err := device.GetRetiredPagesCount(nvml.PAGE_RETIREMENT_CAUSE_DOUBLE_BIT_ECC_ERROR)
	require.Error(t, err)
	require.Equal(t, uint64(0), count)

	var nvmlErr *NvmlAPIError
	require.True(t, errors.As(err, &nvmlErr), "Expected error to be of type *NvmlAPIError")
	require.Equal(t, toNativeName("GetRetiredPages_v2"), nvmlErr.APIName)
	require.Equal(t, nvml.ERROR_FUNCTION_NOT_FOUND, nvmlErr.NvmlErrorCode)
}

func TestReadPRMCountersRequiresAPISymbol(t *testing.T) {
	// Simulate a driver whose NVML library predates nvmlDeviceReadPRMCounters_v1.
	// The wrapper must return an unsupported error, which the PRM handler treats
	// as "no recovery metrics" rather than a failure, without calling the API.
	symbols := defaultMockCapabilities()
	delete(symbols, "nvmlDeviceReadPRMCounters_v1")

	mockNvml := testutil.NewMockNVML(
		testutil.WithSymbolsMock(symbols),
		testutil.WithDeviceOptions(0, testutil.WithCustomHook(func(device *testutil.MockDevice) {
			device.ReadPRMCounters_v1Func = func([]nvml.PRMCounterId, int) ([]nvml.PRMCounter_v1, nvml.Return) {
				t.Error("ReadPRMCounters_v1 must not be called when the symbol is missing from the library")
				return nil, nvml.ERROR_FUNCTION_NOT_FOUND
			}
		})),
	)

	WithPartialMockNVML(t, mockNvml, symbols)

	device, err := NewPhysicalDevice(mockNvml.Device(0))
	require.NoError(t, err)

	counters, err := device.ReadPRMCounters_v1([]nvml.PRMCounterId{nvml.PRM_COUNTER_ID_PPCNT_RECOVERY_CTRS_TIME_SINCE_LAST_RECOVERY}, 1)
	require.Error(t, err)
	require.Nil(t, counters)
	require.True(t, IsUnsupported(err), "missing symbol must be reported as unsupported, got %v", err)

	var nvmlErr *NvmlAPIError
	require.True(t, errors.As(err, &nvmlErr), "Expected error to be of type *NvmlAPIError")
	require.Equal(t, "nvmlDeviceReadPRMCounters_v1", nvmlErr.APIName)
	require.Equal(t, nvml.ERROR_FUNCTION_NOT_FOUND, nvmlErr.NvmlErrorCode)
}

func TestGetGridLicensableFeaturesRequiresVersionedAPISymbol(t *testing.T) {
	// Simulate an NVML library that does not contain nvmlDeviceGetGridLicensableFeatures_v4.
	// The wrapper must return a function-not-found error without invoking the
	// underlying NVIDIA API.
	symbols := defaultMockCapabilities()
	delete(symbols, toNativeName("GetGridLicensableFeatures_v4"))

	mockNvml := testutil.NewMockNVML(
		testutil.WithSymbolsMock(symbols),
		testutil.WithDeviceOptions(0, testutil.WithCustomHook(func(device *testutil.MockDevice) {
			device.GetGridLicensableFeaturesFunc = func() (nvml.GridLicensableFeatures, nvml.Return) {
				t.Error("GetGridLicensableFeatures must not be called when the symbol is missing from the library")
				return nvml.GridLicensableFeatures{}, nvml.ERROR_FUNCTION_NOT_FOUND
			}
		})),
	)

	WithPartialMockNVML(t, mockNvml, symbols)

	device, err := NewPhysicalDevice(mockNvml.Device(0))
	require.NoError(t, err)

	_, err = device.GetGridLicensableFeatures()
	require.Error(t, err)

	var nvmlErr *NvmlAPIError
	require.True(t, errors.As(err, &nvmlErr), "Expected error to be of type *NvmlAPIError")
	require.Equal(t, toNativeName("GetGridLicensableFeatures_v4"), nvmlErr.APIName)
	require.Equal(t, nvml.ERROR_FUNCTION_NOT_FOUND, nvmlErr.NvmlErrorCode)
}

func TestDeviceSafeMethodSuccess(t *testing.T) {
	// Create mock with all symbols available
	mockNvml := testutil.NewMockNVML(
		testutil.WithSymbolsMock(allSymbols),
	)

	// Use WithMockNVML to set the mock
	WithMockNVML(t, mockNvml)

	// Create device
	mockDevice := mockNvml.Device(0)
	device, err := NewPhysicalDevice(mockDevice)
	require.NoError(t, err)
	require.NotNil(t, device)

	// Test a method that calls the underlying NVML device
	memInfo, err := device.GetMemoryInfo()
	require.NoError(t, err)
	require.Equal(t, testutil.DefaultTotalMemory, memInfo.Total)

	// Test the embedded interface delegation
	cores, err := device.GetNumGpuCores()
	require.NoError(t, err)
	require.Equal(t, testutil.DefaultGpuCores, cores)
}

func TestGetGpuFabricInfoRequiresVersionedAPISymbol(t *testing.T) {
	symbols := maps.Clone(allSymbols)
	delete(symbols, toNativeName("GetGpuFabricInfoV"))

	device := &safeDeviceImpl{
		lib: &safeNvml{capabilities: symbols},
	}

	_, err := device.GetGpuFabricInfo()
	require.Error(t, err)
	require.True(t, IsUnsupported(err))
}

func TestGetMIGInstanceProfileNameRequiresGpuInstanceSymbols(t *testing.T) {
	for _, symbol := range []string{
		toNativeName("GetGpuInstanceById"),
		"nvmlGpuInstanceGetInfo",
		toNativeName("GetGpuInstanceProfileInfoByIdV"),
	} {
		t.Run(symbol, func(t *testing.T) {
			symbols := maps.Clone(allSymbols)
			delete(symbols, symbol)

			device := &safeDeviceImpl{
				lib: &safeNvml{capabilities: symbols},
			}

			_, err := device.GetMIGInstanceProfileName(3)
			require.Error(t, err)
			require.True(t, IsUnsupported(err))
		})
	}
}

func TestGetMIGInstanceProfileName(t *testing.T) {
	for _, tt := range []struct {
		name                  string
		driverName            string
		instanceRet           nvml.Return
		instanceInfoRet       nvml.Return
		profileInfoRet        nvml.Return
		want                  string
		wantErrorAPI          string
		wantErrorCode         nvml.Return
		wantInstanceInfoCalls int
		wantProfileInfoCalls  int
	}{
		{
			name:                  "resolves profile ID and strips MIG prefix",
			driverName:            "MIG 1g.35gb",
			want:                  "1g.35gb",
			wantInstanceInfoCalls: 1,
			wantProfileInfoCalls:  1,
		},
		{
			name:                  "preserves media extension",
			driverName:            "MIG 1g.35gb+me",
			want:                  "1g.35gb+me",
			wantInstanceInfoCalls: 1,
			wantProfileInfoCalls:  1,
		},
		{
			name:                  "empty profile name",
			wantInstanceInfoCalls: 1,
			wantProfileInfoCalls:  1,
		},
		{
			name:          "GPU instance lookup error",
			instanceRet:   nvml.ERROR_NOT_FOUND,
			wantErrorAPI:  "GetGpuInstanceById",
			wantErrorCode: nvml.ERROR_NOT_FOUND,
		},
		{
			name:                  "GPU instance info error",
			instanceInfoRet:       nvml.ERROR_GPU_IS_LOST,
			wantErrorAPI:          "GpuInstanceGetInfo",
			wantErrorCode:         nvml.ERROR_GPU_IS_LOST,
			wantInstanceInfoCalls: 1,
		},
		{
			name:                  "profile info unsupported",
			profileInfoRet:        nvml.ERROR_NOT_SUPPORTED,
			wantErrorAPI:          "GetGpuInstanceProfileInfoByIdV",
			wantErrorCode:         nvml.ERROR_NOT_SUPPORTED,
			wantInstanceInfoCalls: 1,
			wantProfileInfoCalls:  1,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			gpuInstance := &nvmlmock.GpuInstance{
				GetInfoFunc: func() (nvml.GpuInstanceInfo, nvml.Return) {
					return nvml.GpuInstanceInfo{Id: 3, ProfileId: 19}, tt.instanceInfoRet
				},
			}
			mockDevice := &nvmlmock.Device{
				GetGpuInstanceByIdFunc: func(id int) (nvml.GpuInstance, nvml.Return) {
					require.Equal(t, 3, id)
					if tt.instanceRet != nvml.SUCCESS {
						return nil, tt.instanceRet
					}
					return gpuInstance, nvml.SUCCESS
				},
			}
			device := &safeDeviceImpl{
				nvmlDevice: mockDevice,
				lib:        &safeNvml{capabilities: maps.Clone(allSymbols)},
			}
			profileInfoCalls := 0
			name, err := device.getMIGInstanceProfileName(3, func(profileID int) (nvml.GpuInstanceProfileInfo_v2, nvml.Return) {
				profileInfoCalls++
				// The profile ID is not the GPU instance ID.
				require.Equal(t, 19, profileID)
				var info nvml.GpuInstanceProfileInfo_v2
				copy(info.Name[:], int8s(tt.driverName))
				return info, tt.profileInfoRet
			})
			if tt.wantErrorAPI == "" {
				require.NoError(t, err)
			} else {
				var nvmlErr *NvmlAPIError
				require.ErrorAs(t, err, &nvmlErr)
				require.Equal(t, tt.wantErrorAPI, nvmlErr.APIName)
				require.Equal(t, tt.wantErrorCode, nvmlErr.NvmlErrorCode)
			}
			require.Equal(t, tt.want, name)
			require.Len(t, mockDevice.GetGpuInstanceByIdCalls(), 1)
			require.Len(t, gpuInstance.GetInfoCalls(), tt.wantInstanceInfoCalls)
			require.Equal(t, tt.wantProfileInfoCalls, profileInfoCalls)
		})
	}
}

func TestGetGpuFabricInfoV3(t *testing.T) {
	clusterUUID := [16]uint8{0x33, 0x34, 0xf8}
	v3 := nvml.GpuFabricInfo_v3{ClusterUuid: clusterUUID, Status: uint32(nvml.SUCCESS), CliqueId: 7, State: nvml.GPU_FABRIC_STATE_COMPLETED, HealthMask: 0xaa, HealthSummary: nvml.GPU_FABRIC_HEALTH_SUMMARY_HEALTHY}
	v2 := nvml.GpuFabricInfo_v2{ClusterUuid: clusterUUID, Status: uint32(nvml.SUCCESS), CliqueId: 7, State: nvml.GPU_FABRIC_STATE_COMPLETED, HealthMask: 0xaa}

	for _, tt := range []struct {
		name       string
		v3Ret      nvml.Return
		v2Ret      nvml.Return
		want       nvml.GpuFabricInfo_v3
		wantErr    nvml.Return
		wantV2Call bool
	}{
		{name: "v3 supported", v3Ret: nvml.SUCCESS, want: v3},
		{
			name:  "older driver falls back to v2",
			v3Ret: nvml.ERROR_ARGUMENT_VERSION_MISMATCH, v2Ret: nvml.SUCCESS, wantV2Call: true,
			// V2 fields are kept and the health summary stays unsupported.
			want: nvml.GpuFabricInfo_v3{ClusterUuid: clusterUUID, Status: uint32(nvml.SUCCESS), CliqueId: 7, State: nvml.GPU_FABRIC_STATE_COMPLETED, HealthMask: 0xaa, HealthSummary: nvml.GPU_FABRIC_HEALTH_SUMMARY_NOT_SUPPORTED},
		},
		{name: "v2 error is returned", v3Ret: nvml.ERROR_ARGUMENT_VERSION_MISMATCH, v2Ret: nvml.ERROR_NOT_SUPPORTED, wantErr: nvml.ERROR_NOT_SUPPORTED, wantV2Call: true},
		{name: "v3 error is returned without fallback", v3Ret: nvml.ERROR_UNKNOWN, wantErr: nvml.ERROR_UNKNOWN},
	} {
		t.Run(tt.name, func(t *testing.T) {
			v2Called := false
			info, err := getGpuFabricInfoV3(
				func() (nvml.GpuFabricInfo_v3, nvml.Return) { return v3, tt.v3Ret },
				func() (nvml.GpuFabricInfo_v2, nvml.Return) { v2Called = true; return v2, tt.v2Ret },
			)
			require.Equal(t, tt.wantV2Call, v2Called)
			if tt.wantErr != nvml.SUCCESS {
				var nvmlErr *NvmlAPIError
				require.ErrorAs(t, err, &nvmlErr)
				require.Equal(t, tt.wantErr, nvmlErr.NvmlErrorCode)
				require.Equal(t, nvml.GpuFabricInfo_v3{}, info)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.want, info)
		})
	}
}

func TestFixedSizeString(t *testing.T) {
	tests := []struct {
		name     string
		input    []int8
		expected string
	}{
		{
			name:     "plain profile name",
			input:    int8s("1g.35gb"),
			expected: "1g.35gb",
		},
		{
			name:     "media extension profile",
			input:    int8s("1g.35gb+me"),
			expected: "1g.35gb+me",
		},
		{
			name:     "NUL-terminated",
			input:    append(int8s("1g.10gb"), 0, 0, 0),
			expected: "1g.10gb",
		},
		{
			name:     "empty",
			input:    []int8{0, 0, 0},
			expected: "",
		},
		{
			name:     "trailing whitespace trimmed",
			input:    append(int8s(" 1g.20gb "), 0),
			expected: "1g.20gb",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.expected, fixedSizeString(tt.input))
		})
	}
}

func TestParseMIGProfileFromDeviceName(t *testing.T) {
	for _, tt := range []struct {
		name  string
		input string
		want  string
	}{
		{name: "plain profile", input: "NVIDIA H200 MIG 1g.35gb", want: "1g.35gb"},
		{name: "media extension profile", input: "NVIDIA H200 MIG 1g.18gb+me", want: "1g.18gb+me"},
		{name: "model with memory suffix", input: "NVIDIA A100-SXM4-40GB MIG 3g.20gb", want: "3g.20gb"},
		// Blackwell (RTX PRO 6000) profile names, as advertised in live
		// ResourceSlices.
		{name: "media engines excluded", input: "NVIDIA RTX PRO 6000 Blackwell Server Edition MIG 1g.24gb-me", want: "1g.24gb-me"},
		{name: "all media engines", input: "NVIDIA RTX PRO 6000 Blackwell Server Edition MIG 1g.24gb+me.all", want: "1g.24gb+me.all"},
		{name: "graphics", input: "NVIDIA RTX PRO 6000 Blackwell Server Edition MIG 4g.96gb+gfx", want: "4g.96gb+gfx"},
		// Split compute instances prefix the compute-slice count; the tag
		// describes the GPU instance.
		{name: "split compute instance", input: "NVIDIA A100-SXM4-40GB MIG 1c.3g.20gb", want: "3g.20gb"},
		{name: "split compute instance with suffix", input: "NVIDIA H100 80GB HBM3 MIG 2c.4g.40gb+me", want: "4g.40gb+me"},
		{name: "physical device has no profile", input: "NVIDIA H200", want: ""},
		{name: "MIG marker without profile", input: "NVIDIA H200 MIG", want: ""},
		{name: "unrecognized suffix", input: "NVIDIA H200 MIG unknown", want: ""},
		{name: "empty", input: "", want: ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, ParseMIGProfileFromDeviceName(tt.input))
		})
	}
}

func TestNormalizeMIGProfileName(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{
			name:     "driver format with MIG prefix",
			input:    "MIG 1g.35gb",
			expected: "1g.35gb",
		},
		{
			name:     "driver format with media extension",
			input:    "MIG 1g.35gb+me",
			expected: "1g.35gb+me",
		},
		{
			name:     "already canonical",
			input:    "1g.18gb",
			expected: "1g.18gb",
		},
		{
			name:     "padding trimmed",
			input:    "  MIG  1g.10gb  ",
			expected: "1g.10gb",
		},
		{
			name:     "empty",
			input:    "",
			expected: "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.expected, normalizeMIGProfileName(tt.input))
		})
	}
}

func int8s(s string) []int8 {
	out := make([]int8, len(s))
	for i, c := range []byte(s) {
		out[i] = int8(c)
	}
	return out
}

func TestDeviceCachesStaticAttributes(t *testing.T) {
	mockNvml := testutil.NewMockNVML(testutil.WithDeviceOptions(0, testutil.WithCustomHook(func(d *testutil.MockDevice) {
		d.GetMemoryBusWidthFunc = func() (uint32, nvml.Return) { return 512, nvml.SUCCESS }
		d.GetSerialFunc = func() (string, nvml.Return) { return " BOARD ", nvml.SUCCESS }
		d.GetPlatformInfoFunc = func() (nvml.PlatformInfo, nvml.Return) {
			info := nvml.PlatformInfo{SlotNumber: 2, TrayIndex: 3, ModuleId: 4}
			copy(info.ChassisSerialNumber[:], "CHASSIS")
			info.IbGuid[0] = 0xab
			return info, nvml.SUCCESS
		}
	})))
	WithMockNVML(t, mockNvml)
	device, err := NewPhysicalDevice(mockNvml.Device(0))
	require.NoError(t, err)
	require.Equal(t, uint32(512), device.MemoryBusWidth)
	require.Equal(t, "BOARD", device.BoardSerial)
	require.Equal(t, "CHASSIS", device.ChassisSerial)
	require.Equal(t, "0x00000000000000ab", device.FabricGUID)
	require.Equal(t, uint8(2), device.SlotNumber)
	require.Equal(t, "none", device.VirtualizationModeName)
	require.Equal(t, testutil.DefaultNvidiaDriverVersion, device.DriverVersion)
}

func TestDeviceFailedVirtualizationQueryStaysUnknown(t *testing.T) {
	mockNvml := testutil.NewMockNVML(testutil.WithDeviceOptions(0, testutil.WithCustomHook(func(d *testutil.MockDevice) {
		d.GetVirtualizationModeFunc = func() (nvml.GpuVirtualizationMode, nvml.Return) { return 0, nvml.ERROR_UNKNOWN }
	})))
	WithMockNVML(t, mockNvml)
	device, err := NewPhysicalDevice(mockNvml.Device(0))
	require.NoError(t, err)
	require.Empty(t, device.VirtualizationModeName)
}

func TestMIGParentCapacityUsesTheLargestProfile(t *testing.T) {
	// H200 GPU instance profiles (nvidia-smi mig -lgip): ID -> SMs, memory, instances
	h200Profiles := map[int]nvml.GpuInstanceProfileInfo{
		nvml.GPU_INSTANCE_PROFILE_1_SLICE:      {MultiprocessorCount: 16, MemorySizeMB: 16384, InstanceCount: 7},   // 1g.18gb
		nvml.GPU_INSTANCE_PROFILE_2_SLICE:      {MultiprocessorCount: 32, MemorySizeMB: 33280, InstanceCount: 3},   // 2g.35gb
		nvml.GPU_INSTANCE_PROFILE_3_SLICE:      {MultiprocessorCount: 60, MemorySizeMB: 71424, InstanceCount: 2},   // 3g.71gb
		nvml.GPU_INSTANCE_PROFILE_4_SLICE:      {MultiprocessorCount: 64, MemorySizeMB: 71424, InstanceCount: 1},   // 4g.71gb
		nvml.GPU_INSTANCE_PROFILE_7_SLICE:      {MultiprocessorCount: 132, MemorySizeMB: 143360, InstanceCount: 1}, // 7g.141gb
		nvml.GPU_INSTANCE_PROFILE_1_SLICE_REV2: {MultiprocessorCount: 26, MemorySizeMB: 33280, InstanceCount: 4},   // 1g.35gb
	}
	mockNvml := testutil.NewMockNVML(
		testutil.WithDefaultMIGDevices(),
		testutil.WithDeviceOptions(testutil.DefaultMIGParentDeviceIdx,
			testutil.WithArchitecture("hopper"),
			testutil.WithCustomHook(func(d *testutil.MockDevice) {
				d.GetGpuInstanceProfileInfoFunc = func(profile int) (nvml.GpuInstanceProfileInfo, nvml.Return) {
					info, ok := h200Profiles[profile]
					if !ok {
						return nvml.GpuInstanceProfileInfo{}, nvml.ERROR_NOT_SUPPORTED
					}
					return info, nvml.SUCCESS
				}
			}),
		),
	)
	WithMockNVML(t, mockNvml)

	device, err := NewPhysicalDevice(mockNvml.Device(testutil.DefaultMIGParentDeviceIdx))
	require.NoError(t, err)
	require.True(t, device.HasMIGFeatureEnabled)
	// 7g.141gb: more than 7 x 1g.18gb (112 SMs, 112 GiB)
	require.Equal(t, 132*128, device.CoreCount)
	require.Equal(t, uint64(143360)*1024*1024, device.Memory)
}

func TestMIGProfileCapacityTakesIndependentMaxima(t *testing.T) {
	// The profile with the most SMs is not the one with the most memory
	profiles := map[int]nvml.GpuInstanceProfileInfo{
		nvml.GPU_INSTANCE_PROFILE_1_SLICE: {MultiprocessorCount: 14, MemorySizeMB: 10240, InstanceCount: 4}, // 56 SMs, 40 GiB
		nvml.GPU_INSTANCE_PROFILE_4_SLICE: {MultiprocessorCount: 60, MemorySizeMB: 30720, InstanceCount: 1}, // 60 SMs, 30 GiB
	}
	var multiprocessors, memoryMB uint64
	for _, info := range profiles {
		m, mem := migProfileCapacity(info)
		multiprocessors, memoryMB = max(multiprocessors, m), max(memoryMB, mem)
	}
	require.Equal(t, uint64(60), multiprocessors)
	require.Equal(t, uint64(40960), memoryMB)
}

func TestMIGInstanceProfilesOnOptionalProfileError(t *testing.T) {
	failing := false
	mockDevice := &nvmlmock.Device{
		GetGpuInstanceProfileInfoFunc: func(profile int) (nvml.GpuInstanceProfileInfo, nvml.Return) {
			switch {
			case profile == nvml.GPU_INSTANCE_PROFILE_1_SLICE:
				return nvml.GpuInstanceProfileInfo{MultiprocessorCount: 16, InstanceCount: 7}, nvml.SUCCESS
			case profile == nvml.GPU_INSTANCE_PROFILE_7_SLICE && failing:
				return nvml.GpuInstanceProfileInfo{}, nvml.ERROR_UNKNOWN
			case profile == nvml.GPU_INSTANCE_PROFILE_7_SLICE:
				return nvml.GpuInstanceProfileInfo{MultiprocessorCount: 132, InstanceCount: 1}, nvml.SUCCESS
			}
			return nvml.GpuInstanceProfileInfo{}, nvml.ERROR_NOT_SUPPORTED
		},
	}
	device := &PhysicalDevice{
		SafeDevice: &safeDeviceImpl{nvmlDevice: mockDevice, lib: &safeNvml{capabilities: maps.Clone(allSymbols)}},
		DeviceInfo: DeviceInfo{UUID: "GPU-profile-error"},
	}
	t.Cleanup(func() { lastMIGInstanceProfiles.Delete(device.UUID) })

	// No previous list: the failing profile is skipped, the GPU is still listed
	failing = true
	profiles, err := device.migInstanceProfiles()
	require.NoError(t, err)
	require.Len(t, profiles, 1)

	// Once a complete list is known, it is used on errors
	failing = false
	profiles, err = device.migInstanceProfiles()
	require.NoError(t, err)
	require.Len(t, profiles, 2)
	failing = true
	profiles, err = device.migInstanceProfiles()
	require.NoError(t, err)
	require.Len(t, profiles, 2)
}

func TestMIGParentCapacityWithUnsupportedProfiles(t *testing.T) {
	// MIG-backed vGPU (e.g. Azure NCv6 with DC-1-24Q or DC-4-24Q profiles): the smallest profile (0) is not
	// supported, only the profile backing the VM is. The profile values are illustrative. The two default MIG
	// devices have 40 SMs and 1.5 GiB each, 10240 cores and 3 GiB in total.
	for _, tc := range []struct {
		name       string
		profiles   map[int]nvml.GpuInstanceProfileInfo // the others are not supported
		wantCores  int
		wantMemory uint64
	}{
		{
			name:       "smallest profile not supported",
			profiles:   map[int]nvml.GpuInstanceProfileInfo{nvml.GPU_INSTANCE_PROFILE_1_SLICE_GFX: {MultiprocessorCount: 96, MemorySizeMB: 24576, InstanceCount: 1}},
			wantCores:  96 * 128,
			wantMemory: 24576 * 1024 * 1024,
		},
		{
			name:       "profile capacity below the MIG devices",
			profiles:   map[int]nvml.GpuInstanceProfileInfo{nvml.GPU_INSTANCE_PROFILE_1_SLICE_GFX: {MultiprocessorCount: 96, MemorySizeMB: 24576, InstanceCount: 0}},
			wantCores:  10240,
			wantMemory: testutil.DefaultTotalMemory,
		},
		{name: "no profile supported"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mockNvml := testutil.NewMockNVML(
				testutil.WithDefaultMIGDevices(),
				testutil.WithDeviceOptions(testutil.DefaultMIGParentDeviceIdx,
					testutil.WithArchitecture("blackwell"),
					testutil.WithDeviceFeatureMode(testutil.DeviceFeatureVGPU),
					testutil.WithMIGEnabled(),
					testutil.WithCustomHook(func(d *testutil.MockDevice) {
						d.GetGpuInstanceProfileInfoFunc = func(profile int) (nvml.GpuInstanceProfileInfo, nvml.Return) {
							info, ok := tc.profiles[profile]
							if !ok {
								return nvml.GpuInstanceProfileInfo{}, nvml.ERROR_NOT_SUPPORTED
							}
							return info, nvml.SUCCESS
						}
					}),
				),
			)
			WithMockNVML(t, mockNvml)
			t.Cleanup(func() { lastMIGInstanceProfiles.Delete(testutil.GPUUUIDs[testutil.DefaultMIGParentDeviceIdx]) })

			device, err := NewPhysicalDevice(mockNvml.Device(testutil.DefaultMIGParentDeviceIdx))
			if len(tc.profiles) == 0 {
				require.ErrorContains(t, err, "profile 0: ")
				require.True(t, IsUnsupported(err), "%v", err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.wantCores, device.CoreCount)
			require.Equal(t, tc.wantMemory, device.Memory)
		})
	}
}

func TestCheckGpuInstanceAccess(t *testing.T) {
	for _, tc := range []struct {
		name string
		ret  nvml.Return
		deny bool
	}{
		{name: "capability held", ret: nvml.SUCCESS},
		{name: "instance gone, capability held", ret: nvml.ERROR_NOT_FOUND},
		{name: "no capability", ret: nvml.ERROR_NO_PERMISSION, deny: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			device := &nvmlmock.Device{
				GetGpuInstanceByIdFunc: func(int) (nvml.GpuInstance, nvml.Return) { return nil, tc.ret },
			}
			err := (&safeDeviceImpl{nvmlDevice: device, lib: &safeNvml{capabilities: maps.Clone(allSymbols)}}).CheckGpuInstanceAccess(1)
			require.Equal(t, tc.deny, IsNoPermission(err), "%v", err)
		})
	}
}
