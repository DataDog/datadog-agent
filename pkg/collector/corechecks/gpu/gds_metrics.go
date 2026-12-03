// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && nvml

package gpu

import (
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	taggertypes "github.com/DataDog/datadog-agent/comp/core/tagger/types"
	"github.com/DataDog/datadog-agent/pkg/aggregator/sender"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/gpu/gds"
	"github.com/DataDog/datadog-agent/pkg/util/kernel"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

const (
	// gdsCollectorName is the gpu.disabled_collectors entry that turns GDS collection off.
	gdsCollectorName = "gds"
	gdsMetricPrefix  = "gpu.gds."
	bytesPerMiB      = 1 << 20
	// The driver's in-flight and active map counters are 32-bit. A stats reset
	// zeroes the in-flight batch counter while batches are pending, so their
	// completion makes it underflow to ~4.29e9 (and it stays low by the number
	// of pending batches until the module reloads). Values above this are
	// dropped as invalid.
	gdsMaxInFlight = math.MaxInt32
)

// gdsStatsPath is the stats file of the GPUDirect Storage kernel driver, relative to the procfs root.
var gdsStatsPath = filepath.Join("driver", "nvidia-fs", "stats")

var gdsLogLimit = log.NewLogLimit(5, 10*time.Minute)

// gdsWarnf logs GDS collection warnings; tests replace it to assert them.
var gdsWarnf = log.Warnf

// defaultProcRoot returns the procfs root (HOST_PROC, /host/proc in containers).
// Tests replace it so that they never read the real host's driver stats.
var defaultProcRoot = kernel.ProcFSRoot

// gdsCounter maps a driver counter to a monotonic count metric.
type gdsCounter struct {
	section string
	key     string
	metric  string
}

// Counters printed whenever nvidia-fs is loaded, whatever rw_stats_enabled is.
var gdsAlwaysCounters = []gdsCounter{
	{gds.SectionReads, "err", "read.errors"},
	{gds.SectionReads, "io_state_err", "read.io_state_errors"},
	{gds.SectionWrites, "err", "write.errors"},
	{gds.SectionWrites, "io_state_err", "write.io_state_errors"},
	{gds.SectionWrites, "pg-cache", "write.page_cache.hits"},
	{gds.SectionWrites, "pg-cache-fail", "write.page_cache.failures"},
	{gds.SectionWrites, "pg-cache-eio", "write.page_cache.eio"},
	{gds.SectionSparseReads, "n", "sparse_read.count"},
	{gds.SectionSparseReads, "io", "sparse_read.io"},
	{gds.SectionSparseReads, "holes", "sparse_read.holes"},
	{gds.SectionSparseReads, "pages", "sparse_read.pages"},
	{gds.SectionMmap, "n", "mmap.count"},
	{gds.SectionMmap, "ok", "mmap.ok"},
	{gds.SectionMmap, "err", "mmap.errors"},
	{gds.SectionMmap, "munmap", "munmap.count"},
	{gds.SectionBar1Map, "n", "bar1.map.count"},
	{gds.SectionBar1Map, "ok", "bar1.map.ok"},
	{gds.SectionBar1Map, "err", "bar1.map.errors"},
	{gds.SectionBar1Map, "free", "bar1.unmap.count"},
	{gds.SectionBar1Map, "callbacks", "bar1.callbacks"},
	{gds.SectionBar1Map, "delay-frees", "bar1.delayed_frees"},
}

// Counters only maintained by the driver when rw_stats_enabled=1.
var gdsRWCounters = []gdsCounter{
	{gds.SectionReads, "n", "read.count"},
	{gds.SectionReads, "ok", "read.ok"},
	{gds.SectionWrites, "n", "write.count"},
	{gds.SectionWrites, "ok", "write.ok"},
	{gds.SectionBatches, "n", "batch.count"},
	{gds.SectionBatches, "ok", "batch.ok"},
	{gds.SectionBatches, "err", "batch.errors"},
}

// DMA error counters of the "Error" line, emitted as one metric with an error_type tag.
var gdsDMAErrors = []struct{ key, errorType string }{
	{"cpu-gpu-pages", "cpu_gpu_pages"},
	{"sg-ext", "sg_ext"},
	{"dma-map", "dma_map"},
	{"dma-ref", "dma_ref"},
}

// In-flight IO counters of the "Ops" line, only maintained when rw_stats_enabled=1.
var gdsInFlight = []struct{ key, op string }{
	{"Read", "read"},
	{"Write", "write"},
	{"BatchIO", "batch"},
}

// gdsDisabled reports whether GDS collection is disabled with gpu.disabled_collectors.
func (c *Check) gdsDisabled() bool {
	return c.gpuConfig != nil && slices.Contains(c.gpuConfig.DisabledCollectors, gdsCollectorName)
}

// emitGDSMetrics reads the GPUDirect Storage driver statistics and emits them.
// It never fails the check run: GDS is optional and independent of NVML, so a
// missing driver is silent and any other problem is only logged and counted.
func (c *Check) emitGDSMetrics(snd sender.Sender) {
	if c.gdsDisabled() {
		return
	}

	defer func() {
		if r := recover(); r != nil {
			c.countGDSReadError("panic")
			if gdsLogLimit.ShouldLog() {
				_ = gdsWarnf("recovered from a panic while collecting GPUDirect Storage metrics: %v", r)
			}
		}
	}()

	stats, err := c.readGDSStats()
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			// nvidia-fs is not loaded on this host: nothing to report.
			return
		}
		c.countGDSReadError("read")
		// nvidia-fs is loaded but its stats are unreadable (permissions, IO
		// error): warn, rate-limited, so the missing gpu.gds metrics are explained.
		if gdsLogLimit.ShouldLog() {
			_ = gdsWarnf("unable to read GPUDirect Storage driver stats, gpu.gds metrics are not reported: %v", err)
		}
		return
	}

	c.sendGDSMetrics(snd, stats)
}

