// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && nvml && test

package trainium

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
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
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	workloadmetamock "github.com/DataDog/datadog-agent/comp/core/workloadmeta/mock"
	"github.com/DataDog/datadog-agent/pkg/aggregator/mocksender"
	"github.com/DataDog/datadog-agent/pkg/collector/check"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/gpu"
	gpuspec "github.com/DataDog/datadog-agent/pkg/collector/corechecks/gpu/spec"
	pkgconfigsetup "github.com/DataDog/datadog-agent/pkg/config/setup"
	"github.com/DataDog/datadog-agent/pkg/gpu/testutil"
	trainiumdevice "github.com/DataDog/datadog-agent/pkg/gpu/trainium"
	"github.com/DataDog/datadog-agent/pkg/gpu/trainium/datastore"
	sysprobeclient "github.com/DataDog/datadog-agent/pkg/system-probe/api/client"
)

// The serial numbers, file layouts and values below were read from the sysfs files of
// the Neuron driver 2.32.6.0 (/sys/class/neuron_device, /sys/module/neuron and the PCI
// devices) on a trn2.48xlarge (Trainium2) and an inf2.xlarge (Inferentia2) instance,
// copied from the hosts while idle and while running Neuron workloads.
const (
	trn2Serial = "a0f8efb5f2b98020"
	trn2UUID   = "neuron-" + trn2Serial
	inf2Serial = "4672f0aec107dbe6"
	inf2UUID   = "neuron-" + inf2Serial
)

// fakeDevice describes one Neuron device of a fake sysfs tree.
type fakeDevice struct {
	index       int
	serial      string
	name        string
	pciDevice   string
	busyPS      []uint64 // busyPS is nc_time_in_use/total of each physical core
	flops       []uint64 // flops is flop_count/total of each physical core, zeros when nil
	memTotal    []uint64 // memTotal is device_mem/total of each physical core
	power       string   // power is the content of stats/hardware/power/utilization_raw
	heartbeat   string   // heartbeat is health_status/healthcheck_heartbeat, "" for none (v2 arch)
	ecc         map[string]string
	temperature string // temperature is the content of stats/hardware/temperature, "" for none (v2 arch)
	health      *string
}

// fakeHost is a sysfs root with Neuron devices.
type fakeHost struct {
	t    *testing.T
	root string
}

func newFakeHost(t *testing.T, driver string) *fakeHost {
	h := &fakeHost{t: t, root: t.TempDir()}
	h.write(filepath.Join("module", "neuron", "version"), driver)
	// Amazon PCI functions that are not Neuron devices, present on every instance.
	h.addPCI("0000:01:00.0", "0x0200")
	h.addPCI("0000:47:00.0", "0xec20")
	// Directories and files next to the devices, which are not devices.
	h.write(filepath.Join("class", "neuron_device", "neuron_soc", "hbm_capacity"), "24")
	h.write(filepath.Join("class", "neuron_device", "platform", "family"), "trn2")
	h.write(filepath.Join("class", "neuron_device", "current_perf_profile"), "0")
	return h
}

func (h *fakeHost) write(rel, content string) {
	h.t.Helper()
	path := filepath.Join(h.root, rel)
	require.NoError(h.t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(h.t, os.WriteFile(path, []byte(content+"\n"), 0o644))
}

func (h *fakeHost) addPCI(address, device string) {
	h.write(filepath.Join("bus", "pci", "devices", address, "vendor"), "0x1d0f")
	h.write(filepath.Join("bus", "pci", "devices", address, "device"), device)
}

func (h *fakeHost) addDevice(d fakeDevice) {
	h.addPCI(fmt.Sprintf("0000:%02x:00.0", 0x80+d.index), d.pciDevice)
	h.setDevice(d)
}

// setDevice writes (or rewrites) the files of a device.
func (h *fakeHost) setDevice(d fakeDevice) {
	dev := filepath.Join("class", "neuron_device", "neuron"+strconv.Itoa(d.index))
	h.write(filepath.Join(dev, "info", "serial_number"), d.serial)
	h.write(filepath.Join(dev, "info", "architecture", "device_name"), d.name)
	h.write(filepath.Join(dev, "info", "architecture", "arch_type"), "NDv3")
	for core, busy := range d.busyPS {
		stats := filepath.Join(dev, "neuron_core"+strconv.Itoa(core), "stats")
		h.write(filepath.Join(stats, "application", "other_info", "nc_time_in_use", "total"), strconv.FormatUint(busy, 10))
		h.write(filepath.Join(stats, "memory_usage", "device_mem", "total"), strconv.FormatUint(d.memTotal[core], 10))
		var flops uint64
		if d.flops != nil {
			flops = d.flops[core]
		}
		h.write(filepath.Join(stats, "application", "other_info", "flop_count", "total"), strconv.FormatUint(flops, 10))
	}
	if d.power != "" {
		h.write(filepath.Join(dev, "stats", "hardware", "power", "utilization_raw"), d.power)
	}
	if d.heartbeat != "" {
		h.write(filepath.Join(dev, "health_status", "healthcheck_heartbeat"), d.heartbeat)
	}
	for file, value := range d.ecc {
		h.write(filepath.Join(dev, "stats", "hardware", file), value)
	}
	if d.temperature != "" {
		h.write(filepath.Join(dev, "stats", "hardware", "temperature"), d.temperature)
	}
	if d.health != nil {
		h.write(filepath.Join(dev, "health_status", "unhealthy_components"), *d.health)
	}
}

var zeroECC = map[string]string{"mem_ecc_corrected": "0", "mem_ecc_uncorrected": "0", "sram_ecc_corrected": "0", "sram_ecc_uncorrected": "2"}

// trn2Idle is neuron0 of the trn2.48xlarge capture with no workload.
func trn2Idle() fakeDevice {
	return fakeDevice{
		index: 0, serial: trn2Serial, name: "Trainium2", pciDevice: "0x7364",
		busyPS:      make([]uint64, 8),
		memTotal:    []uint64{4096, 4096, 4096, 4096, 4096, 4096, 4096, 4096},
		ecc:         zeroECC,
		temperature: "2\n5",
		health:      new(string),
		power:       "die,util_bips,counter\n0,0,18524\n1,0,32159",
		heartbeat:   "201",
	}
}

// inf2Idle is neuron0 of the inf2.xlarge capture: two cores, no health_status and no temperature.
func inf2Idle() fakeDevice {
	return fakeDevice{
		index: 0, serial: inf2Serial, name: "Inferentia2", pciDevice: "0x7264",
		busyPS:   make([]uint64, 2),
		memTotal: []uint64{4096, 4096},
		ecc:      zeroECC,
		power:    "die,util_bips,counter\n0,0,47606",
	}
}

func enableTrainium(t *testing.T, enabled bool) {
	gpu.WithGPUConfigEnabled(t)
	previous := pkgconfigsetup.Datadog().Get("gpu.trainium.enabled")
	t.Cleanup(func() { pkgconfigsetup.Datadog().SetInTest("gpu.trainium.enabled", previous) })
	pkgconfigsetup.Datadog().SetInTest("gpu.trainium.enabled", enabled)
}

// newTestCheck returns an unconfigured check reading root. The settings are applied
// after the component mocks are created, as creating them resets the global configuration.
func newTestCheck(t *testing.T, root string, settings map[string]any) (*Check, *mocksender.MockSender, error) {
	t.Helper()
	senderManager := mocksender.CreateDefaultDemultiplexer(t)
	c, ok := newCheck(taggerfxmock.SetupFakeTagger(t), testutil.GetTelemetryMock(t), testutil.GetWorkloadMetaMock(t)).(*Check)
	require.True(t, ok)
	enableTrainium(t, true)
	for key, value := range settings {
		previous := pkgconfigsetup.Datadog().Get(key)
		t.Cleanup(func() { pkgconfigsetup.Datadog().SetInTest(key, previous) })
		pkgconfigsetup.Datadog().SetInTest(key, value)
	}
	c.sysRoot = root
	c.now = fakeClock()
	c.processClock = fakeClock()
	err := c.Configure(senderManager, integration.FakeConfigHash, []byte{}, []byte{}, "test", "provider")
	if err != nil {
		return c, nil, err
	}
	t.Cleanup(func() { c.Cancel() })
	snd := mocksender.NewMockSenderWithSenderManager(c.ID(), senderManager)
	snd.SetupAcceptAll()
	return c, snd, nil
}

// testInterval is the time between two runs of the fake clock.
const testInterval = 15 * time.Second

// fakeClock returns a clock that advances by testInterval at every call.
func fakeClock() func() time.Time {
	t := time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)
	return func() time.Time {
		t = t.Add(testInterval)
		return t
	}
}

