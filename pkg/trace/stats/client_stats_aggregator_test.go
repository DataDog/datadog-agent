// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package stats

import (
	"errors"
	"math"
	"math/rand"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	fuzz "github.com/google/gofuzz"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/trace"
	"github.com/DataDog/datadog-agent/pkg/trace/config"
	"github.com/DataDog/sketches-go/ddsketch"
	"github.com/DataDog/sketches-go/ddsketch/mapping"
	"github.com/DataDog/sketches-go/ddsketch/pb/sketchpb"

	"github.com/DataDog/datadog-go/v5/statsd"
	"google.golang.org/protobuf/proto"
)

var fuzzer = fuzz.NewWithSeed(1)

func newTestAggregator() *ClientStatsAggregator {
	conf := &config.AgentConfig{
		DefaultEnv: "agentEnv",
		Hostname:   "agentHostname",
	}
	a := NewClientStatsAggregator(conf, noopStatsWriter{}, &statsd.NoOpClient{})
	a.Start()
	a.flushTicker.Stop()
	return a
}

type noopStatsWriter struct{}

func (noopStatsWriter) Write(*pb.StatsPayload) {}

type mockStatsWriter struct {
	payloads []*pb.StatsPayload
	mu       sync.Mutex
}

func (w *mockStatsWriter) Write(p *pb.StatsPayload) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.payloads = append(w.payloads, p)
}

func (w *mockStatsWriter) Reset() []*pb.StatsPayload {
	w.mu.Lock()
	defer w.mu.Unlock()
	ret := w.payloads
	w.payloads = nil
	return ret
}

func payloadWithCounts(ts time.Time, k BucketsAggregationKey, containerID, version, imageTag, gitCommitSha, lang string, hits, errors, duration uint64) *pb.ClientStatsPayload {
	return &pb.ClientStatsPayload{
		Env:          "test-env",
		Version:      version,
		ImageTag:     imageTag,
		GitCommitSha: gitCommitSha,
		ContainerID:  containerID,
		Lang:         lang,
		Stats: []*pb.ClientStatsBucket{
			{
				Start: uint64(ts.UnixNano()),
				Stats: []*pb.ClientGroupedStats{
					{
						Service:        k.Service,
						Name:           k.Name,
						SpanKind:       k.SpanKind,
						Resource:       k.Resource,
						HTTPStatusCode: k.StatusCode,
						Type:           k.Type,
						Synthetics:     k.Synthetics,
						Hits:           hits,
						Errors:         errors,
						Duration:       duration,
						GRPCStatusCode: k.GRPCStatusCode,
						HTTPMethod:     k.HTTPMethod,
						HTTPEndpoint:   k.HTTPEndpoint,
						ServiceSource:  k.ServiceSource,
					},
				},
			},
		},
	}
}

func getTestStatsWithStart(t *testing.T, start time.Time, incPeerTags bool) *pb.ClientStatsPayload {
	b := &pb.ClientStatsBucket{}
	fuzzer.Fuzz(b)

	b.Start = uint64(alignAggTs(start).UnixNano())
	b.Duration = uint64(clientBucketDuration.Nanoseconds())
	b.AgentTimeShift = 0

	stats := make([]*pb.ClientGroupedStats, 0, len(b.Stats))
	for _, s := range b.Stats {
		if s == nil {
			continue
		}
		if !incPeerTags {
			s.PeerTags = nil
		}
		s.DBType = ""
		s.SpanDerivedPrimaryTags = nil
		s.AdditionalMetricTags = nil
		s.OkSummary = encodeTestSketch(t, generateTestSketch(t))
		s.ErrorSummary = encodeTestSketch(t, generateTestSketch(t))
		stats = append(stats, s)
	}
	b.Stats = stats

	p := &pb.ClientStatsPayload{}
	fuzzer.Fuzz(p)
	p.Tags = nil
	p.TracerVersion = ""
	p.RuntimeID = ""
	p.ContainerID = ""
	p.Sequence = 0
	p.Service = ""
	p.Stats = []*pb.ClientStatsBucket{b}
	return p
}

func generateTestSketch(t *testing.T) *ddsketch.DDSketch {
	sketch, err := ddsketch.LogCollapsingLowestDenseDDSketch(relativeAccuracy, maxNumBins)
	assert.NoError(t, err)
	for range 5 {
		v := rand.NormFloat64()
		sketch.Add(v)
	}
	normalized, err := normalizeSketch(sketch)
	assert.NoError(t, err)
	return normalized
}

func encodeTestSketch(t *testing.T, s *ddsketch.DDSketch) []byte {
	msg := s.ToProto()
	data, err := proto.Marshal(msg)
	assert.NoError(t, err)
	return data
}

func assertAggCountsPayload(t *testing.T, aggCounts *pb.StatsPayload) {
	for _, p := range aggCounts.Stats {
		assert.Empty(t, p.TracerVersion)
		assert.Empty(t, p.RuntimeID)
		assert.Equal(t, uint64(0), p.Sequence)
		for _, s := range p.Stats {
			for _, b := range s.Stats {
				assert.Nil(t, b.OkSummary)
				assert.Nil(t, b.ErrorSummary)
			}
		}
	}
}

func assertAggStatsPayload(t *testing.T, aggStats *pb.StatsPayload) {
	for _, p := range aggStats.Stats {
		assert.Empty(t, p.TracerVersion)
		assert.Empty(t, p.RuntimeID)
		assert.Equal(t, uint64(0), p.Sequence)
		for _, s := range p.Stats {
			for _, b := range s.Stats {
				assert.NotNil(t, b.OkSummary)
				assert.NotNil(t, b.ErrorSummary)
			}
		}
	}
}

func duplicateStats(insertionTime time.Time, p *pb.ClientStatsPayload, times uint64) *pb.ClientStatsPayload {
	for _, s := range p.Stats {
		s.Start = uint64(alignAggTs(insertionTime).UnixNano())
		s.Duration = uint64(clientBucketDuration.Nanoseconds())
		s.AgentTimeShift = 0
		for _, stat := range s.Stats {
			if stat == nil {
				continue
			}
			stat.DBType = ""
			stat.Hits *= times
			stat.Errors *= times
			stat.Duration *= times
			stat.TopLevelHits *= times

			if stat.OkSummary != nil {
				okSumBytes := make([]byte, len(stat.OkSummary))
				copy(okSumBytes, stat.OkSummary)

				okSummary, _ := decodeSketch(stat.OkSummary)
				okSummary, _ = normalizeSketch(okSummary)

				mergeSketch(okSummary, okSumBytes)
				stat.OkSummary, _ = proto.Marshal(okSummary.ToProto())
			}
			if stat.ErrorSummary != nil {
				errSumBytes := make([]byte, len(stat.ErrorSummary))
				copy(errSumBytes, stat.ErrorSummary)

				errSummary, _ := decodeSketch(stat.ErrorSummary)
				errSummary, _ = normalizeSketch(errSummary)

				mergeSketch(errSummary, errSumBytes)

				stat.ErrorSummary, _ = proto.Marshal(errSummary.ToProto())
			}

		}
	}
	return p
}

func asserEqualPayloads(t *testing.T, p1, p2 *pb.ClientStatsPayload) {
	assert.Equal(t, p1.Service, p2.Service)
	assert.Equal(t, p1.ContainerID, p2.ContainerID)
	for i, csb := range p1.Stats {
		assert.Equal(t, csb.Start, p2.Stats[i].Start)
		assert.Equal(t, csb.Duration, p2.Stats[i].Duration)
		assert.Equal(t, csb.AgentTimeShift, p2.Stats[i].AgentTimeShift)
		assert.Equal(t, len(csb.Stats), len(p2.Stats[i].Stats))
		assert.ElementsMatch(t, csb.Stats, p2.Stats[i].Stats)
	}
}

