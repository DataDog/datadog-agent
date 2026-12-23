// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package observerimpl

import (
	"fmt"
	"math/rand"
	"sync/atomic"
	"testing"

	"github.com/DataDog/datadog-agent/comp/anomalydetection/internal/servicefilter"
	observerdef "github.com/DataDog/datadog-agent/comp/anomalydetection/observer/def"
	telemetry "github.com/DataDog/datadog-agent/comp/core/telemetry/def"
	telemetryimpl "github.com/DataDog/datadog-agent/comp/core/telemetry/impl"
	"github.com/DataDog/datadog-agent/pkg/metrics"
	"github.com/DataDog/datadog-agent/pkg/tagset"
)

// buildSyntheticStorage creates a storage pre-populated with numSeries series,
// each with numSeconds data points. The last third of the data has a step-change
// to give detectors a realistic signal shape during warm-up.
func buildSyntheticStorage(numSeries, numSeconds int) *timeSeriesStorage {
	rng := rand.New(rand.NewSource(42))
	storage := newTimeSeriesStorage()
	for sec := int64(0); sec < int64(numSeconds); sec++ {
		for s := range numSeries {
			name := fmt.Sprintf("metric_%d", s)
			value := 100.0 + rng.Float64()*10
			if sec > int64(numSeconds*2/3) {
				value = 200.0 + rng.Float64()*10
			}
			storage.Add("ns", name, value, sec, nil)
		}
	}
	return storage
}

// BenchmarkIngestion_SeriesCount ramps the number of series, measuring raw write cost.
func BenchmarkIngestion_SeriesCount(b *testing.B) {
	for _, numSeries := range []int{50, 200, 500, 2000} {
		b.Run(fmt.Sprintf("series=%d", numSeries), func(b *testing.B) {
			rng := rand.New(rand.NewSource(42))
			obs := make([]*metricObs, numSeries)
			for s := range numSeries {
				obs[s] = &metricObs{
					name:      fmt.Sprintf("metric_%d", s),
					value:     100.0 + rng.Float64()*10,
					timestamp: 0,
				}
				obs[s].storageKey = testStorageKeyForMetric("ns", obs[s])
			}

			for i := 0; i < b.N; i++ {
				b.StopTimer()
				storage := newTimeSeriesStorage()
				e := mustNewEngine(engineConfig{storage: storage})
				b.StartTimer()

				for _, o := range obs {
					o.timestamp = int64(i)
					e.IngestMetric("ns", o)
				}
			}
		})
	}
}

// BenchmarkCompositeTagsStorage isolates the two hot storage cases for the
// CompositeTags contract: existing-series writes must not inspect tags, while
// new series may hash once to join the bounded composite interner.
func BenchmarkCompositeTagsStorage(b *testing.B) {
	for _, tc := range []struct {
		name string
		tags tagset.CompositeTags
	}{
		{name: "existing_one_segment", tags: tagset.CompositeTagsFromSlice([]string{"env:prod", "service:api"})},
		{name: "existing_two_segments", tags: tagset.NewCompositeTags([]string{"env:prod"}, []string{"service:api"})},
	} {
		b.Run(tc.name, func(b *testing.B) {
			key := storageKeyForCompositeIdentity("ns", "metric", "", tc.tags)
			storage := newTimeSeriesStorage()
			storage.AddWithKeyAndHostComposite("ns", "metric", "", 1, 0, tc.tags, key, metrics.GaugeType)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				storage.AddWithKeyAndHostComposite("ns", "metric", "", 1, int64(i+1), tc.tags, key, metrics.GaugeType)
			}
		})
	}

	b.Run("new_series_interner_hit", func(b *testing.B) {
		tags := tagset.NewCompositeTags([]string{"env:prod"}, []string{"service:api"})
		anchorKey := storageKeyForCompositeIdentity("ns", "anchor", "", tags)
		key := storageKeyForCompositeIdentity("ns", "metric", "", tags)
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			b.StopTimer()
			storage := newTimeSeriesStorage()
			storage.AddWithKeyAndHostComposite("ns", "anchor", "", 1, 0, tags, anchorKey, metrics.GaugeType)
			b.StartTimer()
			storage.AddWithKeyAndHostComposite("ns", "metric", "", 1, int64(i), tags, key, metrics.GaugeType)
		}
	})
}

