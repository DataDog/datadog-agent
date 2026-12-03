// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && nvml && test

package gpu

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/integration"
	taggerfxmock "github.com/DataDog/datadog-agent/comp/core/tagger/fx-mock"
	taggermock "github.com/DataDog/datadog-agent/comp/core/tagger/mock"
	taggertypes "github.com/DataDog/datadog-agent/comp/core/tagger/types"
	"github.com/DataDog/datadog-agent/pkg/aggregator/mocksender"
	gpuspec "github.com/DataDog/datadog-agent/pkg/collector/corechecks/gpu/spec"
	gpuconfig "github.com/DataDog/datadog-agent/pkg/gpu/config"
	"github.com/DataDog/datadog-agent/pkg/gpu/testutil"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

const gdsTestGPUUUID = "GPU-b9d836e2-27b9-2749-e00e-794cd8c80451"

// gdsProcRoot returns a procfs root holding the given stats fixture from gds/testdata.
func gdsProcRoot(t *testing.T, fixture string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("gds", "testdata", fixture))
	require.NoError(t, err)
	root := t.TempDir()
	dir := filepath.Join(root, "driver", "nvidia-fs")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "stats"), data, 0o444))
	return root
}

func newGDSTestSender(t *testing.T) *mocksender.MockSender {
	snd := mocksender.NewMockSender(t, "gds-test")
	snd.SetupAcceptAll()
	return snd
}

func assertNoGDSMetrics(t *testing.T, snd *mocksender.MockSender) {
	t.Helper()
	for _, call := range snd.Calls {
		if len(call.Arguments) > 0 {
			if name, ok := call.Arguments.Get(0).(string); ok {
				assert.NotContains(t, name, "gpu.gds.", "unexpected GDS metric")
			}
		}
	}
}

// Driver 2.30 on a GB200 node, default module parameters: errors and
// pinning counters are emitted, read/write counters are not.
func TestGDSMetricsShortForm(t *testing.T) {
	c := &Check{procRoot: gdsProcRoot(t, "v2.30-short-idle.txt")}
	snd := newGDSTestSender(t)

	c.emitGDSMetrics(snd)

	snd.AssertMetric(t, "Gauge", "gpu.gds.driver.info", 1, "", []string{
		"gds_version:1.19.1.25", "nvfs_driver_version:2.30.2", "nvfs_stats_version:4.0",
		"rw_stats_enabled:false", "peer_stats_enabled:false",
	})
	snd.AssertMetric(t, "MonotonicCount", "gpu.gds.read.errors", 0, "", nil)
	snd.AssertMetric(t, "MonotonicCount", "gpu.gds.write.page_cache.eio", 0, "", nil)
	snd.AssertMetric(t, "MonotonicCount", "gpu.gds.bar1.callbacks", 0, "", nil)
	snd.AssertMetric(t, "MonotonicCount", "gpu.gds.dma.errors", 0, "", []string{"gds_error_type:dma_ref"})
	snd.AssertMetric(t, "Gauge", "gpu.gds.bar1.active_maps", 0, "", nil)
	snd.AssertMetric(t, "Gauge", "gpu.gds.shadow_buffer.memory", 0, "", nil)
	snd.AssertMetric(t, "Gauge", "gpu.gds.processes.active", 0, "", nil)

	for _, metric := range []string{"gpu.gds.read.count", "gpu.gds.read.bytes", "gpu.gds.batch.count"} {
		snd.AssertNotCalled(t, "MonotonicCount", metric, mock.Anything, mock.Anything, mock.Anything)
	}
	// The Ops line is printed but frozen at 0 without rw_stats_enabled.
	snd.AssertNotCalled(t, "Gauge", "gpu.gds.ops.in_flight", mock.Anything, mock.Anything, mock.Anything)
	snd.AssertNotCalled(t, "Gauge", "gpu.gds.memory.registered", mock.Anything, mock.Anything, mock.Anything)
}

