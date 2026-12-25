// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package generic

import (
	"time"

	tagger "github.com/DataDog/datadog-agent/comp/core/tagger/def"
	"github.com/DataDog/datadog-agent/comp/core/tagger/types"
	taggerUtils "github.com/DataDog/datadog-agent/comp/core/tagger/utils"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/aggregator/sender"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/containers/agentperformance"
	"github.com/DataDog/datadog-agent/pkg/util/containers/metrics"
	"github.com/DataDog/datadog-agent/pkg/util/containers/metrics/provider"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	"github.com/DataDog/datadog-agent/pkg/util/pointer"
)

const (
	// NetworkExtensionID uniquely identifies network extensions
	NetworkExtensionID = "network"
)

// Processor contains the core logic of the generic check, allowing reusability
type Processor struct {
	metricsProvider  metrics.Provider
	ctrLister        ContainerAccessor
	metricsAdapter   MetricsAdapter
	ctrFilter        ContainerFilter
	extensions       map[string]ProcessorExtension
	tagger           tagger.Component
	agentPerformance *agentperformance.Recorder
	now              func() time.Time
	// extendedMemoryMetrics allows to send extednded metrics
	extendedMemoryMetrics bool
}

// NewProcessor creates a new processor
func NewProcessor(provider metrics.Provider, lister ContainerAccessor, adapter MetricsAdapter,
	filter ContainerFilter, tagger tagger.Component, agentPerformance *agentperformance.Recorder, extendedMemoryMetrics bool) Processor {
	return Processor{
		metricsProvider: provider,
		ctrLister:       lister,
		metricsAdapter:  adapter,
		ctrFilter:       filter,
		extensions: map[string]ProcessorExtension{
			NetworkExtensionID: NewProcessorNetwork(),
		},
		tagger:                tagger,
		agentPerformance:      agentPerformance,
		now:                   time.Now,
		extendedMemoryMetrics: extendedMemoryMetrics,
	}
}

// RegisterExtension allows to register (or override) an extension
func (p *Processor) RegisterExtension(id string, extension ProcessorExtension) {
	p.extensions[id] = extension
}

// Run executes the check.
func (p *Processor) Run(sender sender.Sender, cacheValidity time.Duration) error {
	if p.agentPerformance == nil {
		return p.run(sender, cacheValidity)
	}

	return p.agentPerformance.WithRuntimeMetrics(func() error {
		return p.run(sender, cacheValidity)
	})
}

func (p *Processor) run(sender sender.Sender, cacheValidity time.Duration) error {
	collectionTime := p.now()

	allContainers := p.ctrLister.ListRunning()

	if len(allContainers) == 0 {
		return nil
	}

	// Extensions: PreProcess hook
	for _, extension := range p.extensions {
		extension.PreProcess(p.sendMetric, sender)
	}

	for _, container := range allContainers {
		if p.agentPerformance != nil {
			p.agentPerformance.MarkCPUContainerPresent(container.ID)
		}

		if p.ctrFilter != nil && p.ctrFilter.IsExcluded(container) {
			log.Tracef("Container excluded due to filter, name: %s - image: %s - namespace: %s", container.Name, container.Image.Name, container.Labels[kubernetes.CriContainerNamespaceLabel])
			continue
		}

		entityID := types.NewEntityID(types.ContainerID, container.ID)

		tags, err := p.tagger.Tag(entityID, types.HighCardinality)
		if err != nil {
			log.Errorf("Could not collect tags for container %q, err: %v", container.ID[:12], err)
			continue
		}
		if len(tags) == 0 {
			log.Debugf("No tags detected for container %q, dropping metrics", container.ID)
			continue
		}
		tags = p.metricsAdapter.AdaptTags(tags, container)

		collector := p.metricsProvider.GetCollector(provider.NewRuntimeMetadata(
			string(container.Runtime),
			string(container.RuntimeFlavor),
		))
		if collector == nil {
			log.Warnf("Collector not found for container: %v, metrics will be missing", container)
			continue
		}

		containerStats, err := collector.GetContainerStats(container.Namespace, container.ID, cacheValidity)
		if err != nil {
			log.Debugf("Container stats for: %v not available, err: %v", container, err)
			continue
		}

		ownerPod, _ := p.ctrLister.GetPodOfContainer(container.ID)

		if err := p.processContainer(sender, tags, container, containerStats, collectionTime, ownerPod); err != nil {
			log.Debugf("Generating metrics for container: %v failed, metrics may be missing, err: %v", container, err)
			continue
		}

		openFiles, err := collector.GetContainerOpenFilesCount(container.Namespace, container.ID, cacheValidity)
		if err == nil {
			p.sendMetric(sender.Gauge, "container.pid.open_files", pointer.UIntPtrToFloatPtr(openFiles), tags)
		} else {
			log.Debugf("OpenFiles count for: %v not available, err: %v", container, err)
		}

		// TODO: Implement container stats. We currently don't have enough information from Metadata service to do it.

		// Extensions: Process hook
		for _, extension := range p.extensions {
			extension.Process(tags, container, collector, cacheValidity)
		}
	}

	// Extensions: PostProcess hook
	for _, extension := range p.extensions {
		extension.PostProcess(p.tagger)
	}

	sender.Commit()
	return nil
}

