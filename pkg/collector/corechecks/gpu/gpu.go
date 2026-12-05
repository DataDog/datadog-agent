// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2024-present Datadog, Inc.

//go:build linux && nvml

// Package gpu contains gpu core-check implementation.
package gpu

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/integration"
	tagger "github.com/DataDog/datadog-agent/comp/core/tagger/def"
	telemetry "github.com/DataDog/datadog-agent/comp/core/telemetry/def"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/comp/healthplatform/issues/gpuenvironment"
	healthplatformstore "github.com/DataDog/datadog-agent/comp/healthplatform/store/def"
	"github.com/DataDog/datadog-agent/pkg/aggregator/sender"
	"github.com/DataDog/datadog-agent/pkg/collector/check"
	core "github.com/DataDog/datadog-agent/pkg/collector/corechecks"
	gpumodel "github.com/DataDog/datadog-agent/pkg/collector/corechecks/gpu/model"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/gpu/nodeunschedulable"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/gpu/nvidia"
	pkgconfigsetup "github.com/DataDog/datadog-agent/pkg/config/setup"
	"github.com/DataDog/datadog-agent/pkg/gpu/amd/sysfsroot"
	gpuconfig "github.com/DataDog/datadog-agent/pkg/gpu/config"
	"github.com/DataDog/datadog-agent/pkg/gpu/containers"
	gpuresources "github.com/DataDog/datadog-agent/pkg/gpu/resources"
	ddnvml "github.com/DataDog/datadog-agent/pkg/gpu/safenvml"
	tpudevice "github.com/DataDog/datadog-agent/pkg/gpu/tpu"
	trainiumdevice "github.com/DataDog/datadog-agent/pkg/gpu/trainium"
	proccontainers "github.com/DataDog/datadog-agent/pkg/process/util/containers"
	"github.com/DataDog/datadog-agent/pkg/status/health"
	sysprobeclient "github.com/DataDog/datadog-agent/pkg/system-probe/api/client"
	sysconfigtypes "github.com/DataDog/datadog-agent/pkg/system-probe/config/types"
	"github.com/DataDog/datadog-agent/pkg/util/hostname"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/hostinfo"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	"github.com/DataDog/datadog-agent/pkg/util/option"
)

const (
	gpuMetricsNs = "gpu."

	// draCDISpecsMissingThreshold is how long running DRA claims without readable CDI specs must persist before being reported.
	draCDISpecsMissingThreshold = 5 * time.Minute
)

// logLimitCheck is used to limit the number of times we log messages about streams and cuda events, as that can be very verbose
var logLimitCheck = log.NewLogLimit(20, 10*time.Minute)

// Readiness is shared across GPU check instances for the lifetime of the agent.
type Readiness struct {
	handle *health.Handle
	timer  *time.Timer
}

var _ check.IssueAwareCheck = (*Check)(nil)

// Check represents the GPU check that will be periodically executed via the Run() function
type Check struct {
	core.CheckBase
	resourcePublisher   *gpuresources.Publisher
	readiness           *Readiness
	collectors          []nvidia.Collector               // collectors for NVML metrics
	collectorBuilder    *nvidia.CollectorBuilder         // collectorBuilder builds the collectors and retries the ones that failed to be created
	excludedDeviceUUIDs map[string]struct{}              // excludedDeviceUUIDs contains normalized device UUIDs whose metrics should not be collected
	tagger              tagger.Component                 // Tagger instance to add tags to outgoing metrics
	telemetry           *checkTelemetry                  // Internal telemetry metrics for the check
	wmeta               workloadmeta.Component           // Workloadmeta store to get the list of containers
	deviceTags          map[string][]string              // deviceTags is a map of device UUID to tags
	deviceCache         ddnvml.DeviceCache               // deviceCache is a cache of GPU devices
	spCache             *nvidia.SystemProbeCache         // spCache holds system-probe GPU process metrics
	prmCache            *nvidia.PRMCache                 // prmCache holds system-probe privileged NVLink metrics
	migGrEngineActive   func(string) (float64, error)    // migGrEngineActive reads MIG GPM GRAPHICS_UTIL from system-probe
	gpuConfig           *gpuconfig.Config                // gpuConfig is shared with the system-probe GPU module
	deviceEvtGatherer   *nvidia.DeviceEventsGatherer     // deviceEvtGatherer asynchronously listens for device events and gathers them
	stateChanges        *nvidia.StateChangesGatherer     // stateChanges reads the watched values every second and keeps the events of their changes
	workloadTagCache    *WorkloadTagCache                // workloadTagCache caches workload tags for GPU metrics
	containerProvider   proccontainers.ContainerProvider // containerProvider is used as a fallback to get a PID -> CID mapping when workloadmeta does not have the process data
	rateCalculator      *nvidia.RateCalculator           // rateCalculator calculates the rate of metrics
	strictIntervals     *nvidia.StrictIntervalProcessor  // strictIntervals timestamps metrics that must be emitted on a fixed cadence
	parallelCollectors  bool                             // parallelCollectors controls whether NVML collectors are collected concurrently
	issueReporter       healthplatformstore.Component    // issueReporter reports GPU health issues to the health platform
	nvmlIssueID         string                           // nvmlIssueID is the ID of the NVML issue being reported, kept stable across runs since the resource_id is resolved best-effort; only touched from the Run goroutine
	releaseWindowStart  time.Time                        // releaseWindowStart is when the current NVML release window opened (WARN diagnostics); only touched from the Run goroutine
	sysprobeNvmlState   sysprobeNvmlStateNotifier        // sysprobeNvmlState pushes the release state to the system-probe GPU monitoring probe
	nodeInfo            nodeLabelReader                  // nodeInfo caches the node metadata client (created lazily: NewNodeInfo goes through kubelet.GetKubeUtil); only touched from the Run goroutine
	driverEventsEnabled bool                             // driverEventsEnabled is true when driver events are requested from system-probe
	sysprobeData        *sysprobeDataTracker             // sysprobeData tracks failures of the system-probe data sources; only touched from the Run goroutine
	draCDIMissingSince  time.Time                        // draCDIMissingSince is when running DRA claims without readable CDI specs were first seen; only touched from the Run goroutine
	hostname            string                           // hostname scopes health issue IDs to this host, resolved lazily; only touched from the Run goroutine
	skipNVML            bool                             // skipNVML is set in Configure when the host has AMD GPUs but no NVIDIA GPU, Cloud TPUs or AWS Neuron devices: there is nothing for NVML to collect, so Run returns before loading it
	sysRoot             string                           // sysRoot is the sysfs root used to read the PCI inventory
	nodeUnschedulable   *nodeunschedulable.Cache         // nodeUnschedulable is the unschedulable state of the node, nil when gpu.unschedulable_nodes.enabled is false; refreshed before the collectors run
}

type checkTelemetry struct {
	collectorTelemetry *nvidia.CollectorTelemetry // collectorTelemetry holds specific telemetry for the collectors, it will also be passed to the collector dependencies
	metrics            *checkTelemetryMetrics     // metrics holds the metrics for the check
	component          telemetry.Component        // telemetry component, used to create the telemetry metrics
	nvmlState          *ddnvml.NvmlStateTelemetry // nvmlState tracks the state of the NVML library
}