func TestAggregatorFlushTime(t *testing.T) {
	assert := assert.New(t)
	a := newTestAggregator()
	msw := &mockStatsWriter{}
	a.writer = msw
	testTime := time.Now()
	a.flushOnTime(testTime)
	assert.Len(msw.payloads, 0)
	testPayload := getTestStatsWithStart(t, testTime, false)
	a.add(testTime, deepCopy(testPayload))
	a.flushOnTime(testTime)
	assert.Len(msw.payloads, 0)
	a.flushOnTime(testTime.Add(oldestBucketStart - bucketDuration))
	assert.Len(msw.payloads, 0)
	a.flushOnTime(testTime.Add(oldestBucketStart))
	require.NotEmpty(t, msw.payloads)
	s := msw.payloads[0]

	asserEqualPayloads(t, testPayload, s.Stats[0])
	assert.Len(a.buckets, 0)
}

// TestAggregatorForceFlush pins that ForceFlush writes the open bucket, which a
// timed flush holds back, and that the aggregator keeps aggregating afterwards.
func TestAggregatorForceFlush(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := newTestAggregator()
		defer a.Stop()
		msw := &mockStatsWriter{}
		a.writer = msw
		now := time.Now()
		testPayload := getTestStatsWithStart(t, now, false)
		a.add(now, deepCopy(testPayload))
		a.flushOnTime(now)
		require.Empty(t, msw.Reset(), "precondition: a timed flush holds back the open bucket")

		a.ForceFlush()

		payloads := msw.Reset()
		require.NotEmpty(t, payloads, "ForceFlush must write the open bucket")
		asserEqualPayloads(t, testPayload, payloads[0].Stats[0])
		assert.Empty(t, a.buckets)

		a.In <- getTestStatsWithStart(t, now, false)
		assert.Eventually(t, func() bool {
			a.ForceFlush()
			return len(msw.Reset()) > 0
		}, time.Second, 10*time.Millisecond, "the aggregator must keep aggregating after ForceFlush")

	})
}

func TestMergeMany(t *testing.T) {
	assert := assert.New(t)
	for range 10 {
		a := newTestAggregator()
		msw := &mockStatsWriter{}
		a.writer = msw
		payloadTime := time.Now().Truncate(bucketDuration)
		merge1 := getTestStatsWithStart(t, payloadTime, false)
		merge2 := getTestStatsWithStart(t, payloadTime.Add(time.Nanosecond), false)
		other := getTestStatsWithStart(t, payloadTime.Add(-time.Nanosecond), false)
		merge3 := getTestStatsWithStart(t, payloadTime.Add(time.Second-time.Nanosecond), false)

		insertionTime := payloadTime.Add(time.Second)
		a.add(insertionTime, deepCopy(merge1))
		a.add(insertionTime, deepCopy(merge2))
		a.add(insertionTime, deepCopy(other))
		a.add(insertionTime, deepCopy(merge3))
		assert.Len(msw.payloads, 0) // no flush based on item count
		a.flushOnTime(payloadTime.Add(oldestBucketStart - time.Nanosecond))
		assert.Len(msw.payloads, 1)
		asserEqualPayloads(t, other, msw.payloads[0].Stats[0])

		a.flushOnTime(payloadTime.Add(oldestBucketStart))
		assert.Len(msw.payloads, 2)
		assertAggStatsPayload(t, msw.payloads[1])
		assert.Len(a.buckets, 0)
	}
}

func TestConcentratorAggregatorNotAligned(t *testing.T) {
	var ts time.Time
	bsize := clientBucketDuration.Nanoseconds()
	for range 50 {
		fuzzer.Fuzz(&ts)
		aggTs := alignAggTs(ts)
		assert.True(t, aggTs.UnixNano()%bsize != 0)
		concentratorTs := alignTs(ts.UnixNano(), bsize)
		assert.True(t, concentratorTs%bsize == 0)
	}
}

func TestTimeShifts(t *testing.T) {
	type tt struct {
		shift, expectedShift time.Duration
		name                 string
	}
	tts := []tt{
		{
			shift:         100 * time.Hour,
			expectedShift: 100 * time.Hour,
			name:          "future",
		},
		{
			shift:         -11 * time.Hour,
			expectedShift: -11*time.Hour + oldestBucketStart - bucketDuration,
			name:          "past",
		},
	}
	for _, tc := range tts {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			a := newTestAggregator()
			msw := &mockStatsWriter{}
			a.writer = msw
			agentTime := alignAggTs(time.Now())
			payloadTime := agentTime.Add(tc.shift)

			stats := getTestStatsWithStart(t, payloadTime, false)
			a.add(agentTime, deepCopy(stats))
			a.flushOnTime(agentTime)
			assert.Len(msw.payloads, 0)
			a.flushOnTime(agentTime.Add(oldestBucketStart + time.Nanosecond))
			require.Len(t, msw.payloads, 1)

			//stats.Stats[0].AgentTimeShift = -tc.expectedShift.Nanoseconds()
			stats.Stats[0].Start -= uint64(tc.expectedShift.Nanoseconds())

			s := msw.payloads[0]
			asserEqualPayloads(t, stats, s.Stats[0])
		})
	}
}

func TestFuzzCountFields(t *testing.T) {
	assert := assert.New(t)
	//for i := 0; i < 30; i++ {
	for range 1 {
		a := newTestAggregator()
		msw := &mockStatsWriter{}
		a.writer = msw
		// Ensure that peer tags aggregation is on. Some tests may expect non-empty values the peer tags.
		payloadTime := time.Now().Truncate(bucketDuration)
		merge1 := getTestStatsWithStart(t, payloadTime, false)

		insertionTime := payloadTime.Add(time.Second)
		a.add(insertionTime, deepCopy(merge1))
		a.add(insertionTime, deepCopy(merge1))
		a.flushOnTime(payloadTime.Add(oldestBucketStart))
		require.Len(t, msw.payloads, 1)

		s := msw.payloads[0]
		asserEqualPayloads(t, duplicateStats(insertionTime, merge1, 2), s.Stats[0])

		assert.Len(a.buckets, 0)
	}
}

func TestCountAggregation(t *testing.T) {
	assert := assert.New(t)
	type tt struct {
		k    BucketsAggregationKey
		res  *pb.ClientGroupedStats
		name string
	}
	tts := []tt{
		{
			BucketsAggregationKey{Service: "s"},
			&pb.ClientGroupedStats{Service: "s"},
			"service",
		},
		{
			BucketsAggregationKey{Name: "n"},
			&pb.ClientGroupedStats{Name: "n"},
			"name",
		},
		{
			BucketsAggregationKey{Resource: "r"},
			&pb.ClientGroupedStats{Resource: "r"},
			"resource",
		},
		{
			BucketsAggregationKey{Type: "t"},
			&pb.ClientGroupedStats{Type: "t"},
			"resource",
		},
		{
			BucketsAggregationKey{Synthetics: true},
			&pb.ClientGroupedStats{Synthetics: true},
			"synthetics",
		},
		{
			BucketsAggregationKey{StatusCode: 10},
			&pb.ClientGroupedStats{HTTPStatusCode: 10},
			"status",
		},
		{
			BucketsAggregationKey{GRPCStatusCode: "2"},
			&pb.ClientGroupedStats{GRPCStatusCode: "2"},
			"status",
		},
		{
			BucketsAggregationKey{HTTPMethod: "GET"},
			&pb.ClientGroupedStats{HTTPMethod: "GET"},
			"name",
		},
		{
			BucketsAggregationKey{HTTPEndpoint: "/"},
			&pb.ClientGroupedStats{HTTPEndpoint: "/"},
			"name",
		},
	}
	for _, tc := range tts {
		t.Run(tc.name, func(t *testing.T) {
			a := newTestAggregator()
			msw := &mockStatsWriter{}
			a.writer = msw
			testTime := time.Unix(time.Now().Unix(), 0)

			c1 := payloadWithCounts(testTime, tc.k, "", "test-version", "", "", "", 11, 7, 100)
			c2 := payloadWithCounts(testTime, tc.k, "", "test-version", "", "", "", 27, 2, 300)
			c3 := payloadWithCounts(testTime, tc.k, "", "test-version", "", "", "", 5, 10, 3)
			keyDefault := BucketsAggregationKey{}
			cDefault := payloadWithCounts(testTime, keyDefault, "", "test-version", "", "", "", 0, 2, 4)

			assert.Len(msw.payloads, 0)
			a.add(testTime, deepCopy(c1))
			a.add(testTime, deepCopy(c2))
			a.add(testTime, deepCopy(c3))
			a.add(testTime, deepCopy(cDefault))
			assert.Len(msw.payloads, 0)
			a.flushOnTime(testTime.Add(oldestBucketStart + time.Nanosecond))
			require.Len(t, msw.payloads, 1)

			payload := msw.payloads[0]
			assertAggCountsPayload(t, payload)

			tc.res.Hits = 43
			tc.res.Errors = 19
			tc.res.Duration = 403
			assert.ElementsMatch(payload.Stats[0].Stats[0].Stats, []*pb.ClientGroupedStats{
				tc.res,
				// Additional grouped stat object that corresponds to the keyDefault/cDefault.
				// We do not expect this to be aggregated with the non-default key in the test.
				{
					Hits:     0,
					Errors:   2,
					Duration: 4,
				},
			})
			assert.Len(a.buckets, 0)
		})
	}
}

