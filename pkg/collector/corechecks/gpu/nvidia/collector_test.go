// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2024-present Datadog, Inc.

//go:build linux && nvml

package nvidia

import (
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/stretchr/testify/require"

	taggerfxmock "github.com/DataDog/datadog-agent/comp/core/tagger/fx-mock"
	taggermock "github.com/DataDog/datadog-agent/comp/core/tagger/mock"
	taggertypes "github.com/DataDog/datadog-agent/comp/core/tagger/types"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/gpu/model"
	gpuconfig "github.com/DataDog/datadog-agent/pkg/gpu/config"
	"github.com/DataDog/datadog-agent/pkg/gpu/prm"
	ddnvml "github.com/DataDog/datadog-agent/pkg/gpu/safenvml"
	nvmltestutil "github.com/DataDog/datadog-agent/pkg/gpu/safenvml/testutil"
	"github.com/DataDog/datadog-agent/pkg/gpu/testutil"
	ddmetrics "github.com/DataDog/datadog-agent/pkg/metrics"
)

func TestCollectorsStillInitIfOneFails(t *testing.T) {
	succeedCollector := &mockCollector{}
	factorySucceeded := false

	// On the first call, this function returns correctly. On the second it fails.
	// We need this as we cannot rely on the order of the subsystems in the map.
	factory := func(_ ddnvml.Device, _ *CollectorDependencies) (Collector, error) {
		if !factorySucceeded {
			factorySucceeded = true
			return succeedCollector, nil
		}
		return nil, errors.New("failure")
	}

	devices := setupMockDevices(t)
	deps := &CollectorDependencies{Config: gpuconfig.Config{}}
	builder := newCollectorBuilder(map[CollectorName]subsystemBuilder{"ok": factory, "fail": factory})
	collectors := builder.Build(devices, deps)
	// only the first call succeeds, all other collectors are recorded to be retried later
	require.Len(t, collectors, 1)
	require.Len(t, builder.failed, len(devices))
}

func TestCollectorBuilderRetriesFailedCollectors(t *testing.T) {
	devices := setupMockDevices(t)[:1]
	deps := &CollectorDependencies{Config: gpuconfig.Config{}}

	const flakyFailures = 2
	var flakyCalls, unsupportedCalls int
	builder := newCollectorBuilder(map[CollectorName]subsystemBuilder{
		"ok": func(_ ddnvml.Device, _ *CollectorDependencies) (Collector, error) {
			return &mockCollector{}, nil
		},
		"flaky": func(_ ddnvml.Device, _ *CollectorDependencies) (Collector, error) {
			flakyCalls++
			if flakyCalls <= flakyFailures {
				return nil, errors.New("insufficient permissions")
			}
			return &mockCollector{}, nil
		},
		"unsupported": func(_ ddnvml.Device, _ *CollectorDependencies) (Collector, error) {
			unsupportedCalls++
			return nil, errUnsupportedDevice
		},
	})
	now := time.Now()
	builder.now = func() time.Time { return now }

	require.Len(t, builder.Build(devices, deps), 1)
	require.Equal(t, 1, flakyCalls)
	require.Equal(t, 1, unsupportedCalls)

	// no retries until the backoff expires
	require.Empty(t, builder.RetryFailed(devices, deps))
	require.Equal(t, 1, flakyCalls)

	// the first retry fails again, doubling the backoff
	now = now.Add(minRetryBackoff)
	require.Empty(t, builder.RetryFailed(devices, deps))
	require.Equal(t, 2, flakyCalls)

	now = now.Add(minRetryBackoff)
	require.Empty(t, builder.RetryFailed(devices, deps))
	require.Equal(t, 2, flakyCalls)

	now = now.Add(minRetryBackoff)
	require.Len(t, builder.RetryFailed(devices, deps), 1)
	require.Equal(t, 3, flakyCalls)

	// once created, the collector is not retried anymore, and unsupported collectors are never retried
	now = now.Add(maxRetryBackoff)
	require.Empty(t, builder.RetryFailed(devices, deps))
	require.Equal(t, 3, flakyCalls)
	require.Equal(t, 1, unsupportedCalls)
	require.Empty(t, builder.failed)
}

func TestCollectorBuilderRetryBackoffIsCapped(t *testing.T) {
	builder := newCollectorBuilder(nil)
	expected := []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute, maxRetryBackoff, maxRetryBackoff}
	for i, backoff := range expected {
		failures, retryIn := builder.recordFailure("GPU-1", gpm)
		require.Equal(t, i+1, failures)
		require.Equal(t, backoff, retryIn, "failure %d", i+1)
	}

	// collectors that keep failing for a long time must not overflow the backoff
	for range 30 {
		_, retryIn := builder.recordFailure("GPU-1", gpm)
		require.Equal(t, maxRetryBackoff, retryIn)
	}
}

func TestCollectorBuilderTracksFailuresPerDevice(t *testing.T) {
	devices := setupMockDevices(t)[:1]
	deps := &CollectorDependencies{Config: gpuconfig.Config{}}

	calls := 0
	builder := newCollectorBuilder(map[CollectorName]subsystemBuilder{
		"failing": func(_ ddnvml.Device, _ *CollectorDependencies) (Collector, error) {
			calls++
			return nil, errors.New("failure")
		},
	})
	now := time.Now()
	builder.now = func() time.Time { return now }

	require.Empty(t, builder.Build(devices, deps))
	require.Len(t, builder.failed, 1)

	// devices pending a retry are left to RetryFailed
	require.Empty(t, builder.Build(devices, deps))
	require.Equal(t, 1, calls)

	// the device is gone, so its failed collectors are not retried anymore
	now = now.Add(maxRetryBackoff)
	require.Empty(t, builder.RetryFailed(nil, deps))
	require.Empty(t, builder.failed)
	require.Equal(t, 1, calls)
}

