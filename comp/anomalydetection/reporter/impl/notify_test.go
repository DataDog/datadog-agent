// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package reporterimpl

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	observerdef "github.com/DataDog/datadog-agent/comp/anomalydetection/observer/def"
	severityeventsdef "github.com/DataDog/datadog-agent/comp/anomalydetection/severityevents/def"
	"github.com/DataDog/datadog-agent/pkg/tagset"
)

// sumRangeStorage is a minimal StorageReader that answers SumRange calls via a
// user-supplied function and panics on all other methods (they are unused here).
type sumRangeStorage struct {
	fn       func(handle observerdef.SeriesRef, start, end int64, agg observerdef.Aggregate) float64
	metas    map[observerdef.SeriesRef]observerdef.SeriesMeta
	contexts map[observerdef.SeriesRef]*observerdef.MetricContext
}

func (s *sumRangeStorage) SumRange(handle observerdef.SeriesRef, start, end int64, agg observerdef.Aggregate) float64 {
	return s.fn(handle, start, end, agg)
}
func (s *sumRangeStorage) ListSeries(_ observerdef.SeriesFilter) []observerdef.SeriesMeta {
	panic("not implemented")
}
func (s *sumRangeStorage) GetSeriesMeta(ref observerdef.SeriesRef) *observerdef.SeriesMeta {
	meta, ok := s.metas[ref]
	if !ok {
		return nil
	}
	return &meta
}
func (s *sumRangeStorage) GetContext(ref observerdef.SeriesRef) (observerdef.MetricContext, bool) {
	context := s.contexts[ref]
	if context == nil {
		return observerdef.MetricContext{}, false
	}
	return *context, true
}

func TestFormatScorerContributorMessage(t *testing.T) {
	storage := &sumRangeStorage{metas: map[observerdef.SeriesRef]observerdef.SeriesMeta{
		42: {Ref: 42, Namespace: "dogstatsd", Name: "system.cpu.user", Host: "web-1", Tags: tagset.CompositeTagsFromSlice([]string{"env:prod"})},
		7:  {Ref: 7, Namespace: "dogstatsd", Name: "nginx.requests", Tags: tagset.CompositeTagsFromSlice([]string{"service:api"})},
	}}

	message := formatScorerContributorMessage([]observerdef.ScorerContributor{
		{Handle: observerdef.QueryHandle{Ref: 42, Aggregate: observerdef.AggregateAverage}, Weight: 4.2, Share: 0.42, DetectorName: "scanmw", Baseline: 10, Current: 40},
		{Handle: observerdef.QueryHandle{Ref: 99, Aggregate: observerdef.AggregateSum}, Weight: 3.3, Share: 0.33}, // evicted
		{Handle: observerdef.QueryHandle{Ref: 7, Aggregate: observerdef.AggregateCount}, Weight: 2.5, Share: 0.25},
	}, storage)

	assert.Equal(t, "Top contributions:\n1. 42% — system.cpu.user (env:prod) — 10 → 40 (+300%), scanmw\n2. 25% — nginx.requests (service:api)", message)
	assert.NotContains(t, message, "4.2")
	assert.NotContains(t, message, "weight")
}

func TestFormatScorerContributorMessageStripsNoisyContainerTags(t *testing.T) {
	// Simulate 16 realistic Kubernetes container metrics loaded with ~20 build/image/chart tags.
	// Stripping noisy tags should allow all 16 contributors to fit cleanly inside 4 KiB.
	metas := make(map[observerdef.SeriesRef]observerdef.SeriesMeta, 16)
	contributors := make([]observerdef.ScorerContributor, 16)
	for i := range contributors {
		ref := observerdef.SeriesRef(i + 1)
		metas[ref] = observerdef.SeriesMeta{
			Ref:  ref,
			Name: fmt.Sprintf("container.cpu.usage.%d", i),
			Host: "eu1-staging-dog-lagaffe-k8s-3feaab8bd7e35fb0-7pkz.c.datadog-staging.internal",
			Tags: tagset.CompositeTagsFromSlice([]string{
				"service:zookeeper",
				"kube_namespace:postgres-orgstore",
				fmt.Sprintf("pod_name:zookeeper-%d", i),
				"kube_container_name:emissary",
				"env:staging",
				"team:orgstore",
				"container.baseimage.buildstamp:2026-12-13T03:08:17Z",
				"container.baseimage.name:images/base/gbi-distroless-root",
				"container.baseimage.version:v160528416-5a21964-release",
				"git.commit.sha:e0ee34b3c7c341aeea937485b8f98f76f70fb831",
				"image_id:registry-cluster-cache-lagaffe.eu1.staging.dog:5050/emissary/emissary@sha256:67ee45029131a29fc0221d1b9e43daf0a1da2118d0b7dccd0ebc614d61f0bc34",
				"cnab.installation:helm/v1::zookeeper-orgstore-shared.postgres-orgstore.lagaffe.eu1.staging.dog",
				"hostusers_injection_reason:eligible",
			}),
		}
		contributors[i] = observerdef.ScorerContributor{
			Handle:       observerdef.QueryHandle{Ref: ref, Aggregate: observerdef.AggregateAverage},
			Share:        1.0 / 16.0,
			DetectorName: "bocpd",
			Baseline:     0.12,
			Current:      0.48,
		}
	}

	message := formatScorerContributorMessage(contributors, &sumRangeStorage{metas: metas})
	assert.LessOrEqual(t, len(message), changeEventMessageMaxLen)
	assert.Contains(t, message, "16. 6% — container.cpu.usage.15 (service:zookeeper, kube_namespace:postgres-orgstore, pod_name:zookeeper-15, container:emissary, env:staging) — 0.12 → 0.48 (+300%), bocpd")
	assert.NotContains(t, message, "container.baseimage.buildstamp")
	assert.NotContains(t, message, "git.commit.sha")
	assert.NotContains(t, message, "other anomalies")
}

