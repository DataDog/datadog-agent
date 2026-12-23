// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package processor

import (
	"math/rand"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/comp/logs-library/diagnostic"
	"github.com/DataDog/datadog-agent/comp/logs-library/metrics"
	"github.com/DataDog/datadog-agent/comp/logs-library/tagfilter"
	"github.com/DataDog/datadog-agent/comp/logs/agent/config"
	"github.com/DataDog/datadog-agent/pkg/logs/message"
	"github.com/DataDog/datadog-agent/pkg/logs/sources"
)

func randomString(r *rand.Rand, n int) string {
	alphabet := []string{"a", "Z", "0", " ", ":", ",", `"`, `\`, "<", ">", "&", "\n", "\r", "\t", "\b", "\f", "\x00", "\x1f",
		"\x7f", "é", "日本", " ", " ", "\U0001F600", "\xff", "\xc3", "\xe2\x82", "�", "'", "/"}
	var b strings.Builder
	for range n {
		b.WriteString(alphabet[r.Intn(len(alphabet))])
	}
	return b.String()
}

func encodedSize(t *testing.T, p *Processor, msg *message.Message) int64 {
	rendered, err := msg.Render()
	require.NoError(t, err)
	msg.SetRendered(rendered)
	require.NoError(t, p.encoder.Encode(msg, p.GetHostname(msg)))
	return int64(len(msg.GetContent()))
}

func TestJSONSentSizeMatchesEncoder(t *testing.T) {
	filters, _ := tagfilter.Compile(nil, []string{"pod_name:*", "sourcecategory:a*"})
	r := rand.New(rand.NewSource(1))
	for i := range 20000 {
		cfg := &config.LogsConfig{Source: randomString(r, r.Intn(6)), Service: randomString(r, r.Intn(6))}
		if r.Intn(2) == 0 {
			cfg.SourceCategory = randomString(r, r.Intn(4))
		}
		for range r.Intn(4) {
			cfg.Tags = append(cfg.Tags, randomString(r, r.Intn(6)))
		}
		src := sources.NewLogSource("", cfg)
		if r.Intn(3) == 0 {
			ResolveSourceTagFilter(filters, src)
		}
		status := []string{message.StatusInfo, message.StatusError, "", randomString(r, 3)}[r.Intn(4)]
		msg := message.NewMessageWithSource([]byte(randomString(r, r.Intn(60))), status, src, r.Int63n(4e18)-2e18)
		var tags []string
		for range r.Intn(5) {
			tags = append(tags, randomString(r, r.Intn(6))+[]string{"", ":x", "pod_name:y"}[r.Intn(3)])
		}
		if split := r.Intn(len(tags) + 1); r.Intn(2) == 0 {
			var snapshots message.TagSnapshotter
			msg.Origin.SetTagsWithSnapshot(tags, snapshots.Get(src, nil, tags[:split]), tags[split:])
		} else {
			msg.Origin.SetTags(tags)
		}
		if r.Intn(2) == 0 {
			msg.Hostname = randomString(r, r.Intn(8))
		}

		p := New(nil, nil, nil, nil, nil, NewJSONEncoder(false), &diagnostic.NoopMessageReceiver{}, nil,
			metrics.NewNoopPipelineMonitor("0"), "0")
		got := p.sentSize(msg, nil)
		require.Equal(t, got, p.sentSize(msg, nil), "case %d: second call", i)
		require.Equal(t, encodedSize(t, p, msg), got, "case %d: %q", i, msg.GetContent())
	}
}

func BenchmarkSentSize(b *testing.B) {
	src := sources.NewLogSource("", &config.LogsConfig{Source: "java", Service: "payments-api", Tags: []string{"team:payments"}})
	tags := []string{"kube_namespace:payments", "pod_name:payments-api-7d9f8c6b5-x2lqp", "kube_container_name:api",
		"image_name:registry.example.com/payments/api", "image_tag:v2.41.3", "env:prod", "version:2.41.3"}
	var snapshots message.TagSnapshotter
	content := []byte(`2026-12-09T10:00:00.000Z INFO [http-nio-8080-exec-7] OrderController - Processed order id=91 "user"=42 latency_ms=12`)
	msg := message.NewMessageWithSource(content, message.StatusInfo, src, time.Now().UnixNano())
	msg.Origin.SetTagsWithSnapshot(tags, snapshots.Get(src, nil, tags), nil)
	p := New(nil, nil, nil, nil, nil, NewJSONEncoder(false), &diagnostic.NoopMessageReceiver{}, nil,
		metrics.NewNoopPipelineMonitor("0"), "0")
	b.ReportAllocs()
	for b.Loop() {
		p.sentSize(msg, nil)
	}
}