func BenchmarkMetricFilterV1RulesCompositeSegments(b *testing.B) {
	filter := newV1MetricFilter(b)
	metric := highLoadMetric("system.cpu.user")
	first, _ := metric.tags.UnsafeGet()
	metric.tags = tagset.NewCompositeTags(first[:8], first[8:])
	contextKey := testContextKeyFor(metric)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if decision := prepareMetricIngest("check", contextKey, metric, filter); decision.metric == nil {
			b.Fatal("expected metric to be accepted")
		}
	}
}

// BenchmarkStorage_BucketCounts measures the allocation cost of retaining a
// 30-second window for gauge and counter same-second merges without count slices.
func BenchmarkStorage_BucketCounts(b *testing.B) {
	const (
		numSeries  = 200
		numSeconds = 30
	)
	names := make([]string, numSeries)
	keys := make([]uint64, numSeries)
	for i := range names {
		names[i] = fmt.Sprintf("metric_%d", i)
		keys[i] = storageKeyForCompositeIdentity("ns", names[i], "", tagset.CompositeTags{})
	}

	for _, metricType := range []metrics.MetricType{metrics.GaugeType, metrics.CountType} {
		for _, samplesPerBucket := range []int{1, 4} {
			b.Run(fmt.Sprintf("type=%s/samples=%d", metricType.String(), samplesPerBucket), func(b *testing.B) {
				b.ReportAllocs()
				for i := 0; i < b.N; i++ {
					storage := newTimeSeriesStorageWith(StorageConfig{PointRetentionSecs: numSeconds})
					for sec := range int64(numSeconds) {
						for series, name := range names {
							for sample := range samplesPerBucket {
								storage.AddWithKeyAndHostComposite("ns", name, "", float64(series+sample), sec, tagset.CompositeTags{}, keys[series], metricType)
							}
						}
					}
					if got := storage.TotalSeriesCount(); got != numSeries {
						b.Fatalf("series count = %d, want %d", got, numSeries)
					}
				}
			})
		}
	}
}

func BenchmarkMetricFilterV1Rules(b *testing.B) {
	filter := newV1MetricFilter(b)
	for _, tc := range []struct {
		name         string
		metricName   string
		wantRejected bool
	}{
		{name: "rejected_unmatched_16_tags", metricName: "kubernetes.pod.count", wantRejected: true},
		{name: "accepted_first_rule_16_tags", metricName: "system.cpu.user"},
		{name: "accepted_last_rule_16_tags", metricName: "container.net.rcvd"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			sample := highLoadMetric(tc.metricName)
			contextKey := testContextKeyFor(sample)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				decision := prepareMetricIngest("check", contextKey, sample, filter)
				if gotRejected := decision.metric == nil; gotRejected != tc.wantRejected {
					b.Fatalf("rejected=%t, want %t", gotRejected, tc.wantRejected)
				}
			}
		})
	}
}

func BenchmarkHandleObserveMetricV1RulesParallelRejectedMetric(b *testing.B) {
	telemetryComp := telemetryimpl.NewMock(b)
	filter := newV1MetricFilter(b)
	tel := newObserverTelemetry(telemetryComp)
	sample := highLoadMetric("kubernetes.pod.count")
	contextKey := testContextKeyFor(sample)

	b.ReportAllocs()
	b.SetParallelism(4)
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		workerHandle := &handle{
			source:    "check",
			filter:    filter,
			telemetry: tel,
		}
		workerHandle.initTelemetryHandles()
		if workerHandle.observeMetricAndReportDrop(sample, contextKey) {
			panic("expected metric to be rejected by processing rules")
		}
		for pb.Next() {
			if workerHandle.observeMetricAndReportDrop(sample, contextKey) {
				panic("expected metric to be rejected by processing rules")
			}
		}
	})
}