func TestFormatScorerContributorMessageUsesLogDerivedDisplay(t *testing.T) {
	storage := &sumRangeStorage{
		metas: map[observerdef.SeriesRef]observerdef.SeriesMeta{
			42: {Ref: 42, Namespace: logMetricsExtractorNamespace, Name: "log.pattern.abc.count", Host: "web-1", Tags: tagset.CompositeTagsFromSlice([]string{"service:api"})},
			43: {Ref: 43, Namespace: logPatternExtractorNamespace, Name: "log.pattern.def.rate", Tags: tagset.CompositeTagsFromSlice([]string{"env:prod"})},
		},
		contexts: map[observerdef.SeriesRef]*observerdef.MetricContext{
			42: {Pattern: "C3:C8_C1", Example: "ERROR: connection refused to db.prod:5432"},
			43: {Pattern: "GET /checkout <*> returned 500"},
		},
	}

	message := formatScorerContributorMessage([]observerdef.ScorerContributor{
		{Handle: observerdef.QueryHandle{Ref: 42, Aggregate: observerdef.AggregateCount}, Share: 0.75},
		{Handle: observerdef.QueryHandle{Ref: 43, Aggregate: observerdef.AggregateSum}, Share: 0.25},
	}, storage)

	assert.Contains(t, message, "1. 75% — log: ERROR: connection refused to db.prod:5432 (service:api)")
	assert.Contains(t, message, "2. 25% — log: GET /checkout <*> returned 500 (env:prod)")
	assert.NotContains(t, message, "log.pattern.abc.count")
	assert.NotContains(t, message, "log.pattern.def.rate")
}

func TestScorerContributorDisplayNameUsesBothCompositeTagSegments(t *testing.T) {
	storage := &sumRangeStorage{
		metas: map[observerdef.SeriesRef]observerdef.SeriesMeta{
			1: {
				Ref:       1,
				Namespace: logMetricsExtractorNamespace,
				Host:      "web-1",
				Tags:      tagset.NewCompositeTags([]string{"service:api"}, []string{"env:prod"}),
			},
		},
		contexts: map[observerdef.SeriesRef]*observerdef.MetricContext{
			1: {Example: "ERROR <*>"},
		},
	}

	message := formatScorerContributorMessage([]observerdef.ScorerContributor{
		{Handle: observerdef.QueryHandle{Ref: 1, Aggregate: observerdef.AggregateCount}, Share: 1},
	}, storage)
	assert.Equal(t, "Top contributions:\n1. 100% — log: ERROR <*> (service:api, env:prod)", message)
}

func TestFormatScorerEpisodeMessageFallsBackWithoutContributors(t *testing.T) {
	event := observerdef.CorrelatorEvent{
		CorrelatorName: "anomaly_scorer",
		Timestamp:      1234,
		Correlation:    observerdef.ActiveCorrelation{Pattern: "anomaly_scorer_high:1234"},
	}

	message := formatScorerEpisodeMessage(event, nil, "ended")

	assert.Equal(t, "Anomaly scorer \"anomaly_scorer\" episode ended at t=1234\nPattern: anomaly_scorer_high:1234", message)
}