// Driver 2.31 during GDS reads in nvidia-fs mode, rw and peer stats enabled.
func TestGDSMetricsLongFormActive(t *testing.T) {
	deviceTags := []string{"gpu_uuid:" + strings.ToLower(gdsTestGPUUUID), "gpu_device:nvidia_l4"}
	c := &Check{
		procRoot: gdsProcRoot(t, "v2.31-long-active.txt"),
		tagger:   gdsFakeTagger(t, deviceTags),
	}
	snd := newGDSTestSender(t)

	c.emitGDSMetrics(snd)

	snd.AssertMetric(t, "Gauge", "gpu.gds.driver.info", 1, "", []string{"rw_stats_enabled:true", "peer_stats_enabled:true"})
	snd.AssertMetric(t, "MonotonicCount", "gpu.gds.read.count", 654694, "", nil)
	snd.AssertMetric(t, "MonotonicCount", "gpu.gds.read.ok", 654692, "", nil)
	snd.AssertMetric(t, "MonotonicCount", "gpu.gds.read.bytes", 654692*bytesPerMiB, "", nil)
	snd.AssertMetric(t, "MonotonicCount", "gpu.gds.write.io_state_errors", 4, "", nil)
	snd.AssertMetric(t, "MonotonicCount", "gpu.gds.sparse_read.holes", 654692, "", nil)
	snd.AssertMetric(t, "MonotonicCount", "gpu.gds.bar1.map.count", 8, "", nil)
	snd.AssertMetric(t, "MonotonicCount", "gpu.gds.bar1.unmap.count", 4, "", nil)
	snd.AssertMetric(t, "MonotonicCount", "gpu.gds.batch.count", 0, "", nil)
	snd.AssertMetric(t, "Gauge", "gpu.gds.ops.in_flight", 2, "", []string{"gds_op:read"})
	snd.AssertMetric(t, "Gauge", "gpu.gds.ops.in_flight", 0, "", []string{"gds_op:batch"})
	snd.AssertMetric(t, "Gauge", "gpu.gds.bar1.active_maps", 4, "", nil)
	snd.AssertMetric(t, "Gauge", "gpu.gds.shadow_buffer.memory", 4*bytesPerMiB, "", nil)
	snd.AssertMetric(t, "Gauge", "gpu.gds.processes.active", 1, "", nil)

	// Per-GPU series use the tagger's device tags.
	snd.AssertMetric(t, "Gauge", "gpu.gds.memory.registered", 4*bytesPerMiB, "", deviceTags)
	snd.AssertMetric(t, "Gauge", "gpu.gds.memory.bounce_buffer", 0, "", deviceTags)
	snd.AssertMetric(t, "Gauge", "gpu.gds.memory.max_pinned", 4*bytesPerMiB, "", deviceTags)
	snd.AssertMetric(t, "Gauge", "gpu.gds.cross_root_port.ratio", 1, "", deviceTags)

	// The driver's sticky bandwidth and average latencies are deliberately not emitted.
	for _, call := range snd.Calls {
		if len(call.Arguments) == 0 {
			continue
		}
		if name, ok := call.Arguments.Get(0).(string); ok {
			assert.NotContains(t, name, "bandwidth")
			assert.NotContains(t, name, "latency")
		}
	}
}

func TestGDSMetricsDropsUnderflowedInFlight(t *testing.T) {
	c := &Check{procRoot: gdsProcRoot(t, "batchio-underflow.txt")}
	snd := newGDSTestSender(t)

	c.emitGDSMetrics(snd)

	snd.AssertNotCalled(t, "Gauge", "gpu.gds.ops.in_flight", mock.Anything, mock.Anything, []string{"gds_op:batch"})
	snd.AssertMetric(t, "Gauge", "gpu.gds.ops.in_flight", 0, "", []string{"gds_op:read"})
	snd.AssertMetric(t, "MonotonicCount", "gpu.gds.batch.count", 3, "", nil)
}