type checkTelemetryMetrics struct {
	metricsSent                telemetry.Counter
	duplicateMetrics           telemetry.Counter
	activeMetrics              telemetry.Gauge
	missingContainerGpuMapping telemetry.Counter
	containerMappingFailurePct telemetry.Gauge
	deviceCount                telemetry.Gauge // emitted as a telemetry metric too in order to send it through COAT
	gdsReadErrors              telemetry.Counter
}

// NewReadiness registers GPU readiness before the health probe server and checks start.
// The returned state must be shared across check cancellations and reloads.
// The timeout also applies while NVML is released for a GPU reset.
// A non-positive timeout disables the readiness check.
func NewReadiness(timeout time.Duration) *Readiness {
	if timeout <= 0 {
		return nil
	}
	handle := health.RegisterReadiness(CheckName, health.Once)
	timer := time.AfterFunc(timeout, func() {
		select {
		case <-handle.C:
		default:
		}
	})
	return &Readiness{handle: handle, timer: timer}
}

// Factory creates a new check factory
func Factory(tagger tagger.Component, telemetry telemetry.Component, wmeta workloadmeta.Component, readiness *Readiness) option.Option[func() check.Check] {
	return option.New(func() check.Check {
		return newCheck(tagger, telemetry, wmeta, readiness)
	})
}

func newCheck(tagger tagger.Component, telemetry telemetry.Component, wmeta workloadmeta.Component, readiness *Readiness) check.Check {
	return &Check{
		CheckBase:           core.NewCheckBase(CheckName),
		readiness:           readiness,
		tagger:              tagger,
		telemetry:           newCheckTelemetry(telemetry),
		wmeta:               wmeta,
		deviceTags:          make(map[string][]string),
		excludedDeviceUUIDs: make(map[string]struct{}),
		deviceCache:         ddnvml.NewDeviceCache(),
		collectorBuilder:    nvidia.NewCollectorBuilder(),
		rateCalculator:      nvidia.NewRateCalculator(),
		strictIntervals:     nvidia.NewStrictIntervalProcessor(0),
		sysprobeNvmlState:   newSysprobeNvmlStateNotifier(),
		sysprobeData:        newSysprobeDataTracker(),
	}
}

// NewCheck creates a new GPU check instance. This is exported for integration testing.
func NewCheck(tagger tagger.Component, telemetry telemetry.Component, wmeta workloadmeta.Component) check.Check {
	return newCheck(tagger, telemetry, wmeta, nil)
}

// SetContainerProvider sets the container provider on the Check.
// This is exported for integration testing.
func (c *Check) SetContainerProvider(provider proccontainers.ContainerProvider) {
	c.containerProvider = provider
}

// SetIssueReporter implements check.IssueAwareCheck.
func (c *Check) SetIssueReporter(reporter healthplatformstore.Component) {
	c.issueReporter = reporter
}

func newCheckTelemetry(tm telemetry.Component) *checkTelemetry {
	return &checkTelemetry{
		metrics:            newCheckTelemetryMetrics(tm),
		component:          tm,
		nvmlState:          ddnvml.NewNvmlStateTelemetry(tm),
		collectorTelemetry: nvidia.NewCollectorTelemetry(tm),
	}
}

func newCheckTelemetryMetrics(tm telemetry.Component) *checkTelemetryMetrics {
	return &checkTelemetryMetrics{
		metricsSent:                tm.NewCounter(CheckName, "metrics_sent", []string{"collector"}, "Number of GPU metrics sent"),
		activeMetrics:              tm.NewGauge(CheckName, "active_metrics", nil, "Number of active metrics"),
		duplicateMetrics:           tm.NewCounter(CheckName, "duplicate_metrics", []string{"device"}, "Number of duplicate metrics removed from NVML collectors due to priority de-duplication"),
		missingContainerGpuMapping: tm.NewCounter(CheckName, "missing_container_gpu_mapping", []string{"container_name"}, "Number of containers with no matching GPU device"),
		containerMappingFailurePct: tm.NewGauge(CheckName, "container_gpu_mapping_failure_pct", nil, "Percentage of GPU containers whose devices could not be fully matched in the last check run"),
		deviceCount:                tm.NewGauge(CheckName, "device_total", append([]string{"gpu_sharing_mode"}, nvidia.DeviceTelemetryTagNames...), "Number of physical GPU devices"),
		gdsReadErrors:              tm.NewCounter(CheckName, "gds_read_errors", []string{"reason"}, "Number of failures reading or parsing the GPUDirect Storage driver stats"),
	}
}

