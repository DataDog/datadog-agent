// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package stats

import (
	"fmt"
	"math"
	"math/rand"
	"strings"
	"testing"
	"time"

	pb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/trace"
	"github.com/DataDog/datadog-agent/pkg/proto/pbgo/trace/idx"
	"github.com/DataDog/datadog-agent/pkg/trace/config"
	"github.com/DataDog/datadog-agent/pkg/trace/sampler"
	"github.com/DataDog/datadog-agent/pkg/trace/semantics"
	"github.com/DataDog/datadog-agent/pkg/trace/traceutil"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/DataDog/datadog-go/v5/statsd"
	"github.com/DataDog/sketches-go/ddsketch"
	"github.com/DataDog/sketches-go/ddsketch/pb/sketchpb"
)

var (
	testBucketInterval = (2 * time.Second).Nanoseconds()
)

func NewTestConcentrator(now time.Time) *Concentrator {
	cfg := config.AgentConfig{
		BucketInterval: time.Duration(testBucketInterval),
		AgentVersion:   "0.99.0",
		DefaultEnv:     "env",
		Hostname:       "hostname",
	}
	return NewTestConcentratorWithCfg(now, &cfg)
}

func NewTestConcentratorWithCfg(now time.Time, cfg *config.AgentConfig) *Concentrator {
	return NewConcentrator(cfg, noopStatsWriter{}, now, &statsd.NoOpClient{})
}

// getTsInBucket gives a timestamp in ns which is `offset` buckets late
func getTsInBucket(alignedNow int64, bsize int64, offset int64) int64 {
	return alignedNow - offset*bsize + rand.Int63n(bsize)
}

// testSpan avoids typo and inconsistency in test spans (typical pitfall: duration, start time,
// and end time are aligned, and end time is the one that needs to be aligned
func testSpan(now time.Time, spanID uint64, parentID uint64, duration, offset int64, service, resource string, err int32, meta map[string]string) *pb.Span {
	alignedNow := now.UnixNano() - now.UnixNano()%testBucketInterval

	return &pb.Span{
		SpanID:   spanID,
		ParentID: parentID,
		Duration: duration,
		Start:    getTsInBucket(alignedNow, testBucketInterval, offset) - duration,
		Service:  service,
		Name:     "query",
		Resource: resource,
		Error:    err,
		Type:     "db",
		Meta:     meta,
	}
}

func toProcessedTrace(spans []*pb.Span, env, tracerHostname, appVersion, imageTag, gitCommitSha, lang string) *traceutil.ProcessedTrace {
	return &traceutil.ProcessedTrace{
		TracerEnv:      env,
		Root:           traceutil.GetRoot(spans),
		TraceChunk:     spansToTraceChunk(spans),
		TracerHostname: tracerHostname,
		AppVersion:     appVersion,
		ImageTag:       imageTag,
		GitCommitSha:   gitCommitSha,
		Lang:           lang,
	}
}

// spansToTraceChunk converts the given spans to a pb.TraceChunk
func spansToTraceChunk(spans []*pb.Span) *pb.TraceChunk {
	return &pb.TraceChunk{
		Priority: int32(sampler.PriorityNone),
		Spans:    spans,
	}
}

// assertCountsEqual is a test utility function to assert expected == actual for count aggregations.
func assertCountsEqual(t *testing.T, expected []*pb.ClientGroupedStats, actual []*pb.ClientGroupedStats) {
	expectedM := make(map[BucketsAggregationKey]*pb.ClientGroupedStats)
	actualM := make(map[BucketsAggregationKey]*pb.ClientGroupedStats)
	for _, e := range expected {
		e.ErrorSummary = nil
		e.OkSummary = nil
		expectedM[NewAggregationFromGroup(e).BucketsAggregationKey] = e
	}
	for _, a := range actual {
		a.ErrorSummary = nil
		a.OkSummary = nil
		actualM[NewAggregationFromGroup(a).BucketsAggregationKey] = a
	}
	assert.Equal(t, expectedM, actualM)
}

func TestNewConcentratorPeerTags(t *testing.T) {
	statsd := &statsd.NoOpClient{}
	t.Run("no peer tags", func(t *testing.T) {
		assert := assert.New(t)
		cfg := config.AgentConfig{
			BucketInterval: time.Duration(testBucketInterval),
			AgentVersion:   "0.99.0",
			DefaultEnv:     "env",
			Hostname:       "hostname",
		}
		c := NewConcentrator(&cfg, nil, time.Now(), statsd)
		assert.Nil(c.PeerTagKeys())
	})
	t.Run("with peer tags", func(t *testing.T) {
		assert := assert.New(t)
		cfg := config.AgentConfig{
			BucketInterval:      time.Duration(testBucketInterval),
			AgentVersion:        "0.99.0",
			DefaultEnv:          "env",
			Hostname:            "hostname",
			PeerTagsAggregation: true,
			PeerTags:            []string{"zz_tag"},
		}
		c := NewConcentrator(&cfg, nil, time.Now(), statsd)
		assert.Equal(cfg.ConfiguredPeerTags(), c.PeerTagKeys())
	})
}

func TestConcentratorRefreshesPeerTagsForChangedMappingsWithSameContentHash(t *testing.T) {
	original := semantics.DefaultRegistry()
	t.Cleanup(func() { semantics.UpdateRegistry(original) })

	const oldJSON = `{"version":"old","metadata":{"content_hash":"same-hash"},"concepts":{"peer.service":{"fallbacks":[{"name":"peer.old","provider":"datadog","type":"string"}]}}}`
	oldRegistry, err := semantics.NewRegistryFromJSON([]byte(oldJSON))
	require.NoError(t, err)
	semantics.UpdateRegistry(oldRegistry)

	cfg := config.AgentConfig{
		BucketInterval:      time.Duration(testBucketInterval),
		PeerTagsAggregation: true,
	}
	c := NewTestConcentratorWithCfg(time.Now(), &cfg)
	require.Contains(t, c.PeerTagKeys(), "peer.old")

	const newJSON = `{"version":"new","metadata":{"content_hash":"same-hash"},"concepts":{"peer.service":{"fallbacks":[{"name":"peer.new","provider":"datadog","type":"string"}]}}}`
	newRegistry, err := semantics.NewRegistryFromJSON([]byte(newJSON))
	require.NoError(t, err)
	semantics.UpdateRegistry(newRegistry)

	assert.Equal(t, []string{"peer.new"}, c.PeerTagKeys())
}

func TestConcentratorRebuildsPeerTagCacheForMetadataOnlyRegistrySwap(t *testing.T) {
	original := semantics.DefaultRegistry()
	t.Cleanup(func() { semantics.UpdateRegistry(original) })

	const oldJSON = `{"version":"old","metadata":{"content_hash":"old-hash"},"concepts":{"peer.service":{"fallbacks":[{"name":"peer.same","provider":"datadog","type":"string"}]}}}`
	oldRegistry, err := semantics.NewRegistryFromJSON([]byte(oldJSON))
	require.NoError(t, err)
	semantics.UpdateRegistry(oldRegistry)

	cfg := config.AgentConfig{
		BucketInterval:      time.Duration(testBucketInterval),
		PeerTagsAggregation: true,
	}
	c := NewTestConcentratorWithCfg(time.Now(), &cfg)
	cached := c.peerTagsCache.Load()
	require.NotNil(t, cached)

	const newJSON = `{"version":"new","metadata":{"content_hash":"new-hash"},"concepts":{"peer.service":{"fallbacks":[{"name":"peer.same","provider":"datadog","type":"string"}]}}}`
	newRegistry, err := semantics.NewRegistryFromJSON([]byte(newJSON))
	require.NoError(t, err)
	require.NotEqual(t, oldRegistry.Fingerprint(), newRegistry.Fingerprint())
	semantics.UpdateRegistry(newRegistry)

	assert.Equal(t, []string{"peer.same"}, c.PeerTagKeys())
	// A metadata-only payload change deliberately rebuilds this cheap cache so
	// every payload change is guaranteed to invalidate registry-derived state.
	assert.NotSame(t, cached, c.peerTagsCache.Load())
}

func TestNewConcentratorAdditionalMetricTagsValueLengthCapUsesAgentSentinel(t *testing.T) {
	cfg := config.AgentConfig{
		BucketInterval: time.Duration(testBucketInterval),
		AgentVersion:   "0.99.0",
		DefaultEnv:     "env",
		Hostname:       "hostname",
	}
	c := NewConcentrator(&cfg, noopStatsWriter{}, time.Now(), &statsd.NoOpClient{})
	span := &pb.Span{
		Service:  "checkout-service",
		Name:     "checkout.process",
		Resource: "POST /checkout/process",
		Type:     "web",
		Meta: map[string]string{
			"customer_tier": strings.Repeat("a", additionalMetricTagValueMaxLength+1),
		},
	}
	traceutil.SetMeasured(span, true)

	statSpan, ok := c.spanConcentrator.NewStatSpanFromPB(span, nil, []string{"customer_tier"})
	require.True(t, ok)
	assert.Equal(t, []string{"customer_tier:agent_blocked_value"}, statSpan.matchingAdditionalMetricTags)
	assert.Equal(t, BlockCounts{LengthBlocks: 1}, c.spanConcentrator.DrainBlockCounts())
}

func TestNewConcentratorAdditionalMetricTagsCardinalityLimitUsesAgentSentinel(t *testing.T) {
	cfg := config.AgentConfig{
		BucketInterval: time.Duration(testBucketInterval),
		AgentVersion:   "0.99.0",
		DefaultEnv:     "env",
		Hostname:       "hostname",
	}
	c := NewConcentrator(&cfg, noopStatsWriter{}, time.Unix(0, 0), &statsd.NoOpClient{})
	c.spanConcentrator.cardinalityLimits.AdditionalTags = 1
	aggKey := PayloadAggregationKey{Env: "prod", Hostname: "host"}

	admitted := newAdditionalMetricTagStatSpan("admitted")
	admitted.start = 1
	blocked := newAdditionalMetricTagStatSpan("blocked")
	blocked.start = 2

	c.spanConcentrator.addSpan(admitted, aggKey, infraTags{}, "", 1, time.Now().UnixNano())
	c.spanConcentrator.addSpan(blocked, aggKey, infraTags{}, "", 1, time.Now().UnixNano())

	assert.Equal(t, []string{"customer_id:admitted"}, admitted.matchingAdditionalMetricTags)
	assert.Equal(t, []string{"customer_id:blocked"}, blocked.matchingAdditionalMetricTags)
	assert.Equal(t, BlockCounts{CapBlocks: 1}, c.spanConcentrator.DrainBlockCounts())
}

