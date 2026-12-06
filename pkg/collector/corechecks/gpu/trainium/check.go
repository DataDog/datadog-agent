// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && nvml

package trainium

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/integration"
	tagger "github.com/DataDog/datadog-agent/comp/core/tagger/def"
	telemetry "github.com/DataDog/datadog-agent/comp/core/telemetry/def"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/aggregator/sender"
	"github.com/DataDog/datadog-agent/pkg/collector/check"
	core "github.com/DataDog/datadog-agent/pkg/collector/corechecks"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/gpu"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/gpu/nvidia"
	pkgconfigsetup "github.com/DataDog/datadog-agent/pkg/config/setup"
	"github.com/DataDog/datadog-agent/pkg/gpu/amd/sysfsroot"
	gpuconfig "github.com/DataDog/datadog-agent/pkg/gpu/config"
	"github.com/DataDog/datadog-agent/pkg/gpu/containers"
	trainiumdevice "github.com/DataDog/datadog-agent/pkg/gpu/trainium"
	"github.com/DataDog/datadog-agent/pkg/gpu/trainium/datastore"
	"github.com/DataDog/datadog-agent/pkg/metrics"
	proccontainers "github.com/DataDog/datadog-agent/pkg/process/util/containers"
	gpuutil "github.com/DataDog/datadog-agent/pkg/util/gpu"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	"github.com/DataDog/datadog-agent/pkg/util/option"
)

const (
	// collectorName is the collector name used in telemetry for Neuron devices.
	collectorName nvidia.CollectorName = "trainium"
	// vendor is the gpu_vendor tag value of Neuron devices.
	vendor = "amazon"
	// uuidPrefix prefixes the device serial number in gpu_uuid. It names the driver
	// family rather than the chip, so that Inferentia2 devices are not labelled Trainium.
	uuidPrefix = "neuron-"
	// picosecondsPerPercent converts a busy time per second, in picoseconds, into a
	// percentage of the time: 1 s busy (1e12 ps) is 100 percent.
	picosecondsPerPercent = 1e10
)

const gib = 1 << 30

// memoryLimits is the device memory of each Neuron chip, by the chip names of
// pkg/gpu/trainium (from the PCI device ID).
// The driver has no per-device total: neuron_soc/hbm_capacity is the size of one HBM
// stack (24 on Trainium2, 16 on Inferentia2).
var memoryLimits = map[string]float64{
	"trainium":    32 * gib,
	"inferentia2": 32 * gib,
	"trainium2":   96 * gib,
	"trainium3":   144 * gib,
}

var logLimitCheck = log.NewLogLimit(20, 10*time.Minute)

// Check collects the metrics of AWS Neuron devices (Trainium and Inferentia2) from the
// Neuron driver's sysfs files, and emits them with the GPU check metric names.
type Check struct {
	core.CheckBase
	tagger              tagger.Component
	wmeta               workloadmeta.Component
	telemetryComponent  telemetry.Component
	emitterTelemetry    gpu.EmitterTelemetry
	workloadTagCache    *gpu.WorkloadTagCache
	rateCalculator      *nvidia.RateCalculator
	strictIntervals     *nvidia.StrictIntervalProcessor
	sysRoot             string              // sysRoot is the sysfs root the devices are read from
	chip                string              // chip is the Neuron chip of the host, from the PCI device ID, e.g. trainium2
	excludedDevices     map[string]struct{} // excludedDevices are the lowercased gpu_uuid values in gpu.excluded_devices
	serials             map[int]string      // serials caches the serial number of each device index
	names               map[int]string      // names caches the device name of each device index
	warnedSkipped       map[int]bool        // warnedSkipped records the devices already logged as skipped
	now                 func() time.Time    // now returns the time of a run, which the rates divide by
	processClock        func() time.Time    // processClock returns the time of the per-process counters, read when system-probe answers
	processes           processSource       // processes reads per-process counters from system-probe, when gpu_monitoring.enabled
	loggedProcessErrors map[string]bool     // loggedProcessErrors records the kinds of per-process failures already logged

	// The previous counters of devices and processes, to compute rates. They are
	// replaced at every run, so that devices and processes that are gone are forgotten.
	prevBusy    map[string]counterSnapshot
	prevProcess map[processKey]counterSnapshot
}