func (c *Check) readGDSStats() (*gds.Stats, error) {
	// Read-only: any write to this file resets the driver's counters.
	f, err := os.Open(filepath.Join(c.procRoot, gdsStatsPath))
	if err != nil {
		return nil, err
	}
	defer f.Close()

	stats, err := gds.Parse(f)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", f.Name(), err)
	}
	return stats, nil
}

func (c *Check) countGDSReadError(reason string) {
	if c.telemetry != nil && c.telemetry.metrics != nil && c.telemetry.metrics.gdsReadErrors != nil {
		c.telemetry.metrics.gdsReadErrors.Inc(reason)
	}
}

func (c *Check) sendGDSMetrics(snd sender.Sender, stats *gds.Stats) {
	monotonic := func(metric string, value uint64, tags []string) {
		snd.MonotonicCount(gdsMetricPrefix+metric, float64(value), "", tags)
	}
	gauge := func(metric string, value float64, tags []string) {
		snd.Gauge(gdsMetricPrefix+metric, value, "", tags)
	}

	snd.Gauge(gdsMetricPrefix+"driver.info", 1, "", gdsDriverInfoTags(stats))

	for _, counter := range gdsAlwaysCounters {
		if v, ok := stats.Value(counter.section, counter.key); ok {
			monotonic(counter.metric, v, nil)
		}
	}
	for _, dmaErr := range gdsDMAErrors {
		if v, ok := stats.Value(gds.SectionError, dmaErr.key); ok {
			monotonic("dma.errors", v, []string{"gds_error_type:" + dmaErr.errorType})
		}
	}
	// The active map count is a 32-bit driver counter too: drop invalid values.
	if v, ok := stats.Value(gds.SectionBar1Map, "active"); ok && v <= gdsMaxInFlight {
		gauge("bar1.active_maps", float64(v), nil)
	}
	if stats.ShadowBufferMiB != nil {
		gauge("shadow_buffer.memory", float64(*stats.ShadowBufferMiB*bytesPerMiB), nil)
	}
	if stats.ActiveProcesses != nil {
		gauge("processes.active", float64(*stats.ActiveProcesses), nil)
	}

	if stats.RWStatsEnabled {
		// The driver's Bandwidth(MiB/s) and Avg-Latency(usec) are not emitted:
		// it only recomputes them about once per second while IO completes and
		// keeps the last value when idle, so they can be arbitrarily stale. The
		// bandwidth is the rate of read.bytes / write.bytes.
		for _, counter := range gdsRWCounters {
			if v, ok := stats.Value(counter.section, counter.key); ok {
				monotonic(counter.metric, v, nil)
			}
		}
		if v, ok := stats.Value(gds.SectionReads, "readMiB", "readmb"); ok {
			monotonic("read.bytes", v*bytesPerMiB, nil)
		}
		if v, ok := stats.Value(gds.SectionWrites, "writeMiB", "writemb"); ok {
			monotonic("write.bytes", v*bytesPerMiB, nil)
		}
		for _, inFlight := range gdsInFlight {
			if v, ok := stats.Value(gds.SectionOps, inFlight.key); ok && v <= gdsMaxInFlight {
				gauge("ops.in_flight", float64(v), []string{"gds_op:" + inFlight.op})
			}
		}
	}

	for i := range stats.GPUs {
		gpu := &stats.GPUs[i]
		if c.isDeviceExcluded("GPU-" + gpu.UUID) {
			continue
		}
		tags := c.gdsGPUTags(gpu.UUID)
		if v, ok := gpu.Value("Registered_MiB", "Registered_MB", "pinned_MB"); ok {
			gauge("memory.registered", float64(v*bytesPerMiB), tags)
		}
		if v, ok := gpu.Value("Cache_MiB", "Cache_MB", "cache_MB"); ok {
			gauge("memory.bounce_buffer", float64(v*bytesPerMiB), tags)
		}
		if v, ok := gpu.Value("max_pinned_MiB", "max_pinned_MB"); ok {
			gauge("memory.max_pinned", float64(v*bytesPerMiB), tags)
		}
		// The driver reads its total and cross-root-port counters separately,
		// so a concurrent IO can briefly make the percentage exceed 100.
		if v, ok := gpu.Value("cross_root_port(%)"); ok && v <= 100 {
			gauge("cross_root_port.ratio", float64(v)/100, tags)
		}
	}
}