// TestConcentrator_PeerTagKeysFollowRegistry verifies that PeerTagKeys
// rebuilds the cached peer-tag set when the live semantic registry has been
// swapped (e.g. by an RC update) — driven entirely by the registry's
// fingerprint, with no explicit notification from the RC handler.
func TestConcentrator_PeerTagKeysFollowRegistry(t *testing.T) {
	original, err := semantics.NewEmbeddedRegistry()
	require.NoError(t, err)
	t.Cleanup(func() { semantics.UpdateRegistry(original) })

	cfg := config.AgentConfig{
		BucketInterval:      time.Duration(testBucketInterval),
		AgentVersion:        "0.99.0",
		DefaultEnv:          "env",
		Hostname:            "hostname",
		PeerTagsAggregation: true,
	}
	c := NewConcentrator(&cfg, noopStatsWriter{}, time.Now(), &statsd.NoOpClient{})
	originalKeys := c.PeerTagKeys()
	assert.Contains(t, originalKeys, "peer.service", "embedded registry maps peer.service concept")

	// Install a registry with a different Version() and a remapped peer.service concept.
	customJSON := `{"version":"test-custom-1","metadata":{"content_hash":"hash-a"},"concepts":{"peer.service":{"canonical":"peer.service","fallbacks":[{"name":"x.custom.peer","provider":"datadog","type":"string"}]}}}`
	custom, err := semantics.NewRegistryFromJSON([]byte(customJSON))
	require.NoError(t, err)
	semantics.UpdateRegistry(custom)

	refreshedKeys := c.PeerTagKeys()
	assert.Contains(t, refreshedKeys, "x.custom.peer", "PeerTagKeys must pick up the new peer-tag mapping after the registry was swapped")
	assert.NotContains(t, refreshedKeys, "peer.service", "the old peer.service mapping must be gone after the fingerprint-keyed cache invalidates")
}

// TestConcentratorFutureClamp tests that spans ending far in the future are clamped
// into the current time bucket instead of creating a future bucket that would not be
// flushed until the agent's wall clock reaches it (which can look like a memory leak).
func TestConcentratorFutureClamp(t *testing.T) {
	assert := assert.New(t)
	now := time.Now()
	c := NewTestConcentrator(now)

	// Span starting 1 hour in the future with a 10 second duration.
	futureStart := now.UnixNano() + time.Hour.Nanoseconds()
	strings := idx.NewStringTable()
	span := idx.NewInternalSpan(strings, &idx.Span{
		SpanID:      1,
		ParentID:    0,
		ServiceRef:  strings.Add("A1"),
		NameRef:     strings.Add("query"),
		ResourceRef: strings.Add("resource1"),
		TypeRef:     strings.Add("db"),
		Start:       uint64(futureStart),
		Duration:    uint64((10 * time.Second).Nanoseconds()),
		Attributes: map[uint32]*idx.AnyValue{
			strings.Add("_top_level"): {Value: &idx.AnyValue_DoubleValue{DoubleValue: 1}},
		},
	})
	// Build the StatSpan through the V1 API, but call addSpan directly with an
	// explicit timestamp: addNowV1 reads time.Now() internally, and crossing a
	// bucket boundary between this test's `now` and that clock read would make
	// the expected bucket non-deterministic.
	statSpan, ok := c.spanConcentrator.NewStatSpanFromV1(span, c.PeerTagKeys(), nil)
	if !assert.True(ok, "span should be eligible for stats") {
		t.FailNow()
	}
	c.spanConcentrator.addSpan(statSpan, PayloadAggregationKey{Env: "none"}, infraTags{}, "", 1, now.UnixNano())

	// The span must have been added to the bucket containing `now`, not a future one.
	alignedNow := now.UnixNano() - now.UnixNano()%testBucketInterval
	b, ok := c.spanConcentrator.buckets[alignedNow]
	if !assert.True(ok, "span should be in the current time bucket") {
		t.FailNow()
	}
	assert.Len(b.Export(), 1, "current bucket should contain the clamped span")
	assert.Len(c.spanConcentrator.buckets, 1, "no future bucket should have been created")

	// The clamp is counted for telemetry and drained on flush.
	assert.Equal(int64(1), c.spanConcentrator.DrainFutureClamps(), "one span should have been counted as clamped")
	assert.Equal(int64(0), c.spanConcentrator.DrainFutureClamps(), "drain should reset the clamp counter")

	// The clamped stats are flushed normally once the buffer delay has passed.
	flushTime := now.UnixNano() + int64(c.spanConcentrator.bufferLen)*testBucketInterval
	stats := c.flushNow(flushTime, false)
	assert.Equal(1, len(stats.Stats), "We should get exactly 1 Bucket")
	assert.Equal(uint64(alignedNow), stats.Stats[0].Stats[0].Start, "bucket start should be the current time bucket")
}

// TestTracerHostname tests if `Concentrator` uses the tracer hostname rather than agent hostname, if there is one.
func TestTracerHostname(t *testing.T) {
	assert := assert.New(t)
	now := time.Now()

	spans := []*pb.Span{
		testSpan(now, 1, 0, 50, 5, "A1", "resource1", 0, nil),
	}
	traceutil.ComputeTopLevel(spans)
	testTrace := toProcessedTrace(spans, "none", "tracer-hostname", "", "", "", "")
	c := NewTestConcentrator(now)
	c.addNow(testTrace, infraTags{})

	stats := c.flushNow(now.UnixNano()+int64(c.spanConcentrator.bufferLen)*testBucketInterval, false)
	assert.Equal("tracer-hostname", stats.Stats[0].Hostname)
}

// TestConcentratorOldestTs tests that the Agent doesn't report time buckets from a
// time before its start
func TestConcentratorOldestTs(t *testing.T) {
	assert := assert.New(t)
	now := time.Now()

	// Build that simply have spans spread over time windows.
	spans := []*pb.Span{
		testSpan(now, 1, 0, 50, 5, "A1", "resource1", 0, nil),
		testSpan(now, 1, 0, 40, 4, "A1", "resource1", 0, nil),
		testSpan(now, 1, 0, 30, 3, "A1", "resource1", 0, nil),
		testSpan(now, 1, 0, 20, 2, "A1", "resource1", 0, nil),
		testSpan(now, 1, 0, 10, 1, "A1", "resource1", 0, nil),
		testSpan(now, 1, 0, 1, 0, "A1", "resource1", 0, nil),
	}

	traceutil.ComputeTopLevel(spans)
	testTrace := toProcessedTrace(spans, "none", "", "", "", "", "")

	t.Run("cold", func(t *testing.T) {
		// Running cold, all spans in the past should end up in the current time bucket.
		flushTime := now.UnixNano()
		c := NewTestConcentrator(now)
		c.addNow(testTrace, infraTags{})

		for i := 0; i < c.spanConcentrator.bufferLen; i++ {
			stats := c.flushNow(flushTime, false)
			if !assert.Equal(0, len(stats.Stats), "We should get exactly 0 Bucket") {
				t.FailNow()
			}
			flushTime += testBucketInterval
		}

		stats := c.flushNow(flushTime, false)

		if !assert.Equal(1, len(stats.Stats), "We should get exactly 1 Bucket") {
			t.FailNow()
		}

		// First oldest bucket aggregates old past time buckets, so each count
		// should be an aggregated total across the spans.
		expected := []*pb.ClientGroupedStats{
			{
				Service:      "A1",
				Resource:     "resource1",
				Type:         "db",
				Name:         "query",
				Duration:     151,
				Hits:         6,
				TopLevelHits: 6,
				Errors:       0,
				IsTraceRoot:  pb.Trilean_TRUE,
			},
		}
		assertCountsEqual(t, expected, stats.Stats[0].Stats[0].Stats)
	})

	t.Run("hot", func(t *testing.T) {
		flushTime := now.UnixNano()
		c := NewTestConcentrator(now)
		c.spanConcentrator.oldestTs = alignTs(flushTime, c.bsize) - int64(c.spanConcentrator.bufferLen-1)*c.bsize
		c.addNow(testTrace, infraTags{})

		for i := 0; i < c.spanConcentrator.bufferLen-1; i++ {
			stats := c.flushNow(flushTime, false)
			if !assert.Equal(0, len(stats.Stats), "We should get exactly 0 Bucket") {
				t.FailNow()
			}
			flushTime += testBucketInterval
		}

		stats := c.flushNow(flushTime, false)
		if !assert.Equal(1, len(stats.Stats), "We should get exactly 1 Bucket") {
			t.FailNow()
		}
		flushTime += testBucketInterval

		// First oldest bucket aggregates, it should have it all except the
		// last four spans that have offset of 0.
		expected := []*pb.ClientGroupedStats{
			{
				Service:      "A1",
				Resource:     "resource1",
				Type:         "db",
				Name:         "query",
				Duration:     150,
				Hits:         5,
				TopLevelHits: 5,
				Errors:       0,
				IsTraceRoot:  pb.Trilean_TRUE,
			},
		}
		assertCountsEqual(t, expected, stats.Stats[0].Stats[0].Stats)

		stats = c.flushNow(flushTime, false)
		if !assert.Equal(1, len(stats.Stats), "We should get exactly 1 Bucket") {
			t.FailNow()
		}

		// Stats of the last four spans.
		expected = []*pb.ClientGroupedStats{
			{
				Service:      "A1",
				Resource:     "resource1",
				Type:         "db",
				Name:         "query",
				Duration:     1,
				Hits:         1,
				TopLevelHits: 1,
				Errors:       0,
				IsTraceRoot:  pb.Trilean_TRUE,
			},
		}
		assertCountsEqual(t, expected, stats.Stats[0].Stats[0].Stats)
	})
}