func TestCountAggregationPeerTags(t *testing.T) {
	type tt struct {
		k        BucketsAggregationKey
		res      *pb.ClientGroupedStats
		name     string
		peerTags []string
	}
	// The fnv64a hash of the peerTags var.
	peerTagsHash := uint64(8580633704111928789)
	peerTags := []string{"db.instance:a", "db.system:b", "peer.service:remote-service"}
	tts := []tt{
		{
			BucketsAggregationKey{Service: "s", Name: "test.op"},
			&pb.ClientGroupedStats{Service: "s", Name: "test.op"},
			"peer tags aggregation disabled",
			nil,
		},
		{
			BucketsAggregationKey{Service: "s", PeerTagsHash: peerTagsHash},
			&pb.ClientGroupedStats{Service: "s", PeerTags: peerTags},
			"peer tags aggregation enabled",
			peerTags,
		},
	}
	for _, tc := range tts {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			a := newTestAggregator()
			msw := &mockStatsWriter{}
			a.writer = msw
			testTime := time.Unix(time.Now().Unix(), 0)

			c1 := payloadWithCounts(testTime, tc.k, "", "test-version", "", "", "", 11, 7, 100)
			c2 := payloadWithCounts(testTime, tc.k, "", "test-version", "", "", "", 27, 2, 300)
			c3 := payloadWithCounts(testTime, tc.k, "", "test-version", "", "", "", 5, 10, 3)
			c1.Stats[0].Stats[0].PeerTags = tc.peerTags
			c2.Stats[0].Stats[0].PeerTags = tc.peerTags
			c3.Stats[0].Stats[0].PeerTags = tc.peerTags
			keyDefault := BucketsAggregationKey{}
			cDefault := payloadWithCounts(testTime, keyDefault, "", "test-version", "", "", "", 0, 2, 4)

			assert.Len(msw.payloads, 0)
			a.add(testTime, deepCopy(c1))
			a.add(testTime, deepCopy(c2))
			a.add(testTime, deepCopy(c3))
			a.add(testTime, deepCopy(cDefault))
			assert.Len(msw.payloads, 0)
			a.flushOnTime(testTime.Add(oldestBucketStart + time.Nanosecond))
			require.Len(t, msw.payloads, 1)

			aggCounts := msw.payloads[0]
			assertAggCountsPayload(t, aggCounts)

			tc.res.Hits = 43
			tc.res.Errors = 19
			tc.res.Duration = 403
			assert.ElementsMatch(aggCounts.Stats[0].Stats[0].Stats, []*pb.ClientGroupedStats{
				tc.res,
				// Additional grouped stat object that corresponds to the keyDefault/cDefault.
				// We do not expect this to be aggregated with the non-default key in the test.
				{
					Hits:     0,
					Errors:   2,
					Duration: 4,
				},
			})
			assert.Len(a.buckets, 0)
		})
	}
}