func TestSendEpisodeEvent_EnrichedStartedAndEndedPayloads(t *testing.T) {
	forwarder := &fakeEventPlatformForwarder{}
	storage := &sumRangeStorage{
		metas: map[observerdef.SeriesRef]observerdef.SeriesMeta{
			1: {
				Ref:       1,
				Namespace: "check",
				Name:      "container.cpu.usage",
				Tags:      tagset.CompositeTagsFromSlice([]string{"service:zookeeper", "kube_namespace:orgstore", "pod_name:zk-0", "kube_container_name:zk", "env:staging", "team:orgstore", "git.commit.sha:abc123"}),
			},
			2: {
				Ref:       2,
				Namespace: logMetricsExtractorNamespace,
				Name:      "log.pattern.xyz.count",
				Tags:      tagset.CompositeTagsFromSlice([]string{"service:api", "env:staging"}),
			},
			3: {
				Ref:       3,
				Namespace: "check",
				Name:      "container.memory.rss",
				Tags:      tagset.CompositeTagsFromSlice([]string{"service:bystander", "kube_namespace:other-ns", "team:other-team", "env:staging"}),
			},
		},
		contexts: map[observerdef.SeriesRef]*observerdef.MetricContext{
			2: {Pattern: "C1:C2", Example: "ERROR: timeout contacting zookeeper"},
		},
	}

	sender, err := newEventSender(forwarder, storage, nil)
	require.NoError(t, err)

	err = sender.sendEpisodeEvent(observerdef.CorrelatorEvent{
		Kind:                observerdef.CorrelatorEventEpisodeStarted,
		CorrelatorName:      "anomaly_scorer",
		Timestamp:           1700000100,
		HistoricalTimestamp: 1700000080,
		FromLevel:           severityeventsdef.SeverityMedium,
		ToLevel:             severityeventsdef.SeverityHigh,
		EWMA:                2.85,
		Threshold:           2.5,
		ActiveSeriesCount:   9,
		Correlation: observerdef.ActiveCorrelation{
			Pattern:     "anomaly_scorer_high:1700000100",
			FirstSeen:   1700000100,
			LastUpdated: 1700000100,
		},
		Contributors: []observerdef.ScorerContributor{
			{Handle: observerdef.QueryHandle{Ref: 1, Aggregate: observerdef.AggregateAverage}, Share: 0.60, DetectorName: "scanmw", Baseline: 0.1, Current: 0.4, IsSlope: true},
			{Handle: observerdef.QueryHandle{Ref: 2, Aggregate: observerdef.AggregateSum}, Share: 0.35, DetectorName: "bocpd", Baseline: 2, Current: 15},
			{Handle: observerdef.QueryHandle{Ref: 3, Aggregate: observerdef.AggregateAverage}, Share: 0.05, DetectorName: "holt_residual", Baseline: 100, Current: 120},
		},
	})
	require.NoError(t, err)
	require.Len(t, forwarder.messages, 1)

	var started map[string]any
	require.NoError(t, json.Unmarshal(forwarder.messages[0].GetContent(), &started))
	attrs := started["data"].(map[string]any)["attributes"].(map[string]any)

	// Only dominant services (>= 20% share) appear in title, tags, and impacted_resources, ordered by descending share.
	assert.Equal(t, "Anomaly episode started (medium → high): zookeeper, api", attrs["title"])
	assert.Equal(t, "change", attrs["category"])
	assert.Equal(t, "edge-intelligence", attrs["integration_id"])

	msg := attrs["message"].(string)
	assert.Contains(t, msg, "EWMA: 2.85 (high ≥ 2.50) | Active series: 9 | Onset: -20s")
	assert.Contains(t, msg, "1. 60% — container.cpu.usage (service:zookeeper, kube_namespace:orgstore, pod_name:zk-0, container:zk, env:staging) — 0.1/s → 0.4/s (+300%), scanmw")
	assert.Contains(t, msg, "2. 35% — log: ERROR: timeout contacting zookeeper (service:api, env:staging) — 2 → 15 (+650%), bocpd")
	assert.Contains(t, msg, "3. 5% — container.memory.rss (service:bystander, kube_namespace:other-ns, env:staging) — 100 → 120 (+20%), holt_residual")
	assert.NotContains(t, msg, "git.commit.sha")

	tags := attrs["tags"].([]any)
	assert.Contains(t, tags, "source:edge-intelligence")
	assert.Contains(t, tags, "episode_direction:started")
	assert.Contains(t, tags, "severity:high")
	assert.Contains(t, tags, "service:zookeeper")
	assert.Contains(t, tags, "service:api")
	assert.Contains(t, tags, "kube_namespace:orgstore")
	assert.Contains(t, tags, "team:orgstore")
	assert.Contains(t, tags, "env:staging")
	// Tail contributor (< 20% share), internal detector/scorer/pattern tags, and anomaly_type are excluded.
	assert.NotContains(t, tags, "service:bystander")
	assert.NotContains(t, tags, "kube_namespace:other-ns")
	assert.NotContains(t, tags, "team:other-team")
	assert.NotContains(t, tags, "detector:scanmw")
	assert.NotContains(t, tags, "detector:bocpd")
	assert.NotContains(t, tags, "scorer:anomaly_scorer")
	assert.NotContains(t, tags, "pattern:anomaly_scorer_high:1700000100")
	assert.NotContains(t, tags, "anomaly_type:metric")
	assert.NotContains(t, tags, "anomaly_type:log")

	inner := attrs["attributes"].(map[string]any)
	impacted := inner["impacted_resources"].([]any)
	require.Len(t, impacted, 2)
	assert.Equal(t, "zookeeper", impacted[0].(map[string]any)["name"])
	assert.Equal(t, "api", impacted[1].(map[string]any)["name"])

	meta := inner["change_metadata"].(map[string]any)
	assert.Equal(t, 2.85, meta["ewma"])
	assert.Equal(t, 2.5, meta["threshold"])
	assert.Equal(t, float64(9), meta["active_series_count"])
	assert.Contains(t, meta, "historical_first_seen")
	contribs := meta["contributors"].([]any)
	require.Len(t, contribs, 3)
	assert.Equal(t, "scanmw", contribs[0].(map[string]any)["detector"])
	assert.Equal(t, true, contribs[0].(map[string]any)["is_slope"])
	assert.Equal(t, "bystander", contribs[2].(map[string]any)["service"])

	// Verify EpisodeEnded carries duration and peak EWMA.
	err = sender.sendEpisodeEvent(observerdef.CorrelatorEvent{
		Kind:           observerdef.CorrelatorEventEpisodeEnded,
		CorrelatorName: "anomaly_scorer",
		Timestamp:      1700000400,
		FromLevel:      severityeventsdef.SeverityHigh,
		ToLevel:        severityeventsdef.SeverityLow,
		EWMA:           3.12,
		Threshold:      2.5,
		Correlation: observerdef.ActiveCorrelation{
			Pattern:     "anomaly_scorer_high:1700000100",
			FirstSeen:   1700000100,
			LastUpdated: 1700000400,
		},
	})
	require.NoError(t, err)
	require.Len(t, forwarder.messages, 2)

	var ended map[string]any
	require.NoError(t, json.Unmarshal(forwarder.messages[1].GetContent(), &ended))
	endAttrs := ended["data"].(map[string]any)["attributes"].(map[string]any)
	assert.Equal(t, "Anomaly scorer: episode ended (high → low, 5m0s)", endAttrs["title"])
	assert.Contains(t, endAttrs["message"].(string), "duration: 5m0s, peak EWMA: 3.12")
	endTags := endAttrs["tags"].([]any)
	assert.Contains(t, endTags, "episode_direction:ended")
	assert.Contains(t, endTags, "severity:high")
	assert.Contains(t, endTags, "service:zookeeper")
	assert.Contains(t, endTags, "service:api")
	assert.Contains(t, endTags, "env:staging")
	assert.NotContains(t, endTags, "service:bystander")
	endInner := endAttrs["attributes"].(map[string]any)
	endImpacted := endInner["impacted_resources"].([]any)
	require.Len(t, endImpacted, 2)
	assert.Equal(t, "zookeeper", endImpacted[0].(map[string]any)["name"])
	endMeta := endInner["change_metadata"].(map[string]any)
	assert.Equal(t, float64(300), endMeta["duration_seconds"])
	assert.Equal(t, 3.12, endMeta["peak_ewma"])
}