// TestConcentratorStatsTotals tests that the total stats are correct, independently of the
// time bucket they end up.
func TestConcentratorStatsTotals(t *testing.T) {
	assert := assert.New(t)
	now := time.Now()
	c := NewTestConcentrator(now)
	alignedNow := alignTs(now.UnixNano(), c.bsize)

	// update oldestTs as it running for quite some time, to avoid the fact that at startup
	// it only allows recent stats.
	c.spanConcentrator.oldestTs = alignedNow - int64(c.spanConcentrator.bufferLen)*c.bsize

	// Build that simply have spans spread over time windows.
	spans := []*pb.Span{
		testSpan(now, 1, 0, 50, 5, "A1", "resource1", 0, nil),
		testSpan(now, 1, 0, 40, 4, "A1", "resource1", 0, nil),
		testSpan(now, 1, 0, 30, 3, "A1", "resource1", 0, nil),
		testSpan(now, 1, 0, 20, 2, "A1", "resource1", 0, nil),
		testSpan(now, 1, 0, 10, 1, "A1", "resource1", 0, nil),
		testSpan(now, 1, 0, 1, 0, "A1", "resource1", 0, nil),
	}

	traceutil.ComputeTopLevel(spans)
	testTrace := toProcessedTrace(spans, "none", "", "", "", "", "")

	t.Run("ok", func(_ *testing.T) {
		c.addNow(testTrace, infraTags{})

		var duration uint64
		var hits uint64
		var errors uint64
		var topLevelHits uint64

		flushTime := now.UnixNano()
		for i := 0; i <= c.spanConcentrator.bufferLen; i++ {
			stats := c.flushNow(flushTime, false)

			if len(stats.Stats) == 0 {
				continue
			}

			for _, b := range stats.Stats[0].Stats[0].Stats {
				duration += b.Duration
				hits += b.Hits
				errors += b.Errors
				topLevelHits += b.TopLevelHits
			}
			flushTime += c.bsize
		}

		assert.Equal(duration, uint64(50+40+30+20+10+1), "Wrong value for total duration %d", duration)
		assert.Equal(hits, uint64(len(spans)), "Wrong value for total hits %d", hits)
		assert.Equal(topLevelHits, uint64(len(spans)), "Wrong value for total top level hits %d", topLevelHits)
		assert.Equal(errors, uint64(0), "Wrong value for total errors %d", errors)
	})
}

// TestConcentratorSampleRateWeight checks that a valid _sample_rate scales the
// counts and an invalid or too low one counts the span once.
func TestConcentratorSampleRateWeight(t *testing.T) {
	for _, tc := range []struct {
		name     string
		rate     float64
		wantHits uint64
	}{
		{"half", 0.5, 2},
		{"NaN", math.NaN(), 1},
		{"subnormal", math.SmallestNonzeroFloat64, 1},
		{"at the floor 2^-20", 0x1p-20, 1 << 20},
		{"below the floor 2^-21", 0x1p-21, 1},
		{"2^-56, as from tracestate th:ffffffffffffff", 0x1p-56, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now()
			c := NewTestConcentrator(now)
			span := testSpan(now, 1, 0, 50, 0, "A1", "resource1", 0, nil)
			span.Metrics = map[string]float64{"_sample_rate": tc.rate}
			spans := []*pb.Span{span}
			traceutil.ComputeTopLevel(spans)
			c.addNow(toProcessedTrace(spans, "none", "", "", "", "", ""), infraTags{})

			stats := c.flushNow(now.UnixNano(), true)
			require.Len(t, stats.Stats, 1)
			require.Len(t, stats.Stats[0].Stats, 1)
			require.Len(t, stats.Stats[0].Stats[0].Stats, 1)
			got := stats.Stats[0].Stats[0].Stats[0]
			assert.Equal(t, tc.wantHits, got.Hits)
			assert.Equal(t, tc.wantHits, got.TopLevelHits)
			assert.Equal(t, 50*tc.wantHits, got.Duration)
		})
	}
}

// TestConcentratorStatsCounts tests exhaustively each stats bucket, over multiple time buckets.
func TestConcentratorStatsCounts(t *testing.T) {
	now := time.Now()
	c := NewTestConcentrator(now)

	alignedNow := alignTs(now.UnixNano(), c.bsize)

	// update oldestTs as it running for quite some time, to avoid the fact that at startup
	// it only allows recent stats.
	c.spanConcentrator.oldestTs = alignedNow - int64(c.spanConcentrator.bufferLen)*c.bsize

	// Build a trace with stats which should cover 3 time buckets.
	spans := []*pb.Span{
		// more than 2 buckets old, should be added to the 2 bucket-old, first flush.
		testSpan(now, 1, 0, 111, 10, "A1", "resource1", 0, nil),
		testSpan(now, 1, 0, 222, 3, "A1", "resource1", 0, nil),
		testSpan(now, 11, 0, 333, 3, "A1", "resource3", 0, map[string]string{"span.kind": "client"}),
		testSpan(now, 12, 0, 444, 3, "A1", "resource3", 0, map[string]string{"span.kind": "server"}),
		// 2 buckets old, part of the first flush
		testSpan(now, 1, 0, 24, 2, "A1", "resource1", 0, nil),
		testSpan(now, 2, 0, 12, 2, "A1", "resource1", 2, nil),
		testSpan(now, 3, 0, 40, 2, "A2", "resource2", 2, nil),
		testSpan(now, 4, 0, 300000000000, 2, "A2", "resource2", 2, nil), // 5 minutes trace
		testSpan(now, 5, 0, 30, 2, "A2", "resourcefoo", 0, nil),
		// 1 bucket old, part of the second flush
		testSpan(now, 6, 0, 24, 1, "A1", "resource2", 0, nil),
		testSpan(now, 7, 0, 12, 1, "A1", "resource1", 2, nil),
		testSpan(now, 8, 0, 40, 1, "A2", "resource1", 2, nil),
		testSpan(now, 9, 0, 30, 1, "A2", "resource2", 2, nil),
		testSpan(now, 10, 0, 3600000000000, 1, "A2", "resourcefoo", 0, nil), // 1 hour trace
		// present data, part of the third flush
		testSpan(now, 6, 0, 24, 0, "A1", "resource2", 0, nil),
	}

	expectedCountValByKeyByTime := make(map[int64][]*pb.ClientGroupedStats)
	// 2-bucket old flush
	expectedCountValByKeyByTime[alignedNow-2*testBucketInterval] = []*pb.ClientGroupedStats{
		{
			Service:      "A1",
			Resource:     "resource1",
			Type:         "db",
			Name:         "query",
			Duration:     369,
			Hits:         4,
			TopLevelHits: 4,
			Errors:       1,
			IsTraceRoot:  pb.Trilean_TRUE,
		},
		{
			Service:      "A2",
			Resource:     "resource2",
			Type:         "db",
			Name:         "query",
			Duration:     300000000040,
			Hits:         2,
			TopLevelHits: 2,
			Errors:       2,
			IsTraceRoot:  pb.Trilean_TRUE,
		},
		{
			Service:      "A2",
			Resource:     "resourcefoo",
			Type:         "db",
			Name:         "query",
			Duration:     30,
			Hits:         1,
			TopLevelHits: 1,
			Errors:       0,
			IsTraceRoot:  pb.Trilean_TRUE,
		},
		{
			Service:      "A1",
			Resource:     "resource3",
			Type:         "db",
			Name:         "query",
			SpanKind:     "client",
			Duration:     333,
			Hits:         1,
			TopLevelHits: 1,
			Errors:       0,
			IsTraceRoot:  pb.Trilean_TRUE,
		},
		{
			Service:      "A1",
			Resource:     "resource3",
			Type:         "db",
			Name:         "query",
			SpanKind:     "server",
			Duration:     444,
			Hits:         1,
			TopLevelHits: 1,
			Errors:       0,
			IsTraceRoot:  pb.Trilean_TRUE,
		},
	}
	// 1-bucket old flush
	expectedCountValByKeyByTime[alignedNow-testBucketInterval] = []*pb.ClientGroupedStats{
		{
			Service:      "A1",
			Resource:     "resource1",
			Type:         "db",
			Name:         "query",
			Duration:     12,
			Hits:         1,
			TopLevelHits: 1,
			Errors:       1,
			IsTraceRoot:  pb.Trilean_TRUE,
		},
		{
			Service:      "A1",
			Resource:     "resource2",
			Type:         "db",
			Name:         "query",
			Duration:     24,
			Hits:         1,
			TopLevelHits: 1,
			Errors:       0,
			IsTraceRoot:  pb.Trilean_TRUE,
		},
		{
			Service:      "A2",
			Resource:     "resource1",
			Type:         "db",
			Name:         "query",
			Duration:     40,
			Hits:         1,
			TopLevelHits: 1,
			Errors:       1,
			IsTraceRoot:  pb.Trilean_TRUE,
		},
		{
			Service:      "A2",
			Resource:     "resource2",
			Type:         "db",
			Name:         "query",
			Duration:     30,
			Hits:         1,
			TopLevelHits: 1,
			Errors:       1,
			IsTraceRoot:  pb.Trilean_TRUE,
		},
		{
			Service:      "A2",
			Resource:     "resourcefoo",
			Type:         "db",
			Name:         "query",
			Duration:     3600000000000,
			Hits:         1,
			TopLevelHits: 1,
			Errors:       0,
			IsTraceRoot:  pb.Trilean_TRUE,
		},
	}
	// last bucket to be flushed
	expectedCountValByKeyByTime[alignedNow] = []*pb.ClientGroupedStats{
		{
			Service:      "A1",
			Resource:     "resource2",
			Type:         "db",
			Name:         "query",
			Duration:     24,
			Hits:         1,
			TopLevelHits: 1,
			Errors:       0,
			IsTraceRoot:  pb.Trilean_TRUE,
		},
	}
	expectedCountValByKeyByTime[alignedNow+testBucketInterval] = []*pb.ClientGroupedStats{}

	traceutil.ComputeTopLevel(spans)
	testTrace := toProcessedTrace(spans, "none", "", "", "", "", "")

	c.addNow(testTrace, infraTags{})

	// flush every testBucketInterval
	flushTime := now.UnixNano()
	for i := 0; i <= c.spanConcentrator.bufferLen+2; i++ {
		t.Run(fmt.Sprintf("flush-%d", i), func(t *testing.T) {
			assert := assert.New(t)
			stats := c.flushNow(flushTime, false)

			expectedFlushedTs := alignTs(flushTime, c.bsize) - int64(c.spanConcentrator.bufferLen)*testBucketInterval
			if len(expectedCountValByKeyByTime[expectedFlushedTs]) == 0 {
				// That's a flush for which we expect no data
				return
			}
			if !assert.Equal(1, len(stats.Stats), "We should get exactly 1 Bucket") {
				t.FailNow()
			}
			assert.Equal(uint64(expectedFlushedTs), stats.Stats[0].Stats[0].Start)
			expectedCountValByKey := expectedCountValByKeyByTime[expectedFlushedTs]
			assertCountsEqual(t, expectedCountValByKey, stats.Stats[0].Stats[0].Stats)
			assert.Equal("hostname", stats.AgentHostname)
			assert.Equal("env", stats.AgentEnv)
			assert.Equal("0.99.0", stats.AgentVersion)
			assert.Equal(false, stats.ClientComputed)

			// Flushing again at the same time should return nothing
			stats = c.flushNow(flushTime, false)
			if !assert.Equal(0, len(stats.Stats), "Second flush of the same time should be empty") {
				t.FailNow()
			}

		})
		flushTime += c.bsize
	}
}

