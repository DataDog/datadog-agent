// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package info

import (
	"bytes"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/DataDog/datadog-agent/pkg/trace/log"
	"github.com/DataDog/datadog-agent/pkg/trace/teststatsd"

	"github.com/DataDog/datadog-agent/pkg/trace/sampler"

	"github.com/stretchr/testify/assert"
)

func TestTracesDropped(t *testing.T) {
	s := TracesDropped{}
	s.DecodingError.Store(1)
	s.ForeignSpan.Store(1)
	s.TraceIDZero.Store(1)
	s.SpanIDZero.Store(1)

	t.Run("tagValues", func(t *testing.T) {
		assert.Equal(t, map[string]int64{
			"empty_trace":                0,
			"payload_too_large":          0,
			"decoding_error":             1,
			"foreign_span":               1,
			"msgp_short_bytes":           0,
			"duplicate_streaming_string": 0,
			"trace_id_zero":              1,
			"span_id_zero":               1,
			"timeout":                    0,
			"unexpected_eof":             0,
		}, s.tagValues())
	})

	t.Run("String", func(t *testing.T) {
		assert.Equal(t, "decoding_error:1, foreign_span:1, span_id_zero:1, trace_id_zero:1", s.String())
	})
}

func TestSpansMalformed(t *testing.T) {
	s := SpansMalformed{}
	s.ServiceEmpty.Store(1)
	s.ResourceEmpty.Store(1)
	s.ServiceInvalid.Store(1)
	s.SpanNameTruncate.Store(1)
	s.TypeTruncate.Store(1)

	t.Run("tagValues", func(t *testing.T) {
		assert.Equal(t, map[string]int64{
			"span_name_invalid":        0,
			"span_name_empty":          0,
			"service_truncate":         0,
			"peer_service_truncate":    0,
			"peer_service_invalid":     0,
			"base_service_truncate":    0,
			"base_service_invalid":     0,
			"invalid_start_date":       0,
			"invalid_http_status_code": 0,
			"invalid_duration":         0,
			"duplicate_span_id":        0,
			"service_empty":            1,
			"resource_empty":           1,
			"service_invalid":          1,
			"span_name_truncate":       1,
			"type_truncate":            1,
		}, s.tagValues())
	})

	t.Run("String", func(t *testing.T) {
		assert.Equal(t, "resource_empty:1, service_empty:1, service_invalid:1, span_name_truncate:1, type_truncate:1", s.String())
	})
}

func TestStatsTags(t *testing.T) {
	assert.Equal(t, (&Tags{
		Lang:            "go",
		LangVersion:     "1.14",
		LangVendor:      "gov",
		Interpreter:     "goi",
		TracerVersion:   "1.21.0",
		EndpointVersion: "v0.4",
	}).toArray(), []string{
		"lang:go",
		"lang_version:1.14",
		"lang_vendor:gov",
		"interpreter:goi",
		"tracer_version:1.21.0",
		"endpoint_version:v0.4",
	})
}

func TestSamplingPriorityStats(t *testing.T) {
	s := samplingPriorityStats{}
	s.counts[0].Store(1)
	s.counts[10].Store(2)
	s.counts[20].Store(3)

	t.Run("TagValues", func(t *testing.T) {
		assert.Equal(t, map[string]int64{
			"-10": 1,
			"0":   2,
			"10":  3,
		}, s.TagValues())
	})

	t.Run("reset", func(t *testing.T) {
		s.reset()
		assert.Equal(t, map[string]int64{}, s.TagValues())
	})

	s2 := samplingPriorityStats{}
	t.Run("CountSamplingPriority", func(t *testing.T) {
		for i := -10; i <= 10; i++ {
			for j := 0; j <= i+10; j++ {
				s2.CountSamplingPriority(sampler.SamplingPriority(i))
			}
		}
		assert.Equal(t, map[string]int64{
			"-10": 1,
			"-9":  2,
			"-8":  3,
			"-7":  4,
			"-6":  5,
			"-5":  6,
			"-4":  7,
			"-3":  8,
			"-2":  9,
			"-1":  10,
			"0":   11,
			"1":   12,
			"2":   13,
			"3":   14,
			"4":   15,
			"5":   16,
			"6":   17,
			"7":   18,
			"8":   19,
			"9":   20,
			"10":  21,
		}, s2.TagValues())
	})

	s3 := samplingPriorityStats{}
	s3.counts[0].Store(1)
	s3.counts[10].Store(2)
	s3.counts[20].Store(3)
	s4 := samplingPriorityStats{}
	s4.counts[1].Store(1)
	s4.counts[10].Store(5)
	s4.counts[19].Store(10)
	t.Run("update", func(t *testing.T) {
		s3.update(&s4)
		assert.Equal(t, map[string]int64{
			"-10": 1,
			"-9":  1,
			"0":   7,
			"9":   10,
			"10":  3,
		}, s3.TagValues())
	})
}