func setupCheck(t *testing.T, root string, settings map[string]any) (*Check, *mocksender.MockSender) {
	c, snd, err := newTestCheck(t, root, settings)
	require.NoError(t, err)
	return c, snd
}

// gauges returns the gauges sent by the check, keyed by metric name.
func gauges(snd *mocksender.MockSender) map[string][]mock.Call {
	out := map[string][]mock.Call{}
	for _, call := range snd.Mock.Calls {
		if call.Method == "GaugeWithTimestamp" {
			out[call.Arguments.String(0)] = append(out[call.Arguments.String(0)], call)
		}
	}
	return out
}

func value(t *testing.T, calls []mock.Call, tag string) float64 {
	t.Helper()
	for _, call := range calls {
		tags, _ := call.Arguments.Get(3).([]string)
		if tag == "" || assert.ObjectsAreEqual(true, containsString(tags, tag)) {
			v, ok := call.Arguments.Get(1).(float64)
			require.True(t, ok)
			return v
		}
	}
	require.Failf(t, "no sample", "tag %q", tag)
	return 0
}

func containsString(list []string, s string) bool {
	for _, item := range list {
		if item == s {
			return true
		}
	}
	return false
}

func TestConfigureGates(t *testing.T) {
	h := newFakeHost(t, "2.32.6.0")
	h.addDevice(trn2Idle())

	enableTrainium(t, false)
	c, ok := newCheck(taggerfxmock.SetupFakeTagger(t), testutil.GetTelemetryMock(t), testutil.GetWorkloadMetaMock(t)).(*Check)
	require.True(t, ok)
	enableTrainium(t, false)
	c.sysRoot = h.root
	err := c.Configure(mocksender.CreateDefaultDemultiplexer(t), integration.FakeConfigHash, []byte{}, []byte{}, "test", "provider")
	assert.ErrorIs(t, err, check.ErrSkipCheckInstance, "gpu.trainium.enabled is false")

	// Only non-Neuron Amazon PCI functions.
	_, _, err = newTestCheck(t, newFakeHost(t, "2.32.6.0").root, nil)
	assert.ErrorIs(t, err, check.ErrSkipCheckInstance, "no Neuron device")

	// A driver older than 2.31 keeps the check scheduled, without metrics, until it is
	// upgraded.
	old := newFakeHost(t, "2.30.2.0")
	old.addDevice(trn2Idle())
	oldCheck, oldSender, err := newTestCheck(t, old.root, nil)
	require.NoError(t, err)
	require.NoError(t, oldCheck.Run())
	assert.Empty(t, gauges(oldSender))
	assert.Equal(t, "unsupported", oldCheck.loggedDriverState)

	_, _, err = newTestCheck(t, h.root, nil)
	assert.NoError(t, err)
}