// TestRootTag tests that an aggregation will be slit up by the IsTraceRoot aggKey
func TestRootTag(t *testing.T) {
	now := time.Now()
	spans := []*pb.Span{
		testSpan(now, 1, 0, 40, 10, "A1", "resource1", 0, nil),                                      // root span
		testSpan(now, 2, 1, 30, 10, "A1", "resource1", 0, nil),                                      // not top level, doesn't produce stats
		testSpan(now, 3, 2, 20, 10, "A1", "resource1", 0, map[string]string{"span.kind": "client"}), // non-root, non-top level, but client span
		testSpan(now, 4, 1000, 10, 10, "A1", "resource1", 0, nil),                                   // non-root but top level span
	}
	traceutil.ComputeTopLevel(spans)
	testTrace := toProcessedTrace(spans, "none", "", "", "", "", "")
	c := NewTestConcentrator(now)
	c.spanConcentrator.computeStatsBySpanKind = true
	c.addNow(testTrace, infraTags{})

	expected := []*pb.ClientGroupedStats{
		{
			Service:      "A1",
			Resource:     "resource1",
			Type:         "db",
			Name:         "query",
			Duration:     40,
			Hits:         1,
			TopLevelHits: 1,
			Errors:       0,
			IsTraceRoot:  pb.Trilean_TRUE,
		},
		{
			Service:      "A1",
			Resource:     "resource1",
			Type:         "db",
			Name:         "query",
			Duration:     10,
			Hits:         1,
			TopLevelHits: 1,
			Errors:       0,
			IsTraceRoot:  pb.Trilean_FALSE,
		},
		{
			Service:      "A1",
			Resource:     "resource1",
			Type:         "db",
			Name:         "query",
			Duration:     20,
			Hits:         1,
			TopLevelHits: 0,
			Errors:       0,
			IsTraceRoot:  pb.Trilean_FALSE,
			SpanKind:     "client",
		},
	}

	stats := c.flushNow(now.UnixNano()+int64(c.spanConcentrator.bufferLen)*testBucketInterval, false)
	assertCountsEqual(t, expected, stats.Stats[0].Stats[0].Stats)
}

func generateDistribution(t *testing.T, now time.Time, generator func(i int) int64) *ddsketch.DDSketch {
	assert := assert.New(t)
	c := NewTestConcentrator(now)
	alignedNow := alignTs(now.UnixNano(), c.bsize)
	// update oldestTs as it running for quite some time, to avoid the fact that at startup
	// it only allows recent stats.
	c.spanConcentrator.oldestTs = alignedNow - int64(c.spanConcentrator.bufferLen)*c.bsize
	// Build a trace with stats representing the distribution given by the generator
	spans := []*pb.Span{}
	for i := 0; i < 100; i++ {
		spans = append(spans, testSpan(now, uint64(i)+1, 0, generator(i), 0, "A1", "resource1", 0, nil))
	}
	traceutil.ComputeTopLevel(spans)
	c.addNow(toProcessedTrace(spans, "none", "", "", "", "", ""), infraTags{})
	stats := c.flushNow(now.UnixNano()+c.bsize*int64(c.spanConcentrator.bufferLen), false)
	expectedFlushedTs := alignedNow
	assert.Len(stats.Stats, 1)
	assert.Len(stats.Stats[0].Stats, 1)
	assert.Equal(uint64(expectedFlushedTs), stats.Stats[0].Stats[0].Start)
	assert.Len(stats.Stats[0].Stats, 1)
	b := stats.Stats[0].Stats[0].Stats[0].OkSummary
	var msg sketchpb.DDSketch
	err := proto.Unmarshal(b, &msg)
	assert.Nil(err)
	summary, err := ddsketch.FromProto(&msg)
	assert.Nil(err)
	return summary
}

func TestDistributions(t *testing.T) {
	assert := assert.New(t)
	now := time.Now()
	testQuantiles := []float64{0.1, 0.5, 0.95, 0.99, 1}
	t.Run("constant", func(t *testing.T) {
		constantDistribution := generateDistribution(t, now, func(_ int) int64 { return 42 })
		expectedConstant := []float64{42, 42, 42, 42, 42}
		for i, q := range testQuantiles {
			actual, err := constantDistribution.GetValueAtQuantile(q)
			assert.Nil(err)
			assert.InEpsilon(expectedConstant[i], actual, 0.015)
		}
	})
	t.Run("uniform", func(t *testing.T) {
		uniformDistribution := generateDistribution(t, now, func(i int) int64 { return int64(i) + 1 })
		expectedUniform := []float64{10, 50, 95, 99, 100}
		for i, q := range testQuantiles {
			actual, err := uniformDistribution.GetValueAtQuantile(q)
			assert.Nil(err)
			assert.InEpsilon(expectedUniform[i], actual, 0.015)
		}
	})
}
func TestIgnoresPartialSpans(t *testing.T) {
	assert := assert.New(t)
	now := time.Now()

	span := testSpan(now, 1, 0, 50, 5, "A1", "resource1", 0, nil)
	span.Metrics = map[string]float64{"_dd.partial_version": 830604}
	spans := []*pb.Span{span}
	traceutil.ComputeTopLevel(spans)

	// we only have one top level but partial. We expect to ignore it when calculating stats
	testTrace := toProcessedTrace(spans, "none", "tracer-hostname", "", "", "", "")

	c := NewTestConcentrator(now)
	c.addNow(testTrace, infraTags{})

	stats := c.flushNow(now.UnixNano()+int64(c.spanConcentrator.bufferLen)*testBucketInterval, false)
	assert.Empty(stats.GetStats())
}

func TestForceFlush(t *testing.T) {
	assert := assert.New(t)
	now := time.Now()

	spans := []*pb.Span{testSpan(now, 1, 0, 50, 5, "A1", "resource1", 0, nil)}
	traceutil.ComputeTopLevel(spans)
	testTrace := toProcessedTrace(spans, "none", "", "", "", "", "")
	c := NewTestConcentrator(now)
	c.addNow(testTrace, infraTags{})

	assert.Len(c.spanConcentrator.buckets, 1)

	// ts=0 so that flushNow always considers buckets not old enough to be flushed
	ts := int64(0)

	// Without force flush, flushNow should skip the bucket
	stats := c.flushNow(ts, false)
	assert.Len(c.spanConcentrator.buckets, 1)
	assert.Len(stats.GetStats(), 0)

	// With force flush, flushNow should flush buckets regardless of the age
	stats = c.flushNow(ts, true)
	assert.Len(c.spanConcentrator.buckets, 0)
	assert.Len(stats.GetStats(), 1)
}

func TestWithContainerTags(t *testing.T) {
	assert := assert.New(t)
	now := time.Now()

	ctags := []string{"container_id:test_cid", "kube_container_name:k8s_container"}
	spans := []*pb.Span{testSpan(now, 1, 0, 50, 5, "A1", "resource1", 0, map[string]string{"container_id": "cid", "kube_container_name": "k8s_container"})}
	traceutil.ComputeTopLevel(spans)
	testTrace := toProcessedTrace(spans, "none", "", "", "", "", "")
	conf := config.New()
	conf.Hostname = "host"
	conf.DefaultEnv = "env"
	conf.BucketInterval = time.Duration(testBucketInterval)
	c := NewTestConcentratorWithCfg(now, conf)
	c.addNow(testTrace, infraTags{containerID: "cid", containerTags: ctags})

	stats := c.flushNow(time.Now().Unix(), true)
	assert.Len(stats.GetStats(), 1)
	assert.ElementsMatch(stats.Stats[0].Tags, ctags)
}

func TestDisabledContainerTags(t *testing.T) {
	assert := assert.New(t)
	now := time.Now()

	ctags := []string{"container_id:test_cid", "kube_container_name:k8s_container"}
	spans := []*pb.Span{testSpan(now, 1, 0, 50, 5, "A1", "resource1", 0, map[string]string{"container_id": "cid", "kube_container_name": "k8s_container"})}
	traceutil.ComputeTopLevel(spans)
	testTrace := toProcessedTrace(spans, "none", "", "", "", "", "")
	conf := config.New()
	conf.Hostname = "host"
	conf.DefaultEnv = "env"
	conf.Features["disable_cid_stats"] = struct{}{}
	conf.BucketInterval = time.Duration(testBucketInterval)
	c := NewTestConcentratorWithCfg(now, conf)
	c.addNow(testTrace, infraTags{containerID: "cid", containerTags: ctags})

	stats := c.flushNow(time.Now().Unix(), true)
	assert.Len(stats.GetStats(), 1)
	assert.Nil(stats.Stats[0].Tags)
}

func TestWithProcessTags(t *testing.T) {
	assert := assert.New(t)
	now := time.Now()

	ptags := "binary_name:bin33,grpc_server:my_server"
	spans := []*pb.Span{testSpan(now, 1, 0, 50, 5, "A1", "resource1", 0, map[string]string{"container_id": "cid", "kube_container_name": "k8s_container"})}
	traceutil.ComputeTopLevel(spans)
	testTrace := toProcessedTrace(spans, "none", "", "", "", "", "")
	conf := config.New()
	conf.Hostname = "host"
	conf.DefaultEnv = "env"
	conf.BucketInterval = time.Duration(testBucketInterval)
	c := NewTestConcentratorWithCfg(now, conf)
	c.addNow(testTrace, infraTags{processTagsHash: 27, processTags: ptags})

	stats := c.flushNow(time.Now().Unix(), true)
	assert.Len(stats.GetStats(), 1)
	assert.Equal(stats.Stats[0].ProcessTags, ptags)
}