func TestFormatScorerContributorMessageTruncatesAndCountsOmittedItems(t *testing.T) {
	metas := make(map[observerdef.SeriesRef]observerdef.SeriesMeta, 200)
	contributors := make([]observerdef.ScorerContributor, 200)
	for i := range contributors {
		ref := observerdef.SeriesRef(i + 1)
		metas[ref] = observerdef.SeriesMeta{
			Ref:  ref,
			Name: fmt.Sprintf("metric.%d", i),
			Tags: tagset.CompositeTagsFromSlice([]string{"service:" + strings.Repeat("svc", 200)}),
		}
		contributors[i] = observerdef.ScorerContributor{
			Handle: observerdef.QueryHandle{Ref: ref, Aggregate: observerdef.AggregateAverage},
			Share:  1.0 / float64(len(contributors)),
		}
	}

	message := formatScorerContributorMessage(contributors, &sumRangeStorage{metas: metas})
	assert.LessOrEqual(t, len(message), changeEventMessageMaxLen)
	assert.True(t, utf8.ValidString(message))
	assert.Contains(t, message, "metric.3 (...)")
	assert.Contains(t, message, "other anomalies")
}
func (s *sumRangeStorage) GetSeriesRange(_ observerdef.SeriesRef, _, _ int64, _ observerdef.Aggregate) *observerdef.Series {
	panic("not implemented")
}
func (s *sumRangeStorage) ForEachPoint(_ observerdef.SeriesRef, _, _ int64, _ observerdef.Aggregate, _ func(*observerdef.Series, observerdef.Point)) bool {
	panic("not implemented")
}
func (s *sumRangeStorage) PointCountUpTo(_ observerdef.SeriesRef, _ int64) int {
	panic("not implemented")
}
func (s *sumRangeStorage) WriteGeneration(_ observerdef.SeriesRef) int64 { panic("not implemented") }
func (s *sumRangeStorage) SeriesGeneration() uint64                      { panic("not implemented") }