// Per-GPU series carry the device tagset, which only the tagger provides: a GPU
// the tagger does not know yet is skipped, and reported once it is known.
func TestGDSMetricsPerGPUWaitsForTagger(t *testing.T) {
	procRoot := gdsProcRoot(t, "v2.31-long-active.txt")

	unknown := &Check{procRoot: procRoot, tagger: gdsFakeTaggerFor(t, nil)}
	snd := newGDSTestSender(t)
	unknown.emitGDSMetrics(snd)
	snd.AssertNotCalled(t, "Gauge", "gpu.gds.memory.registered", mock.Anything, mock.Anything, mock.Anything)
	snd.AssertNotCalled(t, "Gauge", "gpu.gds.cross_root_port.ratio", mock.Anything, mock.Anything, mock.Anything)
	snd.AssertMetric(t, "MonotonicCount", "gpu.gds.read.count", 654694, "", nil)

	deviceTags := []string{"gpu_uuid:" + strings.ToLower(gdsTestGPUUUID), "gpu_device:nvidia_l4"}
	known := &Check{procRoot: procRoot, tagger: gdsFakeTagger(t, deviceTags)}
	snd = newGDSTestSender(t)
	known.emitGDSMetrics(snd)
	snd.AssertMetric(t, "Gauge", "gpu.gds.memory.registered", 4*bytesPerMiB, "", deviceTags)
}

func TestGDSMetricsOldSpelling(t *testing.T) {
	firstGPU := []string{"gpu_uuid:gpu-aabbccdd-0011-2233-4455-66778899aabb"}
	secondGPU := []string{"gpu_uuid:gpu-11223344-5566-7788-99aa-bbccddeeff00"}
	c := &Check{
		procRoot: gdsProcRoot(t, "old-format.txt"),
		tagger: gdsFakeTaggerFor(t, map[string][]string{
			"GPU-aabbccdd-0011-2233-4455-66778899aabb": firstGPU,
			"GPU-11223344-5566-7788-99aa-bbccddeeff00": secondGPU,
		}),
	}
	snd := newGDSTestSender(t)

	c.emitGDSMetrics(snd)

	snd.AssertMetric(t, "MonotonicCount", "gpu.gds.read.bytes", 20*bytesPerMiB, "", nil)
	snd.AssertMetric(t, "MonotonicCount", "gpu.gds.write.bytes", 6*bytesPerMiB, "", nil)
	snd.AssertMetric(t, "Gauge", "gpu.gds.memory.registered", 8*bytesPerMiB, "", firstGPU)
	snd.AssertMetric(t, "Gauge", "gpu.gds.memory.max_pinned", 16*bytesPerMiB, "", firstGPU)
	snd.AssertMetric(t, "Gauge", "gpu.gds.memory.registered", 5*bytesPerMiB, "", secondGPU)
	snd.AssertMetric(t, "Gauge", "gpu.gds.memory.bounce_buffer", 1*bytesPerMiB, "", secondGPU)
	snd.AssertMetric(t, "Gauge", "gpu.gds.shadow_buffer.memory", 3*bytesPerMiB, "", nil)
	// No "IO stats" header: rw stats inferred from the request count, peer
	// stats from the GPU lines, which have no cross_root_port(%).
	snd.AssertMetric(t, "Gauge", "gpu.gds.driver.info", 1, "", []string{"nvfs_driver_version:2.7.47", "rw_stats_enabled:true", "peer_stats_enabled:false"})
}