func (p *Processor) processContainer(sender sender.Sender, tags []string, container *workloadmeta.Container, containerStats *metrics.ContainerStats, collectionTime time.Time, ownerPod *workloadmeta.KubernetesPod) error {
	// Skip the gauge when neither timestamp is known; the zero time would
	// report the current era as uptime.
	if startedAt := container.State.StartedAtOrCreatedAt(); !startedAt.IsZero() {
		if uptime := time.Since(startedAt); uptime >= 0 {
			p.sendMetric(sender.Gauge, "container.uptime", pointer.Ptr(uptime.Seconds()), tags)
		}
	}

	if containerStats == nil {
		log.Debugf("Metrics provider returned nil stats for container: %v", container)
		return nil
	}

	if containerStats.CPU != nil {
		if p.agentPerformance != nil {
			p.agentPerformance.RecordCPUUsage(container.ID, container.Name, containerStats.CPU.Total, collectionTime, ownerPod)
		}

		p.sendMetric(sender.Rate, "container.cpu.usage", containerStats.CPU.Total, tags)
		p.sendMetric(sender.Rate, "container.cpu.user", containerStats.CPU.User, tags)
		p.sendMetric(sender.Rate, "container.cpu.system", containerStats.CPU.System, tags)
		p.sendMetric(sender.Rate, "container.cpu.throttled", containerStats.CPU.ThrottledTime, tags)
		p.sendMetric(sender.Rate, "container.cpu.throttled.periods", containerStats.CPU.ThrottledPeriods, tags)
		p.sendMetric(sender.Rate, "container.cpu.partial_stall", containerStats.CPU.PartialStallTime, tags)
		// Convert CPU Limit to nanoseconds to allow easy percentage computation in the App.
		if containerStats.CPU.Limit != nil {
			p.sendMetric(sender.Gauge, "container.cpu.limit", pointer.Ptr(*containerStats.CPU.Limit*float64(time.Second/100)), tags)
		}
	}

	if containerStats.Memory != nil {
		if p.agentPerformance != nil {
			p.agentPerformance.RecordMemoryUsage(containerStats.Memory.UsageTotal, ownerPod, container.Name)
			p.agentPerformance.RecordMemoryLimit(containerStats.Memory.Limit, ownerPod, container.Name)
		}

		p.sendMetric(sender.Gauge, "container.memory.usage", containerStats.Memory.UsageTotal, tags)
		p.sendMetric(sender.Gauge, "container.memory.kernel", containerStats.Memory.KernelMemory, tags)
		p.sendMetric(sender.Gauge, "container.memory.limit", containerStats.Memory.Limit, tags)
		p.sendMetric(sender.Gauge, "container.memory.soft_limit", containerStats.Memory.Softlimit, tags)
		p.sendMetric(sender.Gauge, "container.memory.rss", containerStats.Memory.RSS, tags)
		p.sendMetric(sender.Gauge, "container.memory.cache", containerStats.Memory.Cache, tags)
		p.sendMetric(sender.Gauge, "container.memory.swap", containerStats.Memory.Swap, tags)
		p.sendMetric(sender.Gauge, "container.memory.oom_events", containerStats.Memory.OOMEvents, tags)
		p.sendMetric(sender.Gauge, "container.memory.working_set", containerStats.Memory.WorkingSet, tags)        // Linux
		p.sendMetric(sender.Gauge, "container.memory.working_set", containerStats.Memory.PrivateWorkingSet, tags) // Windows
		p.sendMetric(sender.Gauge, "container.memory.commit", containerStats.Memory.CommitBytes, tags)
		p.sendMetric(sender.Gauge, "container.memory.commit.peak", containerStats.Memory.CommitPeakBytes, tags)
		p.sendMetric(sender.Gauge, "container.memory.usage.peak", containerStats.Memory.Peak, tags)
		p.sendMetric(sender.Rate, "container.memory.partial_stall", containerStats.Memory.PartialStallTime, tags)
		p.sendMetric(sender.Rate, "container.memory.full_stall", containerStats.Memory.FullStallTime, tags)
		p.sendMetric(sender.MonotonicCount, "container.memory.page_faults", containerStats.Memory.Pgfault, tags)
		p.sendMetric(sender.MonotonicCount, "container.memory.major_page_faults", containerStats.Memory.Pgmajfault, tags)

		// In order to not afftect end user experince these memory metrics are behind the config flag.
		if p.extendedMemoryMetrics {
			p.sendMetric(sender.Gauge, "container.memory.active_anon", containerStats.Memory.ActiveAnon, tags)
			p.sendMetric(sender.Gauge, "container.memory.inactive_anon", containerStats.Memory.InactiveAnon, tags)
			p.sendMetric(sender.Gauge, "container.memory.active_file", containerStats.Memory.ActiveFile, tags)
			p.sendMetric(sender.Gauge, "container.memory.inactive_file", containerStats.Memory.InactiveFile, tags)
			p.sendMetric(sender.Gauge, "container.memory.unevictable", containerStats.Memory.Unevictable, tags)
			p.sendMetric(sender.Gauge, "container.memory.shmem", containerStats.Memory.Shmem, tags)
			p.sendMetric(sender.Gauge, "container.memory.file_mapped", containerStats.Memory.FileMapped, tags)
			p.sendMetric(sender.Gauge, "container.memory.file_dirty", containerStats.Memory.FileDirty, tags)
			p.sendMetric(sender.Gauge, "container.memory.file_writeback", containerStats.Memory.FileWriteback, tags)
			p.sendMetric(sender.Gauge, "container.memory.page_tables", containerStats.Memory.PageTables, tags)
			p.sendMetric(sender.MonotonicCount, "container.memory.refault_anon", containerStats.Memory.RefaultAnon, tags)
			p.sendMetric(sender.MonotonicCount, "container.memory.refault_file", containerStats.Memory.RefaultFile, tags)
		}
	}

	if containerStats.IO != nil {
		for deviceName, deviceStats := range containerStats.IO.Devices {
			deviceTags := taggerUtils.ConcatenateStringTags(tags, "device:"+deviceName, "device_name:"+deviceName)
			p.sendMetric(sender.Rate, "container.io.read", deviceStats.ReadBytes, deviceTags)
			p.sendMetric(sender.Rate, "container.io.read.operations", deviceStats.ReadOperations, deviceTags)
			p.sendMetric(sender.Rate, "container.io.write", deviceStats.WriteBytes, deviceTags)
			p.sendMetric(sender.Rate, "container.io.write.operations", deviceStats.WriteOperations, deviceTags)
		}

		if len(containerStats.IO.Devices) == 0 {
			p.sendMetric(sender.Rate, "container.io.read", containerStats.IO.ReadBytes, tags)
			p.sendMetric(sender.Rate, "container.io.read.operations", containerStats.IO.ReadOperations, tags)
			p.sendMetric(sender.Rate, "container.io.write", containerStats.IO.WriteBytes, tags)
			p.sendMetric(sender.Rate, "container.io.write.operations", containerStats.IO.WriteOperations, tags)
		}

		p.sendMetric(sender.Rate, "container.io.partial_stall", containerStats.IO.PartialStallTime, tags)
		p.sendMetric(sender.Rate, "container.io.full_stall", containerStats.IO.FullStallTime, tags)
	}

	if containerStats.PID != nil {
		p.sendMetric(sender.Gauge, "container.pid.thread_count", containerStats.PID.ThreadCount, tags)
		p.sendMetric(sender.Gauge, "container.pid.thread_limit", containerStats.PID.ThreadLimit, tags)
	}

	if container.RestartCount > 0 {
		p.sendMetric(sender.Gauge, "container.restarts", pointer.Ptr(float64(container.RestartCount)), tags)
	}

	return nil
}

func (p *Processor) sendMetric(senderFunc func(string, float64, string, []string), metricName string, value *float64, tags []string) {
	if value == nil {
		return
	}

	metricName, val := p.metricsAdapter.AdaptMetrics(metricName, *value)
	if metricName != "" {
		senderFunc(metricName, val, "", tags)
	}
}