// processKey identifies the counters of a process on a device.
type processKey struct {
	uuid string
	proc procID
}

// Factory creates a new Trainium check factory
func Factory(tagger tagger.Component, tm telemetry.Component, wmeta workloadmeta.Component) option.Option[func() check.Check] {
	return option.New(func() check.Check {
		return newCheck(tagger, tm, wmeta)
	})
}

func newCheck(tagger tagger.Component, tm telemetry.Component, wmeta workloadmeta.Component) check.Check {
	tagNames := []string{"collector", "gpu_device"}
	return &Check{
		CheckBase:          core.NewCheckBase(CheckName),
		tagger:             tagger,
		wmeta:              wmeta,
		telemetryComponent: tm,
		emitterTelemetry: gpu.EmitterTelemetry{
			CollectionRuns:   tm.NewCounter(CheckName, "collection_runs", tagNames, "Number of Neuron device telemetry collections"),
			CollectionErrors: tm.NewCounter(CheckName, "collection_errors", tagNames, "Number of errors collecting Neuron device telemetry"),
			CollectionTime:   tm.NewHistogram(CheckName, "collection_time_ms", tagNames, "Time taken to collect Neuron device telemetry, in milliseconds", []float64{10, 100, 500, 1000, 5000}),
			MetricsSent:      tm.NewCounter(CheckName, "metrics_sent", []string{"collector"}, "Number of Neuron device metrics sent"),
			DuplicateMetrics: tm.NewCounter(CheckName, "duplicate_metrics", []string{"device"}, "Number of duplicate Neuron device metrics removed by priority de-duplication"),
		},
		rateCalculator:  nvidia.NewRateCalculator(),
		strictIntervals: nvidia.NewStrictIntervalProcessor(0),
		serials:         map[int]string{},
		names:           map[int]string{},
		warnedSkipped:   map[int]bool{},
		now:             time.Now,

		processClock:        time.Now,
		loggedProcessErrors: map[string]bool{},
	}
}

// Configure parses the check configuration and initializes the check
func (c *Check) Configure(senderManager sender.SenderManager, _ uint64, config, initConfig integration.Data, source string, provider string) error {
	cfg := pkgconfigsetup.Datadog()
	if !cfg.GetBool("gpu.enabled") || !cfg.GetBool("gpu.trainium.enabled") {
		return fmt.Errorf("%w: Trainium check requires gpu.enabled and gpu.trainium.enabled", check.ErrSkipCheckInstance)
	}
	if c.sysRoot == "" {
		c.sysRoot = sysfsroot.DeviceSysFSRoot()
	}
	if c.chip = trainiumdevice.Chip(c.sysRoot); c.chip == "" {
		return fmt.Errorf("%w: no AWS Neuron device found on this host", check.ErrSkipCheckInstance)
	}
	if _, err := os.Stat(filepath.Join(c.sysRoot, "class", "neuron_device")); err != nil {
		log.Warnf("This host has AWS Neuron devices but no Neuron driver loaded (%s): install aws-neuronx-dkms to monitor them", err)
		return fmt.Errorf("%w: Neuron driver not loaded", check.ErrSkipCheckInstance)
	}
	switch version, raw, err := driverVersion(c.sysRoot); {
	case err != nil:
		log.Debugf("Could not read the Neuron driver version, reading the devices anyway: %s", err)
	case !supportedDriver(version):
		log.Warnf("Neuron driver %s is older than %d.%d, whose sysfs layout the Trainium check reads: upgrade aws-neuronx-dkms to monitor these devices", raw, minDriverVersion[0], minDriverVersion[1])
		return fmt.Errorf("%w: unsupported Neuron driver %s", check.ErrSkipCheckInstance, raw)
	default:
		log.Infof("Collecting AWS Neuron device metrics from sysfs, Neuron driver %s", raw)
	}
	if err := c.CommonConfigure(senderManager, initConfig, config, source, provider); err != nil {
		return err
	}
	// CheckBase.Configure is not called, so the configured service tag is finalized here.
	snd, err := c.GetSender()
	if err != nil {
		return err
	}
	snd.FinalizeCheckServiceTag()
	c.excludedDevices = make(map[string]struct{})
	for _, id := range cfg.GetStringSlice("gpu.excluded_devices") {
		c.excludedDevices[strings.ToLower(id)] = struct{}{}
	}
	c.strictIntervals = nvidia.NewStrictIntervalProcessor(gpuconfig.New().StaticMetricsReportingInterval)

	// Per-process metrics need root to read the Neuron driver's per-process datastores:
	// system-probe reads them when its GPU monitoring is enabled, as for NVIDIA GPUs.
	var containerProvider proccontainers.ContainerProvider
	if c.processes == nil && gpuconfig.New().Enabled {
		c.processes = newSysprobeProcesses()
	}
	if c.processes != nil {
		// As in the other GPU checks: not an error, to keep `agent check` working.
		if containerProvider, err = proccontainers.GetSharedContainerProvider(); err != nil {
			log.Errorf("failed to get shared container provider: %v", err)
		}
		log.Info("Collecting per-process metrics of AWS Neuron devices from system-probe")
	} else {
		log.Info("Not collecting per-process metrics of AWS Neuron devices: they need gpu_monitoring.enabled: true in system-probe.yaml")
	}
	workloadTagCache, err := gpu.NewWorkloadTagCacheWithSubsystem(CheckName, c.tagger, c.wmeta, containerProvider, c.telemetryComponent, cfg.GetInt("gpu.workload_tag_cache_size"))
	if err != nil {
		return fmt.Errorf("error creating workload tag cache: %w", err)
	}
	c.workloadTagCache = workloadTagCache
	return nil
}