func TestTrainium2Metrics(t *testing.T) {
	h := newFakeHost(t, "2.32.6.0")
	d := trn2Idle()
	h.addDevice(d)
	c, snd := setupCheck(t, h.root, nil)

	require.NoError(t, c.Run())
	g := gauges(snd)
	assert.Equal(t, 1.0, value(t, g["gpu.device.total"], "gpu_uuid:"+trn2UUID))
	assert.NotContains(t, g, "gpu.gr_engine_active", "the first run is the baseline of the busy counters")
	assert.Equal(t, float64(96<<30), value(t, g["gpu.memory.limit"], ""))
	assert.Equal(t, float64(96<<30-8*4096), value(t, g["gpu.memory.free"], ""))
	assert.InDelta(t, 8*4096/float64(96<<30), value(t, g["gpu.memory.utilization"], ""), 1e-12)
	assert.Equal(t, 2.0, value(t, g["gpu.errors.ecc.uncorrected.total"], "memory_location:sram"))
	assert.Equal(t, 0.0, value(t, g["gpu.errors.ecc.uncorrected.total"], "memory_location:device_memory"))
	assert.Len(t, g["gpu.errors.ecc.corrected.total"], 2)
	assert.InDelta(t, 52.75, value(t, g["gpu.temperature"], ""), 1e-9, "hottest die: 5% of 50-105°C")
	// The driver's power, FLOP and heartbeat files are present but not reported: their
	// values are easy to misread (a percent of an undocumented maximum, per-execution
	// steps, an 8-bit wrapping counter).
	for _, name := range []string{"gpu.power.utilization", "gpu.flops", "gpu.device.heartbeat_stalled"} {
		assert.NotContains(t, g, name)
	}

	// Load: two cores of the device busy 91% of the run interval, as measured.
	snd.ResetCalls()
	interval := testInterval.Seconds()
	d.busyPS[6] = uint64(0.91 * interval * 1e12)
	d.busyPS[7] = uint64(0.91 * interval * 1e12)
	d.memTotal[6] = 444444160
	h.setDevice(d)
	require.NoError(t, c.Run())
	g = gauges(snd)
	busy := value(t, g["gpu.gr_engine_active"], "gpu_uuid:"+trn2UUID)
	assert.InDelta(t, 2*91.0/8, busy, 1e-6, "2 of 8 cores at 91%")
	assert.Equal(t, busy, value(t, g["gpu.sm_active"], ""))
	assert.Equal(t, float64(96<<30-7*4096-444444160), value(t, g["gpu.memory.free"], ""))

	// A counter that goes down (driver reload) gives no value for that interval, not a
	// negative or huge one, and the next interval has a value again.
	snd.ResetCalls()
	d.busyPS = make([]uint64, 8)
	h.setDevice(d)
	require.NoError(t, c.Run())
	assert.NotContains(t, gauges(snd), "gpu.gr_engine_active")
	snd.ResetCalls()
	require.NoError(t, c.Run())
	assert.Equal(t, 0.0, value(t, gauges(snd)["gpu.gr_engine_active"], ""))
}

func TestRepairableHBMErrorsCountAsUncorrected(t *testing.T) {
	h := newFakeHost(t, "2.32.6.0")
	d := trn2Idle()
	d.ecc = map[string]string{"mem_ecc_corrected": "0", "mem_ecc_uncorrected": "1", "mem_ecc_repairable_uncorrected": "3", "sram_ecc_corrected": "0", "sram_ecc_uncorrected": "2"}
	h.addDevice(d)
	c, snd := setupCheck(t, h.root, nil)

	require.NoError(t, c.Run())
	g := gauges(snd)
	assert.Equal(t, 4.0, value(t, g["gpu.errors.ecc.uncorrected.total"], "memory_location:device_memory"), "unrepairable + repairable")
	assert.Equal(t, 2.0, value(t, g["gpu.errors.ecc.uncorrected.total"], "memory_location:sram"), "SRAM unchanged")
	assert.Len(t, g["gpu.errors.ecc.uncorrected.total"], 2, "one series per memory location")
}

func TestInferentia2Metrics(t *testing.T) {
	h := newFakeHost(t, "2.32.6.0")
	d := inf2Idle()
	h.addDevice(d)
	c, snd := setupCheck(t, h.root, nil)
	require.NoError(t, c.Run())

	d.busyPS[0] = uint64(0.947 * testInterval.Seconds() * 1e12) // one of the two cores, as measured
	h.setDevice(d)
	snd.ResetCalls()
	require.NoError(t, c.Run())
	g := gauges(snd)
	// The busy percent averages over 2 cores on Inferentia2, not 8.
	assert.InDelta(t, 94.7/2, value(t, g["gpu.gr_engine_active"], "gpu_uuid:"+inf2UUID), 1e-6)
	assert.Equal(t, float64(32<<30), value(t, g["gpu.memory.limit"], ""))
	assert.NotContains(t, g, "gpu.temperature", "no temperature on driver arch v2")
	assert.Contains(t, g, "gpu.errors.ecc.uncorrected.total")
	tags, _ := g["gpu.device.total"][0].Arguments.Get(3).([]string)
	assert.Subset(t, tags, []string{"gpu_vendor:amazon", "gpu_device:inferentia2", "gpu_architecture:inferentia2"})
}

func TestSerialCacheAndUnreachable(t *testing.T) {
	h := newFakeHost(t, "2.32.6.0")
	d := trn2Idle()
	h.addDevice(d)
	c, snd := setupCheck(t, h.root, nil)
	require.NoError(t, c.Run())

	// During a reset the serial reads empty and health reports the device unreachable:
	// the device keeps its UUID and firmware-backed files are not read.
	d.serial = ""
	unreachable := "device_unreachable"
	d.health = &unreachable
	h.setDevice(d)
	snd.ResetCalls()
	require.NoError(t, c.Run())
	g := gauges(snd)
	assert.Equal(t, 1.0, value(t, g["gpu.device.total"], "gpu_uuid:"+trn2UUID))
	assert.NotContains(t, g, "gpu.temperature")
	assert.NotContains(t, g, "gpu.errors.ecc.uncorrected.total")

	// A device that never had a serial is skipped.
	h2 := newFakeHost(t, "2.32.6.0")
	noSerial := trn2Idle()
	noSerial.serial = ""
	h2.addDevice(noSerial)
	c2, snd2 := setupCheck(t, h2.root, nil)
	require.NoError(t, c2.Run())
	assert.NotContains(t, gauges(snd2), "gpu.device.total")
}