func TestAggregationVersionData(t *testing.T) {
	// Version data refers to all of: Version, GitCommitSha, and ImageTag.
	t.Run("all version data provided in payload", func(t *testing.T) {
		assert := assert.New(t)
		a := newTestAggregator()
		msw := &mockStatsWriter{}
		a.writer = msw
		testTime := time.Unix(time.Now().Unix(), 0)

		bak := BucketsAggregationKey{Service: "s", Name: "test.op"}
		c1 := payloadWithCounts(testTime, bak, "1", "test-version", "abc", "abc123", "", 11, 7, 100)
		c2 := payloadWithCounts(testTime, bak, "1", "test-version", "abc", "abc123", "", 27, 2, 300)
		c3 := payloadWithCounts(testTime, bak, "1", "test-version", "abc", "abc123", "", 5, 10, 3)
		keyDefault := BucketsAggregationKey{}
		cDefault := payloadWithCounts(testTime, keyDefault, "1", "test-version", "abc", "abc123", "", 0, 2, 4)

		assert.Len(msw.payloads, 0)
		a.add(testTime, deepCopy(c1))
		a.add(testTime, deepCopy(c2))
		a.add(testTime, deepCopy(c3))
		a.add(testTime, deepCopy(cDefault))
		assert.Len(msw.payloads, 0)
		a.flushOnTime(testTime.Add(oldestBucketStart + time.Nanosecond))
		require.Len(t, msw.payloads, 1)

		aggCounts := msw.payloads[0]
		assertAggCountsPayload(t, aggCounts)

		expectedRes := &pb.ClientGroupedStats{
			Service:  bak.Service,
			Name:     bak.Name,
			Hits:     43,
			Errors:   19,
			Duration: 403,
		}
		assert.ElementsMatch(aggCounts.Stats[0].Stats[0].Stats, []*pb.ClientGroupedStats{
			expectedRes,
			// Additional grouped stat object that corresponds to the keyDefault/cDefault.
			// We do not expect this to be aggregated with the non-default key in the test.
			{
				Hits:     0,
				Errors:   2,
				Duration: 4,
			},
		})
		assert.Equal("test-version", aggCounts.Stats[0].Version)
		assert.Equal("abc", aggCounts.Stats[0].ImageTag)
		assert.Equal("abc123", aggCounts.Stats[0].GitCommitSha)
		assert.Len(a.buckets, 0)
	})

	t.Run("git commit sha and image tag come from container tags", func(t *testing.T) {
		assert := assert.New(t)
		a := newTestAggregator()
		msw := &mockStatsWriter{}
		a.writer = msw
		cfg := config.New()
		cfg.ContainerTags = func(_ string) ([]string, error) {
			return []string{"git.commit.sha:sha-from-container-tags", "image_tag:image-tag-from-container-tags"}, nil
		}
		a.conf = cfg
		testTime := time.Unix(time.Now().Unix(), 0)

		bak := BucketsAggregationKey{Service: "s", Name: "test.op"}
		c1 := payloadWithCounts(testTime, bak, "1", "", "", "", "", 11, 7, 100)
		c2 := payloadWithCounts(testTime, bak, "1", "", "", "", "", 27, 2, 300)
		c3 := payloadWithCounts(testTime, bak, "1", "", "", "", "", 5, 10, 3)
		keyDefault := BucketsAggregationKey{}
		cDefault := payloadWithCounts(testTime, keyDefault, "1", "", "", "", "", 0, 2, 4)

		assert.Len(msw.payloads, 0)
		a.add(testTime, deepCopy(c1))
		a.add(testTime, deepCopy(c2))
		a.add(testTime, deepCopy(c3))
		a.add(testTime, deepCopy(cDefault))
		assert.Len(msw.payloads, 0)
		a.flushOnTime(testTime.Add(oldestBucketStart + time.Nanosecond))
		require.Len(t, msw.payloads, 1)

		aggCounts := msw.payloads[0]
		assertAggCountsPayload(t, aggCounts)

		expectedRes := &pb.ClientGroupedStats{
			Service:  bak.Service,
			Name:     bak.Name,
			Hits:     43,
			Errors:   19,
			Duration: 403,
		}
		assert.ElementsMatch(aggCounts.Stats[0].Stats[0].Stats, []*pb.ClientGroupedStats{
			expectedRes,
			// Additional grouped stat object that corresponds to the keyDefault/cDefault.
			// We do not expect this to be aggregated with the non-default key in the test.
			{
				Hits:     0,
				Errors:   2,
				Duration: 4,
			},
		})
		assert.Equal("", aggCounts.Stats[0].Version)
		assert.Equal("image-tag-from-container-tags", aggCounts.Stats[0].ImageTag)
		assert.Equal("sha-from-container-tags", aggCounts.Stats[0].GitCommitSha)
		assert.Len(a.buckets, 0)
	})

	t.Run("version comes from container tags when not set in payload", func(t *testing.T) {
		assert := assert.New(t)
		a := newTestAggregator()
		msw := &mockStatsWriter{}
		a.writer = msw
		cfg := config.New()
		cfg.ContainerTags = func(_ string) ([]string, error) {
			return []string{"git.commit.sha:sha-from-container-tags", "image_tag:image-tag-from-container-tags", "version:version-from-container-tags"}, nil
		}
		a.conf = cfg
		testTime := time.Unix(time.Now().Unix(), 0)

		bak := BucketsAggregationKey{Service: "s", Name: "test.op"}
		c1 := payloadWithCounts(testTime, bak, "1", "", "", "", "", 11, 7, 100)

		a.add(testTime, deepCopy(c1))
		a.flushOnTime(testTime.Add(oldestBucketStart + time.Nanosecond))
		require.Len(t, msw.payloads, 1)

		aggCounts := msw.payloads[0]
		assert.Equal("version-from-container-tags", aggCounts.Stats[0].Version)
		assert.Equal("image-tag-from-container-tags", aggCounts.Stats[0].ImageTag)
		assert.Equal("sha-from-container-tags", aggCounts.Stats[0].GitCommitSha)
	})

	t.Run("payload version overrides container tags", func(t *testing.T) {
		assert := assert.New(t)
		a := newTestAggregator()
		msw := &mockStatsWriter{}
		a.writer = msw
		cfg := config.New()
		cfg.ContainerTags = func(_ string) ([]string, error) {
			return []string{"version:version-from-container-tags"}, nil
		}
		a.conf = cfg
		testTime := time.Unix(time.Now().Unix(), 0)

		bak := BucketsAggregationKey{Service: "s", Name: "test.op"}
		c1 := payloadWithCounts(testTime, bak, "1", "payload-version", "", "", "", 11, 7, 100)

		a.add(testTime, deepCopy(c1))
		a.flushOnTime(testTime.Add(oldestBucketStart + time.Nanosecond))
		require.Len(t, msw.payloads, 1)

		aggCounts := msw.payloads[0]
		assert.Equal("payload-version", aggCounts.Stats[0].Version)
	})

	t.Run("payload git commit sha and image tag override container tags", func(t *testing.T) {
		assert := assert.New(t)
		a := newTestAggregator()
		msw := &mockStatsWriter{}
		a.writer = msw
		cfg := config.New()
		cfg.ContainerTags = func(_ string) ([]string, error) {
			return []string{"git.commit.sha:overrideThisSha", "image_tag:overrideThisImageTag"}, nil
		}
		a.conf = cfg
		testTime := time.Unix(time.Now().Unix(), 0)

		bak := BucketsAggregationKey{Service: "s", Name: "test.op"}
		c1 := payloadWithCounts(testTime, bak, "1", "test-version", "abc", "abc123", "", 11, 7, 100)
		c2 := payloadWithCounts(testTime, bak, "1", "test-version", "abc", "abc123", "", 27, 2, 300)
		c3 := payloadWithCounts(testTime, bak, "1", "test-version", "abc", "abc123", "", 5, 10, 3)
		keyDefault := BucketsAggregationKey{}
		cDefault := payloadWithCounts(testTime, keyDefault, "1", "test-version", "abc", "abc123", "", 0, 2, 4)

		assert.Len(msw.payloads, 0)
		a.add(testTime, deepCopy(c1))
		a.add(testTime, deepCopy(c2))
		a.add(testTime, deepCopy(c3))
		a.add(testTime, deepCopy(cDefault))
		assert.Len(msw.payloads, 0)
		a.flushOnTime(testTime.Add(oldestBucketStart + time.Nanosecond))
		require.Len(t, msw.payloads, 1)

		aggCounts := msw.payloads[0]
		assertAggCountsPayload(t, aggCounts)

		expectedRes := &pb.ClientGroupedStats{
			Service:  bak.Service,
			Name:     bak.Name,
			Hits:     43,
			Errors:   19,
			Duration: 403,
		}
		assert.ElementsMatch(aggCounts.Stats[0].Stats[0].Stats, []*pb.ClientGroupedStats{
			expectedRes,
			// Additional grouped stat object that corresponds to the keyDefault/cDefault.
			// We do not expect this to be aggregated with the non-default key in the test.
			{
				Hits:     0,
				Errors:   2,
				Duration: 4,
			},
		})
		assert.Equal("test-version", aggCounts.Stats[0].Version)
		assert.Equal("abc", aggCounts.Stats[0].ImageTag)
		assert.Equal("abc123", aggCounts.Stats[0].GitCommitSha)
		assert.Len(a.buckets, 0)
	})
}

func TestAggregationProcessTags(t *testing.T) {
	assert := assert.New(t)
	a := newTestAggregator()
	msw := &mockStatsWriter{}
	a.writer = msw
	testTime := time.Unix(time.Now().Unix(), 0)

	bak := BucketsAggregationKey{Service: "s", Name: "test.op"}
	c1 := payloadWithCounts(testTime, bak, "", "test-version", "abc", "abc123", "", 11, 7, 100)
	c1.ProcessTags = "a:1,b:2,c:3"
	c2 := payloadWithCounts(testTime, bak, "", "test-version", "abc", "abc123", "", 11, 7, 100)
	c2.ProcessTags = "b:33"

	assert.Len(msw.payloads, 0)
	a.add(testTime, deepCopy(c1))
	a.add(testTime, deepCopy(c2))
	assert.Len(msw.payloads, 0)
	a.flushOnTime(testTime.Add(oldestBucketStart + time.Nanosecond))
	require.Len(t, msw.payloads, 1)

	aggCounts := msw.payloads[0]
	assertAggCountsPayload(t, aggCounts)

	assert.Len(aggCounts.Stats, 2)
	resProcessTags := []string{aggCounts.Stats[0].ProcessTags, aggCounts.Stats[1].ProcessTags}
	resProcessTagsHash := []uint64{aggCounts.Stats[0].ProcessTagsHash, aggCounts.Stats[1].ProcessTagsHash}
	assert.ElementsMatch([]string{"a:1,b:2,c:3", "b:33"}, resProcessTags)
	assert.ElementsMatch([]uint64{7030721150995765661, 6360281807028847755}, resProcessTagsHash)
	assert.Len(a.buckets, 0)
}