// Interval returns the scheduling interval of the check, which follows
// gpu.collection_interval_override like the GPU checks.
func (c *Check) Interval() time.Duration {
	if iv := pkgconfigsetup.Datadog().GetInt("gpu.collection_interval_override"); iv > 0 {
		return time.Duration(iv) * time.Second
	}
	return c.CheckBase.Interval()
}

// Run executes the check
func (c *Check) Run() error {
	snd, err := c.GetSender()
	if err != nil {
		return fmt.Errorf("get metric sender: %w", err)
	}
	defer snd.Commit()

	start := time.Now()
	now := c.now()
	devices, err := readDevices(c.sysRoot)
	if err != nil {
		c.emitterTelemetry.CollectionErrors.Inc(string(collectorName), "")
		return fmt.Errorf("read Neuron devices: %w", err)
	}

	// A device without its serial number and name yet, or excluded, is not reported.
	kept := make([]reported, 0, len(devices))
	for _, d := range devices {
		uuid, name, ok := c.identify(d)
		if !ok {
			continue
		}
		if _, excluded := c.excludedDevices[uuid]; excluded {
			continue
		}
		kept = append(kept, reported{d: d, uuid: uuid, name: name})
	}
	devicePIDs, processesRead := c.readProcesses(kept)
	// The per-process counters are timed when system-probe answers, which can take up to
	// the request timeout after the sysfs reads.
	processesAt := now
	if processesRead {
		processesAt = c.processClock()
	}

	results := make([]gpu.CollectorSamples, 0, len(kept))
	names := make(map[string]string, len(kept))
	byIndex := make(map[int]deviceRef, len(kept))
	gpuToProcesses := map[string][]int32{}
	prevBusy, prevProcess := c.prevBusy, c.prevProcess
	c.prevBusy = map[string]counterSnapshot{}
	// A run without per-process counters (system-probe busy or failing) keeps the previous
	// ones, so that the next run still has a rate.
	if processesRead {
		c.prevProcess = map[processKey]counterSnapshot{}
	}
	for _, k := range kept {
		d, uuid, name := k.d, k.uuid, k.name
		names[uuid] = name
		byIndex[d.index] = deviceRef{uuid: uuid}
		samples := deviceSamples(d, c.chip)
		if d.busyPS != nil {
			cur := counterSnapshot{at: now, values: d.busyPS}
			c.prevBusy[uuid] = cur
			if rate, ok := counterRate(prevBusy[uuid], cur, maxBusyPSPerSecond); ok {
				busy := min(rate/(float64(d.cores)*picosecondsPerPercent), 100)
				samples = append(samples, lowGauge("gr_engine_active", busy), lowGauge("sm_active", busy))
			}
		}
		if procs := devicePIDs[d.index]; len(procs) > 0 {
			var workloads []workloadmeta.EntityID
			for _, p := range procs {
				proc := procID{pid: p.PID, start: p.StartTime}
				key := processKey{uuid: uuid, proc: proc}
				workload := workloadmeta.EntityID{Kind: workloadmeta.KindProcess, ID: strconv.Itoa(proc.pid)}
				workloads = append(workloads, workload)
				gpuToProcesses[uuid] = append(gpuToProcesses[uuid], int32(proc.pid))
				samples = append(samples, nvidia.NewMetric("process.memory.usage", float64(p.DeviceMemory), metrics.GaugeType, nvidia.Medium, nil, []workloadmeta.EntityID{workload}))
				cur := counterSnapshot{at: processesAt, values: p.BusyPS}
				c.prevProcess[key] = cur
				if rate, ok := counterRate(prevProcess[key], cur, maxBusyPSPerSecond); ok {
					busy := min(rate/(float64(d.cores)*picosecondsPerPercent), 100)
					samples = append(samples, nvidia.NewMetric("process.sm_active", busy, metrics.GaugeType, nvidia.Medium, nil, []workloadmeta.EntityID{workload}))
				}
			}
			// As for AMD GPUs: the memory limit associated with the processes of the device,
			// so that their usage and the limit share the process tags.
			if limit, ok := memoryLimits[c.chip]; ok && len(workloads) > 0 {
				samples = append(samples, nvidia.NewMetric("memory.limit", limit, metrics.GaugeType, nvidia.Medium, nil, workloads))
			}
		}
		results = append(results, gpu.CollectorSamples{
			Name:          collectorName,
			DeviceUUID:    uuid,
			TelemetryTags: []string{string(collectorName), name},
			Samples:       samples,
		})
	}
	// The collection time covers the sysfs reads, and the system-probe request of
	// per-process metrics.
	duration := time.Since(start)
	for i := range results {
		results[i].Duration = duration
	}

	c.workloadTagCache.MarkStale()
	emitter := gpu.SampleEmitter{
		WorkloadTagCache: c.workloadTagCache,
		RateCalculator:   c.rateCalculator,
		StrictIntervals:  c.strictIntervals,
		Telemetry:        c.emitterTelemetry,
	}
	tags := func(uuid string) []string { return deviceTags(uuid, names[uuid]) }
	if err := emitter.Emit(snd, results, c.gpuToContainers(byIndex, hostTopology(devices)), gpuToProcesses, tags, now); err != nil && logLimitCheck.ShouldLog() {
		log.Warnf("error while sending Neuron device metrics: %s", err)
	}
	return nil
}

