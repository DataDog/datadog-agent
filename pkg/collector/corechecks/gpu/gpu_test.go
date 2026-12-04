// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2024-present Datadog, Inc.

//go:build linux && nvml

package gpu

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/integration"
	tagger "github.com/DataDog/datadog-agent/comp/core/tagger/def"
	taggerfxmock "github.com/DataDog/datadog-agent/comp/core/tagger/fx-mock"
	taggermock "github.com/DataDog/datadog-agent/comp/core/tagger/mock"
	taggertypes "github.com/DataDog/datadog-agent/comp/core/tagger/types"
	telemetry "github.com/DataDog/datadog-agent/comp/core/telemetry/def"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	workloadmetamock "github.com/DataDog/datadog-agent/comp/core/workloadmeta/mock"
	"github.com/DataDog/datadog-agent/comp/healthplatform/issues/gpuenvironment"
	healthplatformmock "github.com/DataDog/datadog-agent/comp/healthplatform/store/mock"
	"github.com/DataDog/datadog-agent/pkg/aggregator/mocksender"
	"github.com/DataDog/datadog-agent/pkg/aggregator/sender"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/gpu/model"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/gpu/nvidia"
	gpuspec "github.com/DataDog/datadog-agent/pkg/collector/corechecks/gpu/spec"
	"github.com/DataDog/datadog-agent/pkg/config/env"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	pkgconfigsetup "github.com/DataDog/datadog-agent/pkg/config/setup"
	gpuconfig "github.com/DataDog/datadog-agent/pkg/gpu/config"
	"github.com/DataDog/datadog-agent/pkg/gpu/prm"
	ddnvml "github.com/DataDog/datadog-agent/pkg/gpu/safenvml"
	nvmltestutil "github.com/DataDog/datadog-agent/pkg/gpu/safenvml/testutil"
	"github.com/DataDog/datadog-agent/pkg/gpu/testutil"
	ddmetrics "github.com/DataDog/datadog-agent/pkg/metrics"
	"github.com/DataDog/datadog-agent/pkg/metrics/event"
	mock_containers "github.com/DataDog/datadog-agent/pkg/process/util/containers/mocks"
	"github.com/DataDog/datadog-agent/pkg/status/health"
	sysprobeclient "github.com/DataDog/datadog-agent/pkg/system-probe/api/client"
	"github.com/NVIDIA/go-nvml/pkg/nvml"
	nvmlmock "github.com/NVIDIA/go-nvml/pkg/nvml/mock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"
	"go.uber.org/mock/gomock"
)

func newMockContainerProvider(t *testing.T, pidToContainerID map[int]string) *mock_containers.MockContainerProvider {
	t.Helper()

	mockContainerProvider := mock_containers.NewMockContainerProvider(gomock.NewController(t))
	if pidToContainerID != nil {
		mockContainerProvider.EXPECT().GetPidToCid(gomock.Any()).Return(pidToContainerID).AnyTimes()
	}
	return mockContainerProvider
}

func newConfiguredGPUCheck(
	t *testing.T,
	fakeTagger tagger.Component,
	wmeta workloadmeta.Component,
	senderManager sender.SenderManager,
	pidToContainerID map[int]string,
	readiness *Readiness,
) *Check {
	t.Helper()

	factoryOption := Factory(fakeTagger, testutil.GetTelemetryMock(t), wmeta, readiness)
	factory, ok := factoryOption.Get()
	require.True(t, ok)
	check, ok := factory().(*Check)
	require.True(t, ok)

	WithGPUConfigEnabled(t)
	check.containerProvider = newMockContainerProvider(t, pidToContainerID)
	check.sysRoot = t.TempDir() // NVML is mocked: keep the host's PCI inventory out of the test
	require.NoError(t, check.Configure(senderManager, integration.FakeConfigHash, []byte{}, []byte{}, "test", "provider"))
	t.Cleanup(func() { check.Cancel() })

	return check
}

func TestConfigureSystemProbeCacheFeatureGating(t *testing.T) {
	tests := []struct {
		name                string
		gpuMonitoring       bool
		enableEBPFProbes    bool
		prmEndpointEnabled  bool
		driverEventsEnabled bool
		expectStatsCache    bool
		expectPRMCache      bool
	}{
		{
			name:                "all system-probe GPU features enabled",
			gpuMonitoring:       true,
			enableEBPFProbes:    true,
			prmEndpointEnabled:  true,
			driverEventsEnabled: true,
			expectStatsCache:    true,
			expectPRMCache:      true,
		},
		{
			name:                "eBPF enabled",
			gpuMonitoring:       true,
			enableEBPFProbes:    true,
			prmEndpointEnabled:  false,
			driverEventsEnabled: false,
			expectStatsCache:    true,
		},
		{
			name:                "PRM enabled without eBPF",
			gpuMonitoring:       true,
			enableEBPFProbes:    false,
			prmEndpointEnabled:  true,
			driverEventsEnabled: false,
			expectPRMCache:      true,
		},
		{
			name:                "driver events enabled without eBPF",
			gpuMonitoring:       true,
			enableEBPFProbes:    false,
			prmEndpointEnabled:  false,
			driverEventsEnabled: true,
		},
		{
			name:                "system probe disabled",
			gpuMonitoring:       false,
			enableEBPFProbes:    true,
			prmEndpointEnabled:  true,
			driverEventsEnabled: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			senderManager := mocksender.CreateDefaultDemultiplexer(t)
			checkGeneric := newCheck(taggerfxmock.SetupFakeTagger(t), testutil.GetTelemetryMock(t), testutil.GetWorkloadMetaMock(t), nil)
			check, ok := checkGeneric.(*Check)
			require.True(t, ok)

			WithGPUConfigEnabled(t)
			pkgconfigsetup.SystemProbe().SetInTest("gpu_monitoring.enabled", tt.gpuMonitoring)
			pkgconfigsetup.SystemProbe().SetInTest("gpu_monitoring.enable_ebpf_probes", tt.enableEBPFProbes)
			pkgconfigsetup.SystemProbe().SetInTest("gpu_monitoring.prm_endpoint_enabled", tt.prmEndpointEnabled)
			pkgconfigsetup.SystemProbe().SetInTest("gpu_monitoring.driver_events_enabled", tt.driverEventsEnabled)
			t.Cleanup(func() {
				pkgconfigsetup.SystemProbe().SetInTest("gpu_monitoring.enabled", false)
				pkgconfigsetup.SystemProbe().SetInTest("gpu_monitoring.enable_ebpf_probes", true)
				pkgconfigsetup.SystemProbe().SetInTest("gpu_monitoring.prm_endpoint_enabled", true)
				pkgconfigsetup.SystemProbe().SetInTest("gpu_monitoring.driver_events_enabled", false)
			})

			check.containerProvider = newMockContainerProvider(t, nil)
			check.sysRoot = t.TempDir()
			require.NoError(t, check.Configure(senderManager, integration.FakeConfigHash, []byte{}, []byte{}, "test", "provider"))
			t.Cleanup(func() { check.Cancel() })

			if tt.expectStatsCache {
				require.NotNil(t, check.spCache)
			} else {
				require.Nil(t, check.spCache)
			}
			if tt.expectPRMCache {
				require.NotNil(t, check.prmCache)
			} else {
				require.Nil(t, check.prmCache)
			}
			require.Equal(t, tt.gpuMonitoring, check.gpuConfig.Enabled)
			require.Equal(t, tt.enableEBPFProbes, check.gpuConfig.EnableEBPFProbes)
			require.Equal(t, tt.prmEndpointEnabled, check.gpuConfig.PRMEndpointEnabled)
			require.Equal(t, tt.driverEventsEnabled, check.gpuConfig.DriverEventsEnabled)
		})
	}
}

func TestEmitNvmlMetrics(t *testing.T) {
	// Create a mock sender
	mockSender := mocksender.NewMockSender(t, "gpu")
	mockSender.SetupAcceptAll()

	fakeTagger := taggerfxmock.SetupFakeTagger(t)

	wmetaMock := testutil.GetWorkloadMetaMockWithDefaultGPUs(t)
	check := newConfiguredGPUCheck(t, fakeTagger, wmetaMock, mocksender.CreateDefaultDemultiplexer(t), nil, nil)

	device1UUID := "gpu-uuid-1"
	device2UUID := "gpu-uuid-2"

	// create mock library returning just the 2 test devices
	nvmltestutil.SetupMockNVML(t,
		testutil.WithPhysicalDeviceUUIDs([]string{device1UUID, device2UUID}),
		testutil.WithMockAllFunctions(),
	)

	// Create mock collectors
	for i, deviceUUID := range []string{device1UUID, device2UUID} {
		metricValueBase := 10 * i

		check.collectors = append(check.collectors, &mockCollector{
			name:       "device",
			deviceUUID: deviceUUID,
			samples: []nvidia.Sample{
				nvidia.NewMetric("metric1", float64(metricValueBase+1), ddmetrics.GaugeType, 0, nil, nil),
				nvidia.NewMetric("metric2", float64(metricValueBase+2), ddmetrics.GaugeType, 0, nil, nil),
			},
		})

		check.collectors = append(check.collectors, &mockCollector{
			name:       "fields",
			deviceUUID: deviceUUID,
			samples: []nvidia.Sample{
				nvidia.NewMetric("metric2", float64(metricValueBase+2), ddmetrics.GaugeType, 1, nil, nil),
				nvidia.NewMetric("metric3", float64(metricValueBase+3), ddmetrics.GaugeType, 1, nil, nil),
			},
		})
	}

	// Set up GPU and container tags
	containerID1 := "container1"
	containerID2 := "container2"
	containerTags1 := []string{"container_id:" + containerID1}
	containerTags2 := []string{"container_id:" + containerID2}
	containerTags := append(containerTags1, containerTags2...)
	fakeTagger.SetTags(taggertypes.NewEntityID(taggertypes.ContainerID, containerID1), "foo", containerTags1, nil, nil, nil)
	fakeTagger.SetTags(taggertypes.NewEntityID(taggertypes.ContainerID, containerID2), "foo", containerTags2, nil, nil, nil)

	container1 := &workloadmeta.Container{
		EntityID: workloadmeta.EntityID{
			ID:   containerID1,
			Kind: workloadmeta.KindContainer,
		},
	}
	container2 := &workloadmeta.Container{
		EntityID: workloadmeta.EntityID{
			ID:   containerID2,
			Kind: workloadmeta.KindContainer,
		},
	}
	gpuToContainersMap := map[string][]*workloadmeta.Container{
		device1UUID: {container1, container2},
	}
	wmetaMock.Set(container1)
	wmetaMock.Set(container2)

	// Process the metrics
	metricTime := time.Now()
	metricTimestamp := float64(metricTime.UnixNano()) / float64(time.Second)
	require.NoError(t, check.deviceCache.Refresh())
	require.NoError(t, check.emitMetrics(mockSender, gpuToContainersMap, nil, metricTime))

	// Verify metrics for each device
	for i, deviceUUID := range []string{device1UUID, device2UUID} {
		metricValueBase := 10 * i

		// Build expected tags
		var expectedTags []string
		if deviceUUID == device1UUID {
			// Device 1 has container tags
			expectedTags = append([]string{"gpu_uuid:" + deviceUUID}, containerTags...)
		} else {
			// Device 2 has no container tags
			expectedTags = []string{"gpu_uuid:" + deviceUUID}
		}
		slices.Sort(expectedTags)

		matchTagsFunc := func(tags []string) bool {
			slices.Sort(tags)
			return slices.Equal(tags, expectedTags)
		}

		// Verify metrics for this device
		// metric1: only from device collector (priority 0)
		mockSender.AssertCalled(t, "GaugeWithTimestamp", "gpu.metric1", float64(metricValueBase+1), "", mock.MatchedBy(matchTagsFunc), metricTimestamp)

		// metric2: priority 1 wins (from fields collector)
		mockSender.AssertCalled(t, "GaugeWithTimestamp", "gpu.metric2", float64(metricValueBase+2), "", mock.MatchedBy(matchTagsFunc), metricTimestamp)

		// metric3: only from fields collector (priority 1)
		mockSender.AssertCalled(t, "GaugeWithTimestamp", "gpu.metric3", float64(metricValueBase+3), "", mock.MatchedBy(matchTagsFunc), metricTimestamp)
	}
}

func TestRunDoesNotError(t *testing.T) {
	// Tests for the specific output are above, this only ensures that the run function does not error
	// even if things are not correctly setup
	senderManager := mocksender.CreateDefaultDemultiplexer(t)

	fakeTagger := taggerfxmock.SetupFakeTagger(t)
	nvmltestutil.SetupMockNVML(t,
		testutil.WithMockAllFunctions(),
		testutil.WithProcessData(nil, nvml.SUCCESS),
	)
	wmetaMock := testutil.GetWorkloadMetaMockWithDefaultGPUs(t)

	check := newConfiguredGPUCheck(t, fakeTagger, wmetaMock, senderManager, nil, nil)

	// Add a container to the workload meta mock with GPU devices
	wmetaMock.Set(&workloadmeta.Container{
		EntityID: workloadmeta.EntityID{
			ID:   "container1",
			Kind: workloadmeta.KindContainer,
		},
		EntityMeta: workloadmeta.EntityMeta{
			Name: "container1",
		},
		ResolvedAllocatedResources: []workloadmeta.ContainerAllocatedResource{
			{
				Name: "nvidia.com/gpu",
				ID:   testutil.DefaultGpuUUID,
			},
		},
	})

	require.NoError(t, check.Run())
}

func TestContainerGPUMappingFailurePct(t *testing.T) {
	newGPUContainer := func(id string, resourceIDs ...string) *workloadmeta.Container {
		container := &workloadmeta.Container{
			EntityID:   workloadmeta.EntityID{ID: id, Kind: workloadmeta.KindContainer},
			EntityMeta: workloadmeta.EntityMeta{Name: id},
		}
		for _, resourceID := range resourceIDs {
			container.ResolvedAllocatedResources = append(container.ResolvedAllocatedResources, workloadmeta.ContainerAllocatedResource{
				Name: "nvidia.com/gpu",
				ID:   resourceID,
			})
		}
		return container
	}

	const unknownUUID = "GPU-ffffffff-1234-1234-1234-123456789012"
	matched := func(id string) *workloadmeta.Container {
		return newGPUContainer(id, testutil.GPUUUIDs[0])
	}
	partial := func(id string) *workloadmeta.Container {
		return newGPUContainer(id, testutil.GPUUUIDs[1], unknownUUID)
	}
	unmatched := func(id string) *workloadmeta.Container {
		return newGPUContainer(id, unknownUUID)
	}

	tests := []struct {
		name        string
		containers  []*workloadmeta.Container
		expectedPct float64
	}{
		{name: "no GPU containers", containers: nil, expectedPct: 0},
		{name: "all matched", containers: []*workloadmeta.Container{matched("c1"), matched("c2")}, expectedPct: 0},
		{name: "partial match counts as failure", containers: []*workloadmeta.Container{matched("c1"), partial("c2")}, expectedPct: 50},
		{name: "unmatched", containers: []*workloadmeta.Container{unmatched("c1")}, expectedPct: 100},
		{name: "mixed", containers: []*workloadmeta.Container{matched("c1"), partial("c2"), unmatched("c3"), matched("c4")}, expectedPct: 50},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			nvmltestutil.SetupMockNVML(t, testutil.WithMockAllFunctions())
			wmetaMock := testutil.GetWorkloadMetaMockWithDefaultGPUs(t)
			check := newConfiguredGPUCheck(t, taggerfxmock.SetupFakeTagger(t), wmetaMock, mocksender.CreateDefaultDemultiplexer(t), nil, nil)
			require.NoError(t, check.deviceCache.Refresh())

			for _, container := range tt.containers {
				wmetaMock.Set(container)
			}

			check.getGPUToContainersMap(time.Now())

			telemetryMock, ok := check.telemetry.component.(telemetry.Mock)
			require.True(t, ok)
			metrics, err := telemetryMock.GetGaugeMetric(CheckName, "container_gpu_mapping_failure_pct")
			require.NoError(t, err)
			require.Len(t, metrics, 1)
			assert.Equal(t, tt.expectedPct, metrics[0].Value())
		})
	}
}