func TestReceiverStats(t *testing.T) {
	statsclient := &teststatsd.Client{}
	tags := Tags{
		Lang:            "go",
		LangVersion:     "1.12",
		LangVendor:      "gov",
		Interpreter:     "gcc",
		TracerVersion:   "1.33",
		EndpointVersion: "v0.4",
		Service:         "service",
	}
	testStats := func() *ReceiverStats {
		stats := Stats{}
		stats.TracesReceived.Store(1)
		stats.TracesFiltered.Store(4)
		stats.TracesPriorityNone.Store(5)
		stats.TracesPerSamplingPriority = samplingPriorityStats{}
		stats.TracesPerSamplingPriority.counts[maxAbsPriority+0].Store(1)
		stats.TracesPerSamplingPriority.counts[maxAbsPriority+1].Store(2)
		stats.TracesPerSamplingPriority.counts[maxAbsPriority+2].Store(3)
		stats.TracesPerSamplingPriority.counts[maxAbsPriority+3].Store(4)
		stats.TracesPerSamplingPriority.counts[maxAbsPriority+4].Store(5)
		stats.ClientDroppedP0Traces.Store(7)
		stats.ClientDroppedP0Spans.Store(8)
		stats.TracesBytes.Store(9)
		stats.SpansReceived.Store(10)
		stats.SpansDropped.Store(11)
		stats.SpansFiltered.Store(12)
		stats.EventsExtracted.Store(13)
		stats.EventsSampled.Store(14)
		stats.PayloadAccepted.Store(15)
		stats.PayloadRefused.Store(16)
		stats.TracesDropped = &TracesDropped{}
		stats.TracesDropped.DecodingError.Store(1)
		stats.TracesDropped.PayloadTooLarge.Store(2)
		stats.TracesDropped.EmptyTrace.Store(3)
		stats.TracesDropped.TraceIDZero.Store(4)
		stats.TracesDropped.SpanIDZero.Store(5)
		stats.TracesDropped.ForeignSpan.Store(6)
		stats.TracesDropped.Timeout.Store(7)
		stats.TracesDropped.EOF.Store(8)
		stats.TracesDropped.MSGPShortBytes.Store(9)
		stats.TracesDropped.DuplicateStreamingString.Store(10)
		stats.SpansMalformed = &SpansMalformed{}
		stats.SpansMalformed.DuplicateSpanID.Store(1)
		stats.SpansMalformed.ServiceEmpty.Store(2)
		stats.SpansMalformed.ServiceTruncate.Store(3)
		stats.SpansMalformed.ServiceInvalid.Store(4)
		stats.SpansMalformed.SpanNameEmpty.Store(5)
		stats.SpansMalformed.SpanNameTruncate.Store(6)
		stats.SpansMalformed.PeerServiceTruncate.Store(7)
		stats.SpansMalformed.PeerServiceInvalid.Store(8)
		stats.SpansMalformed.BaseServiceTruncate.Store(9)
		stats.SpansMalformed.BaseServiceInvalid.Store(10)
		stats.SpansMalformed.SpanNameInvalid.Store(11)
		stats.SpansMalformed.ResourceEmpty.Store(12)
		stats.SpansMalformed.TypeTruncate.Store(13)
		stats.SpansMalformed.InvalidStartDate.Store(14)
		stats.SpansMalformed.InvalidDuration.Store(15)
		stats.SpansMalformed.InvalidHTTPStatusCode.Store(16)
		return &ReceiverStats{
			Stats: map[Tags]*TagStats{
				tags: {
					Tags:  tags,
					Stats: stats,
				},
			},
		}
	}

	t.Run("PublishAndReset", func(t *testing.T) {
		rs := testStats()
		rs.PublishAndReset(statsclient)
		assert.EqualValues(t, 45, len(statsclient.CountCalls))
		assertStatsAreReset(t, rs)

		// Each per-reason metric must carry the counter's value, not a
		// re-read of the counter after it was reset.
		want := testStats().Stats[tags]
		for metric, wantValues := range map[string]map[string]int64{
			"datadog.trace_agent.normalizer.traces_dropped":  want.TracesDropped.tagValues(),
			"datadog.trace_agent.normalizer.spans_malformed": want.SpansMalformed.tagValues(),
		} {
			got := map[string]int64{}
			for _, call := range statsclient.CountCalls {
				if call.Name != metric {
					continue
				}
				reason := strings.TrimPrefix(call.Tags[len(call.Tags)-1], "reason:")
				got[reason] = int64(call.Value)
			}
			assert.Equal(t, wantValues, got, metric)
		}
	})

	t.Run("update", func(t *testing.T) {
		stats := NewReceiverStats(false)
		newstats := testStats()
		stats.Acc(newstats)
		assert.EqualValues(t, stats, newstats)
	})

	t.Run("LogAndResetStats", func(t *testing.T) {
		var b bytes.Buffer
		log.SetLogger(log.NewBufferLogger(&b))

		rs := testStats()
		rs.LogAndResetStats()

		log.Flush()
		logs := strings.Split(b.String(), "\n")
		assert.Equal(t, "[DEBUG] [lang:go lang_version:1.12 lang_vendor:gov interpreter:gcc tracer_version:1.33 endpoint_version:v0.4 service:service] -> traces received: 1, traces filtered: 4, traces amount: 9 bytes, events extracted: 13, events sampled: 14",
			logs[0])
		assert.Equal(t, "[WARN] [lang:go lang_version:1.12 lang_vendor:gov interpreter:gcc tracer_version:1.33 endpoint_version:v0.4 service:service] -> traces_dropped(decoding_error:1, duplicate_streaming_string:10, empty_trace:3, foreign_span:6, msgp_short_bytes:9, payload_too_large:2, span_id_zero:5, timeout:7, trace_id_zero:4, unexpected_eof:8), spans_malformed(base_service_invalid:10, base_service_truncate:9, duplicate_span_id:1, invalid_duration:15, invalid_http_status_code:16, invalid_start_date:14, peer_service_invalid:8, peer_service_truncate:7, resource_empty:12, service_empty:2, service_invalid:4, service_truncate:3, span_name_empty:5, span_name_invalid:11, span_name_truncate:6, type_truncate:13). Enable debug logging for more details.",
			logs[1])

		assertStatsAreReset(t, rs)
	})
}