func TestCollectorTelemetryTags(t *testing.T) {
	deviceInfo := ddnvml.DeviceInfo{
		Name:               "NVIDIA A100-SXM4-80GB",
		Architecture:       nvml.DEVICE_ARCH_AMPERE,
		VirtualizationMode: nvml.GPU_VIRTUALIZATION_MODE_VGPU,
		NVLinkLinkCount:    4,
		NVLinkVersion:      "4",
	}
	migParent := &ddnvml.PhysicalDevice{
		DeviceInfo: deviceInfo,
		MIGChildren: []*ddnvml.MIGDevice{
			{},
		},
	}

	tests := []struct {
		name     string
		device   ddnvml.Device
		expected []string
	}{
		{
			name:   "physical device",
			device: &ddnvml.PhysicalDevice{DeviceInfo: deviceInfo},
			expected: []string{
				"test",
				"nvidia_a100-sxm4-80gb",
				"vgpu",
				"ampere",
				"none",
				"true",
				"4",
				driverVersionForTelemetry(),
			},
		},
		{
			name:   "MIG parent",
			device: migParent,
			expected: []string{
				"test",
				"nvidia_a100-sxm4-80gb",
				"vgpu",
				"ampere",
				"mig-parent",
				"true",
				"4",
				driverVersionForTelemetry(),
			},
		},
		{
			name:     "MIG device",
			device:   &ddnvml.MIGDevice{DeviceInfo: deviceInfo, Parent: migParent},
			expected: []string{"test", "nvidia_a100-sxm4-80gb", "vgpu", "ampere", "mig", "true", "4", driverVersionForTelemetry()},
		},
	}

	require.Len(t, collectorCreationTelemetryTagNames, len(collectorTelemetryTagNames)+1)
	require.Equal(t, "status", collectorCreationTelemetryTagNames[0])
	require.Equal(t, collectorTelemetryTagNames, collectorCreationTelemetryTagNames[1:])

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tags := collectorTelemetryTags("test", tt.device)
			require.Len(t, tags, len(collectorTelemetryTagNames))
			require.Equal(t, tt.expected, tags)
		})
	}
}