func TestDisabledProcessTags(t *testing.T) {
	assert := assert.New(t)
	now := time.Now()

	ptags := "binary_name:bin33,grpc_server:my_server"
	spans := []*pb.Span{testSpan(now, 1, 0, 50, 5, "A1", "resource1", 0, map[string]string{"container_id": "cid", "kube_container_name": "k8s_container"})}
	traceutil.ComputeTopLevel(spans)
	testTrace := toProcessedTrace(spans, "none", "", "", "", "", "")
	conf := config.New()
	conf.Hostname = "host"
	conf.DefaultEnv = "env"
	conf.Features["disable_process_stats"] = struct{}{}
	conf.BucketInterval = time.Duration(testBucketInterval)
	c := NewTestConcentratorWithCfg(now, conf)
	c.addNow(testTrace, infraTags{processTagsHash: 27, processTags: ptags})

	stats := c.flushNow(time.Now().Unix(), true)
	assert.Len(stats.GetStats(), 1)
	assert.Equal("", stats.Stats[0].ProcessTags)
}

func TestPeerTags(t *testing.T) {
	assert := assert.New(t)
	now := time.Now()
	sp := &pb.Span{
		ParentID: 0,
		SpanID:   1,
		Service:  "myservice",
		Name:     "http.server.request",
		Resource: "GET /users",
		Duration: 100,
		Meta:     map[string]string{"span.kind": "server", "region": "us1"},
	}
	sp2 := &pb.Span{
		ParentID: sp.SpanID,
		SpanID:   2,
		Service:  "myservice",
		Name:     "postgres.query",
		Resource: "SELECT user_id from users WHERE user_name = ?",
		Duration: 75,
		Meta:     map[string]string{"span.kind": "client", "db.instance": "i-1234", "db.system": "postgres", "region": "us1"},
		Metrics:  map[string]float64{"_dd.measured": 1.0},
	}
	t.Run("not configured", func(_ *testing.T) {
		spans := []*pb.Span{sp, sp2}
		traceutil.ComputeTopLevel(spans)
		testTrace := toProcessedTrace(spans, "none", "", "", "", "", "")
		c := NewTestConcentrator(now)
		c.addNow(testTrace, infraTags{})
		stats := c.flushNow(now.UnixNano()+int64(c.spanConcentrator.bufferLen)*testBucketInterval, false)
		assert.Len(stats.Stats[0].Stats[0].Stats, 2)
		for _, st := range stats.Stats[0].Stats[0].Stats {
			assert.Nil(st.PeerTags)
		}
	})
	t.Run("configured", func(_ *testing.T) {
		spans := []*pb.Span{sp, sp2}
		traceutil.ComputeTopLevel(spans)
		testTrace := toProcessedTrace(spans, "none", "", "", "", "", "")
		c := NewTestConcentrator(now)
		// Inject a peer-tag key set directly, keyed by the live registry's
		// fingerprint so PeerTagKeys returns it without rebuilding from conf.
		c.peerTagsCache.Store(&config.PeerTagsCache{
			Fingerprint: semantics.DefaultRegistry().Fingerprint(),
			Keys:        []string{"db.instance", "db.system", "peer.service"},
		})
		c.addNow(testTrace, infraTags{})
		stats := c.flushNow(now.UnixNano()+int64(c.spanConcentrator.bufferLen)*testBucketInterval, false)
		assert.Len(stats.Stats[0].Stats[0].Stats, 2)
		for _, st := range stats.Stats[0].Stats[0].Stats {
			if st.Name == "postgres.query" {
				assert.Equal([]string{"db.instance:i-1234", "db.system:postgres"}, st.PeerTags)
			} else {
				assert.Nil(st.PeerTags)
			}
		}
	})
}

// TestComputeStatsThroughSpanKindCheck ensures that we generate stats for spans that have an eligible span.kind.
func TestComputeStatsThroughSpanKindCheck(t *testing.T) {
	assert := assert.New(t)
	now := time.Now()
	sp := &pb.Span{
		ParentID: 0,
		SpanID:   1,
		Service:  "myservice",
		Name:     "http.server.request",
		Resource: "GET /users",
		Duration: 500,
	}
	// Even though span.kind = internal is an ineligible case, we should still compute stats based on the top_level flag.
	// This is a case that should rarely (if ever) come up in practice though.
	topLevelInternalSpan := &pb.Span{
		ParentID: sp.SpanID,
		SpanID:   2,
		Service:  "myservice",
		Name:     "internal.op1",
		Resource: "compute_1",
		Duration: 25,
		Metrics:  map[string]float64{"_top_level": 1.0},
		Meta:     map[string]string{"span.kind": "internal"},
	}
	// Even though span.kind = internal is an ineligible case, we should still compute stats based on the measured flag.
	measuredInternalSpan := &pb.Span{
		ParentID: sp.SpanID,
		SpanID:   3,
		Service:  "myservice",
		Name:     "internal.op2",
		Resource: "compute_2",
		Duration: 25,
		Metrics:  map[string]float64{"_dd.measured": 1.0},
		Meta:     map[string]string{"span.kind": "internal"},
	}
	// client is an eligible span.kind for stats computation.
	clientSpan := &pb.Span{
		ParentID: sp.SpanID,
		SpanID:   4,
		Service:  "myservice",
		Name:     "postgres.query",
		Resource: "SELECT user_id from users WHERE user_name = ?",
		Duration: 75,
		Meta:     map[string]string{"span.kind": "client"},
	}
	t.Run("disabled", func(_ *testing.T) {
		spans := []*pb.Span{sp, topLevelInternalSpan, measuredInternalSpan, clientSpan}
		traceutil.ComputeTopLevel(spans)
		testTrace := toProcessedTrace(spans, "none", "", "", "", "", "")
		c := NewTestConcentrator(now)
		c.addNow(testTrace, infraTags{})
		stats := c.flushNow(now.UnixNano()+int64(c.spanConcentrator.bufferLen)*testBucketInterval, false)
		assert.Len(stats.Stats[0].Stats[0].Stats, 3)
		opNames := make(map[string]struct{}, 3)
		for _, s := range stats.Stats {
			for _, b := range s.Stats {
				for _, g := range b.Stats {
					opNames[g.Name] = struct{}{}
				}
			}
		}
		assert.Equal(map[string]struct{}{"http.server.request": {}, "internal.op1": {}, "internal.op2": {}}, opNames)
	})
	t.Run("enabled", func(_ *testing.T) {
		spans := []*pb.Span{sp, topLevelInternalSpan, measuredInternalSpan, clientSpan}
		traceutil.ComputeTopLevel(spans)
		testTrace := toProcessedTrace(spans, "none", "", "", "", "", "")
		c := NewTestConcentrator(now)
		c.spanConcentrator.computeStatsBySpanKind = true
		c.addNow(testTrace, infraTags{})
		stats := c.flushNow(now.UnixNano()+int64(c.spanConcentrator.bufferLen)*testBucketInterval, false)
		assert.Len(stats.Stats[0].Stats[0].Stats, 4)
		opNames := make(map[string]struct{}, 4)
		for _, s := range stats.Stats {
			for _, b := range s.Stats {
				for _, g := range b.Stats {
					opNames[g.Name] = struct{}{}
				}
			}
		}
		assert.Equal(map[string]struct{}{"http.server.request": {}, "internal.op1": {}, "internal.op2": {}, "postgres.query": {}}, opNames)
	})
}

func TestVersionData(t *testing.T) {
	// Version data refers to all of: AppVersion, GitCommitSha, and ImageTag.
	assert := assert.New(t)
	now := time.Now()
	sp := &pb.Span{
		ParentID: 0,
		SpanID:   1,
		Service:  "myservice",
		Name:     "http.server.request",
		Resource: "GET /users",
		Duration: 100,
		Meta:     map[string]string{"span.kind": "server", "git_commit_sha": "abc123", "version": "v1.0.1"},
	}
	sp2 := &pb.Span{
		ParentID: sp.SpanID,
		SpanID:   2,
		Service:  "myservice",
		Name:     "postgres.query",
		Resource: "SELECT user_id from users WHERE user_name = ?",
		Duration: 75,
		Meta:     map[string]string{"span.kind": "client", "db.instance": "i-1234", "db.system": "postgres", "region": "us1"},
		Metrics:  map[string]float64{"_dd.measured": 1.0},
	}
	spans := []*pb.Span{sp, sp2}
	traceutil.ComputeTopLevel(spans)
	testTrace := toProcessedTrace(spans, "none", "", "v1.0.1", "abc", "abc123", "")
	c := NewTestConcentrator(now)
	c.addNow(testTrace, infraTags{})
	stats := c.flushNow(now.UnixNano()+int64(c.spanConcentrator.bufferLen)*testBucketInterval, false)
	assert.Len(stats.Stats[0].Stats[0].Stats, 2)
	for _, st := range stats.Stats {
		assert.Equal("v1.0.1", st.Version)
		assert.Equal("abc", st.ImageTag)
		assert.Equal("abc123", st.GitCommitSha)
	}
}

func TestLangInStats(t *testing.T) {
	t.Run("lang_propagated", func(t *testing.T) {
		now := time.Now()
		spans := []*pb.Span{testSpan(now, 1, 0, 50, 5, "A1", "resource1", 0, nil)}
		traceutil.ComputeTopLevel(spans)

		testTrace := toProcessedTrace(spans, "none", "", "", "", "", "python")
		c := NewTestConcentrator(now)
		c.addNow(testTrace, infraTags{})

		stats := c.flushNow(now.UnixNano()+int64(c.spanConcentrator.bufferLen)*testBucketInterval, false)
		require.Len(t, stats.Stats, 1)

		assert.Equal(t, "python", stats.Stats[0].Lang)
	})

	t.Run("different_lang_separate_payloads", func(t *testing.T) {
		now := time.Now()
		c := NewTestConcentrator(now)

		// Add traces with different languages
		spans1 := []*pb.Span{testSpan(now, 1, 0, 50, 5, "A1", "resource1", 0, nil)}
		traceutil.ComputeTopLevel(spans1)
		testTrace1 := toProcessedTrace(spans1, "none", "", "", "", "", "go")

		spans2 := []*pb.Span{testSpan(now, 2, 0, 60, 5, "A1", "resource1", 0, nil)}
		traceutil.ComputeTopLevel(spans2)
		testTrace2 := toProcessedTrace(spans2, "none", "", "", "", "", "python")

		c.addNow(testTrace1, infraTags{})
		c.addNow(testTrace2, infraTags{})

		stats := c.flushNow(now.UnixNano()+int64(c.spanConcentrator.bufferLen)*testBucketInterval, false)
		require.Len(t, stats.Stats, 2) // Different languages create separate payloads

		// Verify both languages are present
		languages := make(map[string]bool)
		for _, stat := range stats.Stats {
			languages[stat.Lang] = true
		}
		assert.True(t, languages["go"])
		assert.True(t, languages["python"])
	})

	t.Run("same_lang_same_payload", func(t *testing.T) {
		now := time.Now()
		c := NewTestConcentrator(now)

		// Add traces with same language
		spans1 := []*pb.Span{testSpan(now, 1, 0, 50, 5, "A1", "resource1", 0, nil)}
		traceutil.ComputeTopLevel(spans1)
		testTrace1 := toProcessedTrace(spans1, "none", "", "", "", "", "go")

		spans2 := []*pb.Span{testSpan(now, 2, 0, 60, 5, "A1", "resource1", 0, nil)}
		traceutil.ComputeTopLevel(spans2)
		testTrace2 := toProcessedTrace(spans2, "none", "", "", "", "", "go")

		c.addNow(testTrace1, infraTags{})
		c.addNow(testTrace2, infraTags{})

		stats := c.flushNow(now.UnixNano()+int64(c.spanConcentrator.bufferLen)*testBucketInterval, false)
		require.Len(t, stats.Stats, 1) // Same language uses same payload

		assert.Equal(t, "go", stats.Stats[0].Lang)
	})
}

