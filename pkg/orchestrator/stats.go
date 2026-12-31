// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package orchestrator

import (
	"slices"
	"strings"
	"sync"
)

// ResourceStats holds what the Cluster Agent status shows for a resource of the dedicated manifest pipeline.
type ResourceStats struct {
	// Resource is the collected resource, such as "deployments.apps".
	Resource string
	// LastRun holds the statistics of the last run of the collector, or nil before its first run.
	LastRun *RunStats
	// SkippedReason is why the collector does not run, or "" when it runs.
	SkippedReason string
}

// RunStats holds the statistics of a collector run.
type RunStats struct {
	// CacheHits is the number of unchanged objects, which the run did not send.
	CacheHits int
	// CacheMiss is the number of objects that the run sent.
	CacheMiss int
}

// resourceStats holds the statistics of the resources that the dedicated manifest pipeline collects.
var resourceStats = struct {
	sync.Mutex
	byResource map[string]ResourceStats
}{byResource: map[string]ResourceStats{}}

// RecordCollectors records the collectors that the dedicated manifest pipeline runs, by resource: a reason marks a
// collector skipped and nil marks it running. It forgets the resources that are not listed.
func RecordCollectors(collectors map[string]error) {
	resourceStats.Lock()
	defer resourceStats.Unlock()
	for resource := range resourceStats.byResource {
		if _, found := collectors[resource]; !found {
			delete(resourceStats.byResource, resource)
		}
	}
	for resource, reason := range collectors {
		stats := resourceStats.byResource[resource]
		stats.Resource, stats.SkippedReason = resource, ""
		if reason != nil {
			stats.SkippedReason = reason.Error()
		}
		resourceStats.byResource[resource] = stats
	}
}

// RecordRun records a run of the collector of a resource, which listed objects and sent some of them, in the status
// and the telemetry. A resource that [RecordCollectors] does not list keeps no statistics, so that the run of a
// removed collector does not add it back.
func RecordRun(resource string, listed, sent int) {
	hits := listed - sent
	tlmCacheHits.Add(float64(hits), "k8s", strings.ToLower(resource))
	tlmCacheMisses.Add(float64(sent), "k8s", strings.ToLower(resource))

	resourceStats.Lock()
	defer resourceStats.Unlock()
	if stats, found := resourceStats.byResource[resource]; found {
		stats.LastRun = &RunStats{CacheHits: hits, CacheMiss: sent}
		resourceStats.byResource[resource] = stats
	}
}

// Stats returns the statistics of the resources, sorted by resource.
func Stats() []ResourceStats {
	resourceStats.Lock()
	defer resourceStats.Unlock()
	stats := make([]ResourceStats, 0, len(resourceStats.byResource))
	for _, s := range resourceStats.byResource {
		stats = append(stats, s)
	}
	slices.SortFunc(stats, func(a, b ResourceStats) int { return strings.Compare(a.Resource, b.Resource) })
	return stats
}