func TestGetDeviceTagsMapping(t *testing.T) {
	tests := []struct {
		name        string
		mockOpts    []testutil.NvmlMockOption
		setupTagger func(taggermock.Mock)
		expected    func(t *testing.T, tagsMapping map[string][]string)
	}{
		{
			name: "Happy flow with 2 devices",
			mockOpts: []testutil.NvmlMockOption{
				testutil.WithDeviceCount(2),
			},
			setupTagger: func(fakeTagger taggermock.Mock) {
				fakeTagger.SetTags(taggertypes.NewEntityID(taggertypes.GPU, testutil.GPUUUIDs[0]), "foo", []string{"gpu_uuid:" + testutil.GPUUUIDs[0], "gpu_vendor:nvidia", "gpu_arch:pascal", "gpu_device:tesla_t4"}, nil, nil, nil)
				fakeTagger.SetTags(taggertypes.NewEntityID(taggertypes.GPU, testutil.GPUUUIDs[1]), "foo", []string{"gpu_uuid:" + testutil.GPUUUIDs[1], "gpu_vendor:nvidia", "gpu_arch:turing", "gpu_device:tesla_t4"}, nil, nil, nil)
			},
			expected: func(t *testing.T, tagsMapping map[string][]string) {
				require.Len(t, tagsMapping, 2)
				tags, ok := tagsMapping[testutil.GPUUUIDs[0]]
				require.True(t, ok)
				require.ElementsMatch(t, []string{"gpu_vendor:nvidia", "gpu_arch:pascal", "gpu_uuid:" + testutil.GPUUUIDs[0], "gpu_device:tesla_t4"}, tags)

				tags, ok = tagsMapping[testutil.GPUUUIDs[1]]
				require.True(t, ok)
				require.ElementsMatch(t, []string{"gpu_vendor:nvidia", "gpu_arch:turing", "gpu_uuid:" + testutil.GPUUUIDs[1], "gpu_device:tesla_t4"}, tags)
			},
		},
		{
			name: "Tagger has not collected the GPU yet",
			mockOpts: []testutil.NvmlMockOption{
				testutil.WithDeviceCount(1),
			},
			expected: func(t *testing.T, tagsMapping map[string][]string) {
				require.Equal(t, map[string][]string{
					testutil.DefaultGpuUUID: {"gpu_uuid:" + testutil.DefaultGpuUUID, "gpu_device:tesla_t4"},
				}, tagsMapping)
			},
		},
		{
			name: "NVML cache supplies the model observed on the affected host",
			mockOpts: []testutil.NvmlMockOption{
				testutil.WithDeviceCount(1),
				testutil.WithCustomHook(func(device *testutil.MockDevice) {
					device.GetNameFunc = func() (string, nvml.Return) { return "NVIDIA A10G", nvml.SUCCESS }
				}),
			},
			expected: func(t *testing.T, tagsMapping map[string][]string) {
				require.Equal(t, map[string][]string{
					testutil.DefaultGpuUUID: {"gpu_uuid:" + testutil.DefaultGpuUUID, "gpu_device:nvidia_a10g"},
				}, tagsMapping)
			},
		},
		{
			name: "Tagger provides partial GPU tags",
			mockOpts: []testutil.NvmlMockOption{
				testutil.WithDeviceCount(1),
			},
			setupTagger: func(fakeTagger taggermock.Mock) {
				fakeTagger.SetTags(taggertypes.NewEntityID(taggertypes.GPU, testutil.DefaultGpuUUID), "foo", []string{
					"gpu_uuid:" + testutil.DefaultGpuUUID, "gpu_vendor:nvidia",
				}, nil, nil, nil)
			},
			expected: func(t *testing.T, tagsMapping map[string][]string) {
				require.ElementsMatch(t, []string{
					"gpu_uuid:" + testutil.DefaultGpuUUID, "gpu_vendor:nvidia", "gpu_device:tesla_t4",
				}, tagsMapping[testutil.DefaultGpuUUID])
			},
		},
		{
			name: "Tagger model takes precedence over the NVML cache",
			mockOpts: []testutil.NvmlMockOption{
				testutil.WithDeviceCount(1),
			},
			setupTagger: func(fakeTagger taggermock.Mock) {
				fakeTagger.SetTags(taggertypes.NewEntityID(taggertypes.GPU, testutil.DefaultGpuUUID), "foo", []string{
					"gpu_uuid:" + testutil.DefaultGpuUUID, "gpu_device:from_tagger",
				}, nil, nil, nil)
			},
			expected: func(t *testing.T, tagsMapping map[string][]string) {
				require.ElementsMatch(t, []string{
					"gpu_uuid:" + testutil.DefaultGpuUUID, "gpu_device:from_tagger",
				}, tagsMapping[testutil.DefaultGpuUUID])
			},
		},
		{
			name: "NVML cache has an empty model",
			mockOpts: []testutil.NvmlMockOption{
				testutil.WithDeviceCount(1),
				testutil.WithCustomHook(func(device *testutil.MockDevice) {
					device.GetNameFunc = func() (string, nvml.Return) { return "", nvml.SUCCESS }
				}),
			},
			expected: func(t *testing.T, tagsMapping map[string][]string) {
				require.Equal(t, map[string][]string{
					testutil.DefaultGpuUUID: {"gpu_uuid:" + testutil.DefaultGpuUUID},
				}, tagsMapping)
			},
		},
		{
			name: "NVML cache has a whitespace-only model",
			mockOpts: []testutil.NvmlMockOption{
				testutil.WithDeviceCount(1),
				testutil.WithCustomHook(func(device *testutil.MockDevice) {
					device.GetNameFunc = func() (string, nvml.Return) { return "   ", nvml.SUCCESS }
				}),
			},
			expected: func(t *testing.T, tagsMapping map[string][]string) {
				require.Equal(t, map[string][]string{
					testutil.DefaultGpuUUID: {"gpu_uuid:" + testutil.DefaultGpuUUID},
				}, tagsMapping)
			},
		},
		{
			name: "No available devices",
			mockOpts: []testutil.NvmlMockOption{
				testutil.WithDeviceCount(0),
			},
			expected: func(t *testing.T, tagsMapping map[string][]string) {
				require.Nil(t, tagsMapping)
			},
		},
		{
			name: "Only one device successfully retrieved",
			mockOpts: []testutil.NvmlMockOption{
				testutil.WithDeviceCount(2),
				testutil.WithDeviceHandleByIndexCallback(func(index int, device nvml.Device) (nvml.Device, nvml.Return) {
					if index == 0 {
						return device, nvml.SUCCESS
					}
					return nil, nvml.ERROR_INVALID_ARGUMENT
				}),
			},
			setupTagger: func(fakeTagger taggermock.Mock) {
				fakeTagger.SetTags(taggertypes.NewEntityID(taggertypes.GPU, testutil.GPUUUIDs[1]), "foo", []string{"gpu_vendor=nvidia", "gpu_arch=pascal", "gpu_uuid=" + testutil.GPUUUIDs[1]}, nil, nil, nil)
			},
			expected: func(t *testing.T, tagsMapping map[string][]string) {
				require.Len(t, tagsMapping, 1)
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// Setup
			nvmltestutil.SetupMockNVML(t, tc.mockOpts...)
			fakeTagger := taggerfxmock.SetupFakeTagger(t)
			if tc.setupTagger != nil {
				tc.setupTagger(fakeTagger)
			}

			// Execute
			deviceCache := ddnvml.NewDeviceCache()
			tagsMapping := GetDeviceTagsMapping(deviceCache, fakeTagger)

			// Assert
			tc.expected(t, tagsMapping)
		})
	}
}