func TestGPUToContainersMapSkipsKAIReservationPods(t *testing.T) {
	nvmltestutil.SetupMockNVML(t, testutil.WithMockAllFunctions())
	wmetaMock := testutil.GetWorkloadMetaMockWithDefaultGPUs(t)
	check := newConfiguredGPUCheck(t, taggerfxmock.SetupFakeTagger(t), wmetaMock, mocksender.CreateDefaultDemultiplexer(t), nil, nil)
	require.NoError(t, check.deviceCache.Refresh())

	reservationPod := &workloadmeta.KubernetesPod{
		EntityID: workloadmeta.EntityID{Kind: workloadmeta.KindKubernetesPod, ID: "reservation-pod-uid"},
		EntityMeta: workloadmeta.EntityMeta{
			Name:        "gpu-reservation-6d8e72c077c10ec9",
			Namespace:   "kai-resource-reservation",
			Labels:      map[string]string{"runai-gpu-group": "c3ced09c-c7e0-4b95-9ba7-59fc43afa1e8"},
			Annotations: map[string]string{"run.ai/reserve_for_gpu_index": testutil.GPUUUIDs[0]},
		},
	}
	wmetaMock.Set(reservationPod)
	wmetaMock.Set(&workloadmeta.Container{
		EntityID:   workloadmeta.EntityID{Kind: workloadmeta.KindContainer, ID: "reservation-container"},
		EntityMeta: workloadmeta.EntityMeta{Name: "resource-reservation"},
		Owner:      &reservationPod.EntityID,
		ResolvedAllocatedResources: []workloadmeta.ContainerAllocatedResource{
			{Name: "nvidia.com/gpu", ID: testutil.GPUUUIDs[0]},
		},
	})

	workloadContainer := &workloadmeta.Container{
		EntityID:   workloadmeta.EntityID{Kind: workloadmeta.KindContainer, ID: "workload-container"},
		EntityMeta: workloadmeta.EntityMeta{Name: "workload"},
		ResolvedAllocatedResources: []workloadmeta.ContainerAllocatedResource{
			{Name: "nvidia.com/gpu", ID: testutil.GPUUUIDs[1]},
		},
	}
	wmetaMock.Set(workloadContainer)

	gpuToContainers := check.getGPUToContainersMap(time.Now())

	assert.Empty(t, gpuToContainers[testutil.GPUUUIDs[0]], "the reservation pod must not be reported as the GPU's user")
	require.Len(t, gpuToContainers[testutil.GPUUUIDs[1]], 1)
	assert.Equal(t, workloadContainer.EntityID, gpuToContainers[testutil.GPUUUIDs[1]][0].EntityID)
}

func TestGPUToContainersMapSkipsUtilityOnlyContainers(t *testing.T) {
	nvmltestutil.SetupMockNVML(t, testutil.WithMockAllFunctions())
	wmetaMock := testutil.GetWorkloadMetaMockWithDefaultGPUs(t)
	check := newConfiguredGPUCheck(t, taggerfxmock.SetupFakeTagger(t), wmetaMock, mocksender.CreateDefaultDemultiplexer(t), nil, nil)
	require.NoError(t, check.deviceCache.Refresh())

	// A GPU monitoring sidecar that only requests the utility capability: it
	// holds the GPU only to monitor it and cannot run workloads on it.
	wmetaMock.Set(&workloadmeta.Container{
		EntityID:   workloadmeta.EntityID{Kind: workloadmeta.KindContainer, ID: "utility-only-container"},
		EntityMeta: workloadmeta.EntityMeta{Name: "gpu-exporter"},
		EnvVars:    map[string]string{"NVIDIA_DRIVER_CAPABILITIES": "utility"},
		ResolvedAllocatedResources: []workloadmeta.ContainerAllocatedResource{
			{Name: "nvidia.com/gpu", ID: testutil.GPUUUIDs[0]},
		},
	})

	// A DRA-provisioned container also declaring utility-only capabilities:
	// the environment variable does not restrict what the CDI spec injects
	// (the container can still run compute), but the declaration is trusted
	// anyway — known limitation, accepted on AXT-73.
	draContainer := &workloadmeta.Container{
		EntityID:   workloadmeta.EntityID{Kind: workloadmeta.KindContainer, ID: "dra-container"},
		EntityMeta: workloadmeta.EntityMeta{Name: "dra-workload"},
		EnvVars:    map[string]string{"NVIDIA_DRIVER_CAPABILITIES": "utility"},
		ResolvedAllocatedResources: []workloadmeta.ContainerAllocatedResource{
			{Name: "gpu.nvidia.com", ID: "gpu-0", CdiDevices: []string{"nvidia.com/gpu=0"}},
		},
	}
	wmetaMock.Set(draContainer)

	// A rendering workload: it does not use compute, but graphics/video
	// containers use the GPU for real workloads and are kept.
	graphicsContainer := &workloadmeta.Container{
		EntityID:   workloadmeta.EntityID{Kind: workloadmeta.KindContainer, ID: "graphics-container"},
		EntityMeta: workloadmeta.EntityMeta{Name: "rendering-workload"},
		EnvVars:    map[string]string{"NVIDIA_DRIVER_CAPABILITIES": "graphics,video,utility"},
		ResolvedAllocatedResources: []workloadmeta.ContainerAllocatedResource{
			{Name: "nvidia.com/gpu", ID: testutil.GPUUUIDs[2]},
		},
	}
	wmetaMock.Set(graphicsContainer)

	workloadContainer := &workloadmeta.Container{
		EntityID:   workloadmeta.EntityID{Kind: workloadmeta.KindContainer, ID: "workload-container"},
		EntityMeta: workloadmeta.EntityMeta{Name: "workload"},
		EnvVars:    map[string]string{"NVIDIA_DRIVER_CAPABILITIES": "compute,utility"},
		ResolvedAllocatedResources: []workloadmeta.ContainerAllocatedResource{
			{Name: "nvidia.com/gpu", ID: testutil.GPUUUIDs[1]},
		},
	}
	wmetaMock.Set(workloadContainer)

	gpuToContainers := check.getGPUToContainersMap(time.Now())

	// The utility-only container is excluded from the device it was allocated,
	// and so is the DRA-provisioned one, whose utility-only declaration is
	// trusted despite not restricting what the CDI spec injects.
	assert.Empty(t, gpuToContainers[testutil.GPUUUIDs[0]])
	require.Len(t, gpuToContainers[testutil.GPUUUIDs[1]], 1)
	assert.Equal(t, workloadContainer.EntityID, gpuToContainers[testutil.GPUUUIDs[1]][0].EntityID)
	require.Len(t, gpuToContainers[testutil.GPUUUIDs[2]], 1)
	assert.Equal(t, graphicsContainer.EntityID, gpuToContainers[testutil.GPUUUIDs[2]][0].EntityID)
}

func initReadiness(t *testing.T) *Readiness {
	t.Helper()
	readiness := NewReadiness(time.Minute)
	t.Cleanup(func() { readiness.CleanupForTest(t) })
	return readiness
}

func TestReadinessUsesNVMLState(t *testing.T) {
	for _, tt := range []struct {
		name            string
		collectionError error
	}{
		{name: "empty collection"},
		{name: "collection error", collectionError: errors.New("collection failed")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				readiness := initReadiness(t)
				nvmltestutil.SetupMockNVML(t, testutil.WithPhysicalDeviceUUIDs([]string{testutil.DefaultGpuUUID}), testutil.WithMockAllFunctions())
				check := newConfiguredGPUCheck(t, taggerfxmock.SetupFakeTagger(t), testutil.GetWorkloadMetaMock(t), mocksender.CreateDefaultDemultiplexer(t), nil, readiness)
				check.collectors = []nvidia.Collector{&mockCollector{
					name:        "test",
					deviceUUID:  testutil.DefaultGpuUUID,
					collectFunc: func() ([]nvidia.Sample, error) { return nil, tt.collectionError },
				}}
				require.Contains(t, health.GetReady().Unhealthy, CheckName)
				require.NotContains(t, health.GetLive().Unhealthy, CheckName)
				synctest.Wait()

				require.NoError(t, check.Run())
				require.True(t, check.telemetry.nvmlState.LastNvmlInitSuccess())
				time.Sleep(15 * time.Second)
				synctest.Wait()
				require.Contains(t, health.GetReady().Healthy, CheckName)
				require.NotContains(t, health.GetReady().Unhealthy, CheckName)
			})
		})
	}
}

func TestReadinessWithSenderError(t *testing.T) {
	for _, tt := range []struct {
		name        string
		initSuccess bool
	}{
		{name: "NVML initialized", initSuccess: true},
		{name: "NVML initialization fails"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				readiness := initReadiness(t)
				lib := nvmltestutil.SetupMockNVML(t, testutil.WithMockAllFunctions())
				if tt.initSuccess {
					require.NoError(t, ddnvml.BeginNVMLUse())
					ddnvml.EndNVMLUse()
				} else {
					lib.InitFunc = func() nvml.Return { return nvml.ERROR_UNKNOWN }
					ddnvml.WithPartialMockNVML(t, nil, nil)
					ddnvml.WithMockNvmlNewFunc(t, func(...nvml.LibraryOption) nvml.Interface { return lib })
				}
				check := newConfiguredGPUCheck(t, taggerfxmock.SetupFakeTagger(t), testutil.GetWorkloadMetaMock(t), mocksender.NewStoppedSenderManager(), nil, readiness)
				require.False(t, check.telemetry.nvmlState.LastNvmlInitSuccess())
				require.Contains(t, health.GetReady().Unhealthy, CheckName)
				synctest.Wait()

				require.ErrorIs(t, check.Run(), mocksender.ErrStoppedSenderManager)
				require.Equal(t, tt.initSuccess, check.telemetry.nvmlState.LastNvmlInitSuccess())
				time.Sleep(15 * time.Second)
				synctest.Wait()
				if tt.initSuccess {
					require.Contains(t, health.GetReady().Healthy, CheckName)
					require.NotContains(t, health.GetReady().Unhealthy, CheckName)
				} else {
					require.Contains(t, health.GetReady().Unhealthy, CheckName)
				}
			})
		})
	}
}

func TestReadinessTimeoutDuringReleaseWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		readiness := initReadiness(t)
		nvmltestutil.SetupMockNVML(t, testutil.WithMockAllFunctions())
		check := newConfiguredGPUCheck(t, taggerfxmock.SetupFakeTagger(t), testutil.GetWorkloadMetaMock(t), mocksender.CreateDefaultDemultiplexer(t), nil, readiness)
		labels := mockNodeLabels{migConfigStateLabel: "pending"}
		check.nodeInfo = labels
		check.sysprobeNvmlState = func(model.NvmlState, time.Duration) error { return nil }
		synctest.Wait()

		require.NoError(t, check.Run())
		require.True(t, ddnvml.IsNVMLReleased())
		require.False(t, check.telemetry.nvmlState.LastNvmlInitSuccess())
		require.Contains(t, health.GetReady().Unhealthy, CheckName)

		time.Sleep(59 * time.Second)
		synctest.Wait()
		require.NoError(t, check.Run())
		require.Contains(t, health.GetReady().Unhealthy, CheckName)

		// The startup deadline passes even though the reset still pauses collection.
		time.Sleep(16 * time.Second)
		synctest.Wait()
		require.NoError(t, check.Run())
		require.True(t, ddnvml.IsNVMLReleased())
		require.False(t, check.telemetry.nvmlState.LastNvmlInitSuccess())
		require.Contains(t, health.GetReady().Healthy, CheckName)
		require.NotContains(t, health.GetReady().Unhealthy, CheckName)
	})
}

func TestReadinessWaitsForNVMLInitialization(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		readiness := initReadiness(t)
		lib := nvmltestutil.SetupMockNVML(t, testutil.WithPhysicalDeviceUUIDs([]string{testutil.DefaultGpuUUID}), testutil.WithMockAllFunctions())
		lib.InitFunc = func() nvml.Return { return nvml.ERROR_UNKNOWN }
		ddnvml.WithPartialMockNVML(t, nil, nil)
		ddnvml.WithMockNvmlNewFunc(t, func(...nvml.LibraryOption) nvml.Interface { return lib })
		check := newConfiguredGPUCheck(t, taggerfxmock.SetupFakeTagger(t), testutil.GetWorkloadMetaMock(t), mocksender.CreateDefaultDemultiplexer(t), nil, readiness)
		check.collectors = []nvidia.Collector{&mockCollector{
			name:       "test",
			deviceUUID: testutil.DefaultGpuUUID,
		}}

		synctest.Wait()

		require.Error(t, check.Run())
		// The unavailability reporting grace period must not satisfy readiness.
		require.False(t, check.telemetry.nvmlState.Unavailable())
		require.False(t, check.telemetry.nvmlState.LastNvmlInitSuccess())
		time.Sleep(15 * time.Second)
		synctest.Wait()
		require.Contains(t, health.GetReady().Unhealthy, CheckName)

		// Stop the state changes worker before replacing the NVML singleton, and before
		// this mock is reset at cleanup: cleanups run in reverse order.
		check.stateChanges.Stop()
		nvmltestutil.SetupMockNVML(t, testutil.WithPhysicalDeviceUUIDs([]string{testutil.DefaultGpuUUID}), testutil.WithMockAllFunctions())
		t.Cleanup(check.stateChanges.Stop)
		require.NoError(t, check.Run())
		require.True(t, check.telemetry.nvmlState.LastNvmlInitSuccess())
		time.Sleep(15 * time.Second)
		synctest.Wait()
		require.Contains(t, health.GetReady().Healthy, CheckName)
	})
}

func TestReadinessStaysHealthyAfterNVMLBecomesUnavailable(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		readiness := initReadiness(t)
		lib := nvmltestutil.SetupMockNVML(t, testutil.WithPhysicalDeviceUUIDs([]string{testutil.DefaultGpuUUID}), testutil.WithMockAllFunctions())
		check := newConfiguredGPUCheck(t, taggerfxmock.SetupFakeTagger(t), testutil.GetWorkloadMetaMock(t), mocksender.CreateDefaultDemultiplexer(t), nil, readiness)
		check.collectors = []nvidia.Collector{&mockCollector{
			name:       "test",
			deviceUUID: testutil.DefaultGpuUUID,
		}}
		synctest.Wait()

		require.NoError(t, check.Run())
		time.Sleep(15 * time.Second)
		synctest.Wait()
		require.Contains(t, health.GetReady().Healthy, CheckName)

		// Stop the event and state changes workers before replacing the NVML singleton with
		// a failing mock.
		require.NoError(t, check.deviceEvtGatherer.Stop())
		check.stateChanges.Stop()
		lib.InitFunc = func() nvml.Return { return nvml.ERROR_UNKNOWN }
		ddnvml.WithPartialMockNVML(t, nil, nil)
		ddnvml.WithMockNvmlNewFunc(t, func(...nvml.LibraryOption) nvml.Interface { return lib })
		require.Error(t, check.Run())
		time.Sleep(5 * time.Minute)
		synctest.Wait()
		require.Error(t, check.Run())
		require.True(t, check.telemetry.nvmlState.Unavailable())
		require.Contains(t, health.GetReady().Healthy, CheckName)

		check.Cancel()
		require.Contains(t, health.GetReady().Healthy, CheckName)
		newConfiguredGPUCheck(t, taggerfxmock.SetupFakeTagger(t), testutil.GetWorkloadMetaMock(t), mocksender.CreateDefaultDemultiplexer(t), nil, readiness)
		require.Contains(t, health.GetReady().Healthy, CheckName)
		require.NotContains(t, health.GetReady().Unhealthy, CheckName)
	})
}

func TestReadinessBeforeCheckConfiguration(t *testing.T) {
	for _, reload := range []bool{false, true} {
		t.Run(fmt.Sprintf("reload=%t", reload), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				readiness := initReadiness(t)
				// Readiness must block even before autodiscovery configures the check.
				require.Contains(t, health.GetReady().Unhealthy, CheckName)
				synctest.Wait()
				time.Sleep(30 * time.Second)
				synctest.Wait()
				require.Contains(t, health.GetReady().Unhealthy, CheckName)
				if reload {
					check := newConfiguredGPUCheck(t, taggerfxmock.SetupFakeTagger(t), testutil.GetWorkloadMetaMock(t), mocksender.CreateDefaultDemultiplexer(t), nil, readiness)
					check.Cancel()
					require.Contains(t, health.GetReady().Unhealthy, CheckName)
					newConfiguredGPUCheck(t, taggerfxmock.SetupFakeTagger(t), testutil.GetWorkloadMetaMock(t), mocksender.CreateDefaultDemultiplexer(t), nil, readiness)
				}

				// The startup deadline must survive delayed scheduling and reloads.
				time.Sleep(29 * time.Second)
				synctest.Wait()
				require.Contains(t, health.GetReady().Unhealthy, CheckName)
				time.Sleep(16 * time.Second)
				synctest.Wait()
				require.NotContains(t, health.GetReady().Unhealthy, CheckName)
				require.Contains(t, health.GetReady().Healthy, CheckName)
			})
		})
	}
}