func TestAggregationContainerID(t *testing.T) {
	t.Run("ContainerID empty", func(t *testing.T) {
		assert := assert.New(t)
		a := newTestAggregator()
		msw := &mockStatsWriter{}
		a.writer = msw
		testTime := time.Unix(time.Now().Unix(), 0)

		bak := BucketsAggregationKey{Service: "s", Name: "test.op"}
		c1 := payloadWithCounts(testTime, bak, "", "test-version", "abc", "abc123", "", 11, 7, 100)
		c2 := payloadWithCounts(testTime, bak, "", "test-version", "abc", "abc123", "", 27, 2, 300)
		c3 := payloadWithCounts(testTime, bak, "", "test-version", "abc", "abc123", "", 5, 10, 3)
		keyDefault := BucketsAggregationKey{}
		cDefault := payloadWithCounts(testTime, keyDefault, "", "test-version", "abc", "abc123", "", 0, 2, 4)

		assert.Len(msw.payloads, 0)
		a.add(testTime, deepCopy(c1))
		a.add(testTime, deepCopy(c2))
		a.add(testTime, deepCopy(c3))
		a.add(testTime, deepCopy(cDefault))
		assert.Len(msw.payloads, 0)
		a.flushOnTime(testTime.Add(oldestBucketStart + time.Nanosecond))
		require.Len(t, msw.payloads, 1)

		aggCounts := msw.payloads[0]
		assertAggCountsPayload(t, aggCounts)

		assert.Equal(aggCounts.Stats[0].ContainerID, "")
		assert.Len(a.buckets, 0)
	})

	t.Run("ContainerID not empty", func(t *testing.T) {
		assert := assert.New(t)
		a := newTestAggregator()
		msw := &mockStatsWriter{}
		a.writer = msw
		testTime := time.Unix(time.Now().Unix(), 0)

		bak := BucketsAggregationKey{Service: "s", Name: "test.op"}
		c1 := payloadWithCounts(testTime, bak, "1", "test-version", "abc", "abc123", "", 11, 7, 100)
		c2 := payloadWithCounts(testTime, bak, "1", "test-version", "abc", "abc123", "", 27, 2, 300)
		c3 := payloadWithCounts(testTime, bak, "1", "test-version", "abc", "abc123", "", 5, 10, 3)
		keyDefault := BucketsAggregationKey{}
		cDefault := payloadWithCounts(testTime, keyDefault, "1", "test-version", "abc", "abc123", "", 0, 2, 4)

		assert.Len(msw.payloads, 0)
		a.add(testTime, deepCopy(c1))
		a.add(testTime, deepCopy(c2))
		a.add(testTime, deepCopy(c3))
		a.add(testTime, deepCopy(cDefault))
		assert.Len(msw.payloads, 0)
		a.flushOnTime(testTime.Add(oldestBucketStart + time.Nanosecond))
		require.Len(t, msw.payloads, 1)

		aggCounts := msw.payloads[0]
		assertAggCountsPayload(t, aggCounts)

		assert.Equal(aggCounts.Stats[0].ContainerID, "1")
		assert.Len(a.buckets, 0)
	})
}

func TestLangAggregation(t *testing.T) {
	t.Run("different_lang_separate_buckets", func(t *testing.T) {
		a := newTestAggregator()
		msw := &mockStatsWriter{}
		a.writer = msw
		testTime := time.Unix(time.Now().Unix(), 0)

		bak := BucketsAggregationKey{Service: "test-service"}
		c1 := payloadWithCounts(testTime, bak, "", "1.0.0", "", "", "go", 10, 1, 100)
		c2 := payloadWithCounts(testTime, bak, "", "1.0.0", "", "", "python", 5, 2, 200)

		a.add(testTime, deepCopy(c1))
		a.add(testTime, deepCopy(c2))
		a.flushOnTime(testTime.Add(oldestBucketStart + time.Nanosecond))

		require.Len(t, msw.payloads, 1)
		assert.Len(t, msw.payloads[0].Stats, 2) // Separate buckets for different languages
	})

	t.Run("same_lang_same_bucket", func(t *testing.T) {
		a := newTestAggregator()
		msw := &mockStatsWriter{}
		a.writer = msw
		testTime := time.Unix(time.Now().Unix(), 0)

		bak := BucketsAggregationKey{Service: "test-service"}
		c1 := payloadWithCounts(testTime, bak, "", "1.0.0", "", "", "go", 10, 1, 100)
		c2 := payloadWithCounts(testTime, bak, "", "1.0.0", "", "", "go", 5, 2, 200)

		a.add(testTime, deepCopy(c1))
		a.add(testTime, deepCopy(c2))
		a.flushOnTime(testTime.Add(oldestBucketStart + time.Nanosecond))

		require.Len(t, msw.payloads, 1)
		require.Len(t, msw.payloads[0].Stats, 1) // Same bucket for same lang

		payload := msw.payloads[0].Stats[0]
		assert.Equal(t, "go", payload.Lang)
		assert.Equal(t, uint64(15), payload.Stats[0].Stats[0].Hits) // 10 + 5
	})
}

func TestBaseServiceAggregation(t *testing.T) {
	t.Run("service_preserved_through_aggregation", func(t *testing.T) {
		a := newTestAggregator()
		msw := &mockStatsWriter{}
		a.writer = msw
		testTime := time.Unix(time.Now().Unix(), 0)

		bak := BucketsAggregationKey{Service: "s", Name: "test.op"}
		c1 := payloadWithCounts(testTime, bak, "", "test-version", "", "", "", 11, 7, 100)
		c1.Service = "my-base-service"
		c2 := payloadWithCounts(testTime, bak, "", "test-version", "", "", "", 27, 2, 300)
		c2.Service = "my-base-service"

		a.add(testTime, deepCopy(c1))
		a.add(testTime, deepCopy(c2))
		a.flushOnTime(testTime.Add(oldestBucketStart + time.Nanosecond))

		require.Len(t, msw.payloads, 1)
		require.Len(t, msw.payloads[0].Stats, 1)
		assert.Equal(t, "my-base-service", msw.payloads[0].Stats[0].Service)
	})

	t.Run("different_service_separate_payloads", func(t *testing.T) {
		a := newTestAggregator()
		msw := &mockStatsWriter{}
		a.writer = msw
		testTime := time.Unix(time.Now().Unix(), 0)

		bak := BucketsAggregationKey{Service: "s", Name: "test.op"}
		c1 := payloadWithCounts(testTime, bak, "", "test-version", "", "", "", 11, 7, 100)
		c1.Service = "service-a"
		c2 := payloadWithCounts(testTime, bak, "", "test-version", "", "", "", 27, 2, 300)
		c2.Service = "service-b"

		a.add(testTime, deepCopy(c1))
		a.add(testTime, deepCopy(c2))
		a.flushOnTime(testTime.Add(oldestBucketStart + time.Nanosecond))

		require.Len(t, msw.payloads, 1)
		require.Len(t, msw.payloads[0].Stats, 2)

		services := make(map[string]bool)
		for _, stat := range msw.payloads[0].Stats {
			services[stat.Service] = true
		}
		assert.True(t, services["service-a"])
		assert.True(t, services["service-b"])
	})

	t.Run("empty_service_preserved", func(t *testing.T) {
		a := newTestAggregator()
		msw := &mockStatsWriter{}
		a.writer = msw
		testTime := time.Unix(time.Now().Unix(), 0)

		bak := BucketsAggregationKey{Service: "s", Name: "test.op"}
		c1 := payloadWithCounts(testTime, bak, "", "test-version", "", "", "", 11, 7, 100)
		c1.Service = ""

		a.add(testTime, deepCopy(c1))
		a.flushOnTime(testTime.Add(oldestBucketStart + time.Nanosecond))

		require.Len(t, msw.payloads, 1)
		require.Len(t, msw.payloads[0].Stats, 1)
		assert.Equal(t, "", msw.payloads[0].Stats[0].Service)
	})
}

func TestNewBucketAggregationKeyPeerTags(t *testing.T) {
	// The hash of "peer.service:remote-service".
	peerTagsHash := uint64(3430395298086625290)
	t.Run("disabled", func(t *testing.T) {
		assert := assert.New(t)
		r := newBucketAggregationKey(&pb.ClientGroupedStats{Service: "a"})
		assert.Equal(BucketsAggregationKey{Service: "a"}, r)
	})
	t.Run("enabled", func(t *testing.T) {
		assert := assert.New(t)
		r := newBucketAggregationKey(&pb.ClientGroupedStats{Service: "a", PeerTags: []string{"peer.service:remote-service"}})
		assert.Equal(BucketsAggregationKey{Service: "a", PeerTagsHash: peerTagsHash}, r)
	})
}

func TestNewBucketAggregationKeyAdditionalMetricTags(t *testing.T) {
	tagsHash := tagsFnvHash([]string{"env:prod", "region:us-east-1"})
	t.Run("empty", func(t *testing.T) {
		assert := assert.New(t)
		r := newBucketAggregationKey(&pb.ClientGroupedStats{Service: "a"})
		assert.Equal(BucketsAggregationKey{Service: "a"}, r)
	})
	t.Run("populated", func(t *testing.T) {
		assert := assert.New(t)
		r := newBucketAggregationKey(&pb.ClientGroupedStats{Service: "a", AdditionalMetricTags: []string{"env:prod", "region:us-east-1"}})
		assert.Equal(BucketsAggregationKey{Service: "a", AdditionalMetricTagsHash: tagsHash}, r)
	})
}