func TestAllCollectorsWork(t *testing.T) {
	// This test doesn't validate the results of the collectors, it only checks that they work with
	// the basic mock, and we don't have any panics or anything.

	devices := setupMockDevices(t,
		testutil.WithCapabilities(testutil.Capabilities{GPM: true, NvLinkGenerationSupported: 6, NvLinkLinkCount: 2}),
		testutil.WithMockAllFunctions(),
		testutil.WithArchitecture("blackwell"), // Ensure all functions are marked as supported
		testutil.WithNvLinkErrorCounters())

	eventsGatherer := NewDeviceEventsGatherer(nil)
	require.NoError(t, eventsGatherer.Start())
	t.Cleanup(func() { require.NoError(t, eventsGatherer.Stop()) })

	spCache := &SystemProbeCache{}
	spCache.SetStatsForTest(&model.GPUStats{})
	prmCache := &PRMCache{}
	deps := &CollectorDependencies{
		DeviceEventsGatherer: eventsGatherer,
		StateChangesGatherer: NewStateChangesGatherer(nil, nil), // not started: Collect only takes events
		SystemProbeCache:     spCache,
		PRMCache:             prmCache,
		Workloadmeta:         workloadMetaMockWithGPUShares(t, devices),
		Config: gpuconfig.Config{
			Enabled:             true,
			EnableEBPFProbes:    true,
			PRMEndpointEnabled:  true,
			KAISchedulerEnabled: true,
		},
	}
	seedPRMCacheForDevices(t, deps.PRMCache, devices)
	collectors := BuildCollectors(devices, deps)
	require.NotNil(t, collectors)

	seenCollectors := make(map[CollectorName]struct{})

	for _, collector := range collectors {
		result, err := collector.Collect()
		require.NoError(t, err, "collector %s failed to collect", collector.Name())
		// Event-only collectors return nothing until something happens.
		if collector.Name() != deviceEvents && collector.Name() != stateChanges {
			require.NotEmpty(t, result, "collector %s returned empty result", collector.Name())
		}
		seenCollectors[collector.Name()] = struct{}{}
	}

	// We should have seen all the collectors
	for name := range factory {
		_, ok := seenCollectors[name]
		require.True(t, ok, "collector %s not seen", name)
	}
}

func removeFromList(list []string, items ...string) []string {
	list = slices.Clone(list)
	return slices.DeleteFunc(list, func(item string) bool {
		return slices.Contains(items, item)
	})
}

func TestIsCollectorName(t *testing.T) {
	require.True(t, IsCollectorName("gpm"))
	require.False(t, IsCollectorName("non_existent"))
}

func TestDisabledCollectors(t *testing.T) {
	numCollectors := NumCollectors()
	allCollectorNames := make([]string, 0, numCollectors)
	for name := range factory {
		allCollectorNames = append(allCollectorNames, string(name))
	}

	tests := []struct {
		name                   string
		disabledCollectors     []string
		expectedCollectorCount int
		expectedCollectorNames []string
		unexpectedNames        []string
	}{
		{
			name:                   "no collectors disabled",
			disabledCollectors:     []string{},
			expectedCollectorCount: numCollectors,
			expectedCollectorNames: allCollectorNames,
		},
		{
			name:                   "disable gpm collector",
			disabledCollectors:     []string{"gpm"},
			expectedCollectorCount: numCollectors - 1,
			expectedCollectorNames: removeFromList(allCollectorNames, "gpm"),
		},
		{
			name:                   "disable multiple collectors",
			disabledCollectors:     []string{"gpm", "fields"},
			expectedCollectorCount: numCollectors - 2,
			expectedCollectorNames: removeFromList(allCollectorNames, "gpm", "fields"),
			unexpectedNames:        []string{"gpm", "fields"},
		},
		{
			name:                   "disable nvlink PLR collector",
			disabledCollectors:     []string{"nvlink_plr"},
			expectedCollectorCount: numCollectors - 1,
			expectedCollectorNames: removeFromList(allCollectorNames, "nvlink_plr"),
			unexpectedNames:        []string{"nvlink_plr"},
		},
		{
			name:                   "disable nvlink FEC collector",
			disabledCollectors:     []string{"nvlink_fec"},
			expectedCollectorCount: numCollectors - 1,
			expectedCollectorNames: removeFromList(allCollectorNames, "nvlink_fec"),
			unexpectedNames:        []string{"nvlink_fec"},
		},
		{
			name:                   "disable all collectors",
			disabledCollectors:     allCollectorNames,
			expectedCollectorCount: 0,
			expectedCollectorNames: []string{},
		},
		{
			name:                   "disable non-existent collector",
			disabledCollectors:     []string{"non_existent"},
			expectedCollectorCount: numCollectors,
			expectedCollectorNames: slices.Clone(allCollectorNames),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Setup NVML mock
			devices := setupMockDevices(t,
				testutil.WithDeviceCount(1),
				testutil.WithCapabilities(testutil.Capabilities{GPM: true, NvLinkGenerationSupported: 6, NvLinkLinkCount: 2}),
				testutil.WithMockAllFunctions(),
				testutil.WithArchitecture("blackwell"),
				testutil.WithNvLinkErrorCounters(),
			)

			// Setup dependencies
			eventsGatherer := NewDeviceEventsGatherer(nil)
			require.NoError(t, eventsGatherer.Start())
			t.Cleanup(func() { require.NoError(t, eventsGatherer.Stop()) })

			spCache := &SystemProbeCache{}
			prmCache := &PRMCache{}
			deps := &CollectorDependencies{
				DeviceEventsGatherer: eventsGatherer,
				StateChangesGatherer: NewStateChangesGatherer(nil, nil),
				SystemProbeCache:     spCache,
				PRMCache:             prmCache,
				Workloadmeta:         testutil.GetWorkloadMetaMockWithDefaultGPUs(t),
				Config: gpuconfig.Config{
					DisabledCollectors:  tt.disabledCollectors,
					Enabled:             true,
					EnableEBPFProbes:    true,
					PRMEndpointEnabled:  true,
					KAISchedulerEnabled: true,
				},
			}
			seedPRMCacheForDevices(t, deps.PRMCache, devices)

			// Build collectors with disabled list
			collectors := BuildCollectors(devices, deps)

			// Verify the correct number of collectors were created
			require.Equal(t, tt.expectedCollectorCount, len(collectors),
				"expected %d collectors, got %d", tt.expectedCollectorCount, len(collectors))

			// Verify the correct collectors were created
			collectorNames := make(map[CollectorName]bool)
			for _, collector := range collectors {
				collectorNames[collector.Name()] = true
			}

			for _, expectedName := range tt.expectedCollectorNames {
				require.True(t, collectorNames[CollectorName(expectedName)],
					"expected collector %s to be created", expectedName)
			}

			// Verify disabled collectors were not created
			for _, unexpectedName := range tt.unexpectedNames {
				require.False(t, collectorNames[CollectorName(unexpectedName)],
					"collector %s should not be created", unexpectedName)
			}
		})
	}
}