// Configure parses the check configuration and init the check
func (c *Check) Configure(senderManager sender.SenderManager, _ uint64, config, initConfig integration.Data, source string, provider string) error {
	// Check if GPU check is enabled (follows SBOM pattern)
	if !pkgconfigsetup.Datadog().GetBool("gpu.enabled") {
		return errors.New("GPU check is disabled")
	}

	if err := c.CommonConfigure(senderManager, initConfig, config, source, provider); err != nil {
		return err
	}

	c.gpuConfig = gpuconfig.New()
	if err := c.configureResources(); err != nil {
		return err
	}
	for _, collectorName := range c.gpuConfig.DisabledCollectors {
		if collectorName != gdsCollectorName && !nvidia.IsCollectorName(collectorName) {
			log.Warnf("invalid disabled collector: %s", collectorName)
			continue
		}
		log.Infof("Collector %s is disabled by configuration", collectorName)
	}
	c.excludedDeviceUUIDs = make(map[string]struct{})
	for _, deviceUUID := range pkgconfigsetup.Datadog().GetStringSlice("gpu.excluded_devices") {
		c.excludedDeviceUUIDs[strings.ToLower(deviceUUID)] = struct{}{}
		log.Infof("GPU device %s is excluded by configuration", deviceUUID)
	}
	c.parallelCollectors = pkgconfigsetup.Datadog().GetBool("gpu.parallel_collectors")
	if c.sysRoot == "" {
		// Tests set the root before Configure; otherwise honor HOST_SYS and /host/sys in containers,
		// falling back to /sys when that root has no devices.
		c.sysRoot = sysfsroot.DeviceSysFSRoot()
	}
	// With no NVIDIA GPU, NVML would only fail on every run.
	c.skipNVML = hasOnlyAMDGPUs(c.sysRoot)
	if c.skipNVML && !pkgconfigsetup.Datadog().GetBool("gpu.amd.enabled") {
		log.Warn("All GPUs on this host are AMD and gpu.amd.enabled is false: set it to true (DD_GPU_AMD_ENABLED) to monitor them with the AMD GPU check")
	} else if c.skipNVML {
		log.Info("All GPUs on this host are AMD: the AMD GPU check collects them, the NVIDIA GPU check stays idle")
	} else if tpudevice.HasTPU(c.sysRoot) {
		// TPU hosts have no NVIDIA GPU.
		c.skipNVML = true
		if !pkgconfigsetup.Datadog().GetBool("gpu.tpu.enabled") {
			log.Warn("This host has Cloud TPUs and gpu.tpu.enabled is false: set it to true (DD_GPU_TPU_ENABLED) to monitor them with the TPU check")
		} else {
			log.Info("This host has Cloud TPUs: the TPU check collects them, the NVIDIA GPU check stays idle")
		}
	} else if trainiumdevice.HasDevices(c.sysRoot) {
		// AWS Neuron (Trainium, Inferentia2) hosts have no NVIDIA GPU.
		c.skipNVML = true
		if !pkgconfigsetup.Datadog().GetBool("gpu.trainium.enabled") {
			log.Warn("This host has AWS Neuron devices and gpu.trainium.enabled is false: set it to true (DD_GPU_TRAINIUM_ENABLED) to monitor them with the Trainium check")
		} else {
			log.Info("This host has AWS Neuron devices: the Trainium check collects them, the NVIDIA GPU check stays idle")
		}
	}
	c.strictIntervals = nvidia.NewStrictIntervalProcessor(c.gpuConfig.StaticMetricsReportingInterval)
	if c.parallelCollectors {
		log.Infof("Enabled concurrent NVML collector collection")
	}

	if c.containerProvider == nil {
		// Do not re-set the container provider if it is already set. It would be better to have it as an argument like the tagger and wmeta,
		// but because it's not componentized yet with FX, we need to do it this way (see service discovery check for a similar pattern).
		containerProvider, err := proccontainers.GetSharedContainerProvider()
		if err != nil {
			// Do not return an error here, as it would prevent the check from running in standalone mode (with `agent check run`)
			log.Errorf("failed to get shared container provider: %v", err)
		}
		c.containerProvider = containerProvider
	}

	workloadTagCacheSize := pkgconfigsetup.Datadog().GetInt("gpu.workload_tag_cache_size")
	workloadTagCache, err := NewWorkloadTagCache(c.tagger, c.wmeta, c.containerProvider, c.telemetry.component, workloadTagCacheSize)
	if err != nil {
		return fmt.Errorf("error creating workload tag cache: %w", err)
	}
	c.workloadTagCache = workloadTagCache

	c.spCache = nil
	c.prmCache = nil
	c.migGrEngineActive = nil
	c.driverEventsEnabled = false
	c.sysprobeData = newSysprobeDataTracker()
	var driverEventsSource nvidia.DriverEventsSource
	if c.gpuConfig.Enabled {
		if c.gpuConfig.EnableEBPFProbes || c.gpuConfig.PRMEndpointEnabled || c.gpuConfig.DriverEventsEnabled || c.gpuConfig.MigGrEndpointEnabled {
			client := nvidia.NewSystemProbeClient()
			if c.gpuConfig.MigGrEndpointEnabled {
				c.migGrEngineActive = newMigGrEngineActiveReader(client)
			}
			if c.gpuConfig.EnableEBPFProbes {
				log.Info("GPU monitoring probe is enabled in system-probe, creating ebpf collectors for all devices")
				c.spCache = nvidia.NewSystemProbeCache(client)
			}
			if c.gpuConfig.PRMEndpointEnabled {
				c.prmCache = nvidia.NewPRMCache(client)
			}
			if c.gpuConfig.DriverEventsEnabled {
				driverEventsSource = nvidia.NewDriverEventsCache(client)
				c.driverEventsEnabled = true
			}
		}
	}
	c.deviceEvtGatherer = nvidia.NewDeviceEventsGatherer(driverEventsSource)
	c.nodeUnschedulable = nodeunschedulable.New(pkgconfigsetup.Datadog())
	c.stateChanges = nvidia.NewStateChangesGatherer(c.deviceCache,
		&nvidia.CollectorDependencies{Workloadmeta: c.wmeta, NodeUnschedulable: c.nodeUnschedulable})

	return nil
}

// ensureInitCollectors initializes the NVML library and the collectors if they are not already initialized.
// It returns an error if the initialization fails.
func (c *Check) ensureInitCollectors() error {
	// the list of devices can change over time, so grab the latest and:
	// - remove collectors for the devices that are not present anymore
	// - collect devices for which a new collector must be added
	devices, err := c.deviceCache.All()
	if err != nil {
		return fmt.Errorf("failed to retrieve physical devices: %w", err)
	}
	curDevices := map[string]ddnvml.Device{}
	var includedDevices []ddnvml.Device
	for _, d := range devices {
		deviceUUID := d.GetDeviceInfo().UUID
		if c.isDeviceExcluded(deviceUUID) {
			continue
		}
		curDevices[deviceUUID] = d
		includedDevices = append(includedDevices, d)
	}

	// discard collectors of devices that are no more available
	collectors := []nvidia.Collector{}
	collectorUUIDs := map[string]struct{}{}
	for _, c := range c.collectors {
		deviceUUID := c.Device().GetDeviceInfo().UUID
		if _, ok := curDevices[deviceUUID]; ok {
			collectors = append(collectors, c)
			collectorUUIDs[deviceUUID] = struct{}{}
		}
	}

	deps := &nvidia.CollectorDependencies{
		DeviceEventsGatherer: c.deviceEvtGatherer,
		StateChangesGatherer: c.stateChanges,
		SystemProbeCache:     c.spCache,
		PRMCache:             c.prmCache,
		MigGrEngineActive:    c.migGrEngineActive,
		NodeUnschedulable:    c.nodeUnschedulable,
		Telemetry:            c.telemetry.collectorTelemetry,
		Workloadmeta:         c.wmeta,
		Config:               *c.gpuConfig,
	}

	// figure out which devices do not have a collector yet and build new ones accordingly
	missingDevices := []ddnvml.Device{}
	for uuid, d := range curDevices {
		if _, ok := collectorUUIDs[uuid]; !ok {
			missingDevices = append(missingDevices, d)
		}
	}
	if len(missingDevices) > 0 {
		collectors = append(collectors, c.collectorBuilder.Build(missingDevices, deps)...)
	}

	collectors = append(collectors, c.collectorBuilder.RetryFailed(includedDevices, deps)...)

	c.collectors = collectors
	c.deviceTags = nvidia.GetDeviceTagsMapping(c.deviceCache, c.tagger)
	return nil
}

func (c *Check) isDeviceExcluded(deviceUUID string) bool {
	_, excluded := c.excludedDeviceUUIDs[strings.ToLower(deviceUUID)]
	return excluded
}

// Cancel stops the check
func (c *Check) Cancel() {
	if c.deviceEvtGatherer != nil {
		if err := c.deviceEvtGatherer.Stop(); err != nil {
			log.Warnf("error stopping event set gatherer: %v", err)
		}
	}
	if c.stateChanges != nil {
		c.stateChanges.Stop()
	}

	// NVML is deliberately not shut down here: the singleton is shared with
	// the workloadmeta nvml collector, which re-initializes it on its next
	// pull.

	// The released flag is process-wide and only Run() clears it, so a check
	// canceled mid-window would latch it forever — every NVML user in the
	// process blocked until an agent restart. force=true because the drain
	// deference needs a later Run() to retry and there is none.
	if ddnvml.IsNVMLReleased() {
		c.reacquireNVML(true)
	}

	c.CheckBase.Cancel()
}

// Interval returns the scheduling interval for the check. When
// gpu.collection_interval_override (DD_GPU_COLLECTION_INTERVAL_OVERRIDE) is set to
// a positive number of seconds it overrides the cadence, taking precedence over
// the instance's min_collection_interval. Otherwise the check falls back to the
// instance's min_collection_interval / default.
func (c *Check) Interval() time.Duration {
	if iv := pkgconfigsetup.Datadog().GetInt("gpu.collection_interval_override"); iv > 0 {
		return time.Duration(iv) * time.Second
	}
	return c.CheckBase.Interval()
}

