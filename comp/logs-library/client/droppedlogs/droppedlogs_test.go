// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package droppedlogs

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/comp/logs-library/metrics"
	"github.com/DataDog/datadog-agent/comp/logs/agent/config"
	"github.com/DataDog/datadog-agent/pkg/logs/message"
	"github.com/DataDog/datadog-agent/pkg/logs/sources"
)

var testTarget = metrics.DropTarget{Kind: metrics.EndpointMain, Host: "intake.example.com"}

func meta(cfg *config.LogsConfig, size int) *message.MessageMetadata {
	return &message.MessageMetadata{Origin: message.NewOrigin(sources.NewLogSource("test", cfg)), RawDataLen: size}
}

func TestRecordDroppedPayloadAttributesPerOrigin(t *testing.T) {
	metrics.ResetDroppedLogsForTest()
	t.Cleanup(metrics.ResetDroppedLogsForTest)

	RecordPayload(&message.Payload{MessageMetas: []*message.MessageMetadata{
		meta(&config.LogsConfig{Source: "nginx", Service: "web"}, 100),
		meta(&config.LogsConfig{Source: "nginx", Service: "web"}, 20),
		meta(&config.LogsConfig{Source: "nginx", Service: "api"}, 5),
	}}, metrics.DropReasonAuth, testTarget)

	got := metrics.DroppedLogsSnapshot()
	require.Len(t, got, 2)
	assert.Equal(t, "web", got[0].Service, "largest first")
	assert.Equal(t, int64(2), got[0].Logs)
	assert.Equal(t, int64(120), got[0].Bytes)
	assert.Equal(t, "api", got[1].Service)
	assert.Equal(t, int64(1), got[1].Logs)
}

// DBM, NDM, network path and the other event-platform producers build messages
// with no Origin. They must never surface as lost logs.
func TestRecordDroppedPayloadSkipsEventPlatform(t *testing.T) {
	metrics.ResetDroppedLogsForTest()
	t.Cleanup(metrics.ResetDroppedLogsForTest)

	RecordPayload(&message.Payload{MessageMetas: []*message.MessageMetadata{
		{RawDataLen: 4096},
		{Origin: &message.Origin{}, RawDataLen: 4096},
		nil,
	}}, metrics.DropReasonAuth, testTarget)
	RecordPayload(nil, metrics.DropReasonAuth, testTarget)

	assert.Empty(t, metrics.DroppedLogsSnapshot())
}

func TestDropOriginFallbacks(t *testing.T) {
	tests := []struct {
		name string
		cfg  *config.LogsConfig
		want metrics.DropOrigin
	}{
		{"source and service", &config.LogsConfig{Source: "nginx", Service: "web"}, metrics.DropOrigin{Source: "nginx", Service: "web"}},
		{"service defaults to source", &config.LogsConfig{Source: "nginx"}, metrics.DropOrigin{Source: "nginx", Service: "nginx"}},
		{"integration name", &config.LogsConfig{IntegrationName: "postgres"}, metrics.DropOrigin{Source: "postgres", Service: "postgres"}},
		{"nothing set", &config.LogsConfig{}, metrics.DropOrigin{Source: "unknown", Service: "unknown"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, dropOrigin(message.NewOrigin(sources.NewLogSource("test", tc.cfg))))
		})
	}
}

// The endpoint's configuration says what it is. Additional and OPW endpoints are
// covered by the config package's accessor test: only it can build them.
func TestTargetFor(t *testing.T) {
	main := config.NewEndpoint("key", "api_key", "intake.example.com", 443, config.EmptyPathPrefix, true)
	assert.Equal(t, metrics.DropTarget{Kind: metrics.EndpointMain, Host: "intake.example.com"}, TargetFor(&main))
	assert.True(t, TargetFor(&main).Main())

	mrf := config.NewEndpoint("key", "multi_region_failover.api_key", "mrf.example.com", 443, config.EmptyPathPrefix, true)
	mrf.IsMRF = true
	assert.Equal(t, metrics.EndpointMRF, TargetFor(&mrf).Kind)
	assert.False(t, TargetFor(&mrf).Main(), "failover is never the main endpoint")

	assert.True(t, BeforeSending().Main(), "dropped before sending: the main endpoint never got it")
}