// Every counter has a distinct value, so a mapping to the wrong metric or tag fails.
func TestGDSMetricsCounterMapping(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "driver", "nvidia-fs")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "stats"), []byte(`GDS Version: 1.20.0.109
NVFS statistics(ver: 4.0)
NVFS Driver(version: 2.31.5)
IO stats: Enabled, peer IO stats: Enabled
Active Shadow-Buffer (MiB): 40
Active Process: 41
Batches				: n=33 ok=34 err=35 Avg-Submit-Latency(usec)=99
Reads				: n=27 ok=28 err=1 readMiB=29 io_state_err=2
Reads				: Bandwidth(MiB/s)=99 Avg-Latency(usec)=99
Sparse Reads		        : n=8 io=9 holes=10 pages=11
Writes				: n=30 ok=31 err=3 writeMiB=32 io_state_err=4 pg-cache=5 pg-cache-fail=6 pg-cache-eio=7
Writes				: Bandwidth(MiB/s)=99 Avg-Latency(usec)=99
Mmap				: n=12 ok=13 err=14 munmap=15
Bar1-map			: n=16 ok=17 err=18 free=19 callbacks=20 active=21 delay-frees=22
Error				: cpu-gpu-pages=23 sg-ext=24 dma-map=25 dma-ref=26
Ops				: Read=36 Write=37 BatchIO=38
GPU 0000:31:00.0  uuid:b9d836e2-27b9-2749-e00e-794cd8c80451 : Registered_MiB=42 Cache_MiB=43 max_pinned_MiB=44 cross_root_port(%)=45
`), 0o444))
	gpuTags := []string{"gpu_uuid:" + strings.ToLower(gdsTestGPUUUID)}
	c := &Check{procRoot: root, tagger: gdsFakeTagger(t, gpuTags)}
	snd := newGDSTestSender(t)

	c.emitGDSMetrics(snd)

	counts := map[string]float64{
		"read.errors": 1, "read.io_state_errors": 2, "write.errors": 3, "write.io_state_errors": 4,
		"write.page_cache.hits": 5, "write.page_cache.failures": 6, "write.page_cache.eio": 7,
		"sparse_read.count": 8, "sparse_read.io": 9, "sparse_read.holes": 10, "sparse_read.pages": 11,
		"mmap.count": 12, "mmap.ok": 13, "mmap.errors": 14, "munmap.count": 15,
		"bar1.map.count": 16, "bar1.map.ok": 17, "bar1.map.errors": 18, "bar1.unmap.count": 19,
		"bar1.callbacks": 20, "bar1.delayed_frees": 22,
		"read.count": 27, "read.ok": 28, "read.bytes": 29 * bytesPerMiB,
		"write.count": 30, "write.ok": 31, "write.bytes": 32 * bytesPerMiB,
		"batch.count": 33, "batch.ok": 34, "batch.errors": 35,
	}
	for metric, value := range counts {
		snd.AssertMetricOnce(t, "MonotonicCount", "gpu.gds."+metric, value, "", nil)
	}
	for errorType, value := range map[string]float64{"cpu_gpu_pages": 23, "sg_ext": 24, "dma_map": 25, "dma_ref": 26} {
		snd.AssertMetric(t, "MonotonicCount", "gpu.gds.dma.errors", value, "", []string{"gds_error_type:" + errorType})
	}
	for op, value := range map[string]float64{"read": 36, "write": 37, "batch": 38} {
		snd.AssertMetric(t, "Gauge", "gpu.gds.ops.in_flight", value, "", []string{"gds_op:" + op})
	}
	snd.AssertMetricOnce(t, "Gauge", "gpu.gds.bar1.active_maps", 21, "", nil)
	snd.AssertMetricOnce(t, "Gauge", "gpu.gds.shadow_buffer.memory", 40*bytesPerMiB, "", nil)
	snd.AssertMetricOnce(t, "Gauge", "gpu.gds.processes.active", 41, "", nil)
	snd.AssertMetricOnce(t, "Gauge", "gpu.gds.memory.registered", 42*bytesPerMiB, "", gpuTags)
	snd.AssertMetricOnce(t, "Gauge", "gpu.gds.memory.bounce_buffer", 43*bytesPerMiB, "", gpuTags)
	snd.AssertMetricOnce(t, "Gauge", "gpu.gds.memory.max_pinned", 44*bytesPerMiB, "", gpuTags)
	snd.AssertMetricOnce(t, "Gauge", "gpu.gds.cross_root_port.ratio", 0.45, "", gpuTags)
}