func TestSyncNvmlHealthIssue(t *testing.T) {
	healthStore := healthplatformmock.New(t, healthplatformmock.WithResourceIdentity("cluster", "cluster-id-123"))
	check := &Check{}
	check.SetIssueReporter(healthStore)

	issueID := gpuenvironment.IssueID + ":" + gpuenvironment.ReasonNvmlUnavailable + ":cluster-id-123"

	check.syncNvmlHealthIssue(true, false)
	issue := healthStore.GetIssue(issueID)
	require.NotNil(t, issue)
	assert.Equal(t, gpuenvironment.IssueName, issue.IssueName)
	assert.Equal(t, issueID, issue.Id)

	check.syncNvmlHealthIssue(false, false)
	assert.NotNil(t, healthStore.GetIssue(issueID))

	check.syncNvmlHealthIssue(false, true)
	assert.Nil(t, healthStore.GetIssue(issueID))
}

func TestSyncNvmlHealthIssueResolvesLegacyID(t *testing.T) {
	healthStore := healthplatformmock.New(t)
	check := &Check{}
	check.SetIssueReporter(healthStore)

	legacyID := gpuenvironment.IssueID + ":" + gpuenvironment.ReasonNvmlUnavailable
	issue, err := gpuenvironment.NewGPUEnvironmentIssue().BuildIssue(map[string]string{"reason": gpuenvironment.ReasonNvmlUnavailable})
	require.NoError(t, err)
	issue.Id = legacyID
	require.NoError(t, healthStore.ReportIssue(issue))

	check.syncNvmlHealthIssue(false, true)
	assert.Nil(t, healthStore.GetIssue(legacyID))
}

func TestSyncNvmlHealthIssueReplacesLegacyIDWhileUnavailable(t *testing.T) {
	healthStore := healthplatformmock.New(t, healthplatformmock.WithResourceIdentity("cluster", "cluster-id-123"))
	check := &Check{}
	check.SetIssueReporter(healthStore)

	legacyID := gpuenvironment.IssueID + ":" + gpuenvironment.ReasonNvmlUnavailable
	issue, err := gpuenvironment.NewGPUEnvironmentIssue().BuildIssue(map[string]string{"reason": gpuenvironment.ReasonNvmlUnavailable})
	require.NoError(t, err)
	issue.Id = legacyID
	require.NoError(t, healthStore.ReportIssue(issue))

	check.syncNvmlHealthIssue(true, false)
	assert.Nil(t, healthStore.GetIssue(legacyID))
	assert.NotNil(t, healthStore.GetIssue(legacyID+":cluster-id-123"))
}

func TestSyncNvmlHealthIssueWithNilReporter(t *testing.T) {
	check := &Check{}

	require.NotPanics(t, func() {
		check.syncNvmlHealthIssue(true, false)
	})
}

func TestCollectorsOnDeviceChanges(t *testing.T) {
	// eBPF is disabled by default, and PLR and NVLink recovery require the
	// system-probe endpoint.
	numSupportedCollectorTypes := nvidia.NumCollectors() - 3

	// mock up device count so that we can check when check collectors are created/destroyed
	curDeviceCount := atomic.Int32{}
	curDeviceCount.Store(int32(len(testutil.GPUUUIDs)) - 2)
	nvmltestutil.SetupMockNVML(t,
		testutil.WithMockAllFunctions(),
		testutil.WithProcessData(nil, nvml.SUCCESS),
		testutil.WithCapabilities(testutil.Capabilities{GPM: true, NvLinkGenerationSupported: 6, NvLinkLinkCount: 2}),
		testutil.WithArchitecture("blackwell"),
		testutil.WithNvLinkErrorCounters(),
		testutil.WithDeviceCountFunc(func() int {
			return int(curDeviceCount.Load())
		}),
	)

	// assert function to be used below, checking that the created collectors map to the current devices
	assertCollectors := func(collectors []nvidia.Collector) {
		visibleDevices := int(curDeviceCount.Load())
		assert.Len(t, collectors, visibleDevices*numSupportedCollectorTypes)

		expectedUUIDs := map[string]int{}
		for i := range visibleDevices { // check only on visible devices
			expectedUUIDs[testutil.GPUUUIDs[i]] = numSupportedCollectorTypes
		}

		actualUUIDs := map[string]int{}
		for _, c := range collectors {
			actualUUIDs[c.Device().GetDeviceInfo().UUID]++
		}

		assert.Equal(t, expectedUUIDs, actualUUIDs)
	}

	check := newConfiguredGPUCheck(
		t,
		taggerfxmock.SetupFakeTagger(t),
		testutil.GetWorkloadMetaMockWithDefaultGPUs(t),
		mocksender.CreateDefaultDemultiplexer(t),
		nil,
		nil,
	)
	require.Empty(t, check.collectors)

	// do a first run and check that collectors have been created
	require.NoError(t, check.Run())
	assertCollectors(check.collectors)

	// a second run should not trigger any new device being added
	require.NoError(t, check.Run())
	assertCollectors(check.collectors)

	// simulate device hot-plug
	curDeviceCount.Add(2)
	require.NoError(t, check.Run())
	assertCollectors(check.collectors)

	// simulate device falling off bus
	curDeviceCount.Add(-1)
	require.NoError(t, check.Run())
	assertCollectors(check.collectors)
}

func TestCollectorsRetriedAfterCreationFailure(t *testing.T) {
	// GPM is denied when the collectors are created, and allowed later
	var gpmPermissionDenied atomic.Bool
	gpmPermissionDenied.Store(true)
	nvmltestutil.SetupMockNVML(t,
		testutil.WithMockAllFunctions(),
		testutil.WithProcessData(nil, nvml.SUCCESS),
		testutil.WithDeviceCount(1),
		testutil.WithCapabilities(testutil.Capabilities{GPM: true}),
		testutil.WithCustomHook(func(device *testutil.MockDevice) {
			gpmSampleGet := device.GpmSampleGetFunc
			device.GpmSampleGetFunc = func(sample nvml.GpmSample) nvml.Return {
				if gpmPermissionDenied.Load() {
					return nvml.ERROR_NO_PERMISSION
				}
				return gpmSampleGet(sample)
			}
		}),
	)

	check := newConfiguredGPUCheck(t, taggerfxmock.SetupFakeTagger(t), testutil.GetWorkloadMetaMockWithDefaultGPUs(t), mocksender.CreateDefaultDemultiplexer(t), nil, nil)
	now := time.Now()
	check.collectorBuilder.SetClockForTest(func() time.Time { return now })
	gpmCollectors := func() int {
		count := 0
		for _, c := range check.collectors {
			if c.Name() == "gpm" {
				count++
			}
		}
		return count
	}

	require.NoError(t, check.Run())
	deniedCount := gpmCollectors()

	gpmPermissionDenied.Store(false)
	now = now.Add(time.Minute)
	require.NoError(t, check.Run())
	require.Equal(t, deniedCount+1, gpmCollectors())

	// no duplicate collectors are created afterwards
	collectorCount := len(check.collectors)
	now = now.Add(time.Hour)
	require.NoError(t, check.Run())
	require.Len(t, check.collectors, collectorCount)
}

func TestCollectorsOnMIGDeviceChanges(t *testing.T) {
	// eBPF is disabled by default, and PLR and NVLink recovery require the
	// system-probe endpoint.
	parentCollectorTypes := nvidia.NumCollectors() - 3
	// MIG slices have no NVLink ports, so per-port NVLink collectors are not created, and
	// state changes are only watched on physical devices.
	migCollectorTypes := parentCollectorTypes - 5

	// Track the number of visible MIG children dynamically.
	migDeviceCount := 0
	migChildren := make(map[int]string)

	// Setup NVML mock with single parent device
	nvmltestutil.SetupMockNVML(t,
		testutil.WithMockAllFunctions(),
		testutil.WithProcessData(nil, nvml.SUCCESS),
		testutil.WithCapabilities(testutil.Capabilities{GPM: true, NvLinkGenerationSupported: 6, NvLinkLinkCount: 2}),
		testutil.WithArchitecture("blackwell"),
		testutil.WithNvLinkErrorCounters(),
		testutil.WithDeviceOptions(0,
			testutil.WithMIGEnabled(),
			testutil.WithMIGChildUUIDs(map[int]string{
				0: testutil.MIGUUIDs[0], 1: testutil.MIGUUIDs[1],
			}),
		),
		testutil.WithMIGDeviceCountCallback(func(int) int { return migDeviceCount }),
		testutil.WithDeviceCount(1),
	)
	parentUUID := testutil.GPUUUIDs[0] // First device is used as the parent

	// Assert function to check collectors match current device state
	assertCollectors := func(collectors []nvidia.Collector) {
		migCount := len(migChildren)
		expectedCollectorCount := parentCollectorTypes + (migCount * migCollectorTypes)
		assert.Len(t, collectors, expectedCollectorCount,
			"Expected %d collectors (1 parent*%d + %d mig*%d), got %d",
			expectedCollectorCount, parentCollectorTypes, migCount, migCollectorTypes, len(collectors))

		// Count collectors by UUID
		actualUUIDs := map[string]int{}
		for _, c := range collectors {
			actualUUIDs[c.Device().GetDeviceInfo().UUID]++
		}

		// Build expected UUIDs
		expectedUUIDs := map[string]int{
			parentUUID: parentCollectorTypes,
		}
		for _, migUUID := range migChildren {
			expectedUUIDs[migUUID] = migCollectorTypes
		}

		assert.Equal(t, expectedUUIDs, actualUUIDs)
	}

	check := newConfiguredGPUCheck(
		t,
		taggerfxmock.SetupFakeTagger(t),
		testutil.GetWorkloadMetaMockWithDefaultGPUs(t),
		mocksender.CreateDefaultDemultiplexer(t),
		map[int]string{},
		nil,
	)
	require.Empty(t, check.collectors)

	// First run: MIG disabled, should have collectors for parent device only
	require.NoError(t, check.Run())
	assertCollectors(check.collectors)

	// Second run: no change, collectors should remain the same
	require.NoError(t, check.Run())
	assertCollectors(check.collectors)

	// Enable MIG with 1 child
	migDeviceCount = 1
	migChildren[0] = testutil.MIGUUIDs[0]
	require.NoError(t, check.Run())
	assertCollectors(check.collectors)

	// Increase MIG children count to 2 (max for the configured parent)
	migDeviceCount = 2
	migChildren[1] = testutil.MIGUUIDs[1]
	require.NoError(t, check.Run())
	assertCollectors(check.collectors)

	// Decrease MIG children count back to 1
	migDeviceCount = 1
	delete(migChildren, 1)
	require.NoError(t, check.Run())
	assertCollectors(check.collectors)

	// Disable MIG completely
	migDeviceCount = 0
	delete(migChildren, 0)
	require.NoError(t, check.Run())
	assertCollectors(check.collectors)
}

func TestEmitMetricsCollectsCollectorsInParallel(t *testing.T) {
	mockSender := mocksender.NewMockSender(t, "gpu")
	mockSender.SetupAcceptAll()

	check := newConfiguredGPUCheck(
		t,
		taggerfxmock.SetupFakeTagger(t),
		testutil.GetWorkloadMetaMock(t),
		mocksender.CreateDefaultDemultiplexer(t),
		nil,
		nil,
	)
	check.parallelCollectors = true

	nvmltestutil.SetupMockNVML(t,
		testutil.WithMockAllFunctions(),
		testutil.WithDeviceCount(1),
	)

	const collectorCount = 3
	deviceUUID := testutil.GPUUUIDs[0]
	allStarted := make(chan struct{})
	started := atomic.Int32{}
	check.collectors = make([]nvidia.Collector, 0, collectorCount)
	for i := range collectorCount {
		collectorName := nvidia.CollectorName(fmt.Sprintf("parallel-%d", i))
		metricName := fmt.Sprintf("parallel.metric%d", i)
		metricValue := float64(i)
		check.collectors = append(check.collectors, &mockCollector{
			name:       collectorName,
			deviceUUID: deviceUUID,
			collectFunc: func() ([]nvidia.Sample, error) {
				if started.Add(1) == collectorCount {
					close(allStarted)
				}

				select {
				case <-allStarted:
				case <-time.After(time.Second):
					return nil, fmt.Errorf("collector %s timed out waiting for other collectors", collectorName)
				}

				return []nvidia.Sample{
					&nvidia.Metric{Name: metricName, Value: metricValue, Type: ddmetrics.GaugeType},
				}, nil
			},
		})
	}

	require.NoError(t, check.deviceCache.Refresh())
	require.NoError(t, check.emitMetrics(mockSender, nil, nil, time.Now()))
	require.Equal(t, int32(collectorCount), started.Load())
}

func TestCollectSamplesDoesNotCrashWhenCollectorPanics(t *testing.T) {
	results := collectSamples([]nvidia.Collector{
		&mockCollector{
			name: "panicking-collector",
			collectFunc: func() ([]nvidia.Sample, error) {
				panic("boom")
			},
		},
	})

	require.Len(t, results, 1)
	assert.Equal(t, nvidia.CollectorName("panicking-collector"), results[0].Name)
	require.Error(t, results[0].Err)
	assert.Contains(t, results[0].Err.Error(), "collector panicked: boom")
}

func TestEmitMetricsCollectsCollectorsSeriallyWhenParallelCollectionDisabled(t *testing.T) {
	mockSender := mocksender.NewMockSender(t, "gpu")
	mockSender.SetupAcceptAll()

	checkGeneric := newCheck(taggerfxmock.SetupFakeTagger(t), testutil.GetTelemetryMock(t), testutil.GetWorkloadMetaMock(t), nil)
	check, ok := checkGeneric.(*Check)
	require.True(t, ok)

	WithGPUConfigEnabled(t)
	pkgconfigsetup.Datadog().SetInTest("gpu.parallel_collectors", false)
	check.containerProvider = newMockContainerProvider(t, nil)
	check.sysRoot = t.TempDir()
	require.NoError(t, check.Configure(mocksender.CreateDefaultDemultiplexer(t), integration.FakeConfigHash, []byte{}, []byte{}, "test", "provider"))
	t.Cleanup(func() { check.Cancel() })

	pkgconfigsetup.Datadog().SetInTest("gpu.parallel_collectors", true)
	nvmltestutil.SetupMockNVML(t,
		testutil.WithMockAllFunctions(),
		testutil.WithDeviceCount(1),
	)

	started := make(chan struct{})
	secondStarted := make(chan struct{})
	releaseFirstCollector := make(chan struct{})
	deviceUUID := testutil.GPUUUIDs[0]
	check.collectors = []nvidia.Collector{
		&mockCollector{
			name:       "serial-0",
			deviceUUID: deviceUUID,
			collectFunc: func() ([]nvidia.Sample, error) {
				close(started)
				select {
				case <-releaseFirstCollector:
				case <-time.After(time.Second):
					return nil, errors.New("collector timed out waiting for release")
				}
				return []nvidia.Sample{
					&nvidia.Metric{Name: "serial.metric0", Value: 0, Type: ddmetrics.GaugeType},
				}, nil
			},
		},
		&mockCollector{
			name:       "serial-1",
			deviceUUID: deviceUUID,
			collectFunc: func() ([]nvidia.Sample, error) {
				close(secondStarted)
				return []nvidia.Sample{
					&nvidia.Metric{Name: "serial.metric1", Value: 1, Type: ddmetrics.GaugeType},
				}, nil
			},
		},
	}

	require.NoError(t, check.deviceCache.Refresh())
	errCh := make(chan error, 1)
	go func() {
		errCh <- check.emitMetrics(mockSender, nil, nil, time.Now())
	}()

	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for first collector to start")
	}

	select {
	case err := <-errCh:
		require.NoError(t, err)
		t.Fatal("emitMetrics returned before the first collector was released")
	default:
	}

	select {
	case <-secondStarted:
		t.Fatal("second collector started before the first collector finished")
	default:
	}

	close(releaseFirstCollector)

	select {
	case err := <-errCh:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for emitMetrics to finish")
	}
}

// mockCollector implements the nvidia.Collector interface for testing
type mockCollector struct {
	name        nvidia.CollectorName
	deviceUUID  string
	samples     []nvidia.Sample
	collectFunc func() ([]nvidia.Sample, error)
}

func (m *mockCollector) Collect() ([]nvidia.Sample, error) {
	if m.collectFunc != nil {
		return m.collectFunc()
	}

	return m.samples, nil
}

func (m *mockCollector) Name() nvidia.CollectorName {
	return m.name
}

func (m *mockCollector) Device() ddnvml.Device {
	return &ddnvml.PhysicalDevice{
		DeviceInfo: ddnvml.DeviceInfo{UUID: m.deviceUUID},
	}
}

func mockMatchesTags(expectedTags []string) interface{} {
	expectedTagsCopy := append([]string(nil), expectedTags...)
	slices.Sort(expectedTagsCopy)
	return mock.MatchedBy(func(tags []string) bool {
		slices.Sort(tags)
		return slices.Equal(tags, expectedTagsCopy)
	})
}

