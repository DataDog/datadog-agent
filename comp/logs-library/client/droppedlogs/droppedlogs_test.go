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

var testTarget = metrics.DropTarget{Host: "intake.example.com", Main: true}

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

// Only the first reliable, non-failover endpoint is the one the customer's org reads.
func TestTargetMain(t *testing.T) {
	assert.True(t, Target("a", true, 0, false).Main)
	assert.False(t, Target("a", true, 1, false).Main, "reliable additional endpoint")
	assert.False(t, Target("a", false, 0, false).Main, "is_reliable: false")
	assert.False(t, Target("a", true, 0, true).Main, "failover")
	assert.Equal(t, "a", Target("a", true, 0, false).Host)
	assert.Equal(t, metrics.DropTarget{Main: true}, BeforeSending)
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