// Run executes the check. Configure must have been called before and returned no errors, otherwise
// we will panic here as we assume certain components have been initialized.
func (c *Check) Run() error {
	// On hosts whose GPUs are all AMD, or that have Cloud TPUs, collected by the
	// AMD GPU and TPU checks, NVML is not expected: skip it entirely. The check stays loaded rather than
	// refusing in Configure, so it resolves an NVML issue raised before (the
	// issue reporter is only set before runs) and does not show as a loading
	// error in the agent status.
	if c.skipNVML {
		if c.issueReporter != nil {
			c.resolveNvmlIssues("")
			c.nvmlIssueID = ""
		}
		c.updateDeviceCountTelemetry(nil)
		return nil
	}

	// GPUDirect Storage driver stats do not depend on NVML, so they are
	// collected before the NVML release window and NVML failures below, keeping
	// their series continuous through a GPU reset. AMD/TPU-only hosts (returned
	// above) have no nvidia-fs. Reading the procfs file never blocks on NVML.
	snd, sndErr := c.GetSender()
	if sndErr == nil {
		// Commit the metrics even in case of an error
		defer snd.Commit()
		c.emitGDSMetrics(snd)
	}

	// While an NVML release window is active, release NVML and skip
	// collection so a GPU reset can proceed; re-acquire when the signals clear.
	if c.shouldReleaseNVML() {
		// Release exactly once per window; the global released state also
		// covers an instance recreated mid-window (autoconfig reload).
		if !ddnvml.IsNVMLReleased() {
			c.releaseNVML()
		}
		// Renew the system-probe release lease (system-probe is an
		// independent NVML client in a separate process); a failed renewal
		// just means its lease expires on its own.
		//
		// Only once the local release actually took effect: releaseNVML bails
		// out on a ReleaseNVML error without arming the flag, and the
		// window-closed path below is gated on that same flag — so leasing
		// system-probe here would pause it with nothing left to send the
		// false push, until the lease expired on its own.
		if ddnvml.IsNVMLReleased() {
			if err := c.pushNvmlStateToSysprobe(gpumodel.NvmlStateReleased); err != nil {
				if logLimitCheck.ShouldLog() {
					log.Warnf("error propagating the NVML release to the system-probe GPU monitoring probe: %v", err)
				}
			}
		}
		// Warnf, not log.Warnf: this also puts the window in `agent status`
		// and turns the check's service check to WARNING, which is where
		// someone looks first when GPU metrics stop. Emitted every cycle
		// rather than rate-limited because GetWarnings drains the list each
		// run, so a rate-limited warning would leave the status blank
		// exactly in between. How long the window has been open is included
		// so a stuck signal is diagnosable.
		var since string
		if !c.releaseWindowStart.IsZero() {
			since = " for " + time.Since(c.releaseWindowStart).Round(time.Second).String()
		}
		_ = c.Warnf("NVML release window active%s (GPU reset in progress or requested); GPU collection paused until it completes", since)
		// Keep the NVML telemetry current before skipping the rest of the run:
		// this is the only core-check caller of Check(), and the released gauge
		// exists precisely to make this window observable. Skipping it would
		// leave that gauge at 0 for the whole window and freeze
		// library_unavailable at whatever it held when the window opened.
		c.telemetry.nvmlState.Check()
		return nil
	}
	if ddnvml.IsNVMLReleased() {
		// The release window closed: the device cache re-enumerates in the
		// Refresh below, and the event gatherer restarts at the !Started() guard.
		c.reacquireNVML(false)
		log.Info("NVML release window closed; resuming GPU collection")
	}

	currentExecutionTime := time.Now()

	// NVML readiness is independent of metric sender availability.
	c.telemetry.nvmlState.Check()
	c.syncNvmlHealthIssue(c.telemetry.nvmlState.Unavailable(), c.telemetry.nvmlState.LastNvmlInitSuccess())
	if c.telemetry.nvmlState.LastNvmlInitSuccess() && c.readiness != nil {
		c.readiness.timer.Stop()
		select {
		case <-c.readiness.handle.C:
		default:
		}
	}

	if sndErr != nil {
		return fmt.Errorf("get metric sender: %w", sndErr)
	}

	if err := c.deviceCache.Refresh(); err != nil {
		return fmt.Errorf("failed to refresh device cache: %w", err)
	}
	if c.resourcePublisher != nil {
		if err := c.resourcePublisher.Publish(currentExecutionTime, snd); err != nil {
			_ = c.Warnf("GPU resource publication failed: %v", err)
		}
	}

	physicalDevices, err := c.deviceCache.AllPhysicalDevices()
	if err != nil && logLimitCheck.ShouldLog() {
		log.Warnf("failed to get physical devices: %v", err)
	}
	c.updateDeviceCountTelemetry(physicalDevices)

	// Refresh system-probe data before collecting metrics.
	if c.spCache != nil && c.gpuConfig.EnableEBPFProbes {
		err := c.spCache.Refresh()
		c.sysprobeData.record(gpuenvironment.SystemProbeSourceEBPF, err, currentExecutionTime)
		if err != nil && logLimitCheck.ShouldLog() {
			log.Warnf("error refreshing system-probe stats cache: %v", err)
			// Continue with NVML-only metrics, SP collectors will return empty metrics
		}
	}

	if c.prmCache != nil {
		err := c.prmCache.Refresh()
		c.sysprobeData.record(gpuenvironment.SystemProbeSourcePRM, err, currentExecutionTime)
		if err != nil && logLimitCheck.ShouldLog() {
			log.Warnf("error refreshing PRM cache: %v", err)
		}
	}

	if c.nodeUnschedulable != nil {
		c.nodeUnschedulable.Refresh(currentExecutionTime)
	}

	// start device event gatherer if we have not already
	if !c.deviceEvtGatherer.Started() {
		if err := c.deviceEvtGatherer.Start(); err != nil {
			log.Warnf("error starting device events collection: %v", err)
		} else {
			// The (re)started gatherer has a fresh event set: reset the
			// collectors' registration latch, or XID collection would silently
			// stay off. Only on success: resetting also skips the collectors'
			// registration backoff.
			nvidia.ResetEventRegistrations(c.collectors)
		}
	}

	// The state changes gatherer is stopped while NVML is released, and not started at all
	// when its collector is disabled: nothing would take its events.
	if nvidia.StateChangesEnabled(*c.gpuConfig) {
		c.stateChanges.Start()
	}

	// Attempt refreshing device events. Only the system-probe driver events
	// source returns errors here.
	err = c.deviceEvtGatherer.Refresh(currentExecutionTime)
	if c.driverEventsEnabled {
		c.sysprobeData.record(gpuenvironment.SystemProbeSourceDriverEvents, err, currentExecutionTime)
	}
	if err != nil && logLimitCheck.ShouldLog() {
		log.Warnf("error refreshing device events cache: %v", err)
		// Might cause empty metrics in collectors depending on device events
	}
	c.syncSysprobeDataHealthIssue(currentExecutionTime)

	// Make sure workload tag resolution attempts retrieving the most up to date values.
	// Stale cache entries (from previous runs) might still be used as a fallback.
	c.workloadTagCache.MarkStale()

	// build the mapping of GPU devices -> containers to allow tagging device
	// metrics with the tags of containers that are using them
	gpuToContainersMap := c.getGPUToContainersMap(currentExecutionTime)
	gpuToProcessesMap := c.getGPUToProcessesMap()

	if err := c.emitMetrics(snd, gpuToContainersMap, gpuToProcessesMap, currentExecutionTime); err != nil && logLimitCheck.ShouldLog() {
		log.Warnf("error while sending gpu metrics: %s", err)
	}

	return nil
}