// A cross-root-port percentage above 100 (racy driver read) is dropped.
func TestGDSMetricsDropsCrossRootPortAbove100(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("gds", "testdata", "v2.31-long-active.txt"))
	require.NoError(t, err)
	root := t.TempDir()
	dir := filepath.Join(root, "driver", "nvidia-fs")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	content := strings.Replace(string(data), "cross_root_port(%)=100", "cross_root_port(%)=101", 1)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "stats"), []byte(content), 0o444))
	c := &Check{procRoot: root, tagger: gdsFakeTagger(t, []string{"gpu_uuid:" + strings.ToLower(gdsTestGPUUUID)})}
	snd := newGDSTestSender(t)

	c.emitGDSMetrics(snd)

	snd.AssertNotCalled(t, "Gauge", "gpu.gds.cross_root_port.ratio", mock.Anything, mock.Anything, mock.Anything)
	snd.AssertMetric(t, "Gauge", "gpu.gds.memory.registered", 4*bytesPerMiB, "", nil)
}

// captureGDSWarnings records the GDS warnings logged during the test.
func captureGDSWarnings(t *testing.T) *[]string {
	t.Helper()
	var warnings []string
	previousWarnf, previousLimit := gdsWarnf, gdsLogLimit
	gdsWarnf = func(format string, params ...interface{}) error {
		warnings = append(warnings, fmt.Sprintf(format, params...))
		return nil
	}
	gdsLogLimit = log.NewLogLimit(5, 10*time.Minute)
	t.Cleanup(func() { gdsWarnf, gdsLogLimit = previousWarnf, previousLimit })
	return &warnings
}

// Without nvidia-fs, nothing is emitted and nothing fails.
func TestGDSMetricsMissingDriverIsSilent(t *testing.T) {
	warnings := captureGDSWarnings(t)
	c := &Check{procRoot: t.TempDir()}
	snd := newGDSTestSender(t)

	c.emitGDSMetrics(snd)

	assertNoGDSMetrics(t, snd)
	assert.Empty(t, *warnings, "a host without nvidia-fs must not log anything")
}

func TestGDSMetricsUnreadableStats(t *testing.T) {
	root := t.TempDir()
	// A directory where the stats file should be: opening works, reading fails.
	require.NoError(t, os.MkdirAll(filepath.Join(root, "driver", "nvidia-fs", "stats"), 0o755))
	warnings := captureGDSWarnings(t)
	c := &Check{procRoot: root}
	snd := newGDSTestSender(t)

	c.emitGDSMetrics(snd)

	assertNoGDSMetrics(t, snd)
	require.Len(t, *warnings, 1, "an unreadable stats file is reported")
	assert.Contains(t, (*warnings)[0], "unable to read GPUDirect Storage driver stats")
}

func TestGDSMetricsDisabledCollector(t *testing.T) {
	c := &Check{
		procRoot:  gdsProcRoot(t, "v2.31-long-active.txt"),
		gpuConfig: &gpuconfig.Config{DisabledCollectors: []string{"gds"}},
	}
	snd := newGDSTestSender(t)

	c.emitGDSMetrics(snd)

	assertNoGDSMetrics(t, snd)
}

// GDS needs no NVML: when NVML is unavailable and the device cache refresh
// fails, the driver stats are still collected.
func TestGDSMetricsCollectedWhenNVMLUnavailable(t *testing.T) {
	withoutNVML(t)
	senderManager := mocksender.CreateDefaultDemultiplexer(t)
	checkGeneric := newCheck(taggerfxmock.SetupFakeTagger(t), testutil.GetTelemetryMock(t), testutil.GetWorkloadMetaMock(t), nil)
	check, ok := checkGeneric.(*Check)
	require.True(t, ok)
	WithGPUConfigEnabled(t)
	check.containerProvider = newMockContainerProvider(t, map[int]string{})
	check.sysRoot = t.TempDir() // no PCI inventory: not an AMD or TPU host
	check.procRoot = gdsProcRoot(t, "v2.30-short-idle.txt")
	require.NoError(t, check.Configure(senderManager, integration.FakeConfigHash, []byte{}, []byte{}, "test", "provider"))
	t.Cleanup(func() { check.Cancel() })
	require.False(t, check.skipNVML)
	snd := mocksender.NewMockSenderWithSenderManager(check.ID(), senderManager)
	snd.SetupAcceptAll()

	err := check.Run()
	require.ErrorContains(t, err, "failed to refresh device cache", "NVML is unavailable")

	snd.AssertMetric(t, "Gauge", "gpu.gds.driver.info", 1, "", []string{"nvfs_driver_version:2.30.2"})
	snd.AssertMetric(t, "MonotonicCount", "gpu.gds.read.errors", 0, "", nil)
	snd.AssertNumberOfCalls(t, "Commit", 1)
}