type rejectedMetricTelemetryCase struct {
	name      string
	warmName  string
	hotName   string
	alternate bool
}

func rejectedMetricTelemetryCases() []rejectedMetricTelemetryCase {
	return []rejectedMetricTelemetryCase{
		{name: "warm_handle_source/hot_handle_source", warmName: "kubernetes.pod.count", hotName: "kubernetes.pod.count"},
		{name: "warm_handle_source/hot_agent_source", warmName: "kubernetes.pod.count", hotName: "datadog.agent.running"},
		{name: "warm_agent_source/hot_handle_source", warmName: "datadog.agent.running", hotName: "kubernetes.pod.count"},
		{name: "warm_handle_source/alternate_sources", warmName: "kubernetes.pod.count", alternate: true},
		{name: "warm_handle_source/alternate_sources_no_telemetry", warmName: "kubernetes.pod.count", alternate: true},
	}
}

// rejectedMetricNameForIteration selects the timed sample, alternating locally per parallel worker.
func rejectedMetricNameForIteration(_ rejectedMetricTelemetryCase, iteration int) string {
	if iteration%2 == 0 {
		return "datadog.agent.running"
	}
	return "kubernetes.pod.count"
}

func BenchmarkHandleObserveMetricRejectedTelemetry(b *testing.B) {
	for _, tc := range rejectedMetricTelemetryCases() {
		b.Run(tc.name, func(b *testing.B) {
			var telemetryComp telemetry.Component
			withTelemetry := tc.name != "warm_handle_source/alternate_sources_no_telemetry"
			if withTelemetry {
				telemetryComp = telemetryimpl.NewMock(b)
			}

			filter := newV1MetricFilter(b)
			var tel *observerTelemetry
			if withTelemetry {
				tel = newObserverTelemetry(telemetryComp)
			}
			newWorkerHandle := func() *handle {
				wh := &handle{source: "check", filter: filter, telemetry: tel}
				if withTelemetry {
					wh.initTelemetryHandles()
				}
				return wh
			}
			checkSample := highLoadMetric("kubernetes.pod.count")
			agentSample := highLoadMetric("datadog.agent.running")
			checkContextKey := testContextKeyFor(checkSample)
			agentContextKey := testContextKeyFor(agentSample)

			sampleFor := func(name string) (observerdef.MetricView, uint64) {
				if name == "datadog.agent.running" {
					return agentSample, agentContextKey
				}
				return checkSample, checkContextKey
			}
			warmName := tc.warmName
			warmSample, warmContextKey := sampleFor(warmName)

			b.ReportAllocs()
			b.ResetTimer()
			if !tc.alternate {
				sample, contextKey := sampleFor(tc.hotName)
				b.RunParallel(func(pb *testing.PB) {
					wh := newWorkerHandle()
					if wh.observeMetricAndReportDrop(warmSample, warmContextKey) {
						panic("expected warm-up metric to be rejected by processing rules")
					}
					for pb.Next() {
						if wh.observeMetricAndReportDrop(sample, contextKey) {
							panic("expected metric to be rejected by processing rules")
						}
					}
				})
			} else {
				b.RunParallel(func(pb *testing.PB) {
					wh := newWorkerHandle()
					if wh.observeMetricAndReportDrop(warmSample, warmContextKey) {
						panic("expected warm-up metric to be rejected by processing rules")
					}
					localIteration := 0
					for pb.Next() {
						name := rejectedMetricNameForIteration(tc, localIteration)
						sample, contextKey := sampleFor(name)
						if wh.observeMetricAndReportDrop(sample, contextKey) {
							panic("expected metric to be rejected by processing rules")
						}
						localIteration++
					}
				})
			}
			b.StopTimer()
			// Drain any interval tail so all variants assert the same totals.
			publishFilteredMetricsForTest(newWorkerHandle())

			if telemetryComp == nil {
				return
			}

			checkCount := 0
			agentCount := 0
			if tc.warmName == "kubernetes.pod.count" {
				checkCount++
			} else {
				agentCount++
			}
			if tc.hotName == "kubernetes.pod.count" {
				checkCount += b.N
			} else {
				agentCount += b.N
			}
			if tc.alternate {
				// Per-source splits vary by scheduling; verify the exact total.
				requireFilteredMetricCounterTotal(b, 1+float64(b.N), telemetryComp)
				return
			}
			// Verify only sources with traffic; unused series may be absent or zero.
			requireCounterMetricValueBySource(b, "check", float64(checkCount), telemetryComp)
			requireCounterMetricValueBySource(b, observerdef.AgentNamespace, float64(agentCount), telemetryComp)
		})
	}
}