func TestIsLogDerivedAnomaly_LogMetricsExtractorWithPattern(t *testing.T) {
	a := observerdef.Anomaly{
		Type:   observerdef.AnomalyTypeMetric,
		Source: observerdef.SeriesDescriptor{Namespace: logMetricsExtractorNamespace},
		Context: &observerdef.MetricContext{
			Pattern: "C3:C8_C1",
			Example: "ERROR: connection refused to db.prod:5432",
		},
	}
	assert.True(t, IsLogDerivedAnomaly(a))
}

func TestIsLogDerivedAnomaly_LogMetricsExtractorExampleOnlyNoPattern(t *testing.T) {
	// Even with an empty pattern, a non-empty example qualifies.
	a := observerdef.Anomaly{
		Type:   observerdef.AnomalyTypeMetric,
		Source: observerdef.SeriesDescriptor{Namespace: logMetricsExtractorNamespace},
		Context: &observerdef.MetricContext{
			Pattern: "",
			Example: "some log line",
		},
	}
	assert.True(t, IsLogDerivedAnomaly(a))
}

func TestIsLogDerivedAnomaly_LogMetricsExtractorNoContext(t *testing.T) {
	a := observerdef.Anomaly{
		Type:    observerdef.AnomalyTypeMetric,
		Source:  observerdef.SeriesDescriptor{Namespace: logMetricsExtractorNamespace},
		Context: nil,
	}
	assert.False(t, IsLogDerivedAnomaly(a))
}

func TestBuildChangeMessage_LogMetricsExtractorUsesExample(t *testing.T) {
	c := observerdef.ActiveCorrelation{
		Pattern: "p",
		Anomalies: []observerdef.Anomaly{
			{
				Type:   observerdef.AnomalyTypeMetric,
				Source: observerdef.SeriesDescriptor{Namespace: logMetricsExtractorNamespace},
				Context: &observerdef.MetricContext{
					Pattern: "C3:C8_C1",
					Example: "ERROR: connection refused to db.prod:5432",
				},
			},
		},
	}
	msg := BuildChangeMessage(c, nil)
	assert.Contains(t, msg, "Log frequency change detected")
	assert.Contains(t, msg, "ERROR: connection refused to db.prod:5432")
	assert.NotContains(t, msg, "C3:C8_C1") // tokenized signature should not appear
}

func TestBuildChangeMessage_LogMetricsExtractorFallsBackToPatternWhenNoExample(t *testing.T) {
	c := observerdef.ActiveCorrelation{
		Pattern: "p",
		Anomalies: []observerdef.Anomaly{
			{
				Type:   observerdef.AnomalyTypeMetric,
				Source: observerdef.SeriesDescriptor{Namespace: logMetricsExtractorNamespace},
				Context: &observerdef.MetricContext{
					Pattern: "C3:C8_C1",
					Example: "",
				},
			},
		},
	}
	msg := BuildChangeMessage(c, nil)
	assert.Contains(t, msg, "Log frequency change detected")
	assert.Contains(t, msg, "C3:C8_C1")
}

func TestBuildChangeMessage_FailureEvidenceReportsErrorCount(t *testing.T) {
	c := observerdef.ActiveCorrelation{
		Pattern: "p",
		Anomalies: []observerdef.Anomaly{
			{
				Type:         observerdef.AnomalyTypeLog,
				DetectorName: "log_failure",
				Evidence:     observerdef.EvidenceFailure,
				Source: observerdef.SeriesDescriptor{
					Name: "log.errors.count", Host: "web-1", Aggregate: observerdef.AggregateAverage,
					Tags: tagset.CompositeTagsFromSlice([]string{"service:checkout", "env:prod"}),
				},
				DebugInfo: &observerdef.AnomalyDebugInfo{CurrentValue: 12, Threshold: 3, FailureWindowSeconds: 30},
			},
		},
	}
	msg := BuildChangeMessage(c, nil)
	assert.Contains(t, msg, "- log.errors.count:avg{host:web-1,service:checkout,env:prod}: 12 errors in 30s")
	assert.NotContains(t, msg, "baseline mean")
}