func TestCountAggregationAdditionalMetricTags(t *testing.T) {
	assert := assert.New(t)
	a := newTestAggregator()
	msw := &mockStatsWriter{}
	a.writer = msw
	testTime := time.Unix(time.Now().Unix(), 0)

	tags := []string{"env:prod", "region:us-east-1"}
	tagsHash := tagsFnvHash(tags)
	k := BucketsAggregationKey{Service: "s", AdditionalMetricTagsHash: tagsHash}

	c1 := payloadWithCounts(testTime, k, "", "test-version", "", "", "", 11, 7, 100)
	c2 := payloadWithCounts(testTime, k, "", "test-version", "", "", "", 27, 2, 300)
	c1.Stats[0].Stats[0].AdditionalMetricTags = tags
	c2.Stats[0].Stats[0].AdditionalMetricTags = tags

	keyDefault := BucketsAggregationKey{}
	cDefault := payloadWithCounts(testTime, keyDefault, "", "test-version", "", "", "", 0, 2, 4)

	a.add(testTime, deepCopy(c1))
	a.add(testTime, deepCopy(c2))
	a.add(testTime, deepCopy(cDefault))
	a.flushOnTime(testTime.Add(oldestBucketStart + time.Nanosecond))
	require.Len(t, msw.payloads, 1)

	payload := msw.payloads[0]
	assertAggCountsPayload(t, payload)

	assert.ElementsMatch(payload.Stats[0].Stats[0].Stats, []*pb.ClientGroupedStats{
		{
			Service:              "s",
			Hits:                 38,
			Errors:               9,
			Duration:             400,
			AdditionalMetricTags: tags,
		},
		{
			Hits:     0,
			Errors:   2,
			Duration: 4,
		},
	})
	assert.Len(a.buckets, 0)
}

func TestGoroutineShutdown(t *testing.T) {
	a := NewClientStatsAggregator(&config.AgentConfig{}, &mockStatsWriter{}, &statsd.NoOpClient{})

	a.Start()

	// Test graceful shutdown
	done := make(chan bool)
	go func() {
		a.Stop() // Should signal both goroutines to exit and wait for them
		done <- true
	}()

	select {
	case <-done:
		// Success - both goroutines stopped properly
	case <-time.After(time.Second):
		t.Fatal("Goroutines did not stop within timeout")
	}
}

func deepCopy(p *pb.ClientStatsPayload) *pb.ClientStatsPayload {
	payload := &pb.ClientStatsPayload{
		Hostname:         p.GetHostname(),
		Env:              p.GetEnv(),
		Version:          p.GetVersion(),
		Lang:             p.GetLang(),
		TracerVersion:    p.GetTracerVersion(),
		RuntimeID:        p.GetRuntimeID(),
		Sequence:         p.GetSequence(),
		AgentAggregation: p.GetAgentAggregation(),
		Service:          p.GetService(),
		ContainerID:      p.GetContainerID(),
		Tags:             p.GetTags(),
		GitCommitSha:     p.GetGitCommitSha(),
		ImageTag:         p.GetImageTag(),
		ProcessTags:      p.GetProcessTags(),
		ProcessTagsHash:  p.GetProcessTagsHash(),
	}
	payload.Stats = deepCopyStatsBucket(p.Stats)
	return payload
}

func deepCopyStatsBucket(s []*pb.ClientStatsBucket) []*pb.ClientStatsBucket {
	if s == nil {
		return nil
	}
	bucket := make([]*pb.ClientStatsBucket, len(s))
	for i, b := range s {
		bucket[i] = &pb.ClientStatsBucket{
			Start:          b.GetStart(),
			Duration:       b.GetDuration(),
			AgentTimeShift: b.GetAgentTimeShift(),
		}
		bucket[i].Stats = deepCopyGroupedStats(b.Stats)
	}
	return bucket
}

func deepCopyGroupedStats(s []*pb.ClientGroupedStats) []*pb.ClientGroupedStats {
	if s == nil {
		return nil
	}
	stats := make([]*pb.ClientGroupedStats, len(s))
	for i, b := range s {
		if b == nil {
			stats[i] = nil
			continue
		}

		stats[i] = &pb.ClientGroupedStats{
			Service:              b.GetService(),
			Name:                 b.GetName(),
			Resource:             b.GetResource(),
			HTTPStatusCode:       b.GetHTTPStatusCode(),
			Type:                 b.GetType(),
			DBType:               b.GetDBType(),
			Hits:                 b.GetHits(),
			Errors:               b.GetErrors(),
			Duration:             b.GetDuration(),
			Synthetics:           b.GetSynthetics(),
			TopLevelHits:         b.GetTopLevelHits(),
			SpanKind:             b.GetSpanKind(),
			PeerTags:             b.GetPeerTags(),
			ServiceSource:        b.GetServiceSource(),
			IsTraceRoot:          b.GetIsTraceRoot(),
			GRPCStatusCode:       b.GetGRPCStatusCode(),
			HTTPMethod:           b.GetHTTPMethod(),
			HTTPEndpoint:         b.GetHTTPEndpoint(),
			AdditionalMetricTags: b.GetAdditionalMetricTags(),
		}
		if b.OkSummary != nil {
			stats[i].OkSummary = make([]byte, len(b.OkSummary))
			copy(stats[i].OkSummary, b.OkSummary)
		}
		if b.ErrorSummary != nil {
			stats[i].ErrorSummary = make([]byte, len(b.ErrorSummary))
			copy(stats[i].ErrorSummary, b.ErrorSummary)
		}
	}
	return stats
}

// degenerateSketchBytes returns an encoded sketch whose index mapping has a
// gamma large enough that its bucket lower bounds overflow to +Inf. sketches-go
// only rejects gamma <= 1, so this decodes successfully; re-mapping it onto the
// agent's mapping used to index out of the bounds of a collapsing store and
// panic. Two bin counts are required: a single-bin sketch is re-mapped through a
// path that does not compute a lower bound.
func degenerateSketchBytes(t *testing.T) []byte {
	t.Helper()
	msg := &sketchpb.DDSketch{
		Mapping: &sketchpb.IndexMapping{
			Gamma:         math.MaxFloat64,
			Interpolation: sketchpb.IndexMapping_NONE,
		},
		PositiveValues: &sketchpb.Store{BinCounts: map[int32]float64{1: 1, 2: 1}},
		NegativeValues: &sketchpb.Store{},
	}
	data, err := proto.Marshal(msg)
	require.NoError(t, err)
	return data
}

func TestValidMapping(t *testing.T) {
	canonical, err := mapping.NewLogarithmicMapping(relativeAccuracy)
	require.NoError(t, err)
	finer, err := mapping.NewLogarithmicMapping(0.005)
	require.NoError(t, err)
	// Passes the gamma > 1 check in sketches-go but is degenerate: both
	// indexable bounds come out finite (4 and 0) yet inverted, and the relative
	// accuracy is 1.
	overflowing, err := mapping.NewLogarithmicMappingWithGamma(math.MaxFloat64, 0)
	require.NoError(t, err)
	coarse, err := mapping.NewLogarithmicMapping(0.9)
	require.NoError(t, err)

	for _, tc := range []struct {
		name  string
		m     mapping.IndexMapping
		valid bool
	}{
		{"nil", nil, false},
		{"canonical", canonical, true},
		{"finer", finer, true},
		{"overflowing gamma", overflowing, false},
		{"too coarse", coarse, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.valid, validMapping(tc.m))
		})
	}
}