func TestExcludedDevices(t *testing.T) {
	h := newFakeHost(t, "2.32.6.0")
	h.addDevice(trn2Idle())
	second := trn2Idle()
	second.index, second.serial = 1, "b1f8efb5f2b98021"
	h.addDevice(second)
	c, snd := setupCheck(t, h.root, map[string]any{"gpu.excluded_devices": []string{strings.ToUpper(trn2UUID)}})
	require.NoError(t, c.Run())
	calls := gauges(snd)["gpu.device.total"]
	require.Len(t, calls, 1)
	tags, _ := calls[0].Arguments.Get(3).([]string)
	assert.Contains(t, tags, "gpu_uuid:neuron-b1f8efb5f2b98021")
}

func TestReadTemperaturePercent(t *testing.T) {
	dir := t.TempDir()
	for content, expected := range map[string]int{"2\n5\n": 5, "62\n9\n": 62, "13\n": 13, "100\n0\n": 100} {
		path := filepath.Join(dir, "temperature")
		require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
		got, err := readTemperaturePercent(path)
		require.NoError(t, err, content)
		assert.Equal(t, expected, got, content)
	}
	for _, bad := range []string{"", "\n", "abc\n", "101\n", "-1\n"} {
		path := filepath.Join(dir, "temperature")
		require.NoError(t, os.WriteFile(path, []byte(bad), 0o644))
		_, err := readTemperaturePercent(path)
		assert.Error(t, err, "%q", bad)
	}
	assert.InDelta(t, 84.1, temperatureCelsius(62), 1e-9)
	assert.Equal(t, 105.0, temperatureCelsius(100))
}

func TestDriverVersion(t *testing.T) {
	for raw, supported := range map[string]bool{"2.32.6.0": true, "2.31.0.0": true, "3.0.1": true, "2.30.2.0": false, "2.21.37.0": false} {
		h := newFakeHost(t, raw)
		v, got, err := driverVersion(h.root)
		require.NoError(t, err, raw)
		assert.Equal(t, raw, got)
		assert.Equal(t, supported, supportedDriver(v), raw)
	}
	h := newFakeHost(t, "garbage")
	_, _, err := driverVersion(h.root)
	assert.Error(t, err)
}

func TestDeviceTagsMatchTagSpec(t *testing.T) {
	tagsSpec, err := gpuspec.LoadTagsSpec()
	require.NoError(t, err)
	for _, name := range []string{"trainium2", "inferentia2"} {
		for _, tag := range deviceTags(trn2UUID, name) {
			key, val, found := strings.Cut(tag, ":")
			require.True(t, found, tag)
			spec, ok := tagsSpec.Tags[key]
			require.True(t, ok, "tag %s is not in the spec", key)
			if spec.Regex != nil {
				assert.Regexp(t, spec.Regex, val, "tag %s", key)
			}
		}
	}
}

// TestMetricsFollowSpec checks every emitted metric, value and tag against the GPU
// metric spec, as the AMD and TPU checks do: metrics-validator only covers NVIDIA.
func TestMetricsFollowSpec(t *testing.T) {
	h := newFakeHost(t, "2.32.6.0")
	d := trn2Idle()
	h.addDevice(d)
	c, snd := setupCheck(t, h.root, nil)
	p := trainiumdevice.ProcID{PID: 4242, Start: 1}
	procs := &fakeProcesses{procs: map[int][]trainiumdevice.ProcID{0: {p}}, counters: map[trainiumdevice.ProcID]processCounters{p: {busyPS: make([]uint64, 8), deviceMem: 1 << 20}}}
	c.processes = procs
	require.NoError(t, c.Run())
	d.busyPS[0] = uint64(0.5 * testInterval.Seconds() * 1e12)
	h.setDevice(d)
	procs.counters[p] = processCounters{busyPS: []uint64{uint64(0.5 * testInterval.Seconds() * 1e12), 0, 0, 0, 0, 0, 0, 0}, deviceMem: 1 << 20}
	snd.ResetCalls()
	require.NoError(t, c.Run())

	specs, err := gpuspec.LoadSpecs()
	require.NoError(t, err)
	emitted := gpu.GetEmittedGPUMetrics(snd)
	require.Contains(t, emitted, "process.sm_active")
	require.Contains(t, emitted, "process.memory.usage")
	for name, observations := range emitted {
		metricSpec, ok := specs.Metrics.Metrics[name]
		require.True(t, ok, "%s is not in the spec", name)
		// A process uses the device: workload-only tags (pid, nspid) are allowed too.
		expectedTags, workloadTags, err := gpuspec.ExpectedTagsForMetric(specs.Tags, metricSpec)
		require.NoError(t, err, name)
		for tag, spec := range workloadTags {
			expectedTags[tag] = spec
		}
		for _, observation := range observations {
			require.NotNil(t, observation.Value, name)
			if metricSpec.Validator != nil {
				assert.NoError(t, metricSpec.Validator.ValidateStaticValue(*observation.Value), name)
			}
			for tagName, values := range gpuspec.TagsToKeyValues(observation.Tags) {
				tagSpec, ok := expectedTags[tagName]
				if !assert.True(t, ok, "%s has unexpected tag %s", name, tagName) {
					continue
				}
				for _, v := range values {
					if tagSpec.Regex != nil {
						assert.Regexp(t, tagSpec.Regex, v, "%s tag %s", name, tagName)
					}
				}
			}
		}
	}
}