func TestBaseServiceInStats(t *testing.T) {
	t.Run("base_service_propagated", func(t *testing.T) {
		now := time.Now()
		spans := []*pb.Span{testSpan(now, 1, 0, 50, 5, "A1", "resource1", 0, map[string]string{
			"_dd.base_service": "base-svc",
		})}
		traceutil.ComputeTopLevel(spans)

		testTrace := toProcessedTrace(spans, "none", "", "", "", "", "")
		c := NewTestConcentrator(now)
		c.addNow(testTrace, infraTags{})

		stats := c.flushNow(now.UnixNano()+int64(c.spanConcentrator.bufferLen)*testBucketInterval, false)
		require.Len(t, stats.Stats, 1)
		assert.Equal(t, "base-svc", stats.Stats[0].Service)
	})

	t.Run("empty_base_service", func(t *testing.T) {
		now := time.Now()
		spans := []*pb.Span{testSpan(now, 1, 0, 50, 5, "A1", "resource1", 0, nil)}
		traceutil.ComputeTopLevel(spans)

		testTrace := toProcessedTrace(spans, "none", "", "", "", "", "")
		c := NewTestConcentrator(now)
		c.addNow(testTrace, infraTags{})

		stats := c.flushNow(now.UnixNano()+int64(c.spanConcentrator.bufferLen)*testBucketInterval, false)
		require.Len(t, stats.Stats, 1)
		assert.Equal(t, "", stats.Stats[0].Service)
	})

	t.Run("different_base_service_separate_payloads", func(t *testing.T) {
		now := time.Now()
		c := NewTestConcentrator(now)

		spans1 := []*pb.Span{testSpan(now, 1, 0, 50, 5, "A1", "resource1", 0, map[string]string{
			"_dd.base_service": "base-svc-1",
		})}
		traceutil.ComputeTopLevel(spans1)
		testTrace1 := toProcessedTrace(spans1, "none", "", "", "", "", "")

		spans2 := []*pb.Span{testSpan(now, 2, 0, 60, 5, "A1", "resource1", 0, map[string]string{
			"_dd.base_service": "base-svc-2",
		})}
		traceutil.ComputeTopLevel(spans2)
		testTrace2 := toProcessedTrace(spans2, "none", "", "", "", "", "")

		c.addNow(testTrace1, infraTags{})
		c.addNow(testTrace2, infraTags{})

		stats := c.flushNow(now.UnixNano()+int64(c.spanConcentrator.bufferLen)*testBucketInterval, false)
		require.Len(t, stats.Stats, 2)

		services := make(map[string]bool)
		for _, stat := range stats.Stats {
			services[stat.Service] = true
		}
		assert.True(t, services["base-svc-1"])
		assert.True(t, services["base-svc-2"])
	})

	t.Run("same_base_service_same_payload", func(t *testing.T) {
		now := time.Now()
		c := NewTestConcentrator(now)

		spans1 := []*pb.Span{testSpan(now, 1, 0, 50, 5, "A1", "resource1", 0, map[string]string{
			"_dd.base_service": "base-svc",
		})}
		traceutil.ComputeTopLevel(spans1)
		testTrace1 := toProcessedTrace(spans1, "none", "", "", "", "", "")

		spans2 := []*pb.Span{testSpan(now, 2, 0, 60, 5, "A1", "resource1", 0, map[string]string{
			"_dd.base_service": "base-svc",
		})}
		traceutil.ComputeTopLevel(spans2)
		testTrace2 := toProcessedTrace(spans2, "none", "", "", "", "", "")

		c.addNow(testTrace1, infraTags{})
		c.addNow(testTrace2, infraTags{})

		stats := c.flushNow(now.UnixNano()+int64(c.spanConcentrator.bufferLen)*testBucketInterval, false)
		require.Len(t, stats.Stats, 1)
		assert.Equal(t, "base-svc", stats.Stats[0].Service)
	})
}

func TestServiceSourceInStats(t *testing.T) {
	now := time.Now()
	c := NewTestConcentrator(now)
	alignedNow := alignTs(now.UnixNano(), c.bsize)
	c.spanConcentrator.oldestTs = alignedNow - int64(c.spanConcentrator.bufferLen)*c.bsize

	spans := []*pb.Span{
		testSpan(now, 1, 0, 50, 0, "A1", "resource1", 0, map[string]string{"_dd.svc_src": "1"}),
		testSpan(now, 2, 0, 30, 0, "A1", "resource1", 0, map[string]string{"_dd.svc_src": "1"}),
		testSpan(now, 3, 0, 60, 0, "A1", "resource1", 0, map[string]string{"_dd.svc_src": "spring_app"}),
		testSpan(now, 4, 0, 40, 0, "A1", "resource1", 1, map[string]string{"_dd.svc_src": "spring_app"}),
		testSpan(now, 5, 0, 70, 0, "A1", "resource1", 0, nil),
		testSpan(now, 6, 0, 10, 0, "A1", "resource1", 0, nil),
	}
	traceutil.ComputeTopLevel(spans)
	testTrace := toProcessedTrace(spans, "none", "", "", "", "", "")
	c.addNow(testTrace, infraTags{})

	stats := c.flushNow(now.UnixNano()+int64(c.spanConcentrator.bufferLen)*testBucketInterval, false)
	require.Len(t, stats.Stats, 1)
	require.Len(t, stats.Stats[0].Stats, 1)

	expected := []*pb.ClientGroupedStats{
		{
			Service:       "A1",
			Resource:      "resource1",
			Type:          "db",
			Name:          "query",
			Duration:      80,
			Hits:          2,
			TopLevelHits:  2,
			Errors:        0,
			IsTraceRoot:   pb.Trilean_TRUE,
			ServiceSource: "1",
		},
		{
			Service:       "A1",
			Resource:      "resource1",
			Type:          "db",
			Name:          "query",
			Duration:      100,
			Hits:          2,
			TopLevelHits:  2,
			Errors:        1,
			IsTraceRoot:   pb.Trilean_TRUE,
			ServiceSource: "spring_app",
		},
		{
			Service:      "A1",
			Resource:     "resource1",
			Type:         "db",
			Name:         "query",
			Duration:     80,
			Hits:         2,
			TopLevelHits: 2,
			Errors:       0,
			IsTraceRoot:  pb.Trilean_TRUE,
		},
	}
	assertCountsEqual(t, expected, stats.Stats[0].Stats[0].Stats)
}

func TestServiceSourceInStatsV1(t *testing.T) {
	now := time.Now()
	c := NewTestConcentrator(now)
	alignedNow := alignTs(now.UnixNano(), c.bsize)
	c.spanConcentrator.oldestTs = alignedNow - int64(c.spanConcentrator.bufferLen)*c.bsize

	strings := idx.NewStringTable()
	mkSpan := func(spanID uint64, parentID uint64, duration int64, spanError bool, meta map[string]string) *idx.InternalSpan {
		attrs := map[uint32]*idx.AnyValue{
			strings.Add("_top_level"): {Value: &idx.AnyValue_DoubleValue{DoubleValue: 1}},
		}
		for k, v := range meta {
			attrs[strings.Add(k)] = &idx.AnyValue{
				Value: &idx.AnyValue_StringValueRef{StringValueRef: strings.Add(v)},
			}
		}
		start := getTsInBucket(alignedNow, testBucketInterval, 0) - duration
		return idx.NewInternalSpan(strings, &idx.Span{
			SpanID:      spanID,
			ParentID:    parentID,
			ServiceRef:  strings.Add("A1"),
			NameRef:     strings.Add("query"),
			ResourceRef: strings.Add("resource1"),
			TypeRef:     strings.Add("db"),
			Start:       uint64(start),
			Duration:    uint64(duration),
			Error:       spanError,
			Attributes:  attrs,
		})
	}

	spans := []*idx.InternalSpan{
		mkSpan(1, 0, 50, false, map[string]string{"_dd.svc_src": "1"}),
		mkSpan(2, 0, 30, false, map[string]string{"_dd.svc_src": "1"}),
		mkSpan(3, 0, 60, false, map[string]string{"_dd.svc_src": "spring_app"}),
		mkSpan(4, 0, 40, true, map[string]string{"_dd.svc_src": "spring_app"}),
		mkSpan(5, 0, 70, false, nil),
		mkSpan(6, 0, 10, false, nil),
	}
	chunk := idx.NewInternalTraceChunk(strings, 0, "", nil, spans, false, nil, 0)
	testTrace := &traceutil.ProcessedTraceV1{
		TraceChunk: chunk,
		Root:       spans[0],
		TracerEnv:  "none",
	}
	c.addNowV1(testTrace, infraTags{})

	stats := c.flushNow(now.UnixNano()+int64(c.spanConcentrator.bufferLen)*testBucketInterval, false)
	require.Len(t, stats.Stats, 1)
	require.Len(t, stats.Stats[0].Stats, 1)

	expected := []*pb.ClientGroupedStats{
		{
			Service:       "A1",
			Resource:      "resource1",
			Type:          "db",
			Name:          "query",
			SpanKind:      "unknown",
			Duration:      80,
			Hits:          2,
			TopLevelHits:  2,
			Errors:        0,
			IsTraceRoot:   pb.Trilean_TRUE,
			ServiceSource: "1",
		},
		{
			Service:       "A1",
			Resource:      "resource1",
			Type:          "db",
			Name:          "query",
			SpanKind:      "unknown",
			Duration:      100,
			Hits:          2,
			TopLevelHits:  2,
			Errors:        1,
			IsTraceRoot:   pb.Trilean_TRUE,
			ServiceSource: "spring_app",
		},
		{
			Service:      "A1",
			Resource:     "resource1",
			Type:         "db",
			Name:         "query",
			SpanKind:     "unknown",
			Duration:     80,
			Hits:         2,
			TopLevelHits: 2,
			Errors:       0,
			IsTraceRoot:  pb.Trilean_TRUE,
		},
	}
	assertCountsEqual(t, expected, stats.Stats[0].Stats[0].Stats)
}