func TestEmitSampleDoesNotAliasDeviceTags(t *testing.T) {
	mockSender := mocksender.NewMockSender(t, "gpu")
	mockSender.SetupAcceptAll()

	check := &Check{}
	deviceTags := make([]string, 1, 4)
	deviceTags[0] = "gpu_uuid:gpu-1"

	firstMetric := nvidia.NewMetric("utilization", 1, ddmetrics.GaugeType, 0, []string{"source:first"}, nil)
	secondMetric := nvidia.NewMetric("utilization", 2, ddmetrics.GaugeType, 0, []string{"source:second"}, nil)

	now := time.Now()
	require.NoError(t, check.emitSample(firstMetric, mockSender, now, nil, nil, deviceTags))
	require.NoError(t, check.emitSample(secondMetric, mockSender, now, nil, nil, deviceTags))

	require.Len(t, mockSender.Mock.Calls, 2)

	firstTags, ok := mockSender.Mock.Calls[0].Arguments.Get(3).([]string)
	require.True(t, ok)
	secondTags, ok := mockSender.Mock.Calls[1].Arguments.Get(3).([]string)
	require.True(t, ok)

	require.ElementsMatch(t, []string{"gpu_uuid:gpu-1", "source:first"}, firstTags)
	require.ElementsMatch(t, []string{"gpu_uuid:gpu-1", "source:second"}, secondTags)
	require.Equal(t, []string{"gpu_uuid:gpu-1"}, deviceTags)
}

func TestEmitSampleHistogramBucket(t *testing.T) {
	mockSender := mocksender.NewMockSender(t, "gpu")

	value := float64(7)
	upperBound := 14.0
	lowerBound := 13.0
	metricName := "nvlink.errors.fec"
	portTag := "nvlink_port:2"
	gpuTag := "gpu_uuid:gpu-1"

	check := &Check{}
	sample := nvidia.NewHistogramSample(metricName, int64(value), [2]float64{lowerBound, upperBound}, true, false, 0, []string{portTag}, nil)
	mockSender.On("HistogramBucket", "gpu."+metricName, int64(value), lowerBound, upperBound, true, "", mockMatchesTags([]string{gpuTag, portTag}), false).Return()

	err := check.emitSample(sample, mockSender, time.Now(), nil, nil, []string{gpuTag})
	require.NoError(t, err)

	mockSender.AssertExpectations(t)
}

func TestEmitSampleEventUsesOccurrenceTimeAndEnrichedTags(t *testing.T) {
	mockSender := mocksender.NewMockSender(t, "gpu")
	mockSender.SetupAcceptAll()

	check := &Check{}
	occurredAt := time.Unix(123, 0)
	sample := nvidia.NewEvent(
		event.Event{
			Title:          "XID 31 error on GPU-1",
			Text:           "NVRM: Xid ...",
			AlertType:      event.AlertTypeError,
			Priority:       event.PriorityNormal,
			SourceTypeName: CheckName,
			EventType:      "gpu_xid",
			AggregationKey: "GPU-1",
			Tags:           []string{"event_tag:value"},
		},
		occurredAt,
		nvidia.Medium,
		[]string{"source:kmsg"},
		nil,
	)

	require.NoError(t, check.emitSample(sample, mockSender, time.Unix(456, 0), nil, nil, []string{"gpu_uuid:GPU-1"}))
	require.Len(t, mockSender.Mock.Calls, 1)

	emitted, ok := mockSender.Mock.Calls[0].Arguments.Get(0).(event.Event)
	require.True(t, ok)
	require.Equal(t, occurredAt.Unix(), emitted.Ts)
	require.Equal(t, sample.Key(), sample.Clone().Key())
	require.ElementsMatch(t, []string{"source:kmsg", "gpu_uuid:GPU-1", "event_tag:value"}, emitted.Tags)
}

func TestTagsChangeBetweenRuns(t *testing.T) {
	// Create a mock sender
	mockSender := mocksender.NewMockSender(t, "gpu")
	mockSender.SetupAcceptAll()

	fakeTagger := taggerfxmock.SetupFakeTagger(t)

	check := newConfiguredGPUCheck(t, fakeTagger, testutil.GetWorkloadMetaMock(t), mocksender.CreateDefaultDemultiplexer(t), nil, nil)
	nvmltestutil.SetupMockNVML(t, testutil.WithMockAllFunctions(), testutil.WithDeviceCount(1))

	// Create mock collector
	deviceUUID := testutil.GPUUUIDs[0]
	check.collectors = []nvidia.Collector{&mockCollector{
		name:       "device",
		deviceUUID: deviceUUID,
		samples: []nvidia.Sample{
			nvidia.NewMetric("test_metric", 42.0, ddmetrics.GaugeType, 0, nil, nil),
		},
	}}

	require.NoError(t, check.deviceCache.Refresh())

	// First run: minimal GPU tags (just uuid fallback)
	metricTime1 := time.Now()
	metricTimestamp1 := float64(metricTime1.UnixNano()) / float64(time.Second)
	require.NoError(t, check.emitMetrics(mockSender, map[string][]*workloadmeta.Container{}, nil, metricTime1))

	expectedTags1 := []string{"gpu_uuid:" + deviceUUID}
	mockSender.AssertCalled(t, "GaugeWithTimestamp", "gpu.test_metric", 42.0, "", mockMatchesTags(expectedTags1), metricTimestamp1)

	// Reset mock to verify new calls
	mockSender.ResetCalls()

	// Second run: add GPU tags via tagger
	gpuTags1 := []string{"gpu_uuid:" + deviceUUID, "gpu_model:Tesla_T4", "pci_bus_id:0000:00:1e.0"}
	fakeTagger.SetTags(taggertypes.NewEntityID(taggertypes.GPU, deviceUUID), "foo", gpuTags1, nil, nil, nil)

	metricTime2 := time.Now()
	metricTimestamp2 := float64(metricTime2.UnixNano()) / float64(time.Second)
	require.NoError(t, check.emitMetrics(mockSender, map[string][]*workloadmeta.Container{}, nil, metricTime2))

	mockSender.AssertCalled(t, "GaugeWithTimestamp", "gpu.test_metric", 42.0, "", mockMatchesTags(gpuTags1), metricTimestamp2)

	// Reset mock for third run
	mockSender.ResetCalls()

	// Third run: change GPU tags to different values
	gpuTags2 := []string{"gpu_uuid:" + deviceUUID, "gpu_model:A100", "pci_bus_id:0000:00:1f.0", "datacenter:us-west-1"}
	fakeTagger.SetTags(taggertypes.NewEntityID(taggertypes.GPU, deviceUUID), "foo", gpuTags2, nil, nil, nil)

	metricTime3 := time.Now()
	metricTimestamp3 := float64(metricTime3.UnixNano()) / float64(time.Second)
	require.NoError(t, check.emitMetrics(mockSender, map[string][]*workloadmeta.Container{}, nil, metricTime3))
	mockSender.AssertCalled(t, "GaugeWithTimestamp", "gpu.test_metric", 42.0, "", mockMatchesTags(gpuTags2), metricTimestamp3)
}

func TestStrictIntervalMetricsEmitOnTheirOwnCadence(t *testing.T) {
	mockSender := mocksender.NewMockSender(t, "gpu")
	mockSender.SetupAcceptAll()

	check := newConfiguredGPUCheck(t, taggerfxmock.SetupFakeTagger(t), testutil.GetWorkloadMetaMock(t), mocksender.CreateDefaultDemultiplexer(t), nil, nil)
	nvmltestutil.SetupMockNVML(t, testutil.WithMockAllFunctions(), testutil.WithDeviceCount(1))

	const strictInterval = 15 * time.Second
	deviceUUID := testutil.GPUUUIDs[0]
	check.collectors = []nvidia.Collector{&mockCollector{
		name:       "device",
		deviceUUID: deviceUUID,
		collectFunc: func() ([]nvidia.Sample, error) {
			// Collectors build fresh samples on every run.
			return []nvidia.Sample{
				&nvidia.Metric{Name: "strict_metric", Value: 1, Type: ddmetrics.GaugeType, StrictInterval: strictInterval},
				&nvidia.Metric{Name: "regular_metric", Value: 2, Type: ddmetrics.GaugeType},
			}, nil
		},
	}}

	require.NoError(t, check.deviceCache.Refresh())

	// The check runs every 5s, so the strict metric is only emitted on every third run.
	start := time.Now()
	var strictTimestamps []float64
	for run := range 7 {
		mockSender.ResetCalls()
		runTime := start.Add(time.Duration(run) * 5 * time.Second)
		require.NoError(t, check.emitMetrics(mockSender, map[string][]*workloadmeta.Container{}, nil, runTime))

		runTimestamp := float64(runTime.UnixNano()) / float64(time.Second)
		mockSender.AssertCalled(t, "GaugeWithTimestamp", "gpu.regular_metric", 2.0, "", mock.Anything, runTimestamp)

		for _, call := range mockSender.Mock.Calls {
			if call.Method == "GaugeWithTimestamp" && call.Arguments.String(0) == "gpu.strict_metric" {
				strictTimestamps = append(strictTimestamps, call.Arguments.Get(4).(float64))
			}
		}
	}

	// Runs at 0s, 15s and 30s produce a point; the ones in between are dropped.
	expected := []float64{
		float64(start.UnixNano()) / float64(time.Second),
		float64(start.Add(strictInterval).UnixNano()) / float64(time.Second),
		float64(start.Add(2*strictInterval).UnixNano()) / float64(time.Second),
	}
	require.Equal(t, expected, strictTimestamps)
}

func TestLostGPUStillReportsDeviceTotal(t *testing.T) {
	lost := atomic.Bool{}
	nvmltestutil.SetupMockNVML(t,
		testutil.WithMockAllFunctions(),
		testutil.WithDeviceCount(1),
		testutil.WithDeviceHandleByIndexCallback(func(_ int, device nvml.Device) (nvml.Device, nvml.Return) {
			if lost.Load() {
				return nil, nvml.ERROR_GPU_IS_LOST
			}
			return device, nvml.SUCCESS
		}),
		testutil.WithCustomHook(func(d *testutil.MockDevice) {
			getIndex := d.GetIndexFunc
			d.GetIndexFunc = func() (int, nvml.Return) {
				if lost.Load() {
					return 0, nvml.ERROR_GPU_IS_LOST
				}
				return getIndex()
			}
		}),
	)

	fakeTagger := taggerfxmock.SetupFakeTagger(t)
	wmeta := testutil.GetWorkloadMetaMock(t)
	senderManager := mocksender.CreateDefaultDemultiplexer(t)
	mockSender := mocksender.NewMockSender(t, "gpu")
	mockSender.SetupAcceptAll()

	// Emit device.total on every run instead of on its fixed reporting cadence.
	pkgconfigsetup.Datadog().SetInTest("gpu.static_metrics_reporting_interval", 0)
	t.Cleanup(func() {
		pkgconfigsetup.Datadog().SetInTest("gpu.static_metrics_reporting_interval", "15s")
	})

	check := newConfiguredGPUCheck(t, fakeTagger, wmeta, senderManager, map[int]string{}, nil)
	// emitMetrics is called directly, so start the device events gatherer as Run does
	require.NoError(t, check.deviceEvtGatherer.Start())

	runCheck := func(runTime time.Time) float64 {
		mockSender.ResetCalls()
		require.NoError(t, check.deviceCache.Refresh())
		require.NoError(t, check.emitMetrics(mockSender, map[string][]*workloadmeta.Container{}, nil, runTime))
		return float64(runTime.UnixNano()) / float64(time.Second)
	}

	start := time.Now()
	ts := runCheck(start)
	mockSender.AssertMetricWithTimestamp(t, "GaugeWithTimestamp", "gpu.device.total", 1, "", nil, ts)
	mockSender.AssertMetricWithTimestamp(t, "GaugeWithTimestamp", "gpu.device.unavailable", 0, "", []string{"unavailable_reason:lost"}, ts)

	lost.Store(true)
	ts = runCheck(start.Add(5 * time.Second))
	mockSender.AssertMetricWithTimestamp(t, "GaugeWithTimestamp", "gpu.device.total", 1, "", nil, ts)
	mockSender.AssertMetricWithTimestamp(t, "GaugeWithTimestamp", "gpu.device.unavailable", 1, "", []string{"unavailable_reason:lost"}, ts)
}

func TestRunEmitsCorrectTags(t *testing.T) {
	fakeTagger := taggerfxmock.SetupFakeTagger(t)
	wmetaMock := testutil.GetWorkloadMetaMock(t)
	senderManager := mocksender.CreateDefaultDemultiplexer(t)

	nvmltestutil.SetupMockNVML(t, testutil.WithMockAllFunctions(), testutil.WithDeviceCount(2))

	check := newConfiguredGPUCheck(t, fakeTagger, wmetaMock, senderManager, nil, nil)
	mockSender := mocksender.NewMockSenderWithSenderManager(check.ID(), senderManager)

	// Reset the collectors, use the mock ones only
	check.collectors = nil

	// Configure the check with the desired gpu/container/process layout For
	// each GPU, we create one collector that sends a metric with no associated
	// workloads, and then another one that sends a metric with all the
	// processes associated with the GPU as associated workloads. For each
	// container associated with a GPU, we create a process that is associated
	// with the container, and a collector that sends a metric with the process
	// ID as associated workload.
	// We also configure the mock sender to expect the corresponding metrics to be emitted.
	var containers []*workloadmeta.Container
	var processes []*workloadmeta.Process
	desiredLayout := []struct {
		deviceUUID    string
		numContainers int
	}{{
		deviceUUID:    testutil.GPUUUIDs[0],
		numContainers: 1,
	},
		{
			deviceUUID:    testutil.GPUUUIDs[1],
			numContainers: 2,
		}}

	callCount := 0
	for _, layout := range desiredLayout {
		var allProcessEntityIDs []workloadmeta.EntityID
		var allContainerTags []string
		var allProcessTags []string

		device := &workloadmeta.GPU{
			EntityID: workloadmeta.EntityID{
				ID:   layout.deviceUUID,
				Kind: workloadmeta.KindGPU,
			},
			Device:             "mock_device",
			Vendor:             "datadog",
			DriverVersion:      "1.0.0",
			VirtualizationMode: "none",
		}
		deviceTags := []string{"gpu_uuid:" + layout.deviceUUID, "gpu_device:mock_device", "gpu_vendor:datadog", "gpu_driver_version:1.0.0", "gpu_virtualization_mode:none"}
		fakeTagger.SetTags(taggertypes.NewEntityID(taggertypes.GPU, layout.deviceUUID), "foo", deviceTags, nil, nil, nil)
		wmetaMock.Set(device)

		var samplesToSend []nvidia.Sample
		for i := 0; i < layout.numContainers; i++ {
			container := &workloadmeta.Container{
				EntityID: workloadmeta.EntityID{
					ID:   fmt.Sprintf("container%d", len(containers)+i),
					Kind: workloadmeta.KindContainer,
				},
				ResolvedAllocatedResources: []workloadmeta.ContainerAllocatedResource{
					{
						Name: "nvidia.com/gpu",
						ID:   layout.deviceUUID,
					},
				},
			}

			pid := int32(len(processes)+i) + 1000
			process := &workloadmeta.Process{
				EntityID: workloadmeta.EntityID{
					ID:   strconv.Itoa(int(pid)),
					Kind: workloadmeta.KindProcess,
				},
				Owner:       &container.EntityID,
				ContainerID: container.EntityID.ID,
				Pid:         pid,
				NsPid:       pid,
			}

			processTags := []string{"pid:" + strconv.Itoa(int(pid)), "nspid:" + strconv.Itoa(int(pid))}
			containerTags := []string{"container_id:" + container.EntityID.ID}

			processes = append(processes, process)
			containers = append(containers, container)
			allProcessEntityIDs = append(allProcessEntityIDs, process.EntityID)
			allContainerTags = append(allContainerTags, containerTags...)
			allProcessTags = append(allProcessTags, processTags...)

			fakeTagger.SetTags(taggertypes.NewEntityID(taggertypes.ContainerID, container.EntityID.ID), "foo", containerTags, nil, nil, nil)
			wmetaMock.Set(process)
			wmetaMock.Set(container)

			callCount++
			samplesToSend = append(samplesToSend, nvidia.NewMetric("workload_metric", float64(callCount), ddmetrics.GaugeType, 0, nil, []workloadmeta.EntityID{process.EntityID}))

			expectedTags := append(deviceTags, processTags...)
			expectedTags = append(expectedTags, containerTags...)
			mockSender.On("GaugeWithTimestamp", "gpu.workload_metric", float64(callCount), "", mockMatchesTags(expectedTags), mock.Anything).Return()
		}

		callCount++
		samplesToSend = append(samplesToSend, nvidia.NewMetric("no_workload_metric", float64(callCount), ddmetrics.GaugeType, 0, nil, nil))
		noWorkloadTags := append(deviceTags, allContainerTags...)
		mockSender.On("GaugeWithTimestamp", "gpu.no_workload_metric", float64(callCount), "", mockMatchesTags(noWorkloadTags), mock.Anything).Return()

		callCount++
		// Use a Count metric just to make it easier to distinguish mock calls
		samplesToSend = append(samplesToSend, nvidia.NewMetric("all_workload_metric", float64(callCount), ddmetrics.CountType, 0, nil, allProcessEntityIDs))
		allWorkloadTags := append(deviceTags, allContainerTags...)
		allWorkloadTags = append(allWorkloadTags, allProcessTags...)
		mockSender.On("CountWithTimestamp", "gpu.all_workload_metric", float64(callCount), "", mockMatchesTags(allWorkloadTags), mock.Anything).Return()

		check.collectors = append(check.collectors, &mockCollector{
			name:       "mockCollector",
			deviceUUID: layout.deviceUUID,
			samples:    samplesToSend,
		})
	}

	mockSender.On("Commit").Return()

	require.NoError(t, check.Run())

	mockSender.AssertExpectations(t)
}