// On an AMD-only host there is no nvidia-fs: the check returns before
// collecting anything, GDS included, and commits nothing.
func TestGDSMetricsNotCollectedOnAMDOnlyHost(t *testing.T) {
	withoutNVML(t)
	senderManager := mocksender.CreateDefaultDemultiplexer(t)
	checkGeneric := newCheck(taggerfxmock.SetupFakeTagger(t), testutil.GetTelemetryMock(t), testutil.GetWorkloadMetaMock(t), nil)
	check, ok := checkGeneric.(*Check)
	require.True(t, ok)
	applyAMDTestSettings(t, nil)
	check.containerProvider = newMockContainerProvider(t, map[int]string{})
	check.sysRoot = fakeAMDHost(t)
	check.procRoot = gdsProcRoot(t, "v2.30-short-idle.txt")
	require.NoError(t, check.Configure(senderManager, integration.FakeConfigHash, []byte{}, []byte{}, "test", "provider"))
	t.Cleanup(func() { check.Cancel() })
	snd := mocksender.NewMockSenderWithSenderManager(check.ID(), senderManager)
	snd.SetupAcceptAll()

	require.NoError(t, check.Run())

	assertNoGDSMetrics(t, snd)
	snd.AssertNotCalled(t, "Commit")
}

func TestGDSMetricsSkipExcludedDevices(t *testing.T) {
	c := &Check{
		procRoot: gdsProcRoot(t, "v2.31-long-active.txt"),
		// gpu.excluded_devices entries are stored lowercased.
		excludedDeviceUUIDs: map[string]struct{}{strings.ToLower(gdsTestGPUUUID): {}},
	}
	snd := newGDSTestSender(t)

	c.emitGDSMetrics(snd)

	snd.AssertNotCalled(t, "Gauge", "gpu.gds.memory.registered", mock.Anything, mock.Anything, mock.Anything)
	snd.AssertNotCalled(t, "Gauge", "gpu.gds.cross_root_port.ratio", mock.Anything, mock.Anything, mock.Anything)
	// Host-level totals are still reported.
	snd.AssertMetric(t, "MonotonicCount", "gpu.gds.read.count", 654694, "", nil)
}

func TestGDSReadErrorsAreCounted(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "driver", "nvidia-fs", "stats"), 0o755))
	tm := testutil.GetTelemetryMock(t)
	c := &Check{procRoot: root, telemetry: newCheckTelemetry(tm)}

	c.emitGDSMetrics(newGDSTestSender(t))

	metrics, err := tm.GetCountMetric(CheckName, "gds_read_errors")
	require.NoError(t, err)
	require.Len(t, metrics, 1)
	assert.Equal(t, float64(1), metrics[0].Value())
	assert.Equal(t, map[string]string{"reason": "read"}, metrics[0].Tags())
}