func TestComputeStatsForSpanKind(t *testing.T) {
	assert := assert.New(t)

	type testCase struct {
		kind string
		res  bool
	}

	for _, tc := range []testCase{
		{
			"server",
			true,
		},
		{
			"consumer",
			true,
		},
		{
			"client",
			true,
		},
		{
			"producer",
			true,
		},
		{
			"internal",
			false,
		},
		{
			"SERVER",
			true,
		},
		{
			"CONSUMER",
			true,
		},
		{
			"CLIENT",
			true,
		},
		{
			"PRODUCER",
			true,
		},
		{
			"INTERNAL",
			false,
		},
		{
			"SErVER",
			true,
		},
		{
			"COnSUMER",
			true,
		},
		{
			"CLiENT",
			true,
		},
		{
			"PRoDUCER",
			true,
		},
		{
			"INtERNAL",
			false,
		},
		{
			"",
			false,
		},
		{
			"",
			false,
		},
	} {
		assert.Equal(tc.res, computeStatsForSpanKind(tc.kind))
	}
}

// BenchmarkConcentrator measures the performance of adding spans to the concentrator
// Half of provided spans will not need stats calculation (this is to ensure improvements that reduce cost of unmeasured spans are included)
func BenchmarkConcentrator(b *testing.B) {
	cfg := &config.AgentConfig{
		BucketInterval:         10 * time.Second,
		AgentVersion:           "0.99.0",
		DefaultEnv:             "env",
		Hostname:               "hostname",
		ComputeStatsBySpanKind: true,
	}
	sp := &pb.Span{
		ParentID: 0,
		SpanID:   1,
		Service:  "myservice",
		Name:     "http.server.request",
		Resource: "GET /users",
		Duration: 500,
	}
	unmeasuredSpan := &pb.Span{
		ParentID: 1,
		SpanID:   555, // technically this isn't okay but it's fine for this test
		Service:  "myservice",
		Name:     "MyInternalSpan",
		Resource: "someWork",
		Duration: 345,
	}
	// Even though span.kind = internal is an ineligible case, we should still compute stats based on the top_level flag.
	// This is a case that should rarely (if ever) come up in practice though.
	topLevelInternalSpan := &pb.Span{
		ParentID: sp.SpanID,
		SpanID:   2,
		Service:  "myservice",
		Name:     "internal.op1",
		Resource: "compute_1",
		Duration: 25,
		Metrics:  map[string]float64{"_top_level": 1.0},
		Meta:     map[string]string{"span.kind": "internal"},
	}
	// Even though span.kind = internal is an ineligible case, we should still compute stats based on the measured flag.
	measuredInternalSpan := &pb.Span{
		ParentID: sp.SpanID,
		SpanID:   3,
		Service:  "myservice",
		Name:     "internal.op2",
		Resource: "compute_2",
		Duration: 25,
		Metrics:  map[string]float64{"_dd.measured": 1.0},
		Meta:     map[string]string{"span.kind": "internal"},
	}
	// client is an eligible span.kind for stats computation.
	clientSpan := &pb.Span{
		ParentID: sp.SpanID,
		SpanID:   4,
		Service:  "myservice",
		Name:     "postgres.query",
		Resource: "SELECT user_id from users WHERE user_name = ?",
		Duration: 75,
		Meta:     map[string]string{"span.kind": "client"},
	}
	spans := []*pb.Span{sp, unmeasuredSpan, unmeasuredSpan, unmeasuredSpan, unmeasuredSpan, topLevelInternalSpan, measuredInternalSpan, clientSpan}
	traceutil.ComputeTopLevel(spans)
	testTrace := toProcessedTrace(spans, "none", "", "", "", "", "")
	// Ignore the overhead of flushing and we finish within a single bucket so no need to "start"
	c := NewTestConcentratorWithCfg(time.Now(), cfg)
	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		c.addNow(testTrace, infraTags{})
	}
}

func TestLangInStatsV1(t *testing.T) {
	now := time.Now()
	c := NewTestConcentrator(now)
	alignedNow := alignTs(now.UnixNano(), c.bsize)
	c.spanConcentrator.oldestTs = alignedNow - int64(c.spanConcentrator.bufferLen)*c.bsize

	strings := idx.NewStringTable()
	start := getTsInBucket(alignedNow, testBucketInterval, 0) - 50
	span := idx.NewInternalSpan(strings, &idx.Span{
		SpanID:      1,
		ParentID:    0,
		ServiceRef:  strings.Add("A1"),
		NameRef:     strings.Add("query"),
		ResourceRef: strings.Add("resource1"),
		TypeRef:     strings.Add("db"),
		Start:       uint64(start),
		Duration:    50,
		Attributes: map[uint32]*idx.AnyValue{
			strings.Add("_top_level"): {Value: &idx.AnyValue_DoubleValue{DoubleValue: 1}},
		},
	})
	chunk := idx.NewInternalTraceChunk(strings, 0, "", nil, []*idx.InternalSpan{span}, false, nil, 0)

	testTrace := &traceutil.ProcessedTraceV1{
		TraceChunk: chunk,
		Root:       span,
		TracerEnv:  "none",
		Lang:       "python",
	}
	c.addNowV1(testTrace, infraTags{})

	stats := c.flushNow(now.UnixNano()+int64(c.spanConcentrator.bufferLen)*testBucketInterval, false)
	require.Len(t, stats.Stats, 1)

	// addNowV1 does not set Lang in the aggregation key, so the language is lost.
	// This assertion fails: stats.Stats[0].Lang will be "" instead of "python".
	assert.Equal(t, "python", stats.Stats[0].Lang)
}

// TestDBSystemPeerTagsKeepBothSpellings checks that stats keep db.system and db.system.name as sent,
// and keep spans that set only db.system.name.
func TestDBSystemPeerTagsKeepBothSpellings(t *testing.T) {
	now := time.Now()
	conf := &config.AgentConfig{BucketInterval: time.Duration(testBucketInterval), PeerTagsAggregation: true}
	c := NewTestConcentratorWithCfg(now, conf)
	span := func(id uint64, meta map[string]string) *pb.Span {
		meta["span.kind"] = "client"
		return &pb.Span{SpanID: id, Service: "svc", Name: "db.query", Resource: "r", Duration: 100, Meta: meta, Metrics: map[string]float64{"_dd.measured": 1}}
	}
	for _, sp := range []*pb.Span{
		span(1, map[string]string{"db.system": "mssql", "db.system.name": "microsoft.sql_server"}),
		span(2, map[string]string{"db.system.name": "microsoft.sql_server"}),
	} {
		c.addNow(toProcessedTrace([]*pb.Span{sp}, "none", "", "", "", "", ""), infraTags{})
	}
	stats := c.flushNow(now.UnixNano()+int64(c.spanConcentrator.bufferLen)*testBucketInterval, false)
	require.Len(t, stats.Stats, 1)
	var got [][]string
	for _, g := range stats.Stats[0].Stats[0].Stats {
		got = append(got, g.PeerTags)
	}
	// The Agent forwards each source unchanged; the backend picks the peer.db.system value from them.
	assert.ElementsMatch(t, [][]string{
		{"db.system.name:microsoft.sql_server", "db.system:mssql"},
		{"db.system.name:microsoft.sql_server"},
	}, got)
}

// TestPubSubIdentityPeerTags checks that Agent-computed stats keep the Pub/Sub topic and
// subscription identities of each observation, as separate groups, including cross-project pairs.
func TestPubSubIdentityPeerTags(t *testing.T) {
	now := time.Now()
	const (
		topic        = "projects/commerce/topics/orders"
		subscription = "projects/analytics/subscriptions/warehouse-orders"
	)
	conf := &config.AgentConfig{BucketInterval: time.Duration(testBucketInterval), PeerTagsAggregation: true}
	c := NewTestConcentratorWithCfg(now, conf)
	span := func(id uint64, kind string, meta map[string]string) *pb.Span {
		meta["span.kind"] = kind
		return &pb.Span{SpanID: id, Service: "svc", Name: "pubsub.request", Resource: "r", Duration: 100, Meta: meta, Metrics: map[string]float64{"_dd.measured": 1}}
	}
	spans := []*pb.Span{
		span(1, "producer", map[string]string{"gcp.pubsub.topic.name": topic}),
		span(2, "consumer", map[string]string{"gcp.pubsub.subscription.name": subscription, "messaging.destination.name": "warehouse-orders", "pubsub.topic": "orders"}),
		span(3, "consumer", map[string]string{"gcp.pubsub.subscription.name": subscription, "gcp.pubsub.topic.name": topic}),
	}
	for _, sp := range spans {
		c.addNow(toProcessedTrace([]*pb.Span{sp}, "none", "", "", "", "", ""), infraTags{})
	}
	stats := c.flushNow(now.UnixNano()+int64(c.spanConcentrator.bufferLen)*testBucketInterval, false)
	require.Len(t, stats.Stats, 1)
	var got [][]string
	for _, g := range stats.Stats[0].Stats[0].Stats {
		got = append(got, g.PeerTags)
	}
	assert.ElementsMatch(t, [][]string{
		{"gcp.pubsub.topic.name:" + topic},
		// the existing destination peer tag is kept as is; pubsub.topic is not a peer tag
		{"gcp.pubsub.subscription.name:" + subscription, "messaging.destination.name:warehouse-orders"},
		{"gcp.pubsub.subscription.name:" + subscription, "gcp.pubsub.topic.name:" + topic},
	}, got)
}