func TestDisabledCollectorsWithSystemProbe(t *testing.T) {
	// Setup NVML mock
	devices := setupMockDevices(t, testutil.WithMockAllFunctions())

	// Setup dependencies with system-probe cache
	eventsGatherer := NewDeviceEventsGatherer(nil)
	require.NoError(t, eventsGatherer.Start())
	t.Cleanup(func() { require.NoError(t, eventsGatherer.Stop()) })

	spCache := &SystemProbeCache{}
	prmCache := &PRMCache{}

	deps := &CollectorDependencies{
		DeviceEventsGatherer: eventsGatherer,
		SystemProbeCache:     spCache,
		PRMCache:             prmCache,
		Workloadmeta:         testutil.GetWorkloadMetaMockWithDefaultGPUs(t),
		Config: gpuconfig.Config{
			DisabledCollectors: []string{"ebpf"},
			Enabled:            true,
			EnableEBPFProbes:   true,
		},
	}

	// Build collectors with ebpf disabled
	collectors := BuildCollectors(devices, deps)

	// Verify no ebpf collectors were created
	for _, collector := range collectors {
		require.NotEqual(t, ebpf, collector.Name(),
			"ebpf collector should not be created when disabled")
	}

	// Verify other collectors were created
	require.Greater(t, len(collectors), 0, "should have created some collectors")

	// Now test without disabling ebpf - should create ebpf collectors
	deps.Config.DisabledCollectors = nil
	collectors = BuildCollectors(devices, deps)

	// Verify ebpf collectors were created
	foundEbpf := false
	for _, collector := range collectors {
		if collector.Name() == ebpf {
			foundEbpf = true
			break
		}
	}
	require.True(t, foundEbpf, "ebpf collector should be created when not disabled")
}

// ebpfOnlyMetricNames lists the metrics that only the ebpf collector can produce. Every
// other GPU metric has an NVML-based source, so it survives with the eBPF probes off.
//
// The probes are deprecated and disabled by default, which makes this list the set of
// metrics a default install does not get. Adding an entry here is a customer-visible
// change and belongs in a release note; if a metric gains an NVML source, remove it.
var ebpfOnlyMetricNames = []string{"process.core.usage"}

// TestMetricNamesWithoutEBPFProbes pins the metric surface of the default configuration.
//
// With gpu_monitoring.enable_ebpf_probes disabled (the default) the check leaves
// SystemProbeCache nil, so BuildCollectors never creates the ebpf collector. That must
// cost us exactly ebpfOnlyMetricNames and nothing else: any other metric going missing is
// a silent regression for everyone who did not opt back in.
func TestMetricNamesWithoutEBPFProbes(t *testing.T) {
	withProbes := collectMetricNames(t, seededSystemProbeCache())
	withoutProbes := collectMetricNames(t, nil)

	for _, name := range ebpfOnlyMetricNames {
		require.Contains(t, withProbes, name,
			"%s should be emitted when the eBPF probes are enabled", name)
		require.NotContains(t, withoutProbes, name,
			"%s has no NVML source, so it cannot be emitted with the eBPF probes disabled", name)
	}

	for name := range withProbes {
		if slices.Contains(ebpfOnlyMetricNames, name) {
			continue
		}
		require.Contains(t, withoutProbes, name,
			"%s disappeared when the eBPF probes were disabled: either give it an NVML source or add it to ebpfOnlyMetricNames", name)
	}
}

// collectMetricNames builds the full collector set for the given system-probe cache (nil
// meaning the eBPF probes are disabled) and returns every metric name it emits.
func collectMetricNames(t *testing.T, spCache *SystemProbeCache) map[string]struct{} {
	t.Helper()

	// One device is enough: the assertions are about which metric names exist, not
	// their values, and every extra mock device costs an event-set wait per Collect.
	devices := setupMockDevices(t,
		testutil.WithDeviceCount(1),
		testutil.WithCapabilities(testutil.Capabilities{GPM: true, NvLinkGenerationSupported: 6, NvLinkLinkCount: 2}),
		testutil.WithMockAllFunctions(),
		testutil.WithArchitecture("blackwell"),
	)

	// Stop the gatherer before returning instead of registering a t.Cleanup: its
	// worker goroutine reads the global NVML mock, and the caller invokes this
	// helper again, which installs a fresh one. A t.Cleanup would not run until
	// the whole test ends, leaving the first worker racing the second setup.
	// Stop() joins the worker, so the two can never overlap.
	eventsGatherer := NewDeviceEventsGatherer(nil)
	require.NoError(t, eventsGatherer.Start())
	defer func() { require.NoError(t, eventsGatherer.Stop()) }()

	prmCache := &PRMCache{}
	deps := &CollectorDependencies{
		DeviceEventsGatherer: eventsGatherer,
		SystemProbeCache:     spCache,
		PRMCache:             prmCache,
		Workloadmeta:         testutil.GetWorkloadMetaMockWithDefaultGPUs(t),
		Config: gpuconfig.Config{
			Enabled:            true,
			EnableEBPFProbes:   spCache != nil,
			PRMEndpointEnabled: true,
		},
	}
	seedPRMCacheForDevices(t, deps.PRMCache, devices)

	collectors := BuildCollectors(devices, deps)

	names := make(map[string]struct{})
	for _, collector := range collectors {
		metrics, err := collector.Collect()
		require.NoError(t, err, "collector %s failed to collect", collector.Name())
		for _, sample := range metrics {
			switch sample := sample.(type) {
			case *Metric:
				names[sample.Name] = struct{}{}
			case *HistogramSample:
				names[sample.Name] = struct{}{}
			}
		}
	}

	return names
}