func TestMatchDevicePluginID(t *testing.T) {
	inf2, inf2Topo := map[int]deviceRef{}, topology{devices: 6, physical: 2}
	for i := range 6 {
		inf2[i] = deviceRef{uuid: fmt.Sprintf("inf2-%d", i)}
	}
	trn2, trn2Topo := map[int]deviceRef{}, topology{devices: 16, physical: 8}
	for i := range 16 {
		trn2[i] = deviceRef{uuid: fmt.Sprintf("trn2-%d", i)}
	}
	// Device 0 excluded from metrics: the IDs of the others don't change.
	trn2Excluded := map[int]deviceRef{}
	for i := 1; i < 16; i++ {
		trn2Excluded[i] = trn2[i]
	}
	for name, tc := range map[string]struct {
		devices  map[int]deviceRef
		topo     topology
		resource string
		id       string
		lnc      int
		expected string
	}{
		// Device plugin 2.34 on an inf2.24xlarge: device ID "2" is host /dev/neuron2,
		// core IDs 7 and 9 are devices 3 and 4.
		"inf2 device":        {devices: inf2, topo: inf2Topo, resource: "aws.amazon.com/neuron", id: "2", lnc: 1, expected: "inf2-2"},
		"inf2 core":          {devices: inf2, topo: inf2Topo, resource: "aws.amazon.com/neuroncore", id: "7", lnc: 1, expected: "inf2-3"},
		"inf2 core 9":        {devices: inf2, topo: inf2Topo, resource: "aws.amazon.com/neuroncore", id: "9", lnc: 1, expected: "inf2-4"},
		"legacy device name": {devices: inf2, topo: inf2Topo, resource: "aws.amazon.com/neurondevice", id: "5", lnc: 1, expected: "inf2-5"},
		// On a trn2.48xlarge with lnc 2 (64 cores advertised), measured on 12 pods:
		// core 7 is device 1, 23 is device 5, 54 is device 13.
		"trn2 core 7":             {devices: trn2, topo: trn2Topo, resource: "aws.amazon.com/neuroncore", id: "7", lnc: 2, expected: "trn2-1"},
		"trn2 core 23":            {devices: trn2, topo: trn2Topo, resource: "aws.amazon.com/neuroncore", id: "23", lnc: 2, expected: "trn2-5"},
		"trn2 core 54":            {devices: trn2, topo: trn2Topo, resource: "aws.amazon.com/neuroncore", id: "54", lnc: 2, expected: "trn2-13"},
		"trn2 lnc 1":              {devices: trn2, topo: trn2Topo, resource: "aws.amazon.com/neuroncore", id: "54", lnc: 1, expected: "trn2-6"},
		"trn2 excluded device":    {devices: trn2Excluded, topo: trn2Topo, resource: "aws.amazon.com/neuroncore", id: "63", lnc: 2, expected: "trn2-15"},
		"core of excluded device": {devices: trn2Excluded, topo: trn2Topo, resource: "aws.amazon.com/neuroncore", id: "3", lnc: 2},
		"unknown device":          {devices: inf2, topo: inf2Topo, resource: "aws.amazon.com/neuron", id: "6", lnc: 1},
		"not a number":            {devices: inf2, topo: inf2Topo, resource: "aws.amazon.com/neuron", id: "neuron2", lnc: 1},
		"other resource":          {devices: inf2, topo: inf2Topo, resource: "nvidia.com/gpu", id: "0", lnc: 1},
		"no lnc":                  {devices: inf2, topo: inf2Topo, resource: "aws.amazon.com/neuroncore", id: "0", lnc: 0},
		"no cores read":           {devices: inf2, topo: topology{devices: 6}, resource: "aws.amazon.com/neuroncore", id: "0", lnc: 1},
		// Neuron DRA driver 1.4.0 (measured on a trn1.32xlarge): neuron-device-1 is
		// /dev/neuron1. The topology is not used, only the 16 device indexes.
		"dra device":          {devices: trn2, topo: trn2Topo, resource: "neuron.aws.com", id: "neuron-device-1", expected: "trn2-1"},
		"dra device 15":       {devices: trn2, topo: trn2Topo, resource: "neuron.aws.com", id: "neuron-device-15", expected: "trn2-15"},
		"dra excluded device": {devices: trn2Excluded, topo: trn2Topo, resource: "neuron.aws.com", id: "neuron-device-0"},
		"dra unknown name":    {devices: trn2, topo: trn2Topo, resource: "neuron.aws.com", id: "neuron-core-1"},
		"dra bad index":       {devices: trn2, topo: trn2Topo, resource: "neuron.aws.com", id: "neuron-device-x"},
		"dra plain index":     {devices: trn2, topo: trn2Topo, resource: "neuron.aws.com", id: "1"},
		"dra out of range":    {devices: trn2, topo: trn2Topo, resource: "neuron.aws.com", id: "neuron-device-16"},
	} {
		t.Run(name, func(t *testing.T) {
			ref, ok := matchDevicePluginID(tc.devices, tc.topo, tc.resource, tc.id, tc.lnc)
			assert.Equal(t, tc.expected != "", ok)
			assert.Equal(t, tc.expected, ref.uuid)
		})
	}
}

func TestHostTopology(t *testing.T) {
	// A device resetting reads no cores; the highest index counts, not the devices read.
	topo := hostTopology([]*device{{index: 0, cores: 8}, {index: 1}, {index: 15, cores: 8}})
	assert.Equal(t, topology{devices: 16, physical: 8}, topo)
	assert.Equal(t, topology{}, hostTopology(nil))
}

func TestNodeLogicalCoreSize(t *testing.T) {
	trn2 := topology{devices: 16, physical: 8}
	inf2 := topology{devices: 1, physical: 2}
	ctr := func(lnc string, coreIDs ...string) *workloadmeta.Container {
		c := &workloadmeta.Container{EnvVars: map[string]string{"NEURON_LOGICAL_NC_CONFIG": lnc}}
		for _, id := range coreIDs {
			c.ResolvedAllocatedResources = append(c.ResolvedAllocatedResources, workloadmeta.ContainerAllocatedResource{Name: "aws.amazon.com/neuroncore", ID: id})
		}
		return c
	}
	assert.Equal(t, 2, nodeLogicalCoreSize(nil, "trainium2", trn2), "chip default")
	assert.Equal(t, 1, nodeLogicalCoreSize(nil, "inferentia2", inf2), "chip default")
	assert.Equal(t, 1, nodeLogicalCoreSize(nil, "trainium2", topology{devices: 16}), "no cores read")
	// Workloads setting their own runtime's size don't change the plugin's numbering,
	// even when most of them do: core 5 stays on device 1.
	assert.Equal(t, 2, nodeLogicalCoreSize([]*workloadmeta.Container{ctr("1", "5"), ctr("1"), ctr("2")}, "trainium2", trn2))
	// A core ID that only exists with smaller logical cores lowers the size: 16 trn2 devices
	// have 64 cores with size 2, so ID 100 means size 1.
	assert.Equal(t, 1, nodeLogicalCoreSize([]*workloadmeta.Container{ctr("2", "100")}, "trainium2", trn2))
	assert.Equal(t, 2, nodeLogicalCoreSize([]*workloadmeta.Container{ctr("2", "63")}, "trainium2", trn2))
}