func TestPeerK8sScopeTags(t *testing.T) {
	now := time.Now()
	newConf := func() *config.AgentConfig {
		return &config.AgentConfig{
			BucketInterval:      time.Duration(testBucketInterval),
			PeerTagsAggregation: true,
			PeerTagsK8sScope:    true,
			KubeClusterUID:      func() string { return testClusterUID },
		}
	}
	clientSpanMeta := func(host string) map[string]string {
		return map[string]string{"span.kind": "client", "peer.hostname": host}
	}
	// peerTagsOf returns the peer tags of the client span's stats.
	peerTagsOf := func(t *testing.T, c *Concentrator, in Input) []string {
		sp := &pb.Span{SpanID: 1, Service: "caller", Name: "http.request", Resource: "GET /", Duration: 100, Meta: in.Traces[0].Root.Meta, Metrics: map[string]float64{"_dd.measured": 1}}
		in.Traces[0] = *toProcessedTrace([]*pb.Span{sp}, "none", "", "", "", "", "")
		c.Add(in)
		stats := c.flushNow(now.UnixNano()+int64(c.spanConcentrator.bufferLen)*testBucketInterval, false)
		require.Len(t, stats.Stats, 1)
		require.Len(t, stats.Stats[0].Stats[0].Stats, 1)
		return stats.Stats[0].Stats[0].Stats[0].PeerTags
	}
	input := func(meta map[string]string, containerTags ...string) Input {
		return Input{
			Traces:        []traceutil.ProcessedTrace{{Root: &pb.Span{Meta: meta}}},
			ContainerID:   "cid",
			ContainerTags: containerTags,
		}
	}
	uidTag := "peer.k8s.cluster.uid:" + testClusterUID

	for _, tc := range []struct {
		name     string
		conf     func(*config.AgentConfig)
		in       Input
		expected []string
	}{
		{
			name:     "service FQDN",
			in:       input(clientSpanMeta("orders.shop.svc.cluster.local")),
			expected: []string{"peer.hostname:orders.shop.svc.cluster.local", uidTag, "peer.k8s.namespace:shop"},
		},
		{
			name:     "bare service with namespace from container tags",
			in:       input(clientSpanMeta("orders"), "kube_namespace:caller-ns", "pod_name:caller-0"),
			expected: []string{"peer.hostname:orders", uidTag, "peer.k8s.namespace:caller-ns"},
		},
		{
			name: "Input.KubeNamespace takes precedence over container tags",
			in: func() Input {
				in := input(clientSpanMeta("orders"), "kube_namespace:ignored")
				in.KubeNamespace = "caller-ns"
				return in
			}(),
			expected: []string{"peer.hostname:orders", uidTag, "peer.k8s.namespace:caller-ns"},
		},
		{
			name:     "bare service without caller namespace",
			in:       input(clientSpanMeta("orders")),
			expected: []string{"peer.hostname:orders"},
		},
		{
			name:     "service and namespace: ambiguous with a headless service pod",
			in:       input(clientSpanMeta("orders.shop"), "kube_namespace:caller-ns"),
			expected: []string{"peer.hostname:orders.shop"},
		},
		{
			name:     "bare grpc.host with port",
			in:       input(map[string]string{"span.kind": "client", "grpc.host": "orders:50051"}, "kube_namespace:caller-ns"),
			expected: []string{"grpc.host:orders:50051", uidTag, "peer.k8s.namespace:caller-ns"},
		},
		{
			name:     "quantized IP address",
			in:       input(clientSpanMeta("10.1.2.3")),
			expected: []string{"peer.hostname:blocked-ip-address"},
		},
		{
			name:     "external hostname",
			in:       input(clientSpanMeta("api.example.org")),
			expected: []string{"peer.hostname:api.example.org"},
		},
		{
			name:     "no peer.hostname",
			in:       input(map[string]string{"span.kind": "client", "peer.service": "orders"}),
			expected: []string{"peer.service:orders"},
		},
		{
			name:     "out.host",
			in:       input(map[string]string{"span.kind": "client", "out.host": "orders.shop.svc"}),
			expected: []string{"out.host:orders.shop.svc", uidTag, "peer.k8s.namespace:shop"},
		},
		{
			name:     "network.destination.name",
			in:       input(map[string]string{"span.kind": "client", "network.destination.name": "orders.shop.svc"}),
			expected: []string{"network.destination.name:orders.shop.svc", uidTag, "peer.k8s.namespace:shop"},
		},
		{
			name:     "server.address",
			in:       input(map[string]string{"span.kind": "client", "server.address": "orders.shop.svc.cluster.local"}),
			expected: []string{uidTag, "peer.k8s.namespace:shop", "server.address:orders.shop.svc.cluster.local"},
		},
		{
			name:     "grpc.host with port",
			in:       input(map[string]string{"span.kind": "client", "grpc.host": "orders.shop.svc:50051"}),
			expected: []string{"grpc.host:orders.shop.svc:50051", uidTag, "peer.k8s.namespace:shop"},
		},
		{
			name:     "higher precedence external hostname",
			in:       input(map[string]string{"span.kind": "client", "out.host": "orders.shop.svc", "server.address": "api.example.org"}),
			expected: []string{"out.host:orders.shop.svc", "server.address:api.example.org"},
		},
		{
			name:     "higher precedence in-cluster hostname",
			in:       input(map[string]string{"span.kind": "client", "peer.hostname": "orders.shop.svc", "out.host": "api.example.org"}),
			expected: []string{"out.host:api.example.org", "peer.hostname:orders.shop.svc", uidTag, "peer.k8s.namespace:shop"},
		},
		{
			name:     "cluster UID unknown",
			conf:     func(c *config.AgentConfig) { c.KubeClusterUID = func() string { return "" } },
			in:       input(clientSpanMeta("orders.shop.svc")),
			expected: []string{"peer.hostname:orders.shop.svc"},
		},
		{
			name:     "not in Kubernetes",
			conf:     func(c *config.AgentConfig) { c.KubeClusterUID = nil },
			in:       input(clientSpanMeta("orders.shop.svc")),
			expected: []string{"peer.hostname:orders.shop.svc"},
		},
		{
			name:     "opted out",
			conf:     func(c *config.AgentConfig) { c.PeerTagsK8sScope = false },
			in:       input(clientSpanMeta("orders.shop.svc")),
			expected: []string{"peer.hostname:orders.shop.svc"},
		},
		{
			name:     "peer tags aggregation disabled",
			conf:     func(c *config.AgentConfig) { c.PeerTagsAggregation = false },
			in:       input(clientSpanMeta("orders.shop.svc")),
			expected: nil,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conf := newConf()
			if tc.conf != nil {
				tc.conf(conf)
			}
			c := NewTestConcentratorWithCfg(now, conf)
			assert.Equal(t, tc.expected, peerTagsOf(t, c, tc.in))
		})
	}

	t.Run("server span", func(t *testing.T) {
		c := NewTestConcentratorWithCfg(now, newConf())
		in := input(map[string]string{"span.kind": "server", "peer.hostname": "orders.shop.svc"})
		assert.Nil(t, peerTagsOf(t, c, in))
	})

	t.Run("v1", func(t *testing.T) {
		for _, tc := range []struct {
			attrs    map[string]string
			expected []string
		}{
			{
				attrs:    map[string]string{"peer.hostname": "pod-0.orders.shop.svc.cluster.local"},
				expected: []string{"peer.hostname:pod-0.orders.shop.svc.cluster.local", uidTag, "peer.k8s.namespace:shop"},
			},
			{
				attrs:    map[string]string{"peer.hostname": "orders"},
				expected: []string{"peer.hostname:orders", uidTag, "peer.k8s.namespace:caller-ns"},
			},
			{
				attrs:    map[string]string{"out.host": "orders.shop"},
				expected: []string{"out.host:orders.shop"},
			},
			{
				attrs:    map[string]string{"out.host": "orders.shop.svc"},
				expected: []string{"out.host:orders.shop.svc", uidTag, "peer.k8s.namespace:shop"},
			},
			{
				attrs:    map[string]string{"network.destination.name": "orders.shop.svc"},
				expected: []string{"network.destination.name:orders.shop.svc", uidTag, "peer.k8s.namespace:shop"},
			},
			{
				attrs:    map[string]string{"server.address": "orders.shop.svc.cluster.local"},
				expected: []string{uidTag, "peer.k8s.namespace:shop", "server.address:orders.shop.svc.cluster.local"},
			},
			{
				attrs:    map[string]string{"grpc.host": "orders.shop.svc:50051"},
				expected: []string{"grpc.host:orders.shop.svc:50051", uidTag, "peer.k8s.namespace:shop"},
			},
			{
				attrs:    map[string]string{"out.host": "orders.shop.svc", "server.address": "api.example.org"},
				expected: []string{"out.host:orders.shop.svc", "server.address:api.example.org"},
			},
		} {
			c := NewTestConcentratorWithCfg(now, newConf())
			strings := idx.NewStringTable()
			attrs := map[uint32]*idx.AnyValue{
				strings.Add("_dd.measured"): {Value: &idx.AnyValue_DoubleValue{DoubleValue: 1}},
			}
			for k, v := range tc.attrs {
				attrs[strings.Add(k)] = &idx.AnyValue{Value: &idx.AnyValue_StringValueRef{StringValueRef: strings.Add(v)}}
			}
			span := idx.NewInternalSpan(strings, &idx.Span{
				SpanID:      1,
				ServiceRef:  strings.Add("caller"),
				NameRef:     strings.Add("http.request"),
				ResourceRef: strings.Add("GET /"),
				Start:       uint64(now.UnixNano() - 100),
				Duration:    100,
				Kind:        idx.SpanKind_SPAN_KIND_CLIENT,
				Attributes:  attrs,
			})
			chunk := idx.NewInternalTraceChunk(strings, 0, "", nil, []*idx.InternalSpan{span}, false, nil, 0)
			c.AddV1(InputV1{
				Traces:        []traceutil.ProcessedTraceV1{{TraceChunk: chunk, Root: span, TracerEnv: "none"}},
				ContainerID:   "cid",
				ContainerTags: []string{"kube_namespace:caller-ns"},
			})
			stats := c.flushNow(now.UnixNano()+int64(c.spanConcentrator.bufferLen)*testBucketInterval, false)
			require.Len(t, stats.Stats, 1)
			require.Len(t, stats.Stats[0].Stats[0].Stats, 1)
			assert.Equal(t, tc.expected, stats.Stats[0].Stats[0].Stats[0].PeerTags, tc.attrs)
		}
	})
}