func TestBuildEventTags_LogMetricsExtractorTreatedAsLog(t *testing.T) {
	c := observerdef.ActiveCorrelation{
		Pattern: "p",
		Anomalies: []observerdef.Anomaly{
			{
				Type:   observerdef.AnomalyTypeMetric,
				Source: observerdef.SeriesDescriptor{Namespace: logMetricsExtractorNamespace},
				Context: &observerdef.MetricContext{
					Pattern: "C3:C8_C1",
					Example: "some log line",
				},
			},
		},
	}
	tags := BuildEventTags(c)
	assert.Contains(t, tags, "anomaly_type:log")
	assert.NotContains(t, tags, "anomaly_type:metric")
}

func TestBuildEventTags_BaseTagsAlwaysPresent(t *testing.T) {
	c := observerdef.ActiveCorrelation{Pattern: "kernel_bottleneck"}
	tags := BuildEventTags(c)
	assert.Contains(t, tags, "source:edge-intelligence")
	assert.Contains(t, tags, "pattern:kernel_bottleneck")
}

func TestBuildEventTags_MetricAnomalyType(t *testing.T) {
	c := observerdef.ActiveCorrelation{
		Pattern: "p",
		Anomalies: []observerdef.Anomaly{
			{Type: observerdef.AnomalyTypeMetric, Source: observerdef.SeriesDescriptor{Namespace: "dogstatsd"}},
		},
	}
	tags := BuildEventTags(c)
	assert.Contains(t, tags, "anomaly_type:metric")
	assert.NotContains(t, tags, "anomaly_type:log")
}

func TestBuildEventTags_LogAnomalyType(t *testing.T) {
	c := observerdef.ActiveCorrelation{
		Pattern: "p",
		Anomalies: []observerdef.Anomaly{
			{Type: observerdef.AnomalyTypeLog, Source: observerdef.SeriesDescriptor{Namespace: "log_detector"}},
		},
	}
	tags := BuildEventTags(c)
	assert.Contains(t, tags, "anomaly_type:log")
	assert.NotContains(t, tags, "anomaly_type:metric")
}

func TestBuildEventTags_LogDerivedMetricAnomaly(t *testing.T) {
	// A metric anomaly originating from log_pattern_extractor with a pattern
	// context is treated as a log anomaly.
	c := observerdef.ActiveCorrelation{
		Pattern: "p",
		Anomalies: []observerdef.Anomaly{
			{
				Type: observerdef.AnomalyTypeMetric,
				Source: observerdef.SeriesDescriptor{
					Namespace: logPatternExtractorNamespace,
				},
				Context: &observerdef.MetricContext{
					Pattern: "some log pattern",
				},
			},
		},
	}
	tags := BuildEventTags(c)
	assert.Contains(t, tags, "anomaly_type:log")
	assert.NotContains(t, tags, "anomaly_type:metric")
}

func TestBuildEventTags_BothTypes(t *testing.T) {
	c := observerdef.ActiveCorrelation{
		Pattern: "p",
		Anomalies: []observerdef.Anomaly{
			{Type: observerdef.AnomalyTypeMetric, Source: observerdef.SeriesDescriptor{Namespace: "dogstatsd"}},
			{Type: observerdef.AnomalyTypeLog, Source: observerdef.SeriesDescriptor{Namespace: "log_detector"}},
		},
	}
	tags := BuildEventTags(c)
	assert.Contains(t, tags, "anomaly_type:metric")
	assert.Contains(t, tags, "anomaly_type:log")
}

func TestBuildEventTags_DimensionalTagsFromSourceTags(t *testing.T) {
	c := observerdef.ActiveCorrelation{
		Pattern: "p",
		Anomalies: []observerdef.Anomaly{
			{
				Type: observerdef.AnomalyTypeMetric,
				Source: observerdef.SeriesDescriptor{
					Namespace: "dogstatsd",
					Tags:      tagset.CompositeTagsFromSlice([]string{"service:web", "env:prod", "host:h1", "version:1.0"}),
				},
			},
		},
	}
	tags := BuildEventTags(c)
	assert.Contains(t, tags, "service:web")
	assert.Contains(t, tags, "env:prod")
	assert.Contains(t, tags, "host:h1")
	assert.NotContains(t, tags, "version:1.0") // non-dimensional tags not propagated
}

func TestBuildEventTags_DimensionalHostFromSource(t *testing.T) {
	c := observerdef.ActiveCorrelation{
		Pattern: "p",
		Anomalies: []observerdef.Anomaly{
			{
				Type: observerdef.AnomalyTypeMetric,
				Source: observerdef.SeriesDescriptor{
					Namespace: "dogstatsd",
					Host:      "web-1",
					Tags:      tagset.CompositeTagsFromSlice([]string{"service:web", "env:prod"}),
				},
			},
		},
	}

	tags := BuildEventTags(c)
	assert.Contains(t, tags, "host:web-1")
}