// Every GDS metric the check can emit is declared in the GPU spec, with the
// same type, the device tagset for the per-GPU metrics only, and tags that
// tags.yaml declares and accepts. And every gds.* spec entry is emitted.
func TestGDSMetricsFollowSpec(t *testing.T) {
	specs, err := gpuspec.LoadSpecs()
	require.NoError(t, err)

	deviceTags := []string{"gpu_uuid:" + strings.ToLower(gdsTestGPUUUID), "gpu_device:nvidia_l4", "gpu_vendor:nvidia"}
	specTypes := map[string]string{"Gauge": "gauge", "MonotonicCount": "count"}
	emitted := map[string]bool{}
	for _, fixture := range []string{"v2.30-short-idle.txt", "v2.31-long-active.txt", "batchio-underflow.txt", "old-format.txt"} {
		c := &Check{procRoot: gdsProcRoot(t, fixture), tagger: gdsFakeTagger(t, deviceTags)}
		snd := newGDSTestSender(t)
		c.emitGDSMetrics(snd)

		for _, call := range snd.Calls {
			if len(call.Arguments) < 4 {
				continue
			}
			prefixed, ok := call.Arguments.Get(0).(string)
			if !ok || !strings.HasPrefix(prefixed, "gpu.gds.") {
				continue
			}
			name := strings.TrimPrefix(prefixed, "gpu.")
			emitted[name] = true

			metricSpec, ok := specs.Metrics.Metrics[name]
			if !assert.Truef(t, ok, "metric %s is not declared in spec/gpu_metrics.yaml", name) {
				continue
			}
			assert.Truef(t, metricSpec.Optional, "metric %s must be optional: only hosts with nvidia-fs report it", name)
			require.NotNil(t, metricSpec.Metadata, name)
			assert.Equalf(t, specTypes[call.Method], metricSpec.Metadata.MetricType, "metric %s type", name)

			tags, _ := call.Arguments.Get(3).([]string)
			hasDeviceTags := slices.ContainsFunc(tags, func(tag string) bool { return strings.HasPrefix(tag, "gpu_uuid:") })
			assert.Equalf(t, slices.Contains(metricSpec.Tagsets, "device"), hasDeviceTags, "metric %s device tags", name)

			if metricSpec.Validator != nil {
				value, _ := call.Arguments.Get(1).(float64)
				assert.NoErrorf(t, metricSpec.Validator.ValidateStaticValue(value), "metric %s value", name)
			}

			expectedTags, _, err := gpuspec.ExpectedTagsForMetric(specs.Tags, metricSpec)
			require.NoError(t, err, name)
			observed := gpuspec.TagsToKeyValues(tags)
			for tagName, tagSpec := range expectedTags {
				// Device tags come from the tagger; the GDS code owns the others.
				if tagSpec.Optional || (slices.Contains(metricSpec.Tagsets, "device") && !slices.Contains(metricSpec.CustomTags, tagName)) {
					continue
				}
				assert.Containsf(t, observed, tagName, "metric %s misses required tag %s", name, tagName)
			}
			for tagName, values := range observed {
				tagSpec, ok := expectedTags[tagName]
				if !assert.Truef(t, ok, "metric %s has undeclared tag %s", name, tagName) {
					continue
				}
				for _, value := range values {
					if tagSpec.Regex != nil {
						assert.Regexpf(t, tagSpec.Regex, value, "metric %s tag %s", name, tagName)
					}
				}
			}
		}
	}
	require.NotEmpty(t, emitted)
	for name := range specs.Metrics.Metrics {
		if strings.HasPrefix(name, "gds.") {
			assert.Truef(t, emitted[name], "spec metric %s is never emitted", name)
		}
	}
}

// gdsFakeTagger returns a tagger that knows the test GPU with the given tags.
func gdsFakeTagger(t *testing.T, tags []string) taggermock.Mock {
	return gdsFakeTaggerFor(t, map[string][]string{gdsTestGPUUUID: tags})
}

// gdsFakeTaggerFor returns a tagger that knows the given GPUs (NVML UUIDs).
func gdsFakeTaggerFor(t *testing.T, gpuTags map[string][]string) taggermock.Mock {
	fakeTagger := taggerfxmock.SetupFakeTagger(t)
	for uuid, tags := range gpuTags {
		fakeTagger.SetTags(taggertypes.NewEntityID(taggertypes.GPU, uuid), "test", tags, nil, nil, nil)
	}
	return fakeTagger
}