// mockMatchesTagSet matches tag lists with the same set of tags, ignoring duplicates, which are
// removed by the aggregator.
func mockMatchesTagSet(expectedTags []string) interface{} {
	expected := slices.Compact(slices.Sorted(slices.Values(expectedTags)))
	return mock.MatchedBy(func(tags []string) bool {
		return slices.Equal(slices.Compact(slices.Sorted(slices.Values(tags))), expected)
	})
}

func TestRunEmitsSharedProcessTags(t *testing.T) {
	fakeTagger := taggerfxmock.SetupFakeTagger(t)
	wmetaMock := testutil.GetWorkloadMetaMock(t)
	senderManager := mocksender.CreateDefaultDemultiplexer(t)

	nvmltestutil.SetupMockNVML(t, testutil.WithMockAllFunctions(), testutil.WithDeviceCount(2))

	check := newConfiguredGPUCheck(t, fakeTagger, wmetaMock, senderManager, nil, nil)
	mockSender := mocksender.NewMockSenderWithSenderManager(check.ID(), senderManager)

	deviceUUID := testutil.GPUUUIDs[0]
	deviceTags := []string{"gpu_uuid:" + deviceUUID, "gpu_vendor:nvidia"}
	fakeTagger.SetTags(taggertypes.NewEntityID(taggertypes.GPU, deviceUUID), "foo", deviceTags, nil, nil, nil)

	// A second GPU with no processes, whose metrics must not get the tags of the processes of the first one
	idleDeviceUUID := testutil.GPUUUIDs[1]
	idleDeviceTags := []string{"gpu_uuid:" + idleDeviceUUID, "gpu_vendor:nvidia"}
	fakeTagger.SetTags(taggertypes.NewEntityID(taggertypes.GPU, idleDeviceUUID), "foo", idleDeviceTags, nil, nil, nil)
	wmetaMock.Set(&workloadmeta.GPU{EntityID: workloadmeta.EntityID{ID: idleDeviceUUID, Kind: workloadmeta.KindGPU}})

	pids := []int32{1000, 1001}
	wmetaMock.Set(&workloadmeta.GPU{
		EntityID:   workloadmeta.EntityID{ID: deviceUUID, Kind: workloadmeta.KindGPU},
		ActivePIDs: []int{int(pids[0]), int(pids[1])},
	})

	// Two processes in different containers of the same namespace and service. Only the first container
	// is assigned to the GPU, e.g. because the second one shares it without requesting it.
	containerTags := make(map[int32][]string)
	for i, pid := range pids {
		containerID := fmt.Sprintf("container%d", i)
		container := &workloadmeta.Container{
			EntityID: workloadmeta.EntityID{ID: containerID, Kind: workloadmeta.KindContainer},
		}
		if i == 0 {
			container.ResolvedAllocatedResources = []workloadmeta.ContainerAllocatedResource{{Name: "nvidia.com/gpu", ID: deviceUUID}}
		}
		wmetaMock.Set(container)
		containerTags[pid] = []string{"container_id:" + containerID, "kube_namespace:ns"}
		fakeTagger.SetTags(taggertypes.NewEntityID(taggertypes.ContainerID, containerID), "foo", containerTags[pid], nil, nil, nil)

		pidStr := strconv.Itoa(int(pid))
		wmetaMock.Set(&workloadmeta.Process{
			EntityID: workloadmeta.EntityID{ID: pidStr, Kind: workloadmeta.KindProcess},
			Owner:    &container.EntityID,
			Pid:      pid,
			NsPid:    pid,
		})
		// Same service with different versions. GPU tags of the process entity must not leak into the metrics
		processTags := []string{"service:svc", fmt.Sprintf("version:v%d", i), "gpu_uuid:other-gpu"}
		fakeTagger.SetTags(taggertypes.NewEntityID(taggertypes.Process, pidStr), "foo", processTags, nil, nil, nil)
	}

	processWorkloadID := workloadmeta.EntityID{ID: strconv.Itoa(int(pids[0])), Kind: workloadmeta.KindProcess}
	check.collectors = []nvidia.Collector{
		&mockCollector{
			name:       "mockCollector",
			deviceUUID: deviceUUID,
			samples: []nvidia.Sample{
				nvidia.NewMetric("no_workload_metric", 1, ddmetrics.GaugeType, 0, nil, nil),
				nvidia.NewMetric("workload_metric", 2, ddmetrics.GaugeType, 0, nil, []workloadmeta.EntityID{processWorkloadID}),
			},
		},
		&mockCollector{
			name:       "mockCollector",
			deviceUUID: idleDeviceUUID,
			samples: []nvidia.Sample{
				nvidia.NewMetric("idle_device_metric", 3, ddmetrics.GaugeType, 0, nil, nil),
			},
		},
	}

	// Device-level metrics get the assigned container tags plus the tags shared by all processes, so
	// the version is not included as it differs between them
	noWorkloadTags := slices.Concat(deviceTags, containerTags[pids[0]], []string{"kube_namespace:ns", "service:svc"})
	mockSender.On("GaugeWithTimestamp", "gpu.no_workload_metric", 1.0, "", mockMatchesTagSet(noWorkloadTags), mock.Anything).Return()

	// Per-process metrics get the full process tags
	workloadTags := slices.Concat(deviceTags, []string{"pid:1000", "nspid:1000", "service:svc", "version:v0"}, containerTags[pids[0]])
	mockSender.On("GaugeWithTimestamp", "gpu.workload_metric", 2.0, "", mockMatchesTagSet(workloadTags), mock.Anything).Return()

	// Metrics of the idle device only get its own device tags
	mockSender.On("GaugeWithTimestamp", "gpu.idle_device_metric", 3.0, "", mockMatchesTagSet(idleDeviceTags), mock.Anything).Return()
	mockSender.On("Commit").Return()

	require.NoError(t, check.Run())

	mockSender.AssertExpectations(t)
}

func TestRunEmitsSharedProcessTagsMultiGPUContainer(t *testing.T) {
	fakeTagger := taggerfxmock.SetupFakeTagger(t)
	wmetaMock := testutil.GetWorkloadMetaMock(t)
	senderManager := mocksender.CreateDefaultDemultiplexer(t)

	nvmltestutil.SetupMockNVML(t, testutil.WithMockAllFunctions(), testutil.WithDeviceCount(2))

	check := newConfiguredGPUCheck(t, fakeTagger, wmetaMock, senderManager, nil, nil)
	mockSender := mocksender.NewMockSenderWithSenderManager(check.ID(), senderManager)

	// One container assigned to two GPUs, with a different process using each of them
	deviceUUIDs := []string{testutil.GPUUUIDs[0], testutil.GPUUUIDs[1]}
	container := &workloadmeta.Container{
		EntityID: workloadmeta.EntityID{ID: "container0", Kind: workloadmeta.KindContainer},
		ResolvedAllocatedResources: []workloadmeta.ContainerAllocatedResource{
			{Name: "nvidia.com/gpu", ID: deviceUUIDs[0]},
			{Name: "nvidia.com/gpu", ID: deviceUUIDs[1]},
		},
	}
	wmetaMock.Set(container)
	containerTags := []string{"container_id:container0", "kube_namespace:ns"}
	fakeTagger.SetTags(taggertypes.NewEntityID(taggertypes.ContainerID, container.ID), "foo", containerTags, nil, nil, nil)

	deviceTags := make([][]string, len(deviceUUIDs))
	for i, deviceUUID := range deviceUUIDs {
		deviceTags[i] = []string{"gpu_uuid:" + deviceUUID, "gpu_vendor:nvidia"}
		fakeTagger.SetTags(taggertypes.NewEntityID(taggertypes.GPU, deviceUUID), "foo", deviceTags[i], nil, nil, nil)

		pid := int32(1000 + i)
		wmetaMock.Set(&workloadmeta.GPU{
			EntityID:   workloadmeta.EntityID{ID: deviceUUID, Kind: workloadmeta.KindGPU},
			ActivePIDs: []int{int(pid)},
		})

		pidStr := strconv.Itoa(int(pid))
		wmetaMock.Set(&workloadmeta.Process{
			EntityID: workloadmeta.EntityID{ID: pidStr, Kind: workloadmeta.KindProcess},
			Owner:    &container.EntityID,
			Pid:      pid,
			NsPid:    pid,
		})
		processTags := []string{"service:svc", fmt.Sprintf("version:v%d", i), "gpu_uuid:" + deviceUUID}
		fakeTagger.SetTags(taggertypes.NewEntityID(taggertypes.Process, pidStr), "foo", processTags, nil, nil, nil)
	}

	check.collectors = []nvidia.Collector{
		&mockCollector{
			name:       "mockCollector",
			deviceUUID: deviceUUIDs[0],
			samples:    []nvidia.Sample{nvidia.NewMetric("device0_metric", 1, ddmetrics.GaugeType, 0, nil, nil)},
		},
		&mockCollector{
			name:       "mockCollector",
			deviceUUID: deviceUUIDs[1],
			samples:    []nvidia.Sample{nvidia.NewMetric("device1_metric", 2, ddmetrics.GaugeType, 0, nil, nil)},
		},
	}

	// Each device gets the container tags and the tags of its own process only
	device0Tags := slices.Concat(deviceTags[0], containerTags, []string{"kube_namespace:ns", "service:svc", "version:v0"})
	mockSender.On("GaugeWithTimestamp", "gpu.device0_metric", 1.0, "", mockMatchesTagSet(device0Tags), mock.Anything).Return()
	device1Tags := slices.Concat(deviceTags[1], containerTags, []string{"kube_namespace:ns", "service:svc", "version:v1"})
	mockSender.On("GaugeWithTimestamp", "gpu.device1_metric", 2.0, "", mockMatchesTagSet(device1Tags), mock.Anything).Return()
	mockSender.On("Commit").Return()

	require.NoError(t, check.Run())

	mockSender.AssertExpectations(t)
}

// withKAISchedulerEnabled enables KAI Scheduler support, which the sharing
// collector requires, for the duration of the test.
func withKAISchedulerEnabled(t *testing.T) {
	t.Helper()
	configmock.New(t).SetInTest("gpu.kai_scheduler.enabled", true)
}

func TestEmitSharingFractionPerContainer(t *testing.T) {
	// Two KAI pods share GPU 0 in halves, and one of them also holds half of
	// GPU 1. Each share, its fraction and its memory, must carry the tags of
	// its own pod only.
	withKAISchedulerEnabled(t)
	fakeTagger := taggerfxmock.SetupFakeTagger(t)
	wmetaMock := testutil.GetWorkloadMetaMock(t)
	senderManager := mocksender.CreateDefaultDemultiplexer(t)
	nvmltestutil.SetupMockNVML(t, testutil.WithMockAllFunctions(), testutil.WithDeviceCount(2))
	// The real collectors run, and their process samples look up containers by PID.
	check := newConfiguredGPUCheck(t, fakeTagger, wmetaMock, senderManager, map[int]string{}, nil)
	mockSender := mocksender.NewMockSenderWithSenderManager(check.ID(), senderManager)
	mockSender.SetupAcceptAll()

	gpu0, gpu1 := testutil.GPUUUIDs[0], testutil.GPUUUIDs[1]
	fracA := &workloadmeta.Container{
		EntityID:     workloadmeta.EntityID{Kind: workloadmeta.KindContainer, ID: "frac-a"},
		Runtime:      workloadmeta.ContainerRuntimeContainerd,
		GPUDeviceIDs: []string{gpu0},
		GPUShares:    map[string]workloadmeta.GPUShare{gpu0: {Fraction: 0.5, Memory: 8 << 30}},
	}
	fracMulti := &workloadmeta.Container{
		EntityID:     workloadmeta.EntityID{Kind: workloadmeta.KindContainer, ID: "frac-multi"},
		Runtime:      workloadmeta.ContainerRuntimeContainerd,
		GPUDeviceIDs: []string{gpu0, gpu1},
		GPUShares:    map[string]workloadmeta.GPUShare{gpu0: {Fraction: 0.5, Memory: 8 << 30}, gpu1: {Fraction: 0.5, Memory: 8 << 30}},
	}
	for _, container := range []*workloadmeta.Container{fracA, fracMulti} {
		wmetaMock.Set(container)
		fakeTagger.SetTags(taggertypes.NewEntityID(taggertypes.ContainerID, container.ID), "foo", []string{"pod_name:" + container.ID}, nil, nil, nil)
	}
	for _, uuid := range []string{gpu0, gpu1} {
		fakeTagger.SetTags(taggertypes.NewEntityID(taggertypes.GPU, uuid), "foo", []string{"gpu_uuid:" + uuid, "gpu_sharing_mode:kai-fraction"}, nil, nil, nil)
	}

	require.NoError(t, check.Run())

	type series struct {
		value float64
		tags  []string
	}
	emitted := make(map[string][]series)
	for _, call := range mockSender.Mock.Calls {
		if call.Method != "GaugeWithTimestamp" {
			continue
		}
		name := call.Arguments.Get(0).(string)
		if name != "gpu.device.sharing_fraction" && name != "gpu.device.sharing_memory" {
			continue
		}
		tags := slices.Sorted(slices.Values(call.Arguments.Get(3).([]string)))
		emitted[name] = append(emitted[name], series{call.Arguments.Get(1).(float64), tags})
	}

	perPod := func(value float64) []series {
		return []series{
			{value, []string{"gpu_sharing_mode:kai-fraction", "gpu_uuid:" + gpu0, "pod_name:frac-a"}},
			{value, []string{"gpu_sharing_mode:kai-fraction", "gpu_uuid:" + gpu0, "pod_name:frac-multi"}},
			{value, []string{"gpu_sharing_mode:kai-fraction", "gpu_uuid:" + gpu1, "pod_name:frac-multi"}},
		}
	}
	assert.ElementsMatch(t, perPod(0.5), emitted["gpu.device.sharing_fraction"])
	assert.ElementsMatch(t, perPod(8<<30), emitted["gpu.device.sharing_memory"])
}

// sharingMetricNames are the metrics of the sharing collector, by spec name.
var sharingMetricNames = []string{"device.sharing_fraction", "device.sharing_memory", "device.sharing_replicas", "device.sharing_replicas_used"}