func TestBuildEventTags_DimensionalTagsFromSplitTags(t *testing.T) {
	// Log-derived anomalies carry dimensional info in Context.SplitTags.
	c := observerdef.ActiveCorrelation{
		Pattern: "p",
		Anomalies: []observerdef.Anomaly{
			{
				Type:   observerdef.AnomalyTypeMetric,
				Source: observerdef.SeriesDescriptor{Namespace: logPatternExtractorNamespace},
				Context: &observerdef.MetricContext{
					Pattern: "some log pattern",
					SplitTags: map[string]string{
						"service": "api",
						"env":     "staging",
						"host":    "h2",
					},
				},
			},
		},
	}
	tags := BuildEventTags(c)
	assert.Contains(t, tags, "service:api")
	assert.Contains(t, tags, "env:staging")
	assert.Contains(t, tags, "host:h2")
}

func TestBuildEventTags_DeduplicatesDimensions(t *testing.T) {
	c := observerdef.ActiveCorrelation{
		Pattern: "p",
		Anomalies: []observerdef.Anomaly{
			{
				Type:   observerdef.AnomalyTypeMetric,
				Source: observerdef.SeriesDescriptor{Namespace: "ns", Tags: tagset.CompositeTagsFromSlice([]string{"service:web"})},
			},
			{
				Type:   observerdef.AnomalyTypeMetric,
				Source: observerdef.SeriesDescriptor{Namespace: "ns", Tags: tagset.CompositeTagsFromSlice([]string{"service:web"})},
			},
		},
	}
	tags := BuildEventTags(c)
	count := 0
	for _, t := range tags {
		if t == "service:web" {
			count++
		}
	}
	assert.Equal(t, 1, count, "service:web should appear exactly once")
}

func TestBuildEventTags_SourceAndPatternAreFirstTwo(t *testing.T) {
	c := observerdef.ActiveCorrelation{
		Pattern: "mypat",
		Anomalies: []observerdef.Anomaly{
			{
				Type:   observerdef.AnomalyTypeMetric,
				Source: observerdef.SeriesDescriptor{Namespace: "ns", Tags: tagset.CompositeTagsFromSlice([]string{"service:svc"})},
			},
		},
	}
	tags := BuildEventTags(c)
	assert.Equal(t, "source:edge-intelligence", tags[0])
	assert.Equal(t, "pattern:mypat", tags[1])
	// Remaining tags are sorted
	rest := tags[2:]
	sorted := make([]string, len(rest))
	copy(sorted, rest)
	sort.Strings(sorted)
	assert.Equal(t, sorted, rest)
}

// --- isSignificantRateChange ---

func TestIsSignificantRateChange_BothAboveThresholds(t *testing.T) {
	// curr is 3× prev → relative change = 2/3 > 0.5, absolute > 0.1
	assert.True(t, isSignificantRateChange(1.0, 3.0))
}

func TestIsSignificantRateChange_RelativeBelowThreshold(t *testing.T) {
	// 10 → 13: relative change = 3/13 ≈ 0.23 < 0.5
	assert.False(t, isSignificantRateChange(10.0, 13.0))
}

func TestIsSignificantRateChange_AbsoluteBelowThreshold(t *testing.T) {
	// 0.01 → 0.05: absolute change = 0.04 < 0.1, even though relative is large
	assert.False(t, isSignificantRateChange(0.01, 0.05))
}

func TestIsSignificantRateChange_BothZero(t *testing.T) {
	assert.False(t, isSignificantRateChange(0.0, 0.0))
}

func TestIsSignificantRateChange_RateDrops(t *testing.T) {
	// 5 → 1: large drop, should be significant
	assert.True(t, isSignificantRateChange(5.0, 1.0))
}

// --- rate display in BuildChangeMessage ---

// makeStorageWithRates returns a sumRangeStorage whose SumRange returns
// prevTotal for the earlier window and currTotal for the current window,
// identified by the end timestamp.
func makeStorageWithRates(ts int64, prevTotal, currTotal float64) *sumRangeStorage {
	return &sumRangeStorage{
		fn: func(_ observerdef.SeriesRef, _ int64, end int64, _ observerdef.Aggregate) float64 {
			if end == ts-logPatternRateWindowSec {
				return prevTotal
			}
			return currTotal
		},
	}
}

func makeLogPatternAnomaly(ts int64) observerdef.Anomaly {
	return observerdef.Anomaly{
		Type:      observerdef.AnomalyTypeMetric,
		Timestamp: ts,
		Source:    observerdef.SeriesDescriptor{Namespace: logPatternExtractorNamespace},
		SourceRef: &observerdef.QueryHandle{Ref: observerdef.SeriesRef(42)},
		Context: &observerdef.MetricContext{
			Pattern: "connection refused",
			Example: "ERROR: connection refused to db:5432",
		},
	}
}

