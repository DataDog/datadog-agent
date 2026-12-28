// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package serializerexporter

import (
	"fmt"
	"slices"
	"strings"

	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/exporter"

	telemetry "github.com/DataDog/datadog-agent/comp/core/telemetry/def"
	"github.com/DataDog/datadog-agent/pkg/metrics"
	"github.com/DataDog/datadog-agent/pkg/tagset"
)

// tagSetKey namespaces a ConsumeTagSet dedup key by metricSuffix, so that two
// different workload types can never collide in seenTagSets even if their
// tag content happens to coincide. sortedTags is derived from tags themselves
// (sorted and joined) so that two calls with identical tags always dedup
type tagSetKey struct {
	metricSuffix string
	sortedTags   string
}

// collectorConsumer is a consumer OSS collector uses to send metrics to the DataDog.
type collectorConsumer struct {
	*serializerConsumer
	seenHosts   map[string]struct{}
	seenTagSets map[tagSetKey][]string
	buildInfo   component.BuildInfo
	// getPushTime returns a Unix time in nanoseconds, representing the time pushing metrics.
	// It will be overwritten in tests.
	getPushTime func() uint64
}

var _ SerializerConsumer = (*collectorConsumer)(nil)

func (c *collectorConsumer) addRuntimeTelemetryMetric(_ string, languageTags []string) {
	timestamp := c.getPushTime()
	buildTags := tagsFromBuildInfo(c.buildInfo)
	series := c.series
	for host := range c.seenHosts {
		// Report the host as running
		runningMetric := exporterDefaultMetrics("metrics", host, timestamp, buildTags)
		series = append(series, runningMetric)
	}

	// Suppress the hostless fallback emission of "metrics.running" (no Host set)
	// when every signal seen was already attributed to a specific workload
	// type via seenTagSets, to avoid double-counting a single workload for
	// billing. Container tag sets don't count: they're reported in addition to
	// a host, not instead of one, so they must not change the host output.
	if len(c.seenHosts) > 0 && !c.sawHostlessWorkload() {
		series = append(series, exporterDefaultMetrics("metrics", "", timestamp, buildTags))
	}

	for key, tags := range c.seenTagSets {
		allTags := append(slices.Clone(buildTags), tags...)
		series = append(series, exporterWorkloadMetrics(key.metricSuffix, timestamp, allTags))
	}

	for _, lang := range languageTags {
		tags := append(buildTags, "language:"+lang) //nolint:gocritic
		runningMetric := exporterDefaultMetrics("runtime_metrics", "", timestamp, tags)
		series = append(series, runningMetric)
	}
	c.series = series
}

// containerMetricSuffix is the tag set suffix the mapping library uses for
// containers. It must match the suffix passed to ConsumeTagSet in
// pkg/opentelemetry-mapping-go/otlp/metrics.
const containerMetricSuffix = "container"

// sawHostlessWorkload reports whether a tag set for a workload that replaces
// the host (Fargate, Azure, Cloud Run) was seen in this flush.
func (c *collectorConsumer) sawHostlessWorkload() bool {
	for key := range c.seenTagSets {
		if key.metricSuffix != containerMetricSuffix {
			return true
		}
	}
	return false
}

func (c *collectorConsumer) addTelemetryMetric(_ string, _ exporter.Settings, _ telemetry.Gauge, _ workloadIdentity) {
}

// addRunningMetric is a no-op for the ossCollector path: collectorConsumer already
// emits its own otel.datadog_exporter.metrics.running* series via addRuntimeTelemetryMetric.
func (c *collectorConsumer) addRunningMetric(_ string, _ workloadIdentity) {
}

// ConsumeHost implements the metrics.HostConsumer interface.
func (c *collectorConsumer) ConsumeHost(host string) {
	c.seenHosts[host] = struct{}{}
}

// ConsumeTagSet implements the metrics.TagSetConsumer interface.
func (c *collectorConsumer) ConsumeTagSet(metricSuffix string, tags []string) {
	key, sorted := newTagSetKey(metricSuffix, tags)
	c.seenTagSets[key] = sorted
}

// newTagSetKey returns the dedup key for a ConsumeTagSet call, and the tags it
// was built from, sorted.
func newTagSetKey(metricSuffix string, tags []string) (tagSetKey, []string) {
	sorted := slices.Clone(tags)
	slices.Sort(sorted)

	// Length-prefix each tag before joining so that no two distinct sorted tag
	// sets can ever collide onto the same dedup key — a plain comma-join would
	// be ambiguous whenever a tag value itself contains a comma (e.g.
	// ["name:a,b", "c:d"] and ["name:a", "b,c:d"] both join to "name:a,b,c:d").
	var dedupKey strings.Builder
	for _, tag := range sorted {
		fmt.Fprintf(&dedupKey, "%d:", len(tag))
		dedupKey.WriteString(tag)
	}
	return tagSetKey{metricSuffix: metricSuffix, sortedTags: dedupKey.String()}, sorted
}

// exporterDefaultMetrics creates built-in metrics to report that an exporter is running
func exporterDefaultMetrics(exporterType string, hostname string, timestamp uint64, tags []string) *metrics.Serie {
	metrics := &metrics.Serie{
		Name: fmt.Sprintf("otel.datadog_exporter.%s.running", exporterType),
		Points: []metrics.Point{
			{
				Ts:    float64(timestamp),
				Value: 1.0,
			},
		},
		Host:   hostname,
		MType:  metrics.APIGaugeType,
		Tags:   tagset.CompositeTagsFromSlice(tags),
		Source: metrics.MetricSourceOpenTelemetryCollectorUnknown,
	}
	return metrics
}

// exporterWorkloadMetrics creates a built-in metric to report that a
// workload-specific exporter (e.g. Fargate, Azure Container Apps) is
// running. The resulting metric name is
// "otel.datadog_exporter.metrics.running.<metricSuffix>".
func exporterWorkloadMetrics(metricSuffix string, timestamp uint64, tags []string) *metrics.Serie {
	return &metrics.Serie{
		Name: "otel.datadog_exporter.metrics.running." + metricSuffix,
		Points: []metrics.Point{
			{
				Ts:    float64(timestamp),
				Value: 1.0,
			},
		},
		Host:   "",
		MType:  metrics.APIGaugeType,
		Tags:   tagset.CompositeTagsFromSlice(tags),
		Source: metrics.MetricSourceOpenTelemetryCollectorUnknown,
	}
}

// tagsFromBuildInfo returns a list of tags derived from buildInfo to be used when creating metrics
func tagsFromBuildInfo(buildInfo component.BuildInfo) []string {
	var tags []string
	if buildInfo.Version != "" {
		tags = append(tags, "version:"+buildInfo.Version)
	}
	if buildInfo.Command != "" {
		tags = append(tags, "command:"+buildInfo.Command)
	}
	return tags
}