func gdsDriverInfoTags(stats *gds.Stats) []string {
	tags := []string{"rw_stats_enabled:" + strconv.FormatBool(stats.RWStatsEnabled)}
	if stats.PeerStatsEnabled != nil {
		tags = append(tags, "peer_stats_enabled:"+strconv.FormatBool(*stats.PeerStatsEnabled))
	}
	if stats.GDSVersion != "" {
		tags = append(tags, "gds_version:"+stats.GDSVersion)
	}
	if stats.DriverVersion != "" {
		tags = append(tags, "nvfs_driver_version:"+stats.DriverVersion)
	}
	if stats.StatsVersion != "" {
		tags = append(tags, "nvfs_stats_version:"+stats.StatsVersion)
	}
	return tags
}

// gdsGPUTags returns the tags of a GPU from its nvidia-fs UUID (lowercase,
// without the "GPU-" prefix NVML uses), looked up in the tagger on every run.
// Until the tagger knows the GPU (e.g. with `agent check gpu`, or when the
// workloadmeta NVML collector is off or failing), it falls back to the UUID
// alone, as nvidia.GetDeviceTagsMapping does for the check's other metrics.
// The fallback is not cached.
func (c *Check) gdsGPUTags(driverUUID string) []string {
	uuid := "GPU-" + driverUUID
	if c.tagger != nil {
		tags, err := c.tagger.Tag(taggertypes.NewEntityID(taggertypes.GPU, uuid), taggertypes.ChecksConfigCardinality)
		if err == nil && len(tags) > 0 {
			return tags
		}
	}
	if gdsLogLimit.ShouldLog() {
		log.Debugf("GPU %s is not known to the tagger yet: its GPUDirect Storage metrics only carry the gpu_uuid tag", uuid)
	}
	// Lowercase, like the tagger's gpu_uuid tag.
	return []string{"gpu_uuid:" + strings.ToLower(uuid)}
}