// A refusal arms the recorder; the next delivered payload ends that endpoint's
// refusal incidents and disarms it. Other reasons never arm it.
func TestRecorderDeliveredEndsRefusals(t *testing.T) {
	metrics.ResetDroppedLogsForTest()
	t.Cleanup(metrics.ResetDroppedLogsForTest)
	t.Cleanup(refusalFlags.Clear)
	payload := &message.Payload{MessageMetas: []*message.MessageMetadata{meta(&config.LogsConfig{Source: "nginx", Service: "web"}, 10)}}

	main := NewRecorder(testTarget)
	copyTo := NewRecorder(metrics.DropTarget{Kind: metrics.EndpointAdditional, Index: 0, Host: "intake.eu"})
	main.Drop(payload, metrics.DropReasonTooLarge)
	main.Drop(payload, metrics.DropReasonBufferFull)
	copyTo.Drop(payload, metrics.DropReasonAuth)
	require.Len(t, metrics.DroppedLogsSnapshot(), 3)

	copyTo.Delivered()
	reasons := func() []metrics.DropReason {
		var got []metrics.DropReason
		for _, s := range metrics.DroppedLogsSnapshot() {
			got = append(got, s.Reason)
		}
		return got
	}
	assert.ElementsMatch(t, []metrics.DropReason{metrics.DropReasonTooLarge, metrics.DropReasonBufferFull}, reasons(),
		"a good send to additional endpoint 0 ends only its own refusal")

	main.Delivered()
	assert.Equal(t, []metrics.DropReason{metrics.DropReasonBufferFull}, reasons(), "buffer_full waits for its quiet period")
	assert.False(t, main.refusalOpen.Load(), "disarmed")

	main.Drop(payload, metrics.DropReasonBufferFull)
	assert.False(t, main.refusalOpen.Load(), "only refusals arm it")
}

// Each logs pipeline has its own destination for the same endpoint. A refusal one
// of them records ends on a 2xx from any other.
func TestRecorderRefusalEndsOnAnyDestinationOfTheEndpoint(t *testing.T) {
	metrics.ResetDroppedLogsForTest()
	t.Cleanup(metrics.ResetDroppedLogsForTest)
	t.Cleanup(refusalFlags.Clear)
	payload := &message.Payload{MessageMetas: []*message.MessageMetadata{meta(&config.LogsConfig{Source: "nginx", Service: "web"}, 10)}}

	pipeline0 := NewRecorder(testTarget)
	pipeline1 := NewRecorder(testTarget)
	pipeline0.Drop(payload, metrics.DropReasonAuth)
	require.Len(t, metrics.DroppedLogsSnapshot(), 1)

	pipeline1.Delivered()
	assert.Empty(t, metrics.DroppedLogsSnapshot(), "the endpoint delivered again, so its refusal ended")
	assert.False(t, pipeline0.refusalOpen.Load(), "disarmed for every destination of the endpoint")
}

// The event platform forwarder (DBM, NDM, ...) builds its own destinations, and
// their recorders name the main endpoint too. A payload of theirs that is refused
// records no log line, so their next accepted payload must not end the logs
// intake's refusal incidents.
func TestRecorderEventPlatformRefusalNeverEndsLogsRefusals(t *testing.T) {
	metrics.ResetDroppedLogsForTest()
	t.Cleanup(metrics.ResetDroppedLogsForTest)
	t.Cleanup(refusalFlags.Clear)
	logs := &message.Payload{MessageMetas: []*message.MessageMetadata{meta(&config.LogsConfig{Source: "nginx", Service: "web"}, 10)}}
	dbm := &message.Payload{MessageMetas: []*message.MessageMetadata{{RawDataLen: 4096}}}

	logsMain := NewRecorder(testTarget)
	dbmMain := NewRecorder(metrics.DropTarget{Kind: metrics.EndpointMain, Host: "dbm-intake.example.com"})
	logsMain.Drop(logs, metrics.DropReasonTooLarge)
	dbmMain.Drop(dbm, metrics.DropReasonTooLarge)
	assert.False(t, dbmMain.refusalOpen.Load(), "a refusal that recorded no log line arms nothing")

	dbmMain.Delivered()
	got := metrics.DroppedLogsSnapshot()
	require.Len(t, got, 1, "the logs intake's 413 incident is still open")
	assert.Equal(t, metrics.DropReasonTooLarge, got[0].Reason)
}