// reported is a device reported in a run, with its gpu_uuid and normalized name.
type reported struct {
	d          *device
	uuid, name string
}

// readProcesses returns the processes using each reported device, by host device index,
// from system-probe, and whether system-probe answered. Unreachable devices are not read: system-probe would wait for
// them in a reset. system-probe is asked even with no device to read, so that it
// closes the devices that processes stopped using.
func (c *Check) readProcesses(kept []reported) (map[int][]datastore.Process, bool) {
	if c.processes == nil {
		return nil, false
	}
	request := []datastore.Device{}
	for _, k := range kept {
		if !k.d.unreachable && k.d.cores > 0 {
			request = append(request, datastore.Device{Index: k.d.index, Cores: k.d.cores})
		}
	}
	byDevice, err := c.processes.processes(request)
	if err != nil {
		c.logProcessesError(err)
		return nil, false
	}
	clear(c.loggedProcessErrors) // a later failure is logged again
	return byDevice, true
}

// identify returns the gpu_uuid and the normalized name of a device. The serial
// number and the name read as empty lines while the device resets: the last good ones
// are kept, and a device that never had them is skipped.
func (c *Check) identify(d *device) (string, string, bool) {
	if d.serial != "" {
		c.serials[d.index] = d.serial
	}
	if name := gpuutil.NormalizeGPUDeviceName(d.name); name != "" {
		c.names[d.index] = name
	}
	serial, hasSerial := c.serials[d.index]
	name, hasName := c.names[d.index]
	if !hasSerial || !hasName {
		if !c.warnedSkipped[d.index] {
			log.Warnf("Skipping Neuron device %d until its serial number and name can be read", d.index)
			c.warnedSkipped[d.index] = true
		}
		return "", "", false
	}
	return uuidPrefix + serial, name, true
}