func TestDeviceMetricsCarryAllocatedContainerTags(t *testing.T) {
	h := newFakeHost(t, "2.32.6.0")
	h.addDevice(trn2Idle())
	second := trn2Idle()
	second.index, second.serial = 1, "b1f8efb5f2b98021"
	h.addDevice(second)
	c, snd := setupCheck(t, h.root, nil)
	wmetaMock, ok := c.wmeta.(workloadmetamock.Mock)
	require.True(t, ok)
	fakeTagger, ok := c.tagger.(taggermock.Mock)
	require.True(t, ok)
	for id, resource := range map[string]workloadmeta.ContainerAllocatedResource{
		"ctr-device": {Name: "aws.amazon.com/neuron", ID: "1"},
		"ctr-core":   {Name: "aws.amazon.com/neuroncore", ID: "5"}, // 4 logical cores per Trainium2 device: device 1
		"ctr-dra":    {Name: "neuron.aws.com", ID: "neuron-device-1", PoolName: "node-1"},
	} {
		wmetaMock.Set(&workloadmeta.Container{
			EntityID:                   workloadmeta.EntityID{Kind: workloadmeta.KindContainer, ID: id},
			EntityMeta:                 workloadmeta.EntityMeta{Name: id},
			ResolvedAllocatedResources: []workloadmeta.ContainerAllocatedResource{resource},
		})
		fakeTagger.SetTags(taggertypes.NewEntityID(taggertypes.ContainerID, id), "fake", []string{"container_id:" + id}, nil, nil, nil)
	}

	require.NoError(t, c.Run())
	limits := gauges(snd)["gpu.memory.limit"]
	require.Len(t, limits, 2)
	for _, call := range limits {
		tags, _ := call.Arguments.Get(3).([]string)
		if containsString(tags, "gpu_uuid:neuron-b1f8efb5f2b98021") {
			assert.Subset(t, tags, []string{"container_id:ctr-device", "container_id:ctr-core", "container_id:ctr-dra"})
		} else {
			assert.NotContains(t, tags, "container_id:ctr-device")
			assert.NotContains(t, tags, "container_id:ctr-core")
			assert.NotContains(t, tags, "container_id:ctr-dra")
		}
	}
}

// processCounters holds the counters a fake process reports for a device.
type processCounters struct {
	busyPS    []uint64
	deviceMem uint64
}

// fakeProcesses is a processSource with fixed processes and counters, standing for
// the system-probe neuron module.
type fakeProcesses struct {
	procs     map[int][]trainiumdevice.ProcID
	counters  map[trainiumdevice.ProcID]processCounters
	err       error                // err is returned instead of the processes
	requests  [][]datastore.Device // requests are the devices of each call
	intervals []time.Duration      // intervals are the collection intervals of each call
}

func (f *fakeProcesses) processes(devices []datastore.Device, interval time.Duration) (map[int][]datastore.Process, error) {
	f.requests = append(f.requests, devices)
	f.intervals = append(f.intervals, interval)
	if f.err != nil {
		return nil, f.err
	}
	out := map[int][]datastore.Process{}
	for _, d := range devices {
		for _, p := range f.procs[d.Index] {
			if c, ok := f.counters[p]; ok {
				out[d.Index] = append(out[d.Index], datastore.Process{PID: p.PID, StartTime: p.Start, BusyPS: c.busyPS, DeviceMemory: c.deviceMem})
			}
		}
	}
	return out, nil
}

func TestProcessMetrics(t *testing.T) {
	h := newFakeHost(t, "2.32.6.0")
	h.addDevice(inf2Idle())
	c, snd := setupCheck(t, h.root, nil)
	a, b := trainiumdevice.ProcID{PID: 2136, Start: 100}, trainiumdevice.ProcID{PID: 2137, Start: 101}
	procs := &fakeProcesses{
		procs:    map[int][]trainiumdevice.ProcID{0: {a, b}},
		counters: map[trainiumdevice.ProcID]processCounters{a: {busyPS: []uint64{0, 0}, deviceMem: 476336720}, b: {busyPS: []uint64{0, 0}, deviceMem: 476336720}},
	}
	c.processes = procs
	require.NoError(t, c.Run())
	g := gauges(snd)
	require.Len(t, g["gpu.process.memory.usage"], 2)
	assert.Equal(t, 476336720.0, value(t, g["gpu.process.memory.usage"], "pid:2136"))
	assert.NotContains(t, g, "gpu.process.sm_active", "the first run is the baseline")

	// As measured on an inf2.8xlarge: each process keeps one of the two cores 96% busy.
	busy := uint64(0.96 * testInterval.Seconds() * 1e12)
	procs.counters[a] = processCounters{busyPS: []uint64{busy, 0}, deviceMem: 476336720}
	procs.counters[b] = processCounters{busyPS: []uint64{0, busy}, deviceMem: 476336720}
	snd.ResetCalls()
	require.NoError(t, c.Run())
	g = gauges(snd)
	assert.InDelta(t, 48, value(t, g["gpu.process.sm_active"], "pid:2136"), 1e-6)
	assert.InDelta(t, 48, value(t, g["gpu.process.sm_active"], "pid:2137"), 1e-6)
	limitWithProcesses := false
	for _, call := range g["gpu.memory.limit"] {
		tags, _ := call.Arguments.Get(3).([]string)
		limitWithProcesses = limitWithProcesses || (containsString(tags, "pid:2136") && containsString(tags, "pid:2137"))
	}
	assert.True(t, limitWithProcesses, "the memory limit carries the tags of the device's processes")

	// The pid is reused by another process: no rate against the old process's counters,
	// and the gone process's counters are forgotten.
	reused := trainiumdevice.ProcID{PID: 2136, Start: 999}
	procs.procs = map[int][]trainiumdevice.ProcID{0: {reused}}
	procs.counters = map[trainiumdevice.ProcID]processCounters{reused: {busyPS: []uint64{5, 0}, deviceMem: 1}}
	snd.ResetCalls()
	require.NoError(t, c.Run())
	assert.NotContains(t, gauges(snd), "gpu.process.sm_active")
	assert.Len(t, c.prevProcess, 1)
}