func TestReceiverStatsZeroValueStatsNotPublished(t *testing.T) {
	statsclient := &teststatsd.Client{}
	tags := Tags{
		Lang:            "go",
		LangVersion:     "1.12",
		LangVendor:      "gov",
		Interpreter:     "gcc",
		TracerVersion:   "1.33",
		EndpointVersion: "v0.4",
		Service:         "service",
	}
	testStats := func() *ReceiverStats {
		stats := NewStats()
		stats.TracesReceived.Store(1)
		stats.TracesFiltered.Store(8)
		return &ReceiverStats{
			Stats: map[Tags]*TagStats{
				tags: {
					Tags:  tags,
					Stats: stats,
				},
			},
			SendAllStats: false,
		}
	}

	t.Run("PublishAndReset", func(t *testing.T) {
		rs := testStats()
		rs.PublishAndReset(statsclient)
		// Non-zero stats for some fields aren't published so only 9 here
		assert.EqualValues(t, 9, len(statsclient.CountCalls))
		assertStatsAreReset(t, rs)
	})
}

func TestReceiverStatsMaxTagStats(t *testing.T) {
	// tagsFor builds a distinct tag combination per i, as requests reporting
	// distinct Datadog-Meta-Tracer-Version values would.
	tagsFor := func(i int) Tags {
		return Tags{Lang: "go", TracerVersion: fmt.Sprintf("1.%d.0", i)}
	}

	t.Run("upToLimit", func(t *testing.T) {
		rs := NewReceiverStats(false)
		for i := 0; i < maxTagStats; i++ {
			rs.GetTagStats(tagsFor(i))
		}
		assert.Equal(t, maxTagStats, len(rs.Stats))
	})

	t.Run("resetAtLimit", func(t *testing.T) {
		rs := NewReceiverStats(false)
		for i := 0; i < maxTagStats; i++ {
			rs.GetTagStats(tagsFor(i))
		}

		// the combination which does not fit empties the map, so the map never
		// holds more than maxTagStats entries however many arrive
		ts := rs.GetTagStats(tagsFor(maxTagStats))
		assert.Equal(t, 1, len(rs.Stats))
		assert.Contains(t, rs.Stats, tagsFor(maxTagStats))

		// the caller still gets the entry which is in the map, so its counters
		// are published
		ts.TracesReceived.Inc()
		assert.EqualValues(t, 1, rs.GetTagStats(tagsFor(maxTagStats)).TracesReceived.Load())
	})

	t.Run("knownTagsNeverReachLimit", func(t *testing.T) {
		// traffic which reports an already known tag combination does not grow
		// the map, so a busy Agent with few tracers never resets
		rs := NewReceiverStats(false)
		for i := 0; i < maxTagStats*2; i++ {
			rs.GetTagStats(tagsFor(0)).TracesReceived.Inc()
		}

		assert.Equal(t, 1, len(rs.Stats))
		assert.EqualValues(t, maxTagStats*2, rs.GetTagStats(tagsFor(0)).TracesReceived.Load())
	})
}

func assertStatsAreReset(t *testing.T, rs *ReceiverStats) {
	for _, tagstats := range rs.Stats {
		stats := tagstats.Stats
		all := reflect.ValueOf(stats)
		for i := 0; i < all.NumField(); i++ {
			v := all.Field(i)
			if v.Kind() == reflect.Pointer {
				v = v.Elem()
			}
			assert.True(t, v.IsZero(), fmt.Sprintf("field %q not reset", all.Type().Field(i).Name))
		}
	}
}