// seededSystemProbeCache returns a cache holding one active process on the default mock
// device, which is what the ebpf collector needs in order to emit per-process metrics.
func seededSystemProbeCache() *SystemProbeCache {
	return &SystemProbeCache{
		stats: &model.GPUStats{
			ProcessMetrics: []model.ProcessStatsTuple{
				{
					Key: model.ProcessStatsKey{
						PID:        123,
						DeviceUUID: testutil.DefaultGpuUUID,
					},
					UtilizationMetrics: model.UtilizationMetrics{
						UsedCores:     50,
						ActiveTimePct: 25,
						Memory:        model.MemoryMetrics{CurrentBytes: 1024},
					},
				},
			},
		},
	}
}

func seedPRMCacheForDevices(t *testing.T, cache *PRMCache, devices []ddnvml.Device) {
	t.Helper()

	for _, device := range devices {
		ports, err := getSupportedNvlinkPorts(device, portIsAlwaysSupported)
		require.NoError(t, err)
		for _, port := range ports {
			cache.SetCountersForTest(device.GetDeviceInfo().UUID, port, prm.PPCNTGroupPLR, makeCounters(uint64(port*100)))
			cache.SetCountersForTest(device.GetDeviceInfo().UUID, port, prm.PPCNTGroupRecovery, recoveryCounters(10, 2000))
		}
	}
}

func TestGetSupportedNvlinkPortsPermissionErrorIsNotUnsupported(t *testing.T) {
	device := setupMockDevice(t, testutil.WithCapabilities(testutil.Capabilities{NvLinkLinkCount: 2}))
	failAllPorts := func(code nvml.Return) func(int) ([]Sample, error) {
		return func(int) ([]Sample, error) {
			return nil, &ddnvml.NvmlAPIError{APIName: "GpmSampleGet", NvmlErrorCode: code}
		}
	}

	_, err := getSupportedNvlinkPorts(device, failAllPorts(nvml.ERROR_UNKNOWN))
	require.ErrorIs(t, err, errUnsupportedDevice)

	_, err = getSupportedNvlinkPorts(device, failAllPorts(nvml.ERROR_NO_PERMISSION))
	require.True(t, ddnvml.IsNoPermission(err))
	require.NotErrorIs(t, err, errUnsupportedDevice)
}

func TestGetSupportedNvlinkPortsMixedPermissionAndUnsupportedErrorIsNotUnsupported(t *testing.T) {
	// A port's discovery can return a joined error mixing an unsupported failure with
	// a permission one (e.g. per-metric GPM or per-field FEC queries). IsUnsupported
	// stops at the first NVML error of a join, so the permission failure would be hidden
	// and the collector marked as unsupported and never retried; permissions can be
	// recovered, so the mixed error must be reported as a permission error instead.
	device := setupMockDevice(t, testutil.WithCapabilities(testutil.Capabilities{NvLinkLinkCount: 1}))
	mixedErr := fmt.Errorf("failed to remove unsupported metrics: %w", errors.Join(
		&ddnvml.NvmlAPIError{APIName: "GpmMetricsGet", NvmlErrorCode: nvml.ERROR_NOT_SUPPORTED},
		&ddnvml.NvmlAPIError{APIName: "GpmMetricsGet", NvmlErrorCode: nvml.ERROR_NO_PERMISSION},
	))

	_, err := getSupportedNvlinkPorts(device, func(int) ([]Sample, error) { return nil, mixedErr })
	require.True(t, ddnvml.IsNoPermission(err), "unexpected error: %v", err)
	require.NotErrorIs(t, err, errUnsupportedDevice)
}

func TestNVLinkStatelessCollectorPermissionErrorIsNotUnsupported(t *testing.T) {
	// a permission error must be detected even when another port fails first with a different error
	device := setupMockDevice(t,
		testutil.WithCapabilities(testutil.Capabilities{NvLinkGenerationSupported: 4, NvLinkLinkCount: 2}),
		testutil.WithCustomHook(func(device *testutil.MockDevice) {
			device.GetNvLinkErrorCounterFunc = func(link int, _ nvml.NvLinkErrorCounter) (uint64, nvml.Return) {
				if link == 0 {
					return 0, nvml.ERROR_UNKNOWN
				}
				return 0, nvml.ERROR_NO_PERMISSION
			}
		}))

	collector, err := newNVLinkStatelessCollector(device, nil)
	require.Nil(t, collector)
	require.True(t, ddnvml.IsNoPermission(err), "unexpected error: %v", err)
	require.NotErrorIs(t, err, errUnsupportedDevice)
}