func TestEmptyNameIsCachedLikeTheSerial(t *testing.T) {
	h := newFakeHost(t, "2.32.6.0")
	d := trn2Idle()
	h.addDevice(d)
	c, snd := setupCheck(t, h.root, nil)
	require.NoError(t, c.Run())
	d.name = ""
	h.setDevice(d)
	snd.ResetCalls()
	require.NoError(t, c.Run())
	tags, _ := gauges(snd)["gpu.device.total"][0].Arguments.Get(3).([]string)
	assert.Contains(t, tags, "gpu_device:trainium2")
	assert.Contains(t, gauges(snd), "gpu.memory.limit")
}

func TestDriverLoadedAfterConfigure(t *testing.T) {
	h := newFakeHost(t, "2.32.6.0")
	d := trn2Idle()
	h.addPCI(fmt.Sprintf("0000:%02x:00.0", 0x80+d.index), d.pciDevice)
	require.NoError(t, os.RemoveAll(filepath.Join(h.root, "class", "neuron_device")))
	require.NoError(t, os.RemoveAll(filepath.Join(h.root, "module", "neuron")))
	c, snd := setupCheck(t, h.root, nil)
	procs := &fakeProcesses{}
	c.processes = procs

	// Neuron PCI devices but no driver yet: the check stays scheduled, and reports nothing.
	require.NoError(t, c.Run())
	require.NoError(t, c.Run())
	assert.Empty(t, gauges(snd))
	assert.Empty(t, procs.requests, "system-probe is not asked before the driver is loaded")
	assert.Equal(t, "not_loaded", c.loggedDriverState, "logged as a warning once")

	// An old driver is loaded: still nothing, as its sysfs layout is not the one read.
	h.write(filepath.Join("module", "neuron", "version"), "2.30.2.0")
	h.setDevice(d)
	require.NoError(t, c.Run())
	assert.Empty(t, gauges(snd))
	assert.Equal(t, "unsupported", c.loggedDriverState)

	// The driver is upgraded: the devices are read from the next run on.
	h.write(filepath.Join("module", "neuron", "version"), "2.32.6.0")
	require.NoError(t, c.Run())
	assert.Equal(t, 1.0, value(t, gauges(snd)["gpu.device.total"], "gpu_uuid:"+trn2UUID))
	assert.True(t, c.driverReady)
	assert.Len(t, procs.requests, 1)
	assert.Empty(t, c.loggedDriverState, "a later state is logged as a warning again")
}

func TestDriverUnloadedAndReloaded(t *testing.T) {
	h := newFakeHost(t, "2.32.6.0")
	d := trn2Idle()
	h.addDevice(d)
	c, snd := setupCheck(t, h.root, nil)
	require.NoError(t, c.Run())
	require.Contains(t, gauges(snd), "gpu.device.total")

	// The driver is unloaded for an upgrade: no metrics, no error, and no warning.
	require.NoError(t, os.RemoveAll(filepath.Join(h.root, "class", "neuron_device")))
	snd.ResetCalls()
	require.NoError(t, c.Run())
	require.NoError(t, c.Run())
	assert.Empty(t, gauges(snd))
	assert.False(t, c.driverReady)
	assert.Equal(t, "not_loaded", c.loggedDriverState, "quiet: the driver was there before")

	// It comes back too old: its version is checked again.
	h.write(filepath.Join("module", "neuron", "version"), "2.30.2.0")
	h.setDevice(d)
	require.NoError(t, c.Run())
	assert.Empty(t, gauges(snd))
	assert.Equal(t, "unsupported", c.loggedDriverState)

	// A supported driver: the devices are read again.
	h.write(filepath.Join("module", "neuron", "version"), "2.32.6.0")
	require.NoError(t, c.Run())
	assert.Equal(t, 1.0, value(t, gauges(snd)["gpu.device.total"], "gpu_uuid:"+trn2UUID))
}

func TestProcessesRequestSkipsUnreachableDevices(t *testing.T) {
	h := newFakeHost(t, "2.32.6.0")
	h.addDevice(trn2Idle())
	unreachable := trn2Idle()
	unreachable.index, unreachable.serial = 1, "b1f8efb5f2b98021"
	health := "device_unreachable"
	unreachable.health = &health
	h.addDevice(unreachable)
	c, _ := setupCheck(t, h.root, nil)
	procs := &fakeProcesses{}
	c.processes = procs
	require.NoError(t, c.Run())
	require.Len(t, procs.requests, 1)
	assert.Equal(t, []datastore.Device{{Index: 0, Cores: 8}}, procs.requests[0], "an unreachable device is not read: system-probe would wait for its reset")
	assert.Equal(t, []time.Duration{15 * time.Second}, procs.intervals, "the default interval of the check")
}

func TestProcessesRequestCarriesTheCollectionInterval(t *testing.T) {
	h := newFakeHost(t, "2.32.6.0")
	h.addDevice(trn2Idle())
	c, _ := setupCheck(t, h.root, map[string]any{"gpu.collection_interval_override": 600})
	procs := &fakeProcesses{}
	c.processes = procs
	require.NoError(t, c.Run())
	assert.Equal(t, []time.Duration{10 * time.Minute}, procs.intervals, "system-probe keeps the devices open for 3 intervals")
}