func TestSharingFractionFollowsSpec(t *testing.T) {
	// The sharing collector's metrics need a container on the device, which
	// TestMetricsFollowSpec cannot add without giving every device metric
	// container tags that their spec does not list. Validate them on their
	// own, against the same spec and validation code.
	env.SetFeatures(t, env.KubernetesDevicePlugins, env.NVML)
	nvidia.WithDeviceEventsSetWaitTimeoutForTest(t, time.Millisecond)
	withKAISchedulerEnabled(t)

	specs, err := gpuspec.LoadSpecs()
	require.NoError(t, err)

	for _, config := range gpuspec.KnownGPUConfigs(specs) {
		if config.DeviceMode == gpuspec.DeviceModeMIG || config.DeviceMode == gpuspec.DeviceModeMIGParent {
			// The MIG mock exposes a different device layout; the share
			// logic does not depend on the device mode.
			continue
		}
		t.Run(fmt.Sprintf("arch=%s/mode=%s", config.Architecture, config.DeviceMode), func(t *testing.T) {
			setup := setupMockCheckForMetricCollection(t, config, specs.Architectures, specs.Architectures.Architectures[config.Architecture])
			setup.wmeta.Set(&workloadmeta.Container{
				EntityID:     workloadmeta.EntityID{Kind: workloadmeta.KindContainer, ID: "fractional"},
				Runtime:      workloadmeta.ContainerRuntimeContainerd,
				GPUDeviceIDs: []string{testutil.DefaultGpuUUID},
				GPUShares:    map[string]workloadmeta.GPUShare{testutil.DefaultGpuUUID: {Fraction: 0.5, Memory: 8 << 30}},
			})
			setup.fakeTagger.SetTags(taggertypes.NewEntityID(taggertypes.ContainerID, "fractional"), "spec-test", []string{"kube_container_name:fractional"}, nil, nil, nil)

			// The device's sharing factor, and a container holding two of
			// its replicas, for the sharing_replicas metrics.
			setup.wmeta.Set(&workloadmeta.GPU{
				EntityID:        workloadmeta.EntityID{Kind: workloadmeta.KindGPU, ID: testutil.DefaultGpuUUID},
				SharingMode:     workloadmeta.GPUSharingModeTimeSlicing,
				SharingReplicas: 4,
			})
			setup.wmeta.Set(&workloadmeta.Container{
				EntityID:          workloadmeta.EntityID{Kind: workloadmeta.KindContainer, ID: "timesliced"},
				Runtime:           workloadmeta.ContainerRuntimeContainerd,
				GPUDeviceIDs:      []string{testutil.DefaultGpuUUID},
				GPUDeviceReplicas: map[string]int{testutil.DefaultGpuUUID: 2},
			})
			setup.fakeTagger.SetTags(taggertypes.NewEntityID(taggertypes.ContainerID, "timesliced"), "spec-test", []string{"kube_container_name:timesliced"}, nil, nil, nil)

			setup.runCollection()

			emitted := GetEmittedGPUMetrics(setup.mockSender)
			observations := make(map[string][]gpuspec.MetricObservation)
			for _, name := range sharingMetricNames {
				require.NotEmpty(t, emitted[name], "%s not emitted", name)
				observations[name] = emitted[name]
			}
			results, err := gpuspec.ValidateEmittedMetricsAgainstSpec(specs, config, observations, setup.knownTagValues, gpuspec.ValidationOptions{
				WorkloadActive:  true,
				ConfigFeatures:  gpuspec.AllConfigFeatures(),
				WorkloadTagsets: gpuspec.AllWorkloadTagsets(specs.Tags),
			})
			require.NoError(t, err)
			for _, name := range sharingMetricNames {
				status := results.Metrics[name]
				require.NotNil(t, status, name)
				assert.False(t, status.HasFailures(), "%s: %+v", name, status)
				for tag, tagResult := range status.TagResults {
					assert.Zero(t, tagResult.Missing, "%s: tag %s missing", name, tag)
					assert.Zero(t, tagResult.Unknown, "%s: tag %s unknown", name, tag)
					assert.Zero(t, tagResult.InvalidValue, "%s: tag %s invalid: %v", name, tag, tagResult.InvalidValueSamples)
				}
			}
		})
	}
}

func TestEmitSharingReplicasPerContainer(t *testing.T) {
	// Two time-sliced GPUs: one shared by two pods -- one holding a single
	// replica, one holding two -- and one shared by the second pod with two
	// replicas. Each replica count must carry the tags of its own pod and of
	// its own device only, and each device's sharing factor is reported once,
	// on the device's tags alone.
	fakeTagger := taggerfxmock.SetupFakeTagger(t)
	wmetaMock := testutil.GetWorkloadMetaMock(t)
	senderManager := mocksender.CreateDefaultDemultiplexer(t)
	nvmltestutil.SetupMockNVML(t, testutil.WithMockAllFunctions(), testutil.WithDeviceCount(2))
	check := newConfiguredGPUCheck(t, fakeTagger, wmetaMock, senderManager, map[int]string{}, nil)
	mockSender := mocksender.NewMockSenderWithSenderManager(check.ID(), senderManager)
	mockSender.SetupAcceptAll()

	gpu0, gpu1 := testutil.GPUUUIDs[0], testutil.GPUUUIDs[1]
	// The devices' sharing factors, as the NVML workloadmeta collector
	// publishes them on the GPU entities.
	for _, uuid := range []string{gpu0, gpu1} {
		wmetaMock.Set(&workloadmeta.GPU{
			EntityID:        workloadmeta.EntityID{Kind: workloadmeta.KindGPU, ID: uuid},
			SharingMode:     workloadmeta.GPUSharingModeTimeSlicing,
			SharingReplicas: 4,
		})
		fakeTagger.SetTags(taggertypes.NewEntityID(taggertypes.GPU, uuid), "foo", []string{"gpu_uuid:" + uuid, "gpu_sharing_mode:time-slicing"}, nil, nil, nil)
	}

	single := &workloadmeta.Container{
		EntityID:          workloadmeta.EntityID{Kind: workloadmeta.KindContainer, ID: "burner-one"},
		Runtime:           workloadmeta.ContainerRuntimeContainerd,
		GPUDeviceIDs:      []string{gpu0},
		GPUDeviceReplicas: map[string]int{gpu0: 1},
	}
	multi := &workloadmeta.Container{
		EntityID:          workloadmeta.EntityID{Kind: workloadmeta.KindContainer, ID: "burner-two"},
		Runtime:           workloadmeta.ContainerRuntimeContainerd,
		GPUDeviceIDs:      []string{gpu0, gpu1},
		GPUDeviceReplicas: map[string]int{gpu0: 2, gpu1: 2},
	}
	for _, container := range []*workloadmeta.Container{single, multi} {
		wmetaMock.Set(container)
		fakeTagger.SetTags(taggertypes.NewEntityID(taggertypes.ContainerID, container.ID), "foo", nil, []string{"pod_name:" + container.ID}, nil, nil)
	}

	require.NoError(t, check.Run())

	type series struct {
		value float64
		tags  []string
	}
	var factor, held []series
	for _, call := range mockSender.Mock.Calls {
		if call.Method != "GaugeWithTimestamp" {
			continue
		}
		name := call.Arguments.Get(0).(string)
		s := series{call.Arguments.Get(1).(float64), slices.Sorted(slices.Values(call.Arguments.Get(3).([]string)))}
		switch name {
		case "gpu.device.sharing_replicas":
			factor = append(factor, s)
		case "gpu.device.sharing_replicas_used":
			held = append(held, s)
		}
	}

	// The sharing factor is one device-level series per shared device, on
	// the device's tags alone.
	assert.ElementsMatch(t, []series{
		{4, []string{"gpu_sharing_mode:time-slicing", "gpu_uuid:" + gpu0}},
		{4, []string{"gpu_sharing_mode:time-slicing", "gpu_uuid:" + gpu1}},
	}, factor)

	// Each replica count is attributable to its own pod and device.
	assert.ElementsMatch(t, []series{
		{1, []string{"gpu_sharing_mode:time-slicing", "gpu_uuid:" + gpu0, "pod_name:burner-one"}},
		{2, []string{"gpu_sharing_mode:time-slicing", "gpu_uuid:" + gpu0, "pod_name:burner-two"}},
		{2, []string{"gpu_sharing_mode:time-slicing", "gpu_uuid:" + gpu1, "pod_name:burner-two"}},
	}, held)
}

func TestGetGPUToProcessesMap(t *testing.T) {
	wmetaMock := testutil.GetWorkloadMetaMock(t)
	check := &Check{wmeta: wmetaMock}

	assert.Empty(t, check.getGPUToProcessesMap())

	physicalUUID := testutil.GPUUUIDs[0]
	migUUID := testutil.MIGChildrenUUIDs[testutil.DefaultMIGParentDeviceIdx][0]
	idleUUID := testutil.GPUUUIDs[1]
	partiallyInvalidUUID := testutil.GPUUUIDs[2]
	onlyInvalidUUID := testutil.GPUUUIDs[3]
	wmetaMock.Set(&workloadmeta.GPU{EntityID: workloadmeta.EntityID{ID: physicalUUID, Kind: workloadmeta.KindGPU}, ActivePIDs: []int{10, 20}})
	wmetaMock.Set(&workloadmeta.GPU{EntityID: workloadmeta.EntityID{ID: migUUID, Kind: workloadmeta.KindGPU}, ActivePIDs: []int{30}})
	wmetaMock.Set(&workloadmeta.GPU{EntityID: workloadmeta.EntityID{ID: idleUUID, Kind: workloadmeta.KindGPU}})
	wmetaMock.Set(&workloadmeta.GPU{EntityID: workloadmeta.EntityID{ID: partiallyInvalidUUID, Kind: workloadmeta.KindGPU}, ActivePIDs: []int{0, 40}})
	wmetaMock.Set(&workloadmeta.GPU{EntityID: workloadmeta.EntityID{ID: onlyInvalidUUID, Kind: workloadmeta.KindGPU}, ActivePIDs: []int{0}})

	// Invalid PIDs are dropped, and GPUs without valid PIDs are not in the map
	assert.Equal(t, map[string][]int32{
		physicalUUID:         {10, 20},
		migUUID:              {30},
		partiallyInvalidUUID: {40},
	}, check.getGPUToProcessesMap())
}

// TestMemoryLimitTagStabilityOnIdleSample reproduces a non-determinism bug:
// when the GPU is idle (no running processes), the stateless collector downgrades
// memory.limit to Low priority (because allWorkloadIDs is empty). The eBPF
// collector also emits memory.limit at Low priority but may still carry cached
// inactive PIDs as AssociatedWorkloads. Because RemoveDuplicateSamples resolves
// same-priority ties by map iteration order, the winner—and therefore the tag
// set on gpu.memory.limit—flips between PID-scoped and device-wide tagging
// across runs, creating unstable timeseries cardinality.
func TestMemoryLimitTagStabilityOnIdleSample(t *testing.T) {
	cachedPid := uint32(5678)
	deviceUUID := testutil.GPUUUIDs[0]
	var procInfo testutil.MockProcessInfoList

	// Mock NVML: single device, no running processes (idle GPU).
	nvmltestutil.SetupMockNVML(t,
		testutil.WithDeviceCount(1),
		testutil.WithMockAllFunctions(),
		testutil.WithProcessDataCallback(func(_ string) (testutil.MockProcessInfoList, nvml.Return) {
			return procInfo, nvml.SUCCESS
		}),
	)
	deviceCache := ddnvml.NewDeviceCache()
	devices, err := deviceCache.AllPhysicalDevices()
	require.NoError(t, err)

	// SP cache: starts with one active PID so the eBPF collector seeds its
	// internal activeMetrics map.
	spCache := &nvidia.SystemProbeCache{}

	deps := &nvidia.CollectorDependencies{
		SystemProbeCache: spCache,
		Workloadmeta:     testutil.GetWorkloadMetaMockWithDefaultGPUs(t),
		Config: gpuconfig.Config{
			DisabledCollectors: []string{"sampling", "fields", "gpm", "device_events"},
			Enabled:            true,
			EnableEBPFProbes:   true,
		},
	}

	// Only keep stateless + ebpf; disable everything else.
	collectors := nvidia.BuildCollectors(devices, deps)

	processData := []testutil.MockProcessInfoList{
		// Round 1: active process
		{{Pid: cachedPid, UsedGpuMemory: 1024}},
		// Round 2: no active process
		{},
	}

	for _, procData := range processData {
		// Setup data sources for both collectors
		var spStats model.GPUStats
		for _, proc := range procData {
			spStats.ProcessMetrics = append(spStats.ProcessMetrics, model.ProcessStatsTuple{
				Key: model.ProcessStatsKey{PID: proc.Pid, DeviceUUID: deviceUUID},
				UtilizationMetrics: model.UtilizationMetrics{
					Memory: model.MemoryMetrics{CurrentBytes: proc.UsedGpuMemory},
				},
			})
		}
		spCache.SetStatsForTest(&spStats)

		procInfo = slices.Clone(procData)

		// Collect from the real collectors and group by collector name.
		collectorSamples := make(map[nvidia.CollectorName][]nvidia.Sample)
		for _, c := range collectors {
			samples, _ := c.Collect() // errors expected from unsupported APIs, ignore
			collectorSamples[c.Name()] = samples
		}

		// Part 1 (deterministic): the two collectors must NOT emit memory.limit
		// at the same priority. Equal priorities let map-iteration order decide
		// the dedup winner, which is non-deterministic.
		memLimitMetrics := make(map[nvidia.CollectorName][]*nvidia.Metric)
		for name, samples := range collectorSamples {
			for _, sample := range samples {
				m, ok := sample.(*nvidia.Metric)
				require.True(t, ok)
				if m.Name == "memory.limit" {
					memLimitMetrics[name] = append(memLimitMetrics[name], m)
				}
			}
		}

		// We expect memory.limit from at least two different collectors.
		statelessCollector := nvidia.CollectorName("stateless")
		ebpfCollector := nvidia.CollectorName("ebpf")

		require.Len(t, memLimitMetrics, 2)
		require.Contains(t, memLimitMetrics, statelessCollector)
		require.Contains(t, memLimitMetrics, ebpfCollector)
		require.Len(t, memLimitMetrics[statelessCollector], 2) // memory.limit comes from two APIs in stateless collector
		require.Len(t, memLimitMetrics[ebpfCollector], 1)      // memory.limit comes from one API in ebpf collector
		require.NotEmpty(t, memLimitMetrics[ebpfCollector][0].AssociatedWorkloads(), "memory.limit must be emitted when deduplication happens")

		for _, m := range memLimitMetrics[statelessCollector] {
			require.Greater(t, m.Priority(), memLimitMetrics[ebpfCollector][0].Priority(), "memory.limit must always have higher priority in stateless collector than in ebpf collector")
		}
	}
}

// TestNvlinkErrorCounterDedupPrefersStatelessCollector verifies that on Hopper,
// nvlink_stateless (Medium) wins over nvlink_fields (MediumLow) for overlapping
// error counter metrics, matching RemoveDuplicateSamples in emitMetrics.
func TestNvlinkErrorCounterDedupPrefersStatelessCollector(t *testing.T) {
	const (
		nvlinkFieldsCollector    = nvidia.CollectorName("nvlink_fields")
		nvlinkStatelessCollector = nvidia.CollectorName("nvlink_stateless")
	)

	counterValues := map[nvml.NvLinkErrorCounter]uint64{
		nvml.NVLINK_ERROR_DL_REPLAY:   1,
		nvml.NVLINK_ERROR_DL_RECOVERY: 2,
		nvml.NVLINK_ERROR_DL_CRC_FLIT: 3,
		nvml.NVLINK_ERROR_DL_ECC_DATA: 4,
	}
	expectedByName := map[string]float64{
		"nvlink.errors.replay":   1,
		"nvlink.errors.recovery": 2,
		"nvlink.errors.crc.flit": 3,
		"nvlink.errors.ecc":      4,
	}
	fieldsValuesByName := map[string]float64{
		"nvlink.errors.replay":   float64(testutil.DefaultFieldValues[nvml.FI_DEV_NVLINK_ERROR_DL_REPLAY].Value),
		"nvlink.errors.recovery": float64(testutil.DefaultFieldValues[nvml.FI_DEV_NVLINK_ERROR_DL_RECOVERY].Value),
		"nvlink.errors.crc.flit": float64(testutil.DefaultFieldValues[nvml.FI_DEV_NVLINK_ERROR_DL_CRC].Value),
	}
	legacyFieldsValuesByName := map[string]float64{
		"nvlink.errors.ecc": float64(testutil.DefaultFieldValues[nvml.FI_DEV_NVLINK_ECC_DATA_ERROR_COUNT_TOTAL].Value),
	}

	nvmltestutil.SetupMockNVML(t,
		testutil.WithDeviceCount(1),
		testutil.WithMockAllFunctions(),
		testutil.WithArchitecture("hopper"),
		testutil.WithCapabilities(testutil.Capabilities{GPM: true, NvLinkGenerationSupported: 6, NvLinkLinkCount: 2}),
		// Blackwell-only field; otherwise it ties with ERROR_DL_RECOVERY at MediumLow.
		testutil.WithUnsupportedFields(nvml.FI_DEV_NVLINK_COUNT_LINK_RECOVERY_EVENTS),
		testutil.WithCustomHook(func(d *testutil.MockDevice) {
			d.GetNvLinkErrorCounterFunc = func(_ int, counter nvml.NvLinkErrorCounter) (uint64, nvml.Return) {
				value, ok := counterValues[counter]
				if !ok {
					return 0, nvml.ERROR_NOT_SUPPORTED
				}
				return value, nvml.SUCCESS
			}
		}),
	)

	deviceCache := ddnvml.NewDeviceCache()
	devices, err := deviceCache.AllPhysicalDevices()
	require.NoError(t, err)

	disabled := []string{
		"stateless", "sampling", "fields", "gpm", "device_events", "sharing",
		"nvlink_plr", "nvlink_recovery", "nvlink_fec", "nvlink_gpm", "state_changes",
	}
	deps := &nvidia.CollectorDependencies{
		Workloadmeta: testutil.GetWorkloadMetaMockWithDefaultGPUs(t),
		Config:       gpuconfig.Config{DisabledCollectors: disabled},
	}
	collectors := nvidia.BuildCollectors(devices, deps)
	require.Len(t, collectors, 2)

	collectorSamples := make(map[nvidia.CollectorName][]nvidia.Sample)
	for _, collector := range collectors {
		samples, collectErr := collector.Collect()
		require.NoError(t, collectErr, "collector %s failed", collector.Name())
		collectorSamples[collector.Name()] = samples
	}
	require.Contains(t, collectorSamples, nvlinkFieldsCollector)
	require.Contains(t, collectorSamples, nvlinkStatelessCollector)

	for metricName, fieldsValue := range fieldsValuesByName {
		fieldsMetrics := nvlinkMetricsByName(collectorSamples[nvlinkFieldsCollector], metricName, nvidia.MediumLow)
		require.NotEmpty(t, fieldsMetrics, "nvlink_fields should emit %s at MediumLow", metricName)
		require.Equal(t, fieldsValue, fieldsMetrics[0].Value)
	}
	for metricName, fieldsValue := range legacyFieldsValuesByName {
		fieldsMetrics := nvlinkMetricsByName(collectorSamples[nvlinkFieldsCollector], metricName, nvidia.Low)
		require.NotEmpty(t, fieldsMetrics, "nvlink_fields should emit legacy %s", metricName)
		require.Equal(t, fieldsValue, fieldsMetrics[0].Value)
	}

	for metricName, statelessValue := range expectedByName {
		statelessMetrics := nvlinkMetricsByName(collectorSamples[nvlinkStatelessCollector], metricName, nvidia.Medium)
		require.NotEmpty(t, statelessMetrics, "nvlink_stateless should emit %s", metricName)
		require.Equal(t, statelessValue, statelessMetrics[0].Value)
	}

	deduped := nvidia.RemoveDuplicateSamples(collectorSamples)
	for metricName, expectedValue := range expectedByName {
		metrics := nvlinkMetricsByName(deduped, metricName, nvidia.Medium)
		require.Len(t, metrics, 2, "expected one %s metric per NVLink port after dedup", metricName)
		for _, metric := range metrics {
			require.Equal(t, expectedValue, metric.Value)
		}
	}
}