func requireFilteredMetricCounterTotal(b testing.TB, want float64, telemetryComp telemetry.Component) {
	b.Helper()

	metricFamilies, err := telemetryComp.Gather(telemetry.NoFilter)
	if err != nil {
		b.Fatal(err)
	}

	metricName := "observer__" + telemetryFilteredMetrics
	var total float64
	var found bool
	for _, family := range metricFamilies {
		if family.GetName() != metricName {
			continue
		}
		found = true
		for _, metric := range family.GetMetric() {
			total += metric.GetCounter().GetValue()
		}
	}
	if !found {
		b.Fatalf("counter %q not found", metricName)
	}
	if total != want {
		b.Fatalf("filtered metric counter total %v, want %v", total, want)
	}
}

func newV1MetricFilter(b *testing.B) *metricsFilterRules {
	b.Helper()

	rules := make([]metricsProcessingRule, 0, 16)
	for _, name := range []string{
		"system.cpu.user",
		"system.cpu.system",
		"system.cpu.iowait",
		"system.load.norm.1",
		"system.mem.pct_usable",
		"system.io.r_await",
		"system.io.w_await",
		"system.io.util",
		"container.cpu.usage",
		"container.cpu.throttled",
		"container.memory.working_set",
		"container.memory.oom_events",
		"container.io.partial_stall",
		"container.net.sent",
		"container.net.rcvd",
	} {
		rules = append(rules, metricsProcessingRule{
			Type:        includeAtMatch,
			Name:        "keep_" + name,
			NamePattern: name,
		})
	}
	rules = append(rules, metricsProcessingRule{
		Type:        excludeAtMatch,
		Name:        "drop_everything_else",
		NamePattern: "*",
	})

	filter, err := newMetricsFilterRules(rules)
	if err != nil {
		b.Fatal(err)
	}
	return filter
}

func highLoadMetric(name string) *metricObs {
	return &metricObs{
		name:      name,
		timestamp: 1000,
		tags: testCompositeTags([]string{
			"pod_name:api-123", "container_id:abc", "env:staging", "service:api",
			"kube_namespace:default", "kube_deployment:api", "image_name:api", "image_tag:v1",
			"cluster_name:stormeagle", "region:us-east-1", "team:agent", "version:7.84.0",
			"orchestrator:ecs", "container_name:api", "kube_replica_set:api-123", "short_image:api",
		}),
	}
}

func benchmarkServiceTags(service string) tagset.CompositeTags {
	return testCompositeTags([]string{
		"pod_name:pod-123", "container_id:abc", "env:prod", "service:" + service,
		"kube_namespace:default", "kube_deployment:" + service, "image_name:" + service, "image_tag:v1",
		"cluster_name:prod-us1", "region:us-east-1", "team:core", "version:7.84.0",
		"orchestrator:kubelet", "container_name:" + service, "kube_replica_set:rs-123", "short_image:" + service,
		"availability_zone:us-east-1a", "cloud_provider:aws", "kube_cluster_name:prod", "kube_qos:Burstable",
		"docker_image:" + service + ":v1", "kube_ownerref_kind:ReplicaSet", "app:" + service, "tier:backend",
		"component:server",
	})
}