// deviceTags returns the device tags of a Neuron device, with the keys of GPU device tags.
func deviceTags(uuid, name string) []string {
	return []string{
		"gpu_vendor:" + vendor,
		"gpu_uuid:" + uuid,
		"gpu_parent_uuid:" + uuid,
		"gpu_device:" + name,
		"gpu_type:" + name,
		"gpu_architecture:" + name,
		"gpu_slicing_mode:none",
		"gpu_sharing_mode:none",
		"gpu_mig_profile:none",
		"gpu_nvlink_capable:false",
	}
}

// lowGauge returns a device-level gauge sample.
func lowGauge(metric string, value float64, tags ...string) nvidia.Sample {
	return nvidia.NewMetric(metric, value, metrics.GaugeType, nvidia.Low, tags, nil)
}

// deviceSamples returns the device-level samples of a Neuron device that need no
// previous run: the busy time is a rate, computed in Run.
func deviceSamples(d *device, chip string) []nvidia.Sample {
	gauge := lowGauge
	samples := []nvidia.Sample{gauge("device.total", 1)}

	if limit, ok := memoryLimits[chip]; ok {
		samples = append(samples, gauge("memory.limit", limit))
		if used := float64(d.memUsed); d.hasMemUsed && used <= limit {
			samples = append(samples, gauge("memory.free", limit-used), gauge("memory.utilization", used/limit))
		}
	}

	for _, e := range d.ecc {
		metric := "errors.ecc.uncorrected.total"
		if e.corrected {
			metric = "errors.ecc.corrected.total"
		}
		samples = append(samples, gauge(metric, float64(e.value), "memory_location:"+e.location))
	}

	if d.hasTemp {
		samples = append(samples, gauge("temperature", d.temperatureC))
	}
	return samples
}

// deviceRef identifies a device read in this run, by its host device index.
type deviceRef struct {
	uuid string
}

// topology is the layout of all the Neuron devices of the host, including the ones
// that are skipped or excluded from metrics: device plugin IDs number them all.
type topology struct {
	devices  int // devices is the number of devices, the highest index + 1
	physical int // physical is the number of physical NeuronCores of a device
}

// hostTopology returns the topology of the devices read from sysfs. All the devices of
// a host are the same model: the one with the most cores read gives the core count (a
// device resetting can read none).
func hostTopology(devices []*device) topology {
	var t topology
	for _, d := range devices {
		t.devices = max(t.devices, d.index+1)
		t.physical = max(t.physical, d.cores)
	}
	return t
}

// gpuToContainers returns the containers that Kubernetes allocated Neuron devices or
// NeuronCores to, keyed by device UUID. The Neuron device plugin uses the host device
// index as the ID of aws.amazon.com/neuron, and the global logical core index as the
// ID of aws.amazon.com/neuroncore. The Neuron DRA driver (neuron.aws.com) allocates
// whole devices, named neuron-device-<host device index>.
func (c *Check) gpuToContainers(byIndex map[int]deviceRef, topo topology) map[string][]*workloadmeta.Container {
	if len(byIndex) == 0 {
		return nil
	}
	gpuToContainers := make(map[string][]*workloadmeta.Container)
	allocated := c.wmeta.ListContainersWithFilter(hasNeuronResource)
	lnc := nodeLogicalCoreSize(allocated, c.chip, topo)
	for _, container := range allocated {
		if containers.IsDatadogAgentContainer(c.wmeta, container) {
			continue
		}
		matched := make(map[string]struct{})
		for _, resource := range container.ResolvedAllocatedResources {
			ref, ok := matchDevicePluginID(byIndex, topo, resource.Name, resource.ID, lnc)
			if !ok {
				continue
			}
			if _, dup := matched[ref.uuid]; dup {
				continue // two cores of the same device
			}
			matched[ref.uuid] = struct{}{}
			gpuToContainers[ref.uuid] = append(gpuToContainers[ref.uuid], container)
		}
	}
	return gpuToContainers
}