func TestRemoveDuplicateSamples(t *testing.T) {
	metric := func(name string, priority MetricPriority, tags ...string) *Metric {
		return NewMetric(name, 0, ddmetrics.GaugeType, priority, tags, nil)
	}

	t.Run("ComprehensiveScenario", func(t *testing.T) {
		// Test the exact scenario from function comment plus additional edge cases including zero priority
		allMetrics := map[CollectorName][]Sample{
			sampling: {
				metric("memory.usage", Medium, "pid:1001"),
				metric("memory.usage", Medium, "pid:1002"),
				metric("core.temp", Low), // Zero priority (default)
			},
			stateless: {
				metric("memory.usage", Low, "pid:1003"),
				metric("fan.speed", Low), // Zero priority (default)
				metric("power.draw", Low),
				metric("disk.usage", Low), // Zero priority, unique metric
			},
			ebpf: {
				metric("core.temp", Medium), // Conflicts with CollectorA, higher priority beats zero
				metric("voltage", Low),
				metric("fan.speed", Low), // Zero priority tie with CollectorB
			},
			field: {}, // Empty collector
		}

		result := requireMetrics(t, RemoveDuplicateSamples(allMetrics))

		require.Len(t, result, 7) // 6 + 1 for fan.speed winner

		// Check all the deterministic results
		var memoryUsageCount, coreTempCount, powerDrawCount, voltageCount, diskUsageCount, fanSpeedCount int
		for _, metric := range result {
			switch metric.Name {
			case "memory.usage":
				require.Equal(t, Medium, metric.Priority())
				require.NotContains(t, metric.Tags(), "pid:1003")
				memoryUsageCount++
			case "core.temp":
				require.Equal(t, Medium, metric.Priority())
				coreTempCount++
			case "power.draw":
				require.Equal(t, Low, metric.Priority())
				powerDrawCount++
			case "voltage":
				require.Equal(t, Low, metric.Priority())
				voltageCount++
			case "disk.usage":
				require.Equal(t, Low, metric.Priority())
				diskUsageCount++
			case "fan.speed":
				require.Equal(t, Low, metric.Priority()) // Zero priority tie winner
				fanSpeedCount++
			}
		}

		require.Equal(t, 2, memoryUsageCount) // Both from CollectorA
		require.Equal(t, 1, coreTempCount)    // CollectorC wins
		require.Equal(t, 1, powerDrawCount)   // CollectorB unique
		require.Equal(t, 1, voltageCount)     // CollectorC unique
		require.Equal(t, 1, diskUsageCount)   // CollectorB unique (zero priority)
		require.Equal(t, 1, fanSpeedCount)    // One collector wins the zero priority tie
	})

	t.Run("SingleCollectorMultipleSameName", func(t *testing.T) {
		// Ensure intra-collector preservation - no deduplication within same collector
		allMetrics := map[CollectorName][]Sample{
			sampling: {
				metric("memory.usage", Medium, "pid:1001"),
				metric("memory.usage", Medium, "pid:1002"),
				metric("memory.usage", Medium, "pid:1003"),
				metric("cpu.usage", Low),
			},
		}

		result := requireMetrics(t, RemoveDuplicateSamples(allMetrics))

		expected := []*Metric{
			metric("memory.usage", Medium, "pid:1001"),
			metric("memory.usage", Medium, "pid:1002"),
			metric("memory.usage", Medium, "pid:1003"),
			metric("cpu.usage", Low),
		}

		require.Len(t, result, 4)
		require.ElementsMatch(t, result, expected)
	})

	t.Run("PriorityTie", func(t *testing.T) {
		// Edge case: same metric name with same priority across collectors
		// First collector (in iteration order) should win
		allMetrics := map[CollectorName][]Sample{
			sampling: {
				metric("metric1", Low, "tagA"),
			},
			stateless: {
				metric("metric1", Low, "tagB"),
			},
		}

		result := requireMetrics(t, RemoveDuplicateSamples(allMetrics))

		// Should have exactly 1 metric (one collector wins the tie)
		require.Len(t, result, 1)
		require.Equal(t, Low, result[0].Priority())
		// Don't assert which specific tag wins since map iteration order is not guaranteed
	})

	t.Run("EmptyInputs", func(t *testing.T) {
		// Edge case: empty inputs
		t.Run("EmptyMap", func(t *testing.T) {
			result := RemoveDuplicateSamples(map[CollectorName][]Sample{})
			require.Len(t, result, 0)
		})

		t.Run("EmptyCollectors", func(t *testing.T) {
			allMetrics := map[CollectorName][]Sample{
				sampling: {},
				ebpf:     {},
			}
			result := RemoveDuplicateSamples(allMetrics)
			require.Len(t, result, 0)
		})

		t.Run("MixedEmptyAndNonEmpty", func(t *testing.T) {
			allMetrics := map[CollectorName][]Sample{
				sampling: {},
				stateless: {
					metric("metric1", Low),
				},
			}
			result := requireMetrics(t, RemoveDuplicateSamples(allMetrics))
			require.Len(t, result, 1)
			require.Equal(t, "metric1", result[0].Name)
		})
	})

	t.Run("PreservedTags", func(t *testing.T) {
		tags := []string{"pid:1001", "pid:1002"}
		allMetrics := map[CollectorName][]Sample{
			sampling: {
				metric("memory.limit", Medium, tags...),
			},
			ebpf: {
				metric("memory.limit", Low),
			},
		}
		result := requireMetrics(t, RemoveDuplicateSamples(allMetrics))
		require.Len(t, result, 1)
		require.ElementsMatch(t, result[0].Tags(), tags)
	})

	t.Run("DifferentPrioritySameCollector", func(t *testing.T) {
		allMetrics := map[CollectorName][]Sample{
			sampling: {
				metric("memory.limit", Medium, "pid:1001"),
				metric("memory.limit", Low, ""),
			},
		}
		result := requireMetrics(t, RemoveDuplicateSamples(allMetrics))
		require.Len(t, result, 1)
		require.ElementsMatch(t, result[0].Tags(), []string{"pid:1001"})
	})
}