func BenchmarkServiceAllowlist_ObserveMetric(b *testing.B) {
	rejectedMetric := &metricObs{
		name:      "system.cpu.user",
		timestamp: 1000,
		tags:      benchmarkServiceTags("other"),
	}
	allowedMetric := &metricObs{
		name:      "system.cpu.user",
		timestamp: 1000,
		tags:      benchmarkServiceTags("api"),
	}

	b.Run("disabled_nil_filter", func(b *testing.B) {
		metricsCh := make(chan observation, 1024)
		done := make(chan struct{})
		go func() {
			defer close(done)
			for range metricsCh {
			}
		}()
		filter := &metricsFilterRules{}
		h := &handle{metricsCh: metricsCh, source: "dogstatsd", filter: filter}

		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			h.ObserveMetric(rejectedMetric, uint64(i+1))
		}
		b.StopTimer()
		close(metricsCh)
		<-done
	})

	b.Run("rejected_cache_hit", func(b *testing.B) {
		metricsCh := make(chan observation, 16)
		filter := &metricsFilterRules{}
		filter.setServiceFilter(servicefilter.NewFilter(servicefilter.PolicyBlock, servicefilter.UntaggedInherit, []string{"api"}))
		h := &handle{metricsCh: metricsCh, source: "dogstatsd", filter: filter}
		h.ObserveMetric(rejectedMetric, 4242)

		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			h.ObserveMetric(rejectedMetric, 4242)
		}
	})

	b.Run("rejected_cache_miss_no_key", func(b *testing.B) {
		metricsCh := make(chan observation, 16)
		filter := &metricsFilterRules{}
		filter.setServiceFilter(servicefilter.NewFilter(servicefilter.PolicyBlock, servicefilter.UntaggedInherit, []string{"api"}))
		h := &handle{metricsCh: metricsCh, source: "dogstatsd", filter: filter}

		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			h.ObserveMetric(rejectedMetric, 0)
		}
	})

	b.Run("rejected_high_cardinality_20k", func(b *testing.B) {
		metricsCh := make(chan observation, 16)
		filter := &metricsFilterRules{}
		filter.setServiceFilter(servicefilter.NewFilter(servicefilter.PolicyBlock, servicefilter.UntaggedInherit, []string{"api"}))
		h := &handle{metricsCh: metricsCh, source: "dogstatsd", filter: filter}

		const cardinality = 20000
		for idx := uint64(1); idx <= cardinality; idx++ {
			h.ObserveMetric(rejectedMetric, idx*2654435761)
		}

		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			key := uint64((i%cardinality)+1) * 2654435761
			h.ObserveMetric(rejectedMetric, key)
		}
	})

	b.Run("parallel_99pct_rejected", func(b *testing.B) {
		metricsCh := make(chan observation, 4096)
		done := make(chan struct{})
		go func() {
			defer close(done)
			for range metricsCh {
			}
		}()
		filter := &metricsFilterRules{}
		filter.setServiceFilter(servicefilter.NewFilter(servicefilter.PolicyBlock, servicefilter.UntaggedInherit, []string{"api"}))

		const cardinality = 10000
		var counter atomic.Uint64
		var totalDrops atomic.Int64
		b.ReportAllocs()
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			wh := &handle{metricsCh: metricsCh, source: "dogstatsd", filter: filter}
			for idx := uint64(1); idx <= cardinality; idx++ {
				key := idx * 2654435761
				if idx%100 == 0 {
					wh.ObserveMetric(allowedMetric, key)
				} else {
					wh.ObserveMetric(rejectedMetric, key)
				}
			}
			wh.dropCount.Store(0)
			local := counter.Add(1) * 131
			for pb.Next() {
				local++
				idx := (local % cardinality) + 1
				key := idx * 2654435761
				if idx%100 == 0 {
					wh.ObserveMetric(allowedMetric, key)
				} else {
					wh.ObserveMetric(rejectedMetric, key)
				}
			}
			totalDrops.Add(wh.dropCount.Load())
		})
		b.StopTimer()
		b.ReportMetric(float64(totalDrops.Load())/float64(b.N), "drops/op")
		close(metricsCh)
		<-done
	})

	b.Run("processing_rules_tag_filter_single", func(b *testing.B) {
		filter, err := newMetricsFilterRules([]metricsProcessingRule{
			{Type: includeAtMatch, Name: "keep_api", Tags: []string{"service:api"}},
			{Type: excludeAtMatch, Name: "drop_all", NamePattern: "*"},
		})
		if err != nil {
			b.Fatal(err)
		}
		metricsCh := make(chan observation, 1024)
		done := make(chan struct{})
		keyGen := NewSliceKeyGenerator()
		go func() {
			defer close(done)
			for obs := range metricsCh {
				_ = prepareMetricHandoff(obs.source, obs.metric, filter, keyGen)
			}
		}()
		h := &handle{metricsCh: metricsCh, source: "dogstatsd", filter: filter}

		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			h.ObserveMetric(rejectedMetric, uint64((i%10000)+1)*2654435761)
		}
		b.StopTimer()
		b.ReportMetric(float64(h.dropCount.Load())/float64(b.N), "drops/op")
		close(metricsCh)
		<-done
	})

	b.Run("processing_rules_tag_filter_parallel_99pct_rejected", func(b *testing.B) {
		filter, err := newMetricsFilterRules([]metricsProcessingRule{
			{Type: includeAtMatch, Name: "keep_api", Tags: []string{"service:api"}},
			{Type: excludeAtMatch, Name: "drop_all", NamePattern: "*"},
		})
		if err != nil {
			b.Fatal(err)
		}
		metricsCh := make(chan observation, 4096)
		done := make(chan struct{})
		keyGen := NewSliceKeyGenerator()
		go func() {
			defer close(done)
			for obs := range metricsCh {
				_ = prepareMetricHandoff(obs.source, obs.metric, filter, keyGen)
			}
		}()

		const cardinality = 10000
		var counter atomic.Uint64
		var totalDrops atomic.Int64
		b.ReportAllocs()
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			wh := &handle{metricsCh: metricsCh, source: "dogstatsd", filter: filter}
			local := counter.Add(1) * 131
			for pb.Next() {
				local++
				idx := (local % cardinality) + 1
				key := idx * 2654435761
				if idx%100 == 0 {
					wh.ObserveMetric(allowedMetric, key)
				} else {
					wh.ObserveMetric(rejectedMetric, key)
				}
			}
			totalDrops.Add(wh.dropCount.Load())
		})
		b.StopTimer()
		b.ReportMetric(float64(totalDrops.Load())/float64(b.N), "drops/op")
		close(metricsCh)
		<-done
	})
}

func BenchmarkAcceptedMetricTelemetry(b *testing.B) {
	b.Run("direct_inc", func(b *testing.B) {
		tel := newObserverTelemetry(telemetryimpl.NewMock(b))
		tel.recordMetricAcceptedDirect("dogstatsd")

		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			tel.recordMetricAcceptedDirect("dogstatsd")
		}
	})

	b.Run("batched_1024", func(b *testing.B) {
		tel := newObserverTelemetry(telemetryimpl.NewMock(b))
		var pending pendingAcceptedMetrics
		pending.add("dogstatsd")
		pending.flush(tel)

		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			pending.add("dogstatsd")
			if i&1023 == 1023 {
				pending.flush(tel)
			}
		}
		pending.flush(tel)
	})
}