func TestECCHeldWhenFirmwareReadFails(t *testing.T) {
	for name, d := range map[string]fakeDevice{"inferentia2": inf2Idle(), "trainium2": trn2Idle()} {
		t.Run(name, func(t *testing.T) {
			h := newFakeHost(t, "2.32.6.0")
			d.ecc = map[string]string{"mem_ecc_corrected": "7", "mem_ecc_uncorrected": "1", "sram_ecc_corrected": "0", "sram_ecc_uncorrected": "2"}
			h.addDevice(d)
			c, snd := setupCheck(t, h.root, nil)
			require.NoError(t, c.Run())

			// A failed firmware read: every counter reads 0, for 2 runs.
			d.ecc = map[string]string{"mem_ecc_corrected": "0", "mem_ecc_uncorrected": "0", "sram_ecc_corrected": "0", "sram_ecc_uncorrected": "0"}
			h.setDevice(d)
			for range 2 {
				snd.ResetCalls()
				require.NoError(t, c.Run())
				g := gauges(snd)
				assert.Equal(t, 7.0, value(t, g["gpu.errors.ecc.corrected.total"], "memory_location:device_memory"), "the last value is kept")
				assert.Equal(t, 1.0, value(t, g["gpu.errors.ecc.uncorrected.total"], "memory_location:device_memory"))
				assert.Equal(t, 2.0, value(t, g["gpu.errors.ecc.uncorrected.total"], "memory_location:sram"))
				assert.Equal(t, 0.0, value(t, g["gpu.errors.ecc.corrected.total"], "memory_location:sram"), "a counter that was 0 stays 0")
			}
			key := eccKey{uuid: "neuron-" + d.serial, file: "mem_ecc_corrected"}
			assert.Equal(t, eccState{last: 7, zeros: 2, logged: true}, c.ecc[key])

			// The read works again, with a new error.
			d.ecc["mem_ecc_corrected"] = "8"
			h.setDevice(d)
			snd.ResetCalls()
			require.NoError(t, c.Run())
			assert.Equal(t, 8.0, value(t, gauges(snd)["gpu.errors.ecc.corrected.total"], "memory_location:device_memory"))
			assert.Equal(t, eccState{last: 8}, c.ecc[key], "a later run of zeros is logged again")
		})
	}
}

func TestECCResetAcceptedAfterThreeZeroReads(t *testing.T) {
	h := newFakeHost(t, "2.32.6.0")
	d := inf2Idle()
	d.ecc = map[string]string{"mem_ecc_corrected": "7", "mem_ecc_uncorrected": "0", "sram_ecc_corrected": "0", "sram_ecc_uncorrected": "0"}
	h.addDevice(d)
	c, snd := setupCheck(t, h.root, nil)
	require.NoError(t, c.Run())

	// The counter was reset (a firmware update): 0 is reported from the 4th zero read on.
	d.ecc["mem_ecc_corrected"] = "0"
	h.setDevice(d)
	var reported []float64
	for range 5 {
		snd.ResetCalls()
		require.NoError(t, c.Run())
		reported = append(reported, value(t, gauges(snd)["gpu.errors.ecc.corrected.total"], "memory_location:device_memory"))
	}
	assert.Equal(t, []float64{7, 7, 7, 0, 0}, reported)
	assert.Equal(t, eccState{}, c.ecc[eccKey{uuid: inf2UUID, file: "mem_ecc_corrected"}], "a later drop is held and logged again")
}

func TestProcessesErrorsKeepDeviceMetrics(t *testing.T) {
	for name, err := range map[string]error{
		"module not loaded": &sysprobeclient.StatusCodeError{StatusCode: http.StatusNotFound},
		"no Neuron device":  &sysprobeclient.StatusCodeError{StatusCode: http.StatusNotImplemented},
		"busy":              &sysprobeclient.StatusCodeError{StatusCode: http.StatusTooManyRequests},
		"not started yet":   sysprobeclient.ErrNotStartedYet,
		"other":             errors.New("connection refused"),
	} {
		t.Run(name, func(t *testing.T) {
			h := newFakeHost(t, "2.32.6.0")
			h.addDevice(trn2Idle())
			c, snd := setupCheck(t, h.root, nil)
			c.processes = &fakeProcesses{err: err}
			require.NoError(t, c.Run())
			require.NoError(t, c.Run())
			g := gauges(snd)
			assert.Contains(t, g, "gpu.device.total")
			assert.NotContains(t, g, "gpu.process.memory.usage")
			if !errors.Is(err, sysprobeclient.ErrNotStartedYet) {
				assert.Len(t, c.loggedProcessErrors, 1, "logged once")
			} else {
				assert.Empty(t, c.loggedProcessErrors, "quiet while system-probe starts")
			}
		})
	}
}

func TestFailedProcessesRunKeepsPreviousCounters(t *testing.T) {
	h := newFakeHost(t, "2.32.6.0")
	h.addDevice(inf2Idle())
	c, snd := setupCheck(t, h.root, nil)
	p := trainiumdevice.ProcID{PID: 2136, Start: 100}
	procs := &fakeProcesses{procs: map[int][]trainiumdevice.ProcID{0: {p}}, counters: map[trainiumdevice.ProcID]processCounters{p: {busyPS: []uint64{0, 0}, deviceMem: 1}}}
	c.processes = procs
	require.NoError(t, c.Run())

	// system-probe busy for one run: no per-process metrics, the counters are kept.
	procs.err = &sysprobeclient.StatusCodeError{StatusCode: http.StatusTooManyRequests}
	snd.ResetCalls()
	require.NoError(t, c.Run())
	assert.NotContains(t, gauges(snd), "gpu.process.memory.usage")
	assert.Len(t, c.prevProcess, 1, "the previous counters are kept")
	assert.Equal(t, map[string]bool{"busy": true}, c.loggedProcessErrors)

	// The next run has a rate, against the counters of the first run.
	procs.err = nil
	procs.counters[p] = processCounters{busyPS: []uint64{uint64(0.5 * testInterval.Seconds() * 1e12), 0}, deviceMem: 1}
	snd.ResetCalls()
	require.NoError(t, c.Run())
	assert.InDelta(t, 25, value(t, gauges(snd)["gpu.process.sm_active"], "pid:2136"), 1e-6, "process counters are timed by processClock, once per answer")
	assert.Empty(t, c.loggedProcessErrors, "a later failure is logged again")
}

func TestProcessCountersTimedAfterTheAnswer(t *testing.T) {
	h := newFakeHost(t, "2.32.6.0")
	h.addDevice(inf2Idle())
	c, _ := setupCheck(t, h.root, nil)
	procs := &fakeProcesses{}
	c.processes = procs
	clock := fakeClock()
	c.processClock = func() time.Time {
		assert.Len(t, procs.requests, 1, "timed after system-probe answered")
		return clock()
	}
	require.NoError(t, c.Run())
}