func (c *Check) syncNvmlHealthIssue(unavailable bool, nvmlInitSuccess bool) {
	if c.issueReporter == nil {
		return
	}

	if !unavailable {
		// Only mark the issue as resolved if we had a successful init of the
		// NVML library. unavailable is only true after a certain amount of
		// time, so we can't rely on that being false to resolve the issue. For
		// example, after an agent restart, we would resolve the issue too early
		// (unavailable will be false at the start) even if the NVML library is
		// not available still.
		if nvmlInitSuccess {
			c.resolveNvmlIssues("")
			c.nvmlIssueID = ""
		}
		return
	}

	context := map[string]string{
		"reason": gpuenvironment.ReasonNvmlUnavailable,
	}
	issue, buildErr := gpuenvironment.NewGPUEnvironmentIssue().BuildIssue(context)
	if buildErr != nil {
		log.Warnf("failed to build GPU NVML health issue: %v", buildErr)
		return
	}
	if c.nvmlIssueID == "" {
		c.nvmlIssueID = c.gpuHealthIssueID(gpuenvironment.ReasonNvmlUnavailable)
	}
	issue.Id = c.nvmlIssueID

	if err := c.issueReporter.ReportIssue(issue); err != nil {
		log.Warnf("failed to report GPU NVML health issue: %v", err)
		return
	}
	c.resolveNvmlIssues(c.nvmlIssueID)
}

// resolveNvmlIssues resolves every active NVML issue except keep. Active issues
// are looked up by name rather than by recomputing the id, so that issues
// persisted by a previous run (possibly with another discriminator, or the
// legacy unscoped id) are resolved too.
func (c *Check) resolveNvmlIssues(keep string) {
	prefix := gpuenvironment.IssueID + ":" + gpuenvironment.ReasonNvmlUnavailable
	for _, issueID := range c.issueReporter.GetActiveIssueIDsByIssueName(gpuenvironment.IssueName) {
		if issueID != keep && strings.HasPrefix(issueID, prefix) {
			_ = c.issueReporter.ResolveIssue(issueID)
		}
	}
}

func (c *Check) syncSysprobeDataHealthIssue(now time.Time) {
	if c.issueReporter == nil {
		return
	}

	failures := c.sysprobeData.failures(now)
	if len(failures) == 0 {
		c.resolveIssuesByName(gpuenvironment.SystemProbeDataIssueName, "")
		return
	}

	issue, err := gpuenvironment.NewSystemProbeDataIssue().BuildIssue(failures)
	if err != nil {
		if logLimitCheck.ShouldLog() {
			log.Warnf("failed to build GPU system-probe data health issue: %v", err)
		}
		return
	}
	// The failures can be specific to this host, such as NVML errors, so the
	// issue is scoped per host and not per Agent deployment.
	issue.Id = scopedIssueID(gpuenvironment.SystemProbeDataIssueID, c.agentHostname())
	c.resolveIssuesByName(gpuenvironment.SystemProbeDataIssueName, issue.Id)

	if err := c.issueReporter.ReportIssue(issue); err != nil && logLimitCheck.ShouldLog() {
		log.Warnf("failed to report GPU system-probe data health issue: %v", err)
	}
}

// scopedIssueID returns base suffixed with a hash of scope. The backend
// deduplicates Agent Health issues by ID alone, so the ID must include the host
// or Agent deployment the issue applies to.
func scopedIssueID(base, scope string) string {
	h := fnv.New64a()
	_, _ = h.Write([]byte(scope))
	return fmt.Sprintf("%s:%016x", base, h.Sum64())
}

// agentHostname returns the Agent hostname, or the OS hostname if it cannot be
// resolved.
func (c *Check) agentHostname() string {
	if c.hostname != "" {
		return c.hostname
	}

	name, err := hostname.Get(context.TODO())
	if err != nil {
		if logLimitCheck.ShouldLog() {
			log.Warnf("failed to get the Agent hostname for GPU health issue IDs, using the OS hostname: %v", err)
		}
		name, _ = os.Hostname()
	}
	c.hostname = name
	return name
}

// resolveIssuesByName resolves all active issues named issueName except keepID.
// Resolving by name also clears issues reported with a different scope, such
// as before the Agent deployment was identified or before a restart.
func (c *Check) resolveIssuesByName(issueName, keepID string) {
	for _, id := range c.issueReporter.GetActiveIssueIDsByIssueName(issueName) {
		if id != keepID {
			_ = c.issueReporter.ResolveIssue(id)
		}
	}
}

// gpuHealthIssueID scopes the issue to the resource_id the outbound report
// carries, so agents on different resources don't share the same id.
func (c *Check) gpuHealthIssueID(reason string) string {
	return gpuenvironment.IssueID + ":" + reason + ":" + c.issueReporter.ResourceID()
}

// PCI identifiers used to tell from the PCI inventory whether a host only has
// AMD GPUs. GPUs have the display controller (0x03: VGA 0x0300, 3D controller
// 0x0302) or processing accelerator (0x12) base class. NVIDIA data center GPUs,
// including those of Grace superchips (GH200, GB200), are 3D controllers;
// NVSwitch devices are bridges (0x06) and are not GPUs.
const (
	pciVendorAMD                  = 0x1002
	pciVendorNVIDIA               = 0x10de
	pciClassDisplayController     = 0x03
	pciClassProcessingAccelerator = 0x12
)

// hasOnlyAMDGPUs reports whether the PCI inventory under sysRoot
// (<sysRoot>/bus/pci/devices) has at least one AMD GPU and no NVIDIA GPU. When
// it does, the NVIDIA GPU check stays idle and leaves the host to the AMD GPU
// check.
//
// It reads the PCI bus rather than driver state, so that:
//   - an NVIDIA GPU counts even if its driver is missing or broken: the NVIDIA
//     check then keeps running and reports the NVML issue;
//   - NVIDIA functions that are not GPUs (audio, network adapters, NVSwitch)
//     do not count.
//
// Any doubt keeps the NVIDIA check running as it would without AMD support:
// an unreadable inventory (for example in a container that does not mount the
// host /sys at /host/sys) or an unreadable or unparsable vendor or class
// attribute returns false.
//
// NVIDIA GPUs that are not PCI devices, such as the Jetson integrated GPU, are
// not seen; the Jetson check monitors those. The Check calls this once, in
// Configure: a GPU hot-plugged later is only taken into account after an agent
// restart.
func hasOnlyAMDGPUs(sysRoot string) bool {
	pciDir := filepath.Join(sysRoot, "bus", "pci", "devices")
	entries, err := os.ReadDir(pciDir)
	if err != nil {
		return false
	}
	hasAMDGPU := false
	for _, entry := range entries {
		// The kernel exposes vendor as "0x10de\n" and class as "0x030200\n":
		// base class, subclass and programming interface, one byte each.
		vendor, err := readPCIAttribute(filepath.Join(pciDir, entry.Name(), "vendor"), 16)
		if err != nil {
			return false
		}
		if vendor != pciVendorAMD && vendor != pciVendorNVIDIA {
			continue
		}
		class, err := readPCIAttribute(filepath.Join(pciDir, entry.Name(), "class"), 24)
		if err != nil {
			return false
		}
		if baseClass := class >> 16; baseClass != pciClassDisplayController && baseClass != pciClassProcessingAccelerator {
			continue
		}
		if vendor == pciVendorNVIDIA {
			// One NVIDIA GPU is enough: the NVIDIA check has work to do.
			return false
		}
		hasAMDGPU = true
	}
	return hasAMDGPU
}