func nvlinkMetricsByName(samples []nvidia.Sample, metricName string, priority nvidia.MetricPriority) []*nvidia.Metric {
	metrics := make([]*nvidia.Metric, 0, len(samples))
	for _, sample := range samples {
		metric, ok := sample.(*nvidia.Metric)
		if !ok || metric.Name != metricName || metric.Priority() != priority {
			continue
		}
		metrics = append(metrics, metric)
	}
	return metrics
}

func TestDisabledCollectorsConfiguration(t *testing.T) {
	tests := []struct {
		name               string
		disabledCollectors []string
		expected           []string
	}{
		{
			name:               "disable gpm collector",
			disabledCollectors: []string{"gpm"},
			expected:           []string{"gpm"},
		},
		{
			name:               "disable multiple collectors",
			disabledCollectors: []string{"gpm", "fields", "sampling"},
			expected:           []string{"gpm", "fields", "sampling"},
		},
		{
			name:               "disable all collectors",
			disabledCollectors: []string{"stateless", "sampling", "fields", "gpm", "device_events", "nvlink_plr", "nvlink_fec"},
			expected:           []string{"stateless", "sampling", "fields", "gpm", "device_events", "nvlink_plr", "nvlink_fec"},
		},
		{
			name:               "no collectors disabled",
			disabledCollectors: []string{},
			expected:           []string{},
		},
		{
			name:               "nil disabled_collectors list",
			disabledCollectors: nil,
			expected:           []string{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeTagger := taggerfxmock.SetupFakeTagger(t)
			wmetaMock := testutil.GetWorkloadMetaMockWithDefaultGPUs(t)

			WithGPUConfigEnabled(t)
			pkgconfigsetup.Datadog().SetInTest("gpu.disabled_collectors", tt.disabledCollectors)
			t.Cleanup(func() {
				pkgconfigsetup.Datadog().SetInTest("gpu.disabled_collectors", []string{})
			})

			check := newConfiguredGPUCheck(t, fakeTagger, wmetaMock, mocksender.CreateDefaultDemultiplexer(t), nil, nil)

			// Verify the disabled collectors are correctly identified in the check struct
			assert.Equal(t, len(tt.expected), len(check.gpuConfig.DisabledCollectors),
				"expected %d disabled collectors, got %d", len(tt.expected), len(check.gpuConfig.DisabledCollectors))
			assert.ElementsMatch(t, tt.expected, check.gpuConfig.DisabledCollectors,
				"disabled collectors mismatch")
		})
	}
}

func TestExcludedDevicesConfiguration(t *testing.T) {
	fakeTagger := taggerfxmock.SetupFakeTagger(t)
	wmetaMock := testutil.GetWorkloadMetaMockWithDefaultGPUs(t)

	WithGPUConfigEnabled(t)
	excludedDeviceUUID := testutil.GPUUUIDs[0]
	includedDeviceUUID := testutil.GPUUUIDs[1]
	pkgconfigsetup.Datadog().SetInTest("gpu.excluded_devices", []string{strings.ToLower(excludedDeviceUUID)})
	t.Cleanup(func() {
		pkgconfigsetup.Datadog().SetInTest("gpu.excluded_devices", []string{})
	})

	var createdCollectorUUIDs []string
	nvidia.WithCollectorFactoryForTest(t, map[nvidia.CollectorName]nvidia.SubsystemBuilder{
		"mock": func(device ddnvml.Device, _ *nvidia.CollectorDependencies) (nvidia.Collector, error) {
			deviceUUID := device.GetDeviceInfo().UUID
			createdCollectorUUIDs = append(createdCollectorUUIDs, deviceUUID)
			return &mockCollector{name: "mock", deviceUUID: deviceUUID}, nil
		},
	})

	check := newConfiguredGPUCheck(t, fakeTagger, wmetaMock, mocksender.CreateDefaultDemultiplexer(t), nil, nil)
	nvmltestutil.SetupMockNVML(t,
		testutil.WithMockAllFunctions(),
		testutil.WithDeviceCount(2),
	)

	require.NoError(t, check.ensureInitCollectors())

	assert.Equal(t, []string{includedDeviceUUID}, createdCollectorUUIDs)
	require.Len(t, check.collectors, 1)
	assert.Equal(t, includedDeviceUUID, check.collectors[0].Device().GetDeviceInfo().UUID)
}

func TestDeviceEventsRegisteredOnceGathererStarts(t *testing.T) {
	nvidia.WithDeviceEventsSetWaitTimeoutForTest(t, time.Millisecond)

	var eventSetCreateFails atomic.Bool
	eventSetCreateFails.Store(true)
	var eventTypeQueries atomic.Int32
	nvmltestutil.SetupMockNVML(t,
		testutil.WithMockAllFunctions(),
		testutil.WithProcessData(nil, nvml.SUCCESS),
		testutil.WithDeviceCount(1),
		testutil.WithCustomHook(func(device *testutil.MockDevice) {
			getSupportedEventTypes := device.GetSupportedEventTypesFunc
			device.GetSupportedEventTypesFunc = func() (uint64, nvml.Return) {
				eventTypeQueries.Inc()
				return getSupportedEventTypes()
			}
		}),
		testutil.WithEventSetCreate(func() (nvml.EventSet, nvml.Return) {
			if eventSetCreateFails.Load() {
				return nil, nvml.ERROR_NO_PERMISSION
			}
			return &nvmlmock.EventSet{
				FreeFunc: func() nvml.Return { return nvml.SUCCESS },
				WaitFunc: func(v uint32) (nvml.EventData, nvml.Return) {
					time.Sleep(time.Duration(v) * time.Millisecond)
					return nvml.EventData{}, nvml.ERROR_TIMEOUT
				},
			}, nvml.SUCCESS
		}),
	)

	check := newConfiguredGPUCheck(t, taggerfxmock.SetupFakeTagger(t), testutil.GetWorkloadMetaMockWithDefaultGPUs(t), mocksender.CreateDefaultDemultiplexer(t), nil, nil)

	require.NoError(t, check.Run())
	require.False(t, check.deviceEvtGatherer.Started())
	require.Empty(t, check.deviceEvtGatherer.GetRegisteredDeviceUUIDs())

	// registrations are not reset while the gatherer cannot start, so the backoff applies
	queries := eventTypeQueries.Load()
	require.NoError(t, check.Run())
	require.Equal(t, queries, eventTypeQueries.Load())

	// once the gatherer starts, the devices are registered right away
	eventSetCreateFails.Store(false)
	require.NoError(t, check.Run())
	require.True(t, check.deviceEvtGatherer.Started())
	require.Equal(t, []string{testutil.GPUUUIDs[0]}, check.deviceEvtGatherer.GetRegisteredDeviceUUIDs())
}

func TestReleaseNVMLRebuildsCollectorsOfDevicesPendingRetry(t *testing.T) {
	okCalls := 0
	nvidia.WithCollectorFactoryForTest(t, map[nvidia.CollectorName]nvidia.SubsystemBuilder{
		"ok": func(device ddnvml.Device, _ *nvidia.CollectorDependencies) (nvidia.Collector, error) {
			okCalls++
			return &mockCollector{name: "ok", deviceUUID: device.GetDeviceInfo().UUID}, nil
		},
		"failing": func(_ ddnvml.Device, _ *nvidia.CollectorDependencies) (nvidia.Collector, error) {
			return nil, errors.New("insufficient permissions")
		},
	})

	check := newConfiguredGPUCheck(t, taggerfxmock.SetupFakeTagger(t), testutil.GetWorkloadMetaMockWithDefaultGPUs(t), mocksender.CreateDefaultDemultiplexer(t), nil, nil)
	check.sysprobeNvmlState = func(model.NvmlState, time.Duration) error { return nil }
	nvmltestutil.SetupMockNVML(t,
		testutil.WithMockAllFunctions(),
		testutil.WithDeviceCount(1),
	)

	require.NoError(t, check.ensureInitCollectors())
	require.Len(t, check.collectors, 1)

	check.releaseNVML()
	require.True(t, ddnvml.IsNVMLReleased())
	require.Empty(t, check.collectors)
	check.reacquireNVML(true)
	// releaseNVML shut the library down, so set up the NVML mock again
	nvmltestutil.SetupMockNVML(t,
		testutil.WithMockAllFunctions(),
		testutil.WithDeviceCount(1),
	)

	// the collectors that worked are built again, even if the device has a collector pending a retry
	require.NoError(t, check.deviceCache.Refresh())
	require.NoError(t, check.ensureInitCollectors())
	require.Len(t, check.collectors, 1)
	require.Equal(t, 2, okCalls)
}

func TestMetricsFollowSpec(t *testing.T) {
	// - KubernetesDevicePlugins enables device-plugin health reporting for gpu.device.unavailable
	// - NVML required to ensure the NVML workloadmeta collector starts up
	env.SetFeatures(t, env.KubernetesDevicePlugins, env.NVML)
	nvidia.WithDeviceEventsSetWaitTimeoutForTest(t, time.Millisecond)

	specs, err := gpuspec.LoadSpecs()
	require.NoError(t, err)

	configs := gpuspec.KnownGPUConfigs(specs)

	for _, config := range configs {
		testName := fmt.Sprintf("arch=%s/mode=%s", config.Architecture, config.DeviceMode)
		t.Run(testName, func(t *testing.T) {
			archSpec := specs.Architectures.Architectures[config.Architecture]
			emittedMetrics, knownTagValues := collectMetricSamples(t, config, specs.Architectures, archSpec)
			validationOptions := gpuspec.ValidationOptions{
				WorkloadActive:  true,
				ConfigFeatures:  gpuspec.AllConfigFeatures(),
				WorkloadTagsets: gpuspec.AllWorkloadTagsets(specs.Tags),
			}
			if !config.CanRunWorkloads() {
				validationOptions.WorkloadActive = false
				validationOptions.WorkloadTagsets = nil
			}
			ValidateEmittedMetricsAgainstSpec(t, specs, config, emittedMetrics, knownTagValues, validationOptions)
		})
	}
}

// collectMetricSamples runs the GPU check with a capability-driven mock
// for the given architecture and device mode, then returns emitted metrics (without "gpu." prefix)
// and their tags.
func collectMetricSamples(t *testing.T, config gpuspec.GPUConfig, archSpecs *gpuspec.ArchitecturesSpec, archSpec gpuspec.ArchitectureSpec) (map[string][]gpuspec.MetricObservation, map[string]string) {
	t.Helper()

	collectionSetup := setupMockCheckForMetricCollection(t, config, archSpecs, archSpec)
	collectionSetup.runCollection()

	emitted := GetEmittedGPUMetrics(collectionSetup.mockSender)
	require.NotEmpty(t, emitted, "no metrics emitted for device mode %s", config.DeviceMode)
	return emitted, collectionSetup.knownTagValues
}

type metricCollectionSetup struct {
	mockSender     *mocksender.MockSender
	runCollection  func()
	knownTagValues map[string]string
	wmeta          workloadmetamock.Mock
	fakeTagger     taggermock.Mock
}

func seedContainersForPIDMapping(wmeta workloadmetamock.Mock, fakeTagger taggermock.Mock, pidToContainerID map[int]string) {
	for _, containerID := range pidToContainerID {
		wmeta.Set(&workloadmeta.Container{
			EntityID: workloadmeta.EntityID{
				Kind: workloadmeta.KindContainer,
				ID:   containerID,
			},
			Runtime: workloadmeta.ContainerRuntimeDocker,
		})
		fakeTagger.SetTags(
			taggertypes.NewEntityID(taggertypes.ContainerID, containerID),
			"spec-test",
			nil,
			nil,
			[]string{
				"kube_container_name:name-" + containerID,
			},
			nil,
		)
	}
}

func setupMockCheckForMetricCollection(t *testing.T, config gpuspec.GPUConfig, archSpecs *gpuspec.ArchitecturesSpec, archSpec gpuspec.ArchitectureSpec) metricCollectionSetup {
	t.Helper()
	opts := gpuspec.BuildMockOptionsForConfig(t, config, archSpecs, archSpec)

	senderManager := mocksender.CreateDefaultDemultiplexer(t)
	mockSender := mocksender.NewMockSenderWithSenderManager("gpu", senderManager)
	mockSender.SetupAcceptAll()

	fakeTagger := taggerfxmock.SetupFakeTagger(t)
	nvmltestutil.SetupMockNVML(t, opts...)

	wmeta := testutil.GetWorkloadMetaMock(t)
	SetupWorkloadmetaGPUs(t, wmeta, fakeTagger, config.DeviceMode, false)

	pidToContainerID := map[int]string{
		1:    "container-1",
		1234: "container-1234",
		5678: "container-5678",
	}
	seedContainersForPIDMapping(wmeta, fakeTagger, pidToContainerID)

	// This test asserts on the metrics of a single check run, so the device count must
	// not be held back by its fixed reporting cadence. The cadence itself is covered by
	// TestStrictIntervalMetricsEmitOnTheirOwnCadence.
	pkgconfigsetup.Datadog().SetInTest("gpu.static_metrics_reporting_interval", 0)
	t.Cleanup(func() {
		pkgconfigsetup.Datadog().SetInTest("gpu.static_metrics_reporting_interval", "15s")
	})

	// The MIG mock exposes a parent and its child together, but each mode is validated on its own:
	// exclude the other device so the check only collects the one the mode describes.
	var excludedUUIDs []string
	switch config.DeviceMode {
	case gpuspec.DeviceModeMIG:
		excludedUUIDs = []string{strings.ToLower(testutil.DefaultGpuUUID)}
	case gpuspec.DeviceModeMIGParent:
		excludedUUIDs = []string{strings.ToLower(testutil.MIGUUIDs[0])}
	}
	if len(excludedUUIDs) > 0 {
		pkgconfigsetup.Datadog().SetInTest("gpu.excluded_devices", excludedUUIDs)
		t.Cleanup(func() {
			pkgconfigsetup.Datadog().SetInTest("gpu.excluded_devices", []string{})
		})
	}

	check := newConfiguredGPUCheck(t, fakeTagger, wmeta, senderManager, pidToContainerID, nil)

	// process.core.usage/core.limit come from system-probe/eBPF collector. Provide deterministic
	// cache data for every device shape used by the mode.
	cacheDeviceUUIDs := []string{testutil.DefaultGpuUUID}
	if config.DeviceMode == gpuspec.DeviceModeMIG || config.DeviceMode == gpuspec.DeviceModeMIGParent {
		cacheDeviceUUIDs = append(cacheDeviceUUIDs, testutil.MIGUUIDs[0])
	}
	processMetrics := make([]model.ProcessStatsTuple, 0, len(cacheDeviceUUIDs))
	deviceMetrics := make([]model.DeviceStatsTuple, 0, len(cacheDeviceUUIDs))
	for _, uuid := range cacheDeviceUUIDs {
		// Workloads run on MIG devices, never on their parent: there are no processes on it.
		if config.CanRunWorkloads() {
			processMetrics = append(processMetrics, model.ProcessStatsTuple{
				Key: model.ProcessStatsKey{
					PID:        1234,
					DeviceUUID: uuid,
				},
				UtilizationMetrics: model.UtilizationMetrics{
					UsedCores: 42,
					Memory: model.MemoryMetrics{
						CurrentBytes: 100,
						MaxBytes:     200,
					},
					ActiveTimePct: 50,
				},
			})
		}
		deviceMetrics = append(deviceMetrics, model.DeviceStatsTuple{
			DeviceUUID: uuid,
			Metrics: model.DeviceUtilizationMetrics{
				ActiveTimePct: 50,
			},
		})
	}
	spCache := &nvidia.SystemProbeCache{}
	spCache.SetStatsForTest(&model.GPUStats{
		ProcessMetrics: processMetrics,
		DeviceMetrics:  deviceMetrics,
	})
	check.spCache = spCache
	prmCache := &nvidia.PRMCache{}
	check.prmCache = prmCache
	check.gpuConfig.Enabled = true
	check.gpuConfig.EnableEBPFProbes = true
	if config.Architecture == "blackwell" && config.DeviceMode == gpuspec.DeviceModePhysical {
		check.gpuConfig.PRMEndpointEnabled = true
		for _, uuid := range cacheDeviceUUIDs {
			for port := 1; port <= 2; port++ {
				prmCache.SetCountersForTest(uuid, port, testPRMCounters(uint64(port*100)))
				prmCache.SetTypedCountersForTest(uuid, port, prm.RecoveryCounterIDs, testRecoveryCounters())
			}
		}
	}

	runCollection := func() {
		// Some metrics require a second run to be collected, so we run it twice.
		// XID events are injected between runs, after collectors have registered devices.
		require.NoError(t, check.Run())
		if config.DeviceMode == gpuspec.DeviceModePhysical {
			require.NoError(t, check.deviceEvtGatherer.InjectEventsForTest(testutil.DefaultGpuUUID, []ddnvml.DeviceEventData{{
				DeviceUUID: testutil.DefaultGpuUUID,
				EventType:  nvml.EventTypeXidCriticalError,
				EventData:  31,
			}}))
		}

		mockSender.ResetCalls()
		require.NoError(t, check.Run())
	}

	// Known values are defined at the same place where the mock behavior/data is configured.
	knownTagValues := map[string]string{
		"gpu_vendor":         "nvidia",
		"gpu_driver_version": testutil.DefaultNvidiaDriverVersion,
		"type":               "31",
		"origin":             "hardware",
	}

	return metricCollectionSetup{
		mockSender:     mockSender,
		runCollection:  runCollection,
		knownTagValues: knownTagValues,
		wmeta:          wmeta,
		fakeTagger:     fakeTagger,
	}
}