// nodeLogicalCoreSize returns the logical NeuronCore size the device plugin numbers the
// node's cores with. Device plugin 2.34 has no setting for it: it numbered the cores
// with the instance's default size, measured on trn2 (2) and inf2 (1). The containers'
// NEURON_LOGICAL_NC_CONFIG is not used: a workload can set it for its own runtime,
// which does not change the plugin's numbering. The size is lowered only if an
// allocated core ID would not exist with it.
func nodeLogicalCoreSize(allocated []*workloadmeta.Container, chip string, topo topology) int {
	valid := func(size int) bool {
		return size > 0 && topo.physical > 0 && size <= topo.physical && topo.physical%size == 0
	}
	size := defaultLogicalCoreSize(chip)
	if !valid(size) {
		size = 1
	}
	maxCoreID := -1
	for _, container := range allocated {
		for _, resource := range container.ResolvedAllocatedResources {
			if gpuutil.ResourceGPU(resource.Name) == gpuutil.GpuNeuronCore {
				if id, err := strconv.Atoi(strings.TrimSpace(resource.ID)); err == nil {
					maxCoreID = max(maxCoreID, id)
				}
			}
		}
	}
	// Core IDs go up to devices × physical / size - 1: a larger ID means a smaller size.
	for size > 1 && maxCoreID >= topo.devices*topo.physical/size {
		size--
		for size > 1 && !valid(size) {
			size--
		}
	}
	return size
}

// matchDevicePluginID returns the device that a Neuron device plugin ID refers to, if
// it is reported. NeuronCore IDs count logical cores across all the host's devices: a
// device has its physical cores divided by the logical core size (lnc) of them, as
// measured with device plugin 2.34 (4 per Trainium2 device with lnc 2, 2 per
// Inferentia2 device with lnc 1). The Neuron DRA driver (neuron.aws.com) names whole
// devices neuron-device-<host device index>, as measured with DRA driver 1.4.0.
func matchDevicePluginID(byIndex map[int]deviceRef, topo topology, resource, id string, lnc int) (deviceRef, bool) {
	if gpuutil.ResourceGPU(resource) == gpuutil.GpuNeuronDRA {
		suffix, ok := strings.CutPrefix(strings.TrimSpace(id), draDevicePrefix)
		if !ok {
			return deviceRef{}, false // not a whole device
		}
		index, err := strconv.Atoi(suffix)
		if err != nil || index < 0 {
			return deviceRef{}, false
		}
		ref, ok := byIndex[index]
		return ref, ok
	}
	index, err := strconv.Atoi(strings.TrimSpace(id))
	if err != nil || index < 0 {
		return deviceRef{}, false
	}
	switch gpuutil.ResourceGPU(resource) {
	case gpuutil.GpuNeuron, gpuutil.GpuNeuronDevice:
		ref, ok := byIndex[index]
		return ref, ok
	case gpuutil.GpuNeuronCore:
		if lnc <= 0 {
			return deviceRef{}, false
		}
		perDevice := topo.physical / lnc
		if perDevice <= 0 {
			return deviceRef{}, false
		}
		ref, ok := byIndex[index/perDevice]
		return ref, ok
	}
	return deviceRef{}, false
}

// defaultLogicalCoreSize returns the default number of physical cores per logical
// NeuronCore of a chip: Trainium2 and later default to 2.
func defaultLogicalCoreSize(chip string) int {
	switch chip {
	case "trainium2", "trainium3":
		return 2
	default:
		return 1
	}
}

// draDevicePrefix starts the name of a whole device in the Neuron DRA driver's
// ResourceSlices, followed by the host device index.
const draDevicePrefix = "neuron-device-"

// hasNeuronResource reports whether Kubernetes allocated a Neuron device plugin
// resource or a Neuron DRA device to the container.
func hasNeuronResource(container *workloadmeta.Container) bool {
	for _, resource := range container.ResolvedAllocatedResources {
		switch gpuutil.ResourceGPU(resource.Name) {
		case gpuutil.GpuNeuron, gpuutil.GpuNeuronCore, gpuutil.GpuNeuronDevice, gpuutil.GpuNeuronDRA:
			return true
		}
	}
	return false
}