func readPCIAttribute(path string, bits int) (uint64, error) {
	content, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	return strconv.ParseUint(strings.TrimSpace(string(content)), 0, bits)
}

func (c *Check) getGPUToContainersMap(now time.Time) map[string][]*workloadmeta.Container {
	allPhysicalDevices, err := c.deviceCache.AllPhysicalDevices()
	if err != nil {
		if logLimitCheck.ShouldLog() {
			log.Warnf("Error getting all physical devices: %s", err)
		}
		return nil
	}
	gpuToContainers := make(map[string][]*workloadmeta.Container, len(allPhysicalDevices))
	var gpuContainers, unmatchedContainers int
	hasDRAClaims := false

	for _, container := range c.wmeta.ListContainersWithFilter(containers.HasGPUs) {
		if containers.IsDatadogAgentContainer(c.wmeta, container) {
			log.Debugf("Container %s is a Datadog container, skipping for device assignment", container.Name)
			continue
		}
		if containers.IsKAIReservationContainer(c.wmeta, container) {
			log.Debugf("Container %s belongs to a KAI Scheduler reservation pod, skipping for device assignment", container.Name)
			continue
		}

		if containers.IsUtilityOnlyContainer(container) {
			log.Debugf("Container %s declares utility-only NVIDIA driver capabilities, skipping for device assignment", container.Name)
			continue
		}

		gpuContainers++
		if containers.HasRunningNvidiaDRAGPUClaim(container) {
			hasDRAClaims = true
		}

		containerDevices, err := containers.MatchContainerDevices(container, allPhysicalDevices)
		if err != nil {
			unmatchedContainers++
			c.telemetry.metrics.missingContainerGpuMapping.Inc(container.Name)
		}

		// despite an error, we still might have some devices assigned to the container
		// we also assume that each device can be assigned to only one container, and we store only the first one
		for _, device := range containerDevices {
			deviceID := device.GetDeviceInfo().UUID
			gpuToContainers[deviceID] = append(gpuToContainers[deviceID], container)
		}
	}

	failurePct := 0.0
	if gpuContainers > 0 {
		failurePct = 100 * float64(unmatchedContainers) / float64(gpuContainers)
	}
	c.telemetry.metrics.containerMappingFailurePct.Set(failurePct)

	c.syncDRACDIHealthIssue(hasDRAClaims, now)

	return gpuToContainers
}

// syncDRACDIHealthIssue reports an issue when running containers hold NVIDIA
// DRA GPU claims and no CDI spec directory contains readable NVIDIA DRA claim
// specs, for at least draCDISpecsMissingThreshold.
//
// Both conditions are needed. The CDI spec directory alone is not a signal: on
// nodes that do not use DRA it is empty or not mounted at all. A running claim
// means that the NVIDIA DRA driver has written its spec, so finding none means
// that the Agent cannot see the directory the driver writes to. Claims that the
// NVML collector already mapped to devices count too: it keeps that mapping
// while the claim exists, so losing the specs only affects the containers
// started afterwards, and the issue should be reported before they start.
//
// The threshold avoids reporting the window in which the last claim spec has
// been removed but its container is still listed as running.
//
// The issue is scoped to the Agent deployment, not the host: the CDI spec
// directory is mounted by the Agent DaemonSet and the CDI root is set by the
// NVIDIA DRA driver deployment, so all affected nodes share the cause and the
// fix. As a consequence, an affected node that stops having DRA claims resolves
// the issue for all nodes until another affected node reports it again.
func (c *Check) syncDRACDIHealthIssue(hasDRAClaims bool, now time.Time) {
	if c.issueReporter == nil {
		return
	}

	var specsErr error
	if hasDRAClaims {
		specsErr = containers.CheckNvidiaDRACDISpecs()
	}
	if specsErr == nil {
		c.draCDIMissingSince = time.Time{}
		c.resolveIssuesByName(gpuenvironment.DRACDIIssueName, "")
		return
	}

	if c.draCDIMissingSince.IsZero() {
		c.draCDIMissingSince = now
	}
	if now.Sub(c.draCDIMissingSince) < draCDISpecsMissingThreshold {
		return
	}

	issue, err := gpuenvironment.NewDRACDIIssue().BuildIssue(map[string]string{
		gpuenvironment.DRACDIContextKeySearchedPaths: strings.Join(containers.CDISpecDirs, ","),
		gpuenvironment.DRACDIContextKeyError:         specsErr.Error(),
	})
	if err != nil {
		if logLimitCheck.ShouldLog() {
			log.Warnf("failed to build GPU DRA CDI health issue: %v", err)
		}
		return
	}
	issue.Id = scopedIssueID(gpuenvironment.DRACDIIssueID, c.issueReporter.IssueDiscriminator(c.agentHostname()))
	c.resolveIssuesByName(gpuenvironment.DRACDIIssueName, issue.Id)

	if err := c.issueReporter.ReportIssue(issue); err != nil && logLimitCheck.ShouldLog() {
		log.Warnf("failed to report GPU DRA CDI health issue: %v", err)
	}
}

// getGPUToProcessesMap returns the mapping of GPU device UUIDs to the PIDs of the processes using them
func (c *Check) getGPUToProcessesMap() map[string][]int32 {
	return GPUToProcessesMap(c.wmeta.ListGPUs())
}

func (c *Check) emitMetrics(snd sender.Sender, gpuToContainersMap map[string][]*workloadmeta.Container, gpuToProcessesMap map[string][]int32, currentExecutionTime time.Time) error {
	err := c.ensureInitCollectors()
	if err != nil {
		return fmt.Errorf("failed to initialize NVML collectors: %w", err)
	}

	var collectorResults []CollectorSamples
	if c.parallelCollectors {
		collectorResults = collectSamples(c.collectors)
	} else {
		collectorResults = collectSamplesSerial(c.collectors)
	}

	deviceTags := func(deviceUUID string) []string { return c.deviceTags[deviceUUID] }
	return c.sampleEmitter().Emit(snd, collectorResults, gpuToContainersMap, gpuToProcessesMap, deviceTags, currentExecutionTime)
}

// sampleEmitter returns the emitter of the check, over its current workload
// tag cache, rate and cadence state, and telemetry.
func (c *Check) sampleEmitter() *SampleEmitter {
	return &SampleEmitter{
		WorkloadTagCache: c.workloadTagCache,
		RateCalculator:   c.rateCalculator,
		StrictIntervals:  c.strictIntervals,
		Telemetry: EmitterTelemetry{
			CollectionRuns:   c.telemetry.collectorTelemetry.CollectionRuns,
			CollectionErrors: c.telemetry.collectorTelemetry.CollectionErrors,
			CollectionTime:   c.telemetry.collectorTelemetry.Time,
			MetricsSent:      c.telemetry.metrics.metricsSent,
			DuplicateMetrics: c.telemetry.metrics.duplicateMetrics,
		},
	}
}