// TestConfiguredMetricPriority ensures that the priority is as defined for certain critical metrics
func TestConfiguredMetricPriority(t *testing.T) {
	const pid = 123
	device := setupMockDevice(t,
		testutil.WithProcessData([]testutil.MockProcessData{{Pid: pid, SmUtil: 50}}, nvml.SUCCESS),
		testutil.WithCapabilities(testutil.Capabilities{GPM: true}),
		testutil.WithMockAllFunctions(),
		testutil.WithCustomHook(func(device *testutil.MockDevice) {
			device.GetSamplesFunc = func(_ nvml.SamplingType, lastTimestamp uint64) (nvml.ValueType, []nvml.Sample, nvml.Return) {
				return nvml.VALUE_TYPE_UNSIGNED_INT, []nvml.Sample{
					{TimeStamp: lastTimestamp + 100, SampleValue: [8]byte{0, 0, 0, 0, 0, 0, 0, 1}},
					{TimeStamp: lastTimestamp + 200, SampleValue: [8]byte{0, 0, 0, 0, 0, 0, 0, 2}},
				}, nvml.SUCCESS
			}
			device.GpmSampleGetFunc = func(_ nvml.GpmSample) nvml.Return {
				return nvml.SUCCESS
			}
		}))
	deviceUUID := device.GetDeviceInfo().UUID

	spCache := &SystemProbeCache{
		stats: &model.GPUStats{
			ProcessMetrics: []model.ProcessStatsTuple{
				{
					Key: model.ProcessStatsKey{
						PID:        123,
						DeviceUUID: deviceUUID,
					},
					UtilizationMetrics: model.UtilizationMetrics{
						UsedCores: 50,
						Memory: model.MemoryMetrics{
							CurrentBytes: 1024,
						},
						ActiveTimePct: 50,
					},
				},
			},
			DeviceMetrics: []model.DeviceStatsTuple{
				{
					DeviceUUID: deviceUUID,
					Metrics: model.DeviceUtilizationMetrics{
						ActiveTimePct: 50,
					},
				},
			},
		},
	}

	deps := &CollectorDependencies{
		SystemProbeCache: spCache,
		Workloadmeta:     testutil.GetWorkloadMetaMockWithDefaultGPUs(t),
		Config: gpuconfig.Config{
			DisabledCollectors: []string{string(deviceEvents)},
			Enabled:            true,
			EnableEBPFProbes:   true,
		},
	}

	// Build collectors with deviceEvents disabled (not useful for this test)
	collectors := BuildCollectors([]ddnvml.Device{device}, deps)

	// Set up the expected metric order. The first collector in the list should have the highest priority over the rest.
	desiredMetricPriority := map[string][]CollectorName{
		"sm_active":         {sampling, ebpf, gpm},
		"gr_engine_active":  {gpm, sampling, ebpf},
		"process.sm_active": {sampling, ebpf},
	}

	wantedCollectors := make(map[CollectorName]bool)
	for _, collectors := range desiredMetricPriority {
		for _, collector := range collectors {
			wantedCollectors[collector] = true
		}
	}

	for wantedCollector, isWanted := range wantedCollectors {
		found := false
		for _, collector := range collectors {
			if collector.Name() == wantedCollector {
				found = true
				break
			}
		}
		require.Equal(t, isWanted, found, "collector %s state is not as expected", wantedCollector)
	}

	metricsByCollector := make(map[string]map[CollectorName]*Metric)

	for metricName := range desiredMetricPriority {
		metricsByCollector[metricName] = make(map[CollectorName]*Metric)
	}

	for _, collector := range collectors {
		samples, err := collector.Collect()
		require.NoError(t, err)
		for _, metric := range requireMetrics(t, samples) {
			metricMap, ok := metricsByCollector[metric.Name]
			if ok {
				require.NotContains(t, metricMap, collector.Name(), "each collector should only emit one %s metric with the same name", metric.Name)
				metricMap[collector.Name()] = metric
			}
		}
	}

	for metricName, metricMap := range metricsByCollector {
		t.Run(metricName, func(t *testing.T) {
			require.Contains(t, desiredMetricPriority, metricName) // sanity check
			collectorOrder := desiredMetricPriority[metricName]

			require.Len(t, metricMap, len(collectorOrder))
			for _, collectorName := range collectorOrder {
				require.Contains(t, metricMap, collectorName, "each collector should emit the metric")
			}

			for i := range len(collectorOrder) - 1 {
				higherPriorityCollector := collectorOrder[i]
				lowerPriorityCollector := collectorOrder[i+1]
				require.Greater(t, metricMap[higherPriorityCollector].Priority(), metricMap[lowerPriorityCollector].Priority(), "collector %s should have higher priority than collector %s", higherPriorityCollector, lowerPriorityCollector)
			}
		})
	}
}

func TestSlicingModeTag(t *testing.T) {
	require.Equal(t, "none", slicingModeTag(&ddnvml.PhysicalDevice{}))
	require.Equal(t, "mig-parent", slicingModeTag(&ddnvml.PhysicalDevice{HasMIGFeatureEnabled: true}))
	require.Equal(t, "mig-parent", slicingModeTag(&ddnvml.PhysicalDevice{MIGChildren: []*ddnvml.MIGDevice{{}}}))
	require.Equal(t, "mig", slicingModeTag(&ddnvml.MIGDevice{}))
}