func TestNormalizeSketch(t *testing.T) {
	t.Run("nil", func(t *testing.T) {
		s, err := normalizeSketch(nil)
		assert.NoError(t, err)
		assert.Nil(t, s)
	})

	t.Run("canonical mapping is returned as is", func(t *testing.T) {
		in, err := ddsketch.LogCollapsingLowestDenseDDSketch(relativeAccuracy, maxNumBins)
		require.NoError(t, err)
		require.NoError(t, in.Add(1))
		out, err := normalizeSketch(in)
		assert.NoError(t, err)
		assert.Same(t, in, out)
	})

	t.Run("finer mapping is normalized", func(t *testing.T) {
		in, err := ddsketch.LogCollapsingLowestDenseDDSketch(0.005, maxNumBins)
		require.NoError(t, err)
		require.NoError(t, in.Add(1))
		require.NoError(t, in.Add(1000))
		out, err := normalizeSketch(in)
		require.NoError(t, err)
		require.NotNil(t, out)
		assert.True(t, out.IndexMapping.Equals(ddsketchMapping))
		assert.Equal(t, 2.0, out.GetCount())
	})

	t.Run("degenerate mapping is rejected", func(t *testing.T) {
		in, err := decodeSketch(degenerateSketchBytes(t))
		require.NoError(t, err)
		require.NotNil(t, in)
		out, err := normalizeSketch(in)
		assert.Error(t, err)
		assert.Nil(t, out)
	})
}

func TestMergeSketchDegenerate(t *testing.T) {
	raw := degenerateSketchBytes(t)

	t.Run("no existing sketch", func(t *testing.T) {
		out, err := mergeSketch(nil, raw)
		assert.Error(t, err)
		assert.Nil(t, out)
	})

	t.Run("existing sketch is preserved", func(t *testing.T) {
		s1 := generateTestSketch(t)
		count := s1.GetCount()
		out, err := mergeSketch(s1, raw)
		assert.Error(t, err)
		assert.Same(t, s1, out)
		assert.Equal(t, count, out.GetCount())
	})
}

// TestAggregatorDegenerateSketch covers the full aggregation path: a client
// sends the same degenerate sketch twice, so the second payload forces the
// aggregator to decode and re-map the first one. The counts must survive and
// only the distributions are dropped.
func TestAggregatorDegenerateSketch(t *testing.T) {
	a := newTestAggregator()
	msw := &mockStatsWriter{}
	a.writer = msw
	testTime := time.Unix(time.Now().Unix(), 0)
	raw := degenerateSketchBytes(t)
	k := BucketsAggregationKey{Service: "s", Name: "n", Resource: "r"}

	for range 2 {
		p := payloadWithCounts(testTime, k, "", "test-version", "", "", "", 11, 7, 100)
		p.Stats[0].Stats[0].OkSummary = raw
		p.Stats[0].Stats[0].ErrorSummary = raw
		a.add(testTime, p)
	}

	a.flushOnTime(testTime.Add(oldestBucketStart + time.Nanosecond))
	require.Len(t, msw.payloads, 1)
	stats := msw.payloads[0].Stats[0].Stats[0].Stats
	require.Len(t, stats, 1)
	assert.Equal(t, uint64(22), stats[0].Hits)
	assert.Equal(t, uint64(14), stats[0].Errors)
	assert.Equal(t, uint64(200), stats[0].Duration)
	assert.Nil(t, stats[0].OkSummary)
	assert.Nil(t, stats[0].ErrorSummary)
	assert.Len(t, a.buckets, 0)
}

// TestAggregatorAddRecovers checks that a panic while aggregating one payload
// drops that payload instead of taking down the trace-agent, and that the
// aggregator's lock is released so later payloads still go through.
func TestAggregatorAddRecovers(t *testing.T) {
	a := newTestAggregator()
	msw := &mockStatsWriter{}
	a.writer = msw
	testTime := time.Unix(time.Now().Unix(), 0)

	assert.NotPanics(t, func() { a.add(testTime, nil) })

	k := BucketsAggregationKey{Service: "s"}
	a.add(testTime, payloadWithCounts(testTime, k, "", "test-version", "", "", "", 11, 7, 100))
	a.flushOnTime(testTime.Add(oldestBucketStart + time.Nanosecond))
	require.Len(t, msw.payloads, 1)
	stats := msw.payloads[0].Stats[0].Stats[0].Stats
	require.Len(t, stats, 1)
	assert.Equal(t, uint64(11), stats[0].Hits)
}

// TestAggregationPubSubIdentityPeerTags checks that client-computed stats keep topic-only,
// subscription-only and both-known observations apart, including cross-project pairs.
func TestAggregationPubSubIdentityPeerTags(t *testing.T) {
	const (
		topic        = "gcp.pubsub.topic.name:projects/commerce/topics/orders"
		subscription = "gcp.pubsub.subscription.name:projects/analytics/subscriptions/warehouse-orders"
	)
	a := newTestAggregator()
	msw := &mockStatsWriter{}
	a.writer = msw
	testTime := time.Unix(time.Now().Unix(), 0)
	p := payloadWithCounts(testTime, BucketsAggregationKey{Service: "svc", Name: "pubsub.request", SpanKind: "consumer"}, "", "v", "img", "sha", "go", 1, 0, 10)
	base := p.Stats[0].Stats[0]
	p.Stats[0].Stats = nil
	for _, peerTags := range [][]string{{topic}, {subscription}, {subscription, topic}} {
		g := proto.Clone(base).(*pb.ClientGroupedStats)
		g.PeerTags = peerTags
		p.Stats[0].Stats = append(p.Stats[0].Stats, g)
	}
	a.add(testTime, p)
	a.flushOnTime(testTime.Add(oldestBucketStart + time.Nanosecond))
	require.Len(t, msw.payloads, 1)
	var got [][]string
	for _, g := range msw.payloads[0].Stats[0].Stats[0].Stats {
		got = append(got, g.PeerTags)
	}
	assert.ElementsMatch(t, [][]string{{topic}, {subscription}, {subscription, topic}}, got)
}