func collectSamplesSerial(collectors []nvidia.Collector) []CollectorSamples {
	results := make([]CollectorSamples, len(collectors))

	for i, collector := range collectors {
		results[i] = collectSample(collector)
	}

	return results
}

func collectSamples(collectors []nvidia.Collector) []CollectorSamples {
	results := make([]CollectorSamples, len(collectors))

	var wg sync.WaitGroup
	wg.Add(len(collectors))
	for i, collector := range collectors {
		go func(i int, collector nvidia.Collector) {
			defer wg.Done()
			results[i] = collectSample(collector)
		}(i, collector)
	}
	wg.Wait()

	return results
}

func collectSample(collector nvidia.Collector) (result CollectorSamples) {
	defer func() {
		if r := recover(); r != nil {
			result.Err = fmt.Errorf("collector panicked: %v", r)
			log.Errorf("Recovered from panic in collector %s: %v", result.Name, r)
		}
	}()
	result.Name = collector.Name()
	result.DeviceUUID = collector.Device().GetDeviceInfo().UUID
	result.TelemetryTags = nvidia.CollectorTelemetryTags(collector)
	log.Debugf("Collecting samples from NVML collector: %s", result.Name)
	startTime := time.Now()
	result.Samples, result.Err = collector.Collect()
	result.Duration = time.Since(startTime)
	return
}

func (c *Check) emitSample(sample nvidia.Sample, snd sender.Sender, currentExecutionTime time.Time, deviceContainers []*workloadmeta.Container, devicePIDs []int32, deviceTags []string) error {
	emitter := SampleEmitter{WorkloadTagCache: c.workloadTagCache}
	return emitter.EmitSample(sample, snd, currentExecutionTime, deviceContainers, devicePIDs, deviceTags)
}

// ---------------------------------------------------------------------------
// NVML release for GPU reset windows
//

// Any NVML client blocks a GPU reset, and the Agent holds nvmlInit for its
// process lifetime: the check releases NVML while a release signal is
// present and re-acquires when the signals clear, so the reset can proceed.

const (
	// migConfigStateLabel is the automated release signal: nvidia-mig-manager
	// writes it around every MIG reconfiguration ("pending"/"rebooting" while
	// it runs, terminal "success"/"failed" when it is done). It can also be
	// set by hand with `kubectl label node <node> nvidia.com/mig.config.state=pending`.
	migConfigStateLabel = "nvidia.com/mig.config.state"

	// spNvmlReleaseEndpoint is the system-probe GPU module endpoint the core
	// agent pushes the NVML release lease to (/gpu/nvml-release).
	spNvmlReleaseEndpoint = "/nvml-release"
)

// sysprobeNvmlStateNotifier pushes the NVML release state (and, while
// releasing, the lease duration the check asks for) to the system-probe GPU
// monitoring probe. It is a field on the Check so tests can inject a fake.
type sysprobeNvmlStateNotifier func(state gpumodel.NvmlState, ttl time.Duration) error

// newSysprobeNvmlStateNotifier pushes over the same sysprobe socket the check
// already uses for GPU stats: no extra mount or protocol, the channel exists
// whenever GPU monitoring works.
func newSysprobeNvmlStateNotifier() sysprobeNvmlStateNotifier {
	timeout := pkgconfigsetup.Datadog().GetDuration("gpu.sp_process_metrics_request_timeout")
	client := sysprobeclient.GetCheckClient(
		sysprobeclient.WithSocketPath(pkgconfigsetup.SystemProbe().GetString("system_probe_config.sysprobe_socket")),
		sysprobeclient.WithCheckTimeout(timeout),
		sysprobeclient.WithStartupCheckTimeout(timeout),
	)

	return func(state gpumodel.NvmlState, ttl time.Duration) error {
		body := gpumodel.NvmlReleaseRequest{
			Released:   state,
			TTLSeconds: int(ttl / time.Second),
		}
		_, err := sysprobeclient.Post[struct{}](client, spNvmlReleaseEndpoint, body, sysconfigtypes.GPUMonitoringModule)
		return err
	}
}

// isMigReconfigState reports whether a mig.config.state value means a
// reconfiguration is in flight. "failed" must NOT count: it is terminal and
// stays on the node until the next attempt — treating it as in-flight would
// permanently pause GPU monitoring.
func isMigReconfigState(v string) bool {
	return v == "pending" || v == "rebooting"
}

type nodeLabelReader interface {
	GetNodeLabels(context.Context) (map[string]string, error)
}

// shouldReleaseNVML reports whether an NVML release window is active, driven
// by the release signal: the mig.config.state node label reporting an
// in-flight reconfiguration (the automated path; for any other reset an
// operator restarts the agent, which releases NVML with the process).
//
// The in-flight states are honored for however long they last, with no
// staleness cap on purpose: an in-flight label means a reconfiguration may
// still attempt its GPU reset, and re-acquiring NVML could block it — being
// the blocker is strictly worse than missing telemetry while a label is
// stuck. A stuck label keeps its visibility instead: the window-open WARN
// below keeps firing, and the label itself shows the anomalous state for an
// operator to clean up.
//
// The released state itself is NOT a signal — the window must be observed to
// close through the real signals, or the check could never re-acquire.
// Read errors fail open: a missed release only delays a reset, while a
// spurious release stops GPU collection outright; a reset colliding with a
// fresh nvml.Init is benign (Init gets a clean error and retries).
func (c *Check) shouldReleaseNVML() bool {
	// A label read failure must only skip this signal, not the whole check.
	if c.nodeInfo == nil {
		if ni, err := hostinfo.NewNodeInfo(); err == nil {
			c.nodeInfo = ni
		} // init failure: fail open on this signal, retry on the next run
	}
	if c.nodeInfo != nil {
		// Bounded: an API-server wait loop with context.Background() could
		// stall Run indefinitely during startup or an API outage, defeating
		// the fail-open intent of this signal read. The read is one cached
		// kubelet lookup plus one node GET (via the cluster-agent or the API
		// server), which normally answers in well under a second — the bound
		// only exists so an outage cannot stall the check; a timeout fails
		// open (no release) and retries on the next run.
		labelCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if labels, err := c.nodeInfo.GetNodeLabels(labelCtx); err == nil {
			if v, ok := labels[migConfigStateLabel]; ok && isMigReconfigState(v) {
				return true
			}
		}
	}

	return false
}

// releaseNVML tears down all NVML state so a GPU reset can proceed: the event
// gatherer stops (its event set dies with NVML), the device cache is
// invalidated (its handles are dead after shutdown), the library shuts down,
// and the deliberate-release flag is set last so no NVML user can silently
// re-acquire and re-block the reset mid-window.
func (c *Check) releaseNVML() {
	if c.deviceEvtGatherer != nil && c.deviceEvtGatherer.Started() {
		if err := c.deviceEvtGatherer.Stop(); err != nil {
			log.Warnf("error stopping device events gatherer for the NVML release: %v", err)
		}
	}
	if c.stateChanges != nil {
		c.stateChanges.Stop()
	}

	// The gated release FIRST: it arms the released flag (rejecting new NVML
	// users, so no cache refresh can repopulate mid-release), waits for
	// in-flight users and shuts the library down. On a shutdown error it does
	// not arm the flag, so the next run retries instead of latching a released
	// state over an initialized (still reset-blocking) library.
	if err := ddnvml.ReleaseNVML(); err != nil {
		log.Warnf("error shutting down NVML for the release (will retry next run): %v", err)
		return
	}

	// Only now drop the NVML-backed state: the collectors hold pre-shutdown
	// device handles (physical GPU UUIDs survive a reset, so
	// ensureInitCollectors would otherwise match them by UUID and keep serving
	// dead handles after the reacquire), and the device cache holds the same
	// dead state.
	c.deviceCache.Invalidate()
	c.collectors = nil
	c.collectorBuilder.Reset()
	c.releaseWindowStart = time.Now()
}