func TestLogPatternRatesSumRepresentedLogCounts(t *testing.T) {
	const ts = int64(10_000)
	var aggregates []observerdef.Aggregate
	storage := &sumRangeStorage{
		fn: func(_ observerdef.SeriesRef, _ int64, _ int64, agg observerdef.Aggregate) float64 {
			aggregates = append(aggregates, agg)
			return 300
		},
	}
	a := makeLogPatternAnomaly(ts)

	curr, currOK := logPatternRate(a, storage)
	prev, prevOK := logPatternPrevRate(a, storage)

	assert.True(t, currOK)
	assert.True(t, prevOK)
	assert.Equal(t, 5.0, curr)
	assert.Equal(t, 1.0, prev)
	assert.Equal(t, []observerdef.Aggregate{
		observerdef.AggregateSum,
		observerdef.AggregateSum,
	}, aggregates)
}

func TestBuildChangeMessage_RateChangedDisplay(t *testing.T) {
	const ts = int64(10000)
	// prev window: 6 logs/s, curr window: 0.5 log/s — large drop, should show "changed from"
	storage := makeStorageWithRates(ts, 6.0*logPatternPrevRateWindowSec, 0.5*logPatternRateWindowSec)
	c := observerdef.ActiveCorrelation{
		Pattern:   "p",
		Anomalies: []observerdef.Anomaly{makeLogPatternAnomaly(ts)},
	}
	msg := BuildChangeMessage(c, storage)
	assert.Contains(t, msg, fmt.Sprintf("rate: %.1flog/s (was %.1flog/s last minutes)", 0.5, 6.0))
}

func TestBuildChangeMessage_RateUnchanged_ShowsPlainRate(t *testing.T) {
	const ts = int64(10000)
	// Both windows return the same rate → not significant, plain display
	storage := makeStorageWithRates(ts, 3.0*logPatternPrevRateWindowSec, 3.0*logPatternRateWindowSec)
	c := observerdef.ActiveCorrelation{
		Pattern:   "p",
		Anomalies: []observerdef.Anomaly{makeLogPatternAnomaly(ts)},
	}
	msg := BuildChangeMessage(c, storage)
	assert.Contains(t, msg, fmt.Sprintf("\n\trate: %.1flog/s", 3.0))
	// No previous rate display
	assert.NotContains(t, msg, "was")
	assert.NotContains(t, msg, "last minutes")
}

func TestBuildChangeMessage_LogFrequency_RateChangedDisplay(t *testing.T) {
	const ts = int64(10000)
	// prev window: 0.2 log/s, curr window: 5.0 log/s — large jump
	storage := makeStorageWithRates(ts, 0.2*logPatternPrevRateWindowSec, 5.0*logPatternRateWindowSec)
	a := observerdef.Anomaly{
		Type:      observerdef.AnomalyTypeMetric,
		Timestamp: ts,
		Source:    observerdef.SeriesDescriptor{Namespace: logMetricsExtractorNamespace},
		SourceRef: &observerdef.QueryHandle{Ref: observerdef.SeriesRef(7)},
		Context: &observerdef.MetricContext{
			Example: "panic: runtime error",
		},
	}
	c := observerdef.ActiveCorrelation{Pattern: "p", Anomalies: []observerdef.Anomaly{a}}
	msg := BuildChangeMessage(c, storage)
	assert.Contains(t, msg, fmt.Sprintf("rate: %.1flog/s (was %.1flog/s last minutes)", 5.0, 0.2))
}

func TestBuildChangeMessage_LogFrequencyWithoutStorageOmitsRate(t *testing.T) {
	a := observerdef.Anomaly{
		Type:   observerdef.AnomalyTypeMetric,
		Source: observerdef.SeriesDescriptor{Namespace: logMetricsExtractorNamespace},
		Context: &observerdef.MetricContext{
			Example: "panic: runtime error",
		},
		DebugInfo: &observerdef.AnomalyDebugInfo{CurrentValue: 5},
	}
	c := observerdef.ActiveCorrelation{Pattern: "p", Anomalies: []observerdef.Anomaly{a}}
	msg := BuildChangeMessage(c, nil)
	assert.Contains(t, msg, "panic: runtime error")
	assert.NotContains(t, msg, "rate:")
}

func TestTruncateBytesValidUTF8_AppendsEllipsisAtRuneBoundary(t *testing.T) {
	s := strings.Repeat("☃", 10)
	got := truncateBytesValidUTF8(s, 10)
	assert.Equal(t, "☃☃...", got)
	assert.LessOrEqual(t, len(got), 10)
	assert.True(t, utf8.ValidString(got))
}