// payloadOf builds a payload of lines spread evenly over origins.
func payloadOf(origins, lines int) *message.Payload {
	cfgs := make([]*config.LogsConfig, origins)
	for i := range cfgs {
		cfgs[i] = &config.LogsConfig{Source: fmt.Sprintf("source-%d", i), Service: "svc"}
	}
	metas := make([]*message.MessageMetadata, lines)
	for i := range metas {
		metas[i] = meta(cfgs[i%origins], 512)
	}
	return &message.Payload{MessageMetas: metas}
}

// The drop path for one payload, as a 403 or buffer-full storm hits it: attribute
// every line to its origin, then record once. ns/line is the cost per dropped log.
func BenchmarkRecordPayload(b *testing.B) {
	for _, bc := range []struct{ origins, lines int }{{1, 100}, {8, 100}, {1, 1000}} {
		payload := payloadOf(bc.origins, bc.lines)
		b.Run(fmt.Sprintf("origins=%d/lines=%d", bc.origins, bc.lines), func(b *testing.B) {
			metrics.ResetDroppedLogsForTest()
			b.Cleanup(metrics.ResetDroppedLogsForTest)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				RecordPayload(payload, metrics.DropReasonAuth, testTarget)
			}
			b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*bc.lines), "ns/line")
		})
	}

	b.Run("origins=8/lines=100/parallel", func(b *testing.B) {
		metrics.ResetDroppedLogsForTest()
		b.Cleanup(metrics.ResetDroppedLogsForTest)
		payload := payloadOf(8, 100)
		b.ReportAllocs()
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				RecordPayload(payload, metrics.DropReasonBufferFull, testTarget)
			}
		})
	})

	// Event platform payloads (DBM, NDM, ...) carry no Origin and must cost nothing.
	b.Run("event-platform/lines=100", func(b *testing.B) {
		metrics.ResetDroppedLogsForTest()
		b.Cleanup(metrics.ResetDroppedLogsForTest)
		metas := make([]*message.MessageMetadata, 100)
		for i := range metas {
			metas[i] = &message.MessageMetadata{RawDataLen: 512}
		}
		payload := &message.Payload{MessageMetas: metas}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			RecordPayload(payload, metrics.DropReasonAuth, testTarget)
		}
	})
}

// The delivered hook runs on every payload an endpoint accepts. With no open
// refusal it must cost one atomic load and no allocation; "after-refusal" pays for
// arming it and ending the endpoint's incidents, once per refusal.
// "after-refusal" stops the timer every iteration, so run it with a fixed count
// (-test.benchtime=200000x): a time-based run takes minutes.
func BenchmarkDelivered(b *testing.B) {
	b.Run("happy-path", func(b *testing.B) {
		r := NewRecorder(testTarget)
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			r.Delivered()
		}
	})

	b.Run("happy-path/parallel", func(b *testing.B) {
		r := NewRecorder(testTarget)
		b.ReportAllocs()
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				r.Delivered()
			}
		})
	})

	b.Run("after-refusal", func(b *testing.B) {
		metrics.ResetDroppedLogsForTest()
		b.Cleanup(metrics.ResetDroppedLogsForTest)
		r := NewRecorder(testTarget)
		payload := payloadOf(1, 1)
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			// The refusal itself is the drop path, measured by BenchmarkRecordPayload.
			b.StopTimer()
			r.Drop(payload, metrics.DropReasonAuth)
			b.StartTimer()
			r.Delivered()
		}
	})
}