// pushNvmlStateToSysprobe renews (NvmlStateReleased) or ends
// (NvmlStateAcquired) the system-probe NVML release lease. The lease duration
// is derived from the check interval (3 runs, floored at 30s): a hardcoded
// TTL would expire between renewals when gpu.collection_interval_override
// raises the interval, and system-probe would silently re-acquire NVML
// mid-window. Best-effort: on failure the lease expires on its own, and the
// warn is rate-limited by the caller.
func (c *Check) pushNvmlStateToSysprobe(state gpumodel.NvmlState) error {
	ttl := 3 * c.Interval()
	if ttl < 30*time.Second {
		ttl = 30 * time.Second
	}
	return c.sysprobeNvmlState(state, ttl)
}

// reacquireNVML ends the deliberate-release state: the next NVML use
// re-initializes the library, and the event gatherer restarts on the next
// run. The system-probe lease is ended explicitly too; if that push fails,
// system-probe's lease expires on its own.
// force skips the drain deference; only Cancel passes true (see there).
func (c *Check) reacquireNVML(force bool) {
	// Clearing the flag mid-drain would let new users re-initialize NVML while
	// the reset is still in flight. Let the drain finish; the next Run retries.
	if !force && ddnvml.IsNVMLReleased() && ddnvml.IsDraining() {
		log.Warnf("NVML release drain still in progress; deferring the reacquire")
		return
	}
	ddnvml.ReacquireNVML()
	c.releaseWindowStart = time.Time{}
	if err := c.pushNvmlStateToSysprobe(gpumodel.NvmlStateAcquired); err != nil {
		log.Warnf("error ending the system-probe NVML release lease (it will expire on its own): %v", err)
	}
}

// updateDeviceCountTelemetry partitions the NVML physical inventory using the
// collector device labels plus sharing mode. MIG children and device-plugin
// replicas never increase this physical-device count.
func (c *Check) updateDeviceCountTelemetry(devices []ddnvml.Device) {
	// Rebuild the counts so removed devices and changed tags leave no stale series.
	c.telemetry.metrics.deviceCount.DeletePartialMatch(nil)
	for _, device := range devices {
		mode := workloadmeta.GPUSharingModeNone
		// Sharing detection is asynchronous. Missing state means no sharing
		// detected; unknown is reserved for known replication of unknown strategy.
		if gpu, err := c.wmeta.GetGPU(device.GetDeviceInfo().UUID); err == nil && gpu.SharingMode != "" {
			mode = gpu.SharingMode
		}
		tags := append([]string{string(mode)}, nvidia.DeviceTelemetryTags(device)...)
		c.telemetry.metrics.deviceCount.Inc(tags...)
	}
}

// migGrRequestTimeout bounds each /mig-gr request, so that a slow system-probe delays a check run by little
const migGrRequestTimeout = time.Second

// migGrBackoff is how long the check stops asking system-probe for MIG gr_engine_active after a failed request
const migGrBackoff = time.Minute

// newMigGrEngineActiveReader returns a reader of MIG GPM GRAPHICS_UTIL from system-probe. Calls run one at a time, so
// that with parallel collectors the timeout only covers the request itself, not the queue in system-probe, and a queued
// call sees a pause recorded by the call before it instead of sending its own request.
func newMigGrEngineActiveReader(client *sysprobeclient.CheckClient) func(string) (float64, error) {
	read := newMigGrReader(func(uuid string) (float64, error) {
		ctx, cancel := context.WithTimeout(context.Background(), migGrRequestTimeout)
		defer cancel()
		return sysprobeclient.GetEndpointWithContext[float64](ctx, client, "/mig-gr?uuid="+url.QueryEscape(uuid), sysconfigtypes.GPUMonitoringModule)
	}, time.Now)
	var mu sync.Mutex
	return func(uuid string) (float64, error) {
		mu.Lock()
		defer mu.Unlock()
		return read(uuid)
	}
}

// errMigGrRebaselined is returned for the first value after a failure: system-probe kept its baseline meanwhile, so
// that value can cover the missed runs rather than the check interval.
var errMigGrRebaselined = errors.New("system-probe MIG gr_engine_active value discarded: its baseline may predate this check interval")

// newMigGrReader wraps get with a backoff, so that a failing system-probe is not called for each device on each run.
// The warm-up answer (202, baseline stored), a request too close to the previous one (429) and an NVML release window
// in system-probe (425, during a GPU reset or MIG reconfiguration) are expected and never pause. An error about one device (404, 500) pauses that device only;
// any other error (system-probe unreachable or not started, timeout, NVML unavailable there (503), endpoint disabled)
// pauses every device. After a
// failure, or when system-probe answers a value without this reader having seen it store the baseline (left by an
// earlier Agent process or a manual check), the value is discarded, since it can cover more than the check interval.
func newMigGrReader(get func(uuid string) (float64, error), now func() time.Time) func(string) (float64, error) {
	var mu sync.Mutex
	var pausedAll, failedAll time.Time
	pausedDevice := make(map[string]time.Time)
	failedDevice := make(map[string]time.Time)
	// baselined is when system-probe last stored a sample of the device: with a value or with the warm-up 202
	baselined := make(map[string]time.Time)
	return func(uuid string) (float64, error) {
		mu.Lock()
		t := now()
		paused := t.Before(pausedAll) || t.Before(pausedDevice[uuid])
		mu.Unlock()
		if paused {
			return 0, errors.New("system-probe MIG gr_engine_active paused after a failed request")
		}
		value, err := get(uuid)
		mu.Lock()
		defer mu.Unlock()
		t = now()
		failed := maxTime(failedAll, failedDevice[uuid])
		// Strictly after any failure recorded so far, so that the value after this new baseline is used
		newBaseline := maxTime(t, failed.Add(time.Nanosecond))
		if err == nil {
			last, seen := baselined[uuid]
			baselined[uuid] = newBaseline
			if !seen || (!failed.IsZero() && !last.After(failed)) {
				return 0, errMigGrRebaselined
			}
			return value, nil
		}
		var statusErr *sysprobeclient.StatusCodeError
		isStatus := errors.As(err, &statusErr)
		switch {
		case isStatus && statusErr.StatusCode == http.StatusAccepted:
			baselined[uuid] = newBaseline
		case isStatus && (statusErr.StatusCode == http.StatusTooManyRequests || statusErr.StatusCode == http.StatusTooEarly):
		case isStatus && (statusErr.StatusCode == http.StatusNotFound || statusErr.StatusCode == http.StatusInternalServerError):
			pausedDevice[uuid] = t.Add(migGrBackoff)
			failedDevice[uuid] = t
		default:
			pausedAll = t.Add(migGrBackoff)
			failedAll = t
		}
		return value, err
	}
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}