func TestAggregationPeerK8sScope(t *testing.T) {
	uidTag := "peer.k8s.cluster.uid:" + testClusterUID
	// ContainerTags knows knownCID, returns no tags for untaggedCID, and fails for any other container.
	const (
		knownCID    = "known-container"
		untaggedCID = "untagged-container"
		unknownCID  = "unknown-container"
	)
	// aggregate sends p through a new aggregator and returns the peer tags of
	// the flushed grouped stats, along with the number of container tags lookups.
	aggregate := func(t *testing.T, configure func(*config.AgentConfig), p *pb.ClientStatsPayload) ([]string, int) {
		lookups := 0
		conf := &config.AgentConfig{
			PeerTagsAggregation: true,
			PeerTagsK8sScope:    true,
			KubeClusterUID:      func() string { return testClusterUID },
			ContainerTags: func(cid string) ([]string, error) {
				lookups++
				if cid == untaggedCID {
					return nil, nil
				}
				if cid != knownCID {
					return nil, errors.New("unknown container")
				}
				return []string{"kube_namespace:tagger-ns", "image_tag:1"}, nil
			},
		}
		if configure != nil {
			configure(conf)
		}
		a := newTestAggregator()
		msw := &mockStatsWriter{}
		a.writer = msw
		a.conf = conf
		testTime := time.Unix(time.Now().Unix(), 0)
		p.Stats[0].Start = uint64(testTime.UnixNano())
		a.add(testTime, p)
		a.flushOnTime(testTime.Add(oldestBucketStart + time.Nanosecond))
		require.Len(t, msw.payloads, 1)
		require.Len(t, msw.payloads[0].Stats, 1)
		require.Len(t, msw.payloads[0].Stats[0].Stats[0].Stats, 1)
		return msw.payloads[0].Stats[0].Stats[0].Stats[0].PeerTags, lookups
	}
	// payloadFrom is a payload sent by containerID, with the given payload tags.
	payloadFrom := func(containerID string, tags []string, peerTags ...string) *pb.ClientStatsPayload {
		p := payloadWithCounts(time.Now(), BucketsAggregationKey{Service: "caller", Name: "http.request", SpanKind: "client"}, containerID, "v1", "img", "sha", "go", 1, 0, 10)
		p.Tags = tags
		p.Stats[0].Stats[0].PeerTags = peerTags
		return p
	}
	payload := func(peerTags ...string) *pb.ClientStatsPayload {
		return payloadFrom(knownCID, nil, peerTags...)
	}

	for _, tc := range []struct {
		name     string
		peerTags []string
		expected []string
	}{
		{
			name:     "service FQDN",
			peerTags: []string{"peer.service:orders", "peer.hostname:orders.shop.svc.cluster.local"},
			expected: []string{"peer.hostname:orders.shop.svc.cluster.local", uidTag, "peer.k8s.namespace:shop", "peer.service:orders"},
		},
		{
			name:     "out.host",
			peerTags: []string{"out.host:orders.shop.svc"},
			expected: []string{"out.host:orders.shop.svc", uidTag, "peer.k8s.namespace:shop"},
		},
		{
			name:     "network.destination.name",
			peerTags: []string{"network.destination.name:orders.shop.svc.cluster.local"},
			expected: []string{"network.destination.name:orders.shop.svc.cluster.local", uidTag, "peer.k8s.namespace:shop"},
		},
		{
			name:     "server.address",
			peerTags: []string{"server.address:pod-0.orders.shop.svc"},
			expected: []string{uidTag, "peer.k8s.namespace:shop", "server.address:pod-0.orders.shop.svc"},
		},
		{
			name:     "grpc.host with port",
			peerTags: []string{"grpc.host:orders.shop.svc:50051"},
			expected: []string{"grpc.host:orders.shop.svc:50051", uidTag, "peer.k8s.namespace:shop"},
		},
		{
			name:     "higher precedence external hostname",
			peerTags: []string{"out.host:orders.shop.svc", "server.address:api.example.org"},
			expected: []string{"out.host:orders.shop.svc", "server.address:api.example.org"},
		},
		{
			name:     "empty peer.hostname",
			peerTags: []string{"peer.hostname:", "out.host:orders.shop.svc"},
			expected: []string{"out.host:orders.shop.svc", "peer.hostname:", uidTag, "peer.k8s.namespace:shop"},
		},
		{
			name:     "service and namespace: ambiguous with a headless service pod",
			peerTags: []string{"peer.hostname:orders.shop"},
			expected: []string{"peer.hostname:orders.shop"},
		},
		{
			name:     "bare grpc.host with port and caller namespace",
			peerTags: []string{"grpc.host:orders:50051"},
			expected: []string{"grpc.host:orders:50051", uidTag, "peer.k8s.namespace:tagger-ns"},
		},
		{
			name:     "empty peer.hostname before a bare name",
			peerTags: []string{"peer.hostname:", "out.host:svc"},
			expected: []string{"out.host:svc", "peer.hostname:", uidTag, "peer.k8s.namespace:tagger-ns"},
		},
		{
			name:     "localhost does not resolve the caller namespace",
			peerTags: []string{"peer.hostname:localhost"},
			expected: []string{"peer.hostname:localhost"},
		},
		{
			name:     "scheme",
			peerTags: []string{"grpc.host:dns:///orders.shop.svc"},
			expected: []string{"grpc.host:dns:///orders.shop.svc"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			peerTags, _ := aggregate(t, nil, payload(tc.peerTags...))
			assert.Equal(t, tc.expected, peerTags)
		})
	}
	t.Run("bare service with namespace from container tags", func(t *testing.T) {
		peerTags, lookups := aggregate(t, nil, payload("peer.hostname:orders"))
		assert.Equal(t, []string{"peer.hostname:orders", uidTag, "peer.k8s.namespace:tagger-ns"}, peerTags)
		assert.Equal(t, 1, lookups)
	})
	t.Run("Agent container tags preferred over payload tags", func(t *testing.T) {
		peerTags, lookups := aggregate(t, nil, payloadFrom(knownCID, []string{"kube_namespace:payload-ns"}, "peer.hostname:orders"))
		assert.Equal(t, []string{"peer.hostname:orders", uidTag, "peer.k8s.namespace:tagger-ns"}, peerTags)
		assert.Equal(t, 1, lookups)
	})
	t.Run("payload tags for unknown container", func(t *testing.T) {
		peerTags, _ := aggregate(t, nil, payloadFrom(unknownCID, []string{"kube_namespace:payload-ns"}, "peer.hostname:orders"))
		assert.Equal(t, []string{"peer.hostname:orders", uidTag, "peer.k8s.namespace:payload-ns"}, peerTags)
	})
	t.Run("container tags resolved once", func(t *testing.T) {
		p := payload("peer.hostname:orders")
		p.Version = ""
		peerTags, lookups := aggregate(t, nil, p)
		assert.Equal(t, []string{"peer.hostname:orders", uidTag, "peer.k8s.namespace:tagger-ns"}, peerTags)
		assert.Equal(t, 1, lookups)
	})
	t.Run("failed or empty container tags lookup not repeated", func(t *testing.T) {
		for _, cid := range []string{unknownCID, untaggedCID} {
			p := payloadFrom(cid, []string{"kube_namespace:payload-ns"}, "peer.hostname:orders")
			p.Version = ""
			peerTags, lookups := aggregate(t, nil, p)
			assert.Equal(t, []string{"peer.hostname:orders", uidTag, "peer.k8s.namespace:payload-ns"}, peerTags, cid)
			assert.Equal(t, 1, lookups, cid)
		}
	})
	t.Run("bare service with unknown container", func(t *testing.T) {
		peerTags, _ := aggregate(t, nil, payloadFrom(unknownCID, nil, "peer.hostname:orders"))
		assert.Equal(t, []string{"peer.hostname:orders"}, peerTags)
	})
	t.Run("bare service without container", func(t *testing.T) {
		peerTags, _ := aggregate(t, nil, payloadFrom("", nil, "peer.hostname:orders"))
		assert.Equal(t, []string{"peer.hostname:orders"}, peerTags)
	})
	t.Run("caller namespace not needed", func(t *testing.T) {
		peerTags, lookups := aggregate(t, nil, payload("peer.hostname:orders.shop.svc"))
		assert.Equal(t, []string{"peer.hostname:orders.shop.svc", uidTag, "peer.k8s.namespace:shop"}, peerTags)
		assert.Zero(t, lookups)
		peerTags, lookups = aggregate(t, nil, payload("peer.hostname:orders.shop"))
		assert.Equal(t, []string{"peer.hostname:orders.shop"}, peerTags)
		assert.Zero(t, lookups)
	})
	t.Run("no peer tags", func(t *testing.T) {
		peerTags, lookups := aggregate(t, nil, payload())
		assert.Nil(t, peerTags)
		assert.Zero(t, lookups)
	})
	for name, configure := range map[string]func(*config.AgentConfig){
		"cluster UID unknown":            func(c *config.AgentConfig) { c.KubeClusterUID = func() string { return "" } },
		"not in Kubernetes":              func(c *config.AgentConfig) { c.KubeClusterUID = nil },
		"opted out":                      func(c *config.AgentConfig) { c.PeerTagsK8sScope = false },
		"peer tags aggregation disabled": func(c *config.AgentConfig) { c.PeerTagsAggregation = false },
	} {
		t.Run(name, func(t *testing.T) {
			peerTags, lookups := aggregate(t, configure, payload("peer.hostname:orders"))
			assert.Equal(t, []string{"peer.hostname:orders"}, peerTags)
			assert.Zero(t, lookups)
		})
	}
	t.Run("scoped payloads aggregate together", func(t *testing.T) {
		a := newTestAggregator()
		msw := &mockStatsWriter{}
		a.writer = msw
		a.conf = &config.AgentConfig{PeerTagsAggregation: true, PeerTagsK8sScope: true, KubeClusterUID: func() string { return testClusterUID }}
		testTime := time.Unix(time.Now().Unix(), 0)
		for range 2 {
			p := payload("peer.hostname:orders.shop.svc")
			p.Stats[0].Start = uint64(testTime.UnixNano())
			a.add(testTime, p)
		}
		a.flushOnTime(testTime.Add(oldestBucketStart + time.Nanosecond))
		require.Len(t, msw.payloads, 1)
		groups := msw.payloads[0].Stats[0].Stats[0].Stats
		require.Len(t, groups, 1)
		assert.Equal(t, uint64(2), groups[0].Hits)
		assert.Equal(t, []string{"peer.hostname:orders.shop.svc", uidTag, "peer.k8s.namespace:shop"}, groups[0].PeerTags)
	})
}