func testRecoveryCounters() map[string]uint64 {
	return map[string]uint64{
		prm.CounterKey(prm.CounterIDTimeSinceLastRecovery):        10,
		prm.CounterKey(prm.CounterIDTimeBetweenLastTwoRecoveries): 2000,
	}
}

func testPRMCounters(seed uint64) map[string]uint64 {
	counters := make(map[string]uint64, len(prm.PLRCounterFields))
	for i, field := range prm.PLRCounterFields {
		counters[field] = seed + uint64(i)
	}
	return counters
}

// ---------------------------------------------------------------------------
// NVML release for GPU reset windows
//

type mockNodeLabels map[string]string

func (labels mockNodeLabels) GetNodeLabels(context.Context) (map[string]string, error) {
	return labels, nil
}

// newReleaseTestCheck builds a Check for the release-signal tests, with a
// recording fake for the system-probe lease push.
func newReleaseTestCheck(t *testing.T) (*Check, *[]model.NvmlState) {
	fakeTagger := taggerfxmock.SetupFakeTagger(t)
	wmeta := testutil.GetWorkloadMetaMock(t)
	checkGeneric := newCheck(fakeTagger, testutil.GetTelemetryMock(t), wmeta, nil)
	c, ok := checkGeneric.(*Check)
	require.True(t, ok)

	pushes := &[]model.NvmlState{}
	c.sysprobeNvmlState = func(state model.NvmlState, _ time.Duration) error {
		*pushes = append(*pushes, state)
		return nil
	}
	return c, pushes
}

// TestIsMigReconfigState pins the label semantics: only "pending" and
// "rebooting" mean a reconfiguration is in flight. "failed" is a TERMINAL
// state that stays on the node until the next reconfiguration attempt —
// treating it as in-flight would permanently pause GPU monitoring on that
// node.
func TestIsMigReconfigState(t *testing.T) {
	assert.True(t, isMigReconfigState("pending"))
	assert.True(t, isMigReconfigState("rebooting"))
	assert.False(t, isMigReconfigState("success"))
	assert.False(t, isMigReconfigState("failed"))
	assert.False(t, isMigReconfigState(""))
}

// TestShouldReleaseNVML covers the signal reader: only the real external
// signal (the node label) opens the window. The safenvml released state must
// NOT act as a signal of its own — it would be a one-way latch (released →
// reconfiguring forever → never re-acquire), which was caught live on the
// H200 test cluster: after the node label was cleared the agent stayed
// released indefinitely. With no signal the reader fails open (label read
// errors in a non-k8s test environment read as "not reconfiguring" — the
// fail-open decision).
func TestShouldReleaseNVML(t *testing.T) {
	c, _ := newReleaseTestCheck(t)

	t.Run("released_state_is_not_a_signal", func(t *testing.T) {
		// safenvml released state on (armed through the real release path;
		// in unit tests NVML was never inited, so the release is a no-op
		// shutdown), but no external signal → the window is closed: the check
		// must be able to observe the window closing and re-acquire
		// (ReacquireNVML happens in reacquireNVML)
		_ = ddnvml.ReleaseNVML()
		t.Cleanup(func() { ddnvml.ReacquireNVML() })
		assert.True(t, ddnvml.IsNVMLReleased())
		assert.False(t, c.shouldReleaseNVML())
	})

	t.Run("no_signals_fails_open", func(t *testing.T) {
		// released state off, label unreadable (no kubelet/DCA in tests) →
		// fail open
		ddnvml.ReacquireNVML()
		assert.False(t, c.shouldReleaseNVML())
	})
}

// TestNvmlReleaseCycle covers the release → re-acquire cycle at the check
// level: the release happens once while a signal is present (and the
// system-probe lease is renewed on every push), and the window closing
// (signal cleared) triggers the re-acquire and ends the system-probe lease.
func TestNvmlReleaseCycle(t *testing.T) {
	c, pushes := newReleaseTestCheck(t)

	// window open: the release path arms the released flag. (releaseNVML
	// shuts NVML down if inited; in unit tests NVML was never inited, so
	// ShutdownIfInited is a no-op.) In production the window is opened by the
	// label signal in Run; here it is driven directly — the label cannot be
	// set in a unit-test environment.
	require.False(t, ddnvml.IsNVMLReleased())
	c.releaseNVML()
	assert.True(t, ddnvml.IsNVMLReleased())

	// the Run skip branch renews the system-probe lease on every cycle while
	// the window is open
	require.NoError(t, c.pushNvmlStateToSysprobe(model.NvmlStateReleased))
	require.NoError(t, c.pushNvmlStateToSysprobe(model.NvmlStateReleased))
	assert.Equal(t, []model.NvmlState{model.NvmlStateReleased, model.NvmlStateReleased}, *pushes)

	// window closes: signals clear → the re-acquire ends the system-probe
	// lease too
	c.reacquireNVML(true)
	assert.False(t, ddnvml.IsNVMLReleased())
	assert.Equal(t, []model.NvmlState{model.NvmlStateReleased, model.NvmlStateReleased, model.NvmlStateAcquired}, *pushes, "the reacquire must end the system-probe lease")
}

// TestReacquireAcrossInstanceRecreation guards the instance-recreation path:
// autoconfig can rebuild the check instance in the middle of a window (config
// reload). The new instance has its own notifier and no instance-level
// release state, but the reacquire is driven by the global released state —
// so the fresh instance still observes and ends a release the old instance
// started, and its reacquire push ends the system-probe lease.
func TestReacquireAcrossInstanceRecreation(t *testing.T) {
	old, _ := newReleaseTestCheck(t)

	// old instance releases for the window
	old.releaseNVML()
	require.True(t, ddnvml.IsNVMLReleased())
	t.Cleanup(func() { ddnvml.ReacquireNVML() })

	// signals clear, then the instance is recreated mid-window: the fresh
	// instance must still see that NVML is released and end the window, and
	// end the system-probe lease with its own notifier
	fresh, freshPushes := newReleaseTestCheck(t)
	assert.True(t, ddnvml.IsNVMLReleased(), "the global released state must survive the instance recreation")

	fresh.reacquireNVML(false)
	assert.False(t, ddnvml.IsNVMLReleased())
	assert.Equal(t, []model.NvmlState{model.NvmlStateAcquired}, *freshPushes, "the fresh instance must end the system-probe lease")
}

// TestCancelEndsReleaseWindow guards the removal path: a check canceled while
// a release window is open (autoconfig removal, gpu.enabled off) has no Run()
// left to re-acquire — without ending the window in Cancel, the released flag
// would block every NVML user in this process silently, until an agent
// restart, and the system-probe lease would expire without the window ever
// being observed closed.
func TestCancelEndsReleaseWindow(t *testing.T) {
	c, pushes := newReleaseTestCheck(t)

	c.releaseNVML()
	require.True(t, ddnvml.IsNVMLReleased())
	t.Cleanup(func() { ddnvml.ReacquireNVML() })

	c.Cancel()
	assert.False(t, ddnvml.IsNVMLReleased(), "Cancel must end the release window: no Run() is coming")
	assert.Equal(t, []model.NvmlState{model.NvmlStateAcquired}, *pushes, "Cancel must end the system-probe lease too")
}

// Counts follow the physical inventory even while workloadmeta is catching up;
// MIG children are not extra physical GPUs.
func TestDeviceCountTelemetrySharingModes(t *testing.T) {
	nvmltestutil.SetupMockNVML(t, testutil.WithMockAllFunctions())
	store := testutil.GetWorkloadMetaMockWithDefaultGPUs(t)
	check := newConfiguredGPUCheck(t, taggerfxmock.SetupFakeTagger(t), store, mocksender.CreateDefaultDemultiplexer(t), nil, nil)
	require.NoError(t, check.deviceCache.Refresh())
	devices, err := check.deviceCache.AllPhysicalDevices()
	require.NoError(t, err)
	require.NotEmpty(t, devices)
	tm := check.telemetry.component.(telemetry.Mock)
	assertCounts := func(want map[workloadmeta.GPUSharingMode]float64) {
		t.Helper()
		metrics, err := tm.GetGaugeMetric(CheckName, "device_total")
		require.NoError(t, err)
		got := map[workloadmeta.GPUSharingMode]float64{}
		var total float64
		for _, metric := range metrics {
			require.Positive(t, metric.Value(), "stale label sets must be removed")
			require.Len(t, metric.Tags(), len(nvidia.DeviceTelemetryTagNames)+1)
			got[workloadmeta.GPUSharingMode(metric.Tags()["gpu_sharing_mode"])] += metric.Value()
			total += metric.Value()
		}
		for _, mode := range []workloadmeta.GPUSharingMode{
			workloadmeta.GPUSharingModeNone,
			workloadmeta.GPUSharingModeKAIFraction,
			workloadmeta.GPUSharingModeTimeSlicing,
			workloadmeta.GPUSharingModeMPS,
			workloadmeta.GPUSharingModeUnknown,
		} {
			assert.Equal(t, want[mode], got[mode], mode)
		}
		assert.Equal(t, float64(len(devices)), total)
	}
	for _, mode := range []workloadmeta.GPUSharingMode{
		workloadmeta.GPUSharingModeTimeSlicing, workloadmeta.GPUSharingModeMPS,
		workloadmeta.GPUSharingModeKAIFraction, workloadmeta.GPUSharingModeUnknown, "",
	} {
		store.Set(&workloadmeta.GPU{
			EntityID:    workloadmeta.EntityID{Kind: workloadmeta.KindGPU, ID: devices[0].GetDeviceInfo().UUID},
			SharingMode: mode,
		})
		store.Set(&workloadmeta.GPU{
			EntityID:      workloadmeta.EntityID{Kind: workloadmeta.KindGPU, ID: "MIG-child"},
			ParentGPUUUID: devices[0].GetDeviceInfo().UUID,
			SharingMode:   workloadmeta.GPUSharingModeTimeSlicing,
		})
		check.updateDeviceCountTelemetry(devices)
		want := map[workloadmeta.GPUSharingMode]float64{workloadmeta.GPUSharingModeNone: float64(len(devices) - 1)}
		if mode == "" {
			want[workloadmeta.GPUSharingModeNone]++
		} else {
			want[mode]++
		}
		assertCounts(want)
	}
	store.Unset(&workloadmeta.GPU{EntityID: workloadmeta.EntityID{Kind: workloadmeta.KindGPU, ID: devices[0].GetDeviceInfo().UUID}})
	check.updateDeviceCountTelemetry(devices)
	assertCounts(map[workloadmeta.GPUSharingMode]float64{workloadmeta.GPUSharingModeNone: float64(len(devices))})
	// Device attributes are part of the grouping key too: changing them must
	// replace the old label set without inflating the sum.
	devices[0].GetDeviceInfo().Name = "NVIDIA H200"
	check.updateDeviceCountTelemetry(devices)
	assertCounts(map[workloadmeta.GPUSharingMode]float64{workloadmeta.GPUSharingModeNone: float64(len(devices))})
	check.updateDeviceCountTelemetry(nil)
	_, err = tm.GetGaugeMetric(CheckName, "device_total")
	require.ErrorContains(t, err, "not found")
}

func TestMigGrReaderBackoff(t *testing.T) {
	now := time.Unix(1000, 0)
	errs := map[string]error{}
	calls := map[string]int{}
	read := newMigGrReader(func(uuid string) (float64, error) {
		calls[uuid]++
		return 42, errs[uuid]
	}, func() time.Time { return now })

	// The warm-up answer (baseline stored) never pauses
	errs["a"] = &sysprobeclient.StatusCodeError{StatusCode: http.StatusAccepted}
	_, err := read("a")
	require.Error(t, err)
	errs["a"] = nil
	v, err := read("a")
	require.NoError(t, err)
	require.Equal(t, 42.0, v)

	// An error about one device pauses that device only
	errs["b"] = &sysprobeclient.StatusCodeError{StatusCode: http.StatusNotFound}
	_, err = read("b")
	require.Error(t, err)
	_, err = read("b")
	require.Error(t, err)
	require.Equal(t, 1, calls["b"], "paused")
	_, err = read("a")
	require.NoError(t, err)

	// Any other error pauses every device, until the backoff expires
	errs["a"] = sysprobeclient.ErrNotStartedYet
	_, err = read("a")
	require.Error(t, err)
	errs["a"] = nil
	callsA := calls["a"]
	_, err = read("a")
	require.Error(t, err)
	require.Equal(t, callsA, calls["a"], "paused")

	// After the backoff, the first value of a device that had one before is discarded: system-probe kept its baseline
	// during the pause, so that value can cover the missed runs
	now = now.Add(migGrBackoff)
	errs["b"] = nil
	_, err = read("a")
	require.ErrorIs(t, err, errMigGrRebaselined)
	v, err = read("a")
	require.NoError(t, err)
	require.Equal(t, 42.0, v)
	// A value without having seen system-probe store its baseline is discarded: that baseline may be old
	_, err = read("b")
	require.ErrorIs(t, err, errMigGrRebaselined)
	_, err = read("b")
	require.NoError(t, err)

	// A device that only got the warm-up answer has a baseline in system-probe: discard its first value after a failure
	errs["c"] = &sysprobeclient.StatusCodeError{StatusCode: http.StatusAccepted}
	_, err = read("c")
	require.Error(t, err)
	errs["c"] = sysprobeclient.ErrNotStartedYet
	_, err = read("c")
	require.Error(t, err)
	now = now.Add(migGrBackoff)
	errs["c"] = nil
	_, err = read("c")
	require.ErrorIs(t, err, errMigGrRebaselined)
	v, err = read("c")
	require.NoError(t, err)
	require.Equal(t, 42.0, v)

	// A request too close to the previous one (429) or an NVML release window (425) does not pause; system-probe
	// failing (503) pauses every device
	errs["d"] = &sysprobeclient.StatusCodeError{StatusCode: http.StatusTooManyRequests}
	_, err = read("d")
	require.Error(t, err)
	errs["d"] = &sysprobeclient.StatusCodeError{StatusCode: http.StatusTooEarly}
	_, err = read("d")
	require.Error(t, err)
	require.Equal(t, 2, calls["d"], "not paused")
	errs["d"] = &sysprobeclient.StatusCodeError{StatusCode: http.StatusServiceUnavailable}
	_, err = read("d")
	require.Error(t, err)
	callsC := calls["c"]
	_, err = read("c")
	require.Error(t, err)
	require.Equal(t, callsC, calls["c"], "paused")
}
