// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build clusterchecks

package clusterchecksimpl

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/serializer/sizeguard"
)

// largePayload returns a payload whose two split sections hold groups x entries entries of about
// size bytes each.
func largePayload(groups, entries, size int) *Payload {
	p := &Payload{
		Clustername:                   "test-cluster",
		ClusterID:                     "abc123",
		Timestamp:                     1700000000000000000,
		ClusterCheckMetadata:          map[string][]metadata{},
		ClusterCheckStatus:            map[string]interface{}{"dispatching": true, "nodes": 3},
		ClusterCheckIntegrationStatus: map[string][]metadata{},
		UUID:                          "test-uuid",
	}
	for g := 0; g < groups; g++ {
		name := fmt.Sprintf("integration_%02d:\"quoted\"", g)
		for e := 0; e < entries; e++ {
			p.ClusterCheckMetadata[name] = append(p.ClusterCheckMetadata[name], metadata{
				"config.hash": fmt.Sprintf("%s:%d", name, e),
				"config.yaml": strings.Repeat("y", size),
				"node":        fmt.Sprintf("node-%d", e%3),
			})
		}
		p.ClusterCheckIntegrationStatus[name] = []metadata{{"status": "running", "detail": strings.Repeat("s", size/4)}}
	}
	return p
}

type decodedChunk struct {
	Clustername                   string                 `json:"clustername"`
	ClusterID                     string                 `json:"cluster_id"`
	Timestamp                     int64                  `json:"timestamp"`
	ClusterCheckMetadata          map[string][]metadata  `json:"clustercheck_metadata"`
	ClusterCheckStatus            map[string]interface{} `json:"clustercheck_status"`
	ClusterCheckIntegrationStatus map[string][]metadata  `json:"clustercheck_integration_status"`
	UUID                          string                 `json:"uuid"`
}

func decode(t *testing.T, b []byte) decodedChunk {
	t.Helper()
	var c decodedChunk
	require.NoError(t, json.Unmarshal(b, &c))
	return c
}

func TestSplitChunks(t *testing.T) {
	p := largePayload(10, 20, 2000)
	full, err := p.MarshalJSON()
	require.NoError(t, err)
	want := decode(t, full)

	target := 64 << 10
	chunks, err := p.Split(target, 32)
	require.NoError(t, err)
	require.Greater(t, len(chunks), 2)

	got := decodedChunk{ClusterCheckMetadata: map[string][]metadata{}, ClusterCheckIntegrationStatus: map[string][]metadata{}}
	for _, c := range chunks {
		b, err := c.Payload.MarshalJSON()
		require.NoError(t, err)
		assert.Equal(t, len(b), c.Size, "the predicted size must be exact")
		assert.Equal(t, string(b), string(c.Body), "the chunk body is the chunk marshalled")
		assert.LessOrEqual(t, len(b), target)

		d := decode(t, b)
		assert.Equal(t, want.Clustername, d.Clustername)
		assert.Equal(t, want.ClusterID, d.ClusterID)
		assert.Equal(t, want.Timestamp, d.Timestamp)
		assert.Equal(t, want.ClusterCheckStatus, d.ClusterCheckStatus)
		assert.Equal(t, want.UUID, d.UUID)
		assert.True(t, (d.ClusterCheckMetadata == nil) != (d.ClusterCheckIntegrationStatus == nil),
			"each chunk carries exactly one split section")
		for k, v := range d.ClusterCheckMetadata {
			got.ClusterCheckMetadata[k] = append(got.ClusterCheckMetadata[k], v...)
		}
		for k, v := range d.ClusterCheckIntegrationStatus {
			got.ClusterCheckIntegrationStatus[k] = append(got.ClusterCheckIntegrationStatus[k], v...)
		}
	}
	assert.Equal(t, want.ClusterCheckMetadata, got.ClusterCheckMetadata)
	assert.Equal(t, want.ClusterCheckIntegrationStatus, got.ClusterCheckIntegrationStatus)
}

func TestSplitIsDeterministic(t *testing.T) {
	p := largePayload(10, 20, 2000)
	marshalAll := func() []string {
		chunks, err := p.Split(64<<10, 32)
		require.NoError(t, err)
		out := make([]string, len(chunks))
		for i, c := range chunks {
			b, err := c.Payload.MarshalJSON()
			require.NoError(t, err)
			out[i] = string(b)
		}
		return out
	}
	assert.Equal(t, marshalAll(), marshalAll())
}

func TestSplitOneSectionOnly(t *testing.T) {
	p := largePayload(10, 20, 2000)
	p.ClusterCheckIntegrationStatus = nil
	chunks, err := p.Split(64<<10, 32)
	require.NoError(t, err)
	for _, c := range chunks {
		b, err := c.Payload.MarshalJSON()
		require.NoError(t, err)
		assert.Equal(t, string(b), string(c.Body))
		assert.Equal(t, len(b), c.Size)
		assert.NotContains(t, string(b), "clustercheck_integration_status")
	}
}

func TestSplitErrors(t *testing.T) {
	p := largePayload(10, 20, 2000)

	_, err := p.Split(64<<10, 2)
	assert.ErrorIs(t, err, sizeguard.ErrTooManyChunks)

	empty := &Payload{Clustername: "c", ClusterCheckStatus: map[string]interface{}{"big": strings.Repeat("x", 4096)}}
	_, err = empty.Split(1<<10, 32)
	assert.ErrorIs(t, err, sizeguard.ErrUnitTooLarge)
}

// TestSplitOversizedEntry checks that an entry larger than the target gets a chunk of its own,
// and that the guard drops the payload: cluster checks metadata has no trim ladder.
func TestSplitOversizedEntry(t *testing.T) {
	p := largePayload(1, 2, 2000)
	p.ClusterCheckIntegrationStatus = nil
	chunks, err := p.Split(1<<10, 32)
	require.NoError(t, err)
	require.Len(t, chunks, 2, "each entry is alone in its chunk")
	for _, c := range chunks {
		assert.Greater(t, c.Size, 1<<10)
	}

	body, err := p.MarshalJSON()
	require.NoError(t, err)
	plan, err := sizeguard.New().Evaluate(p, body, sizeguard.Policy{Target: 1 << 10, Mode: sizeguard.ModeReshape, MaxChunks: 32})
	require.NoError(t, err)
	assert.Equal(t, sizeguard.DecisionDrop, plan.Decision)
	assert.Equal(t, sizeguard.ReasonOverTarget, plan.Reason)
}

// TestSplitThroughGuard runs the split through the size guard, as the serializer does.
func TestSplitThroughGuard(t *testing.T) {
	p := largePayload(10, 20, 2000)
	body, err := p.MarshalJSON()
	require.NoError(t, err)
	target := 128 << 10
	require.Greater(t, len(body), target)

	plan, err := sizeguard.New().Evaluate(p, body, sizeguard.Policy{Target: target, Mode: sizeguard.ModeReshape, MaxChunks: 32})
	require.NoError(t, err)
	assert.Equal(t, sizeguard.DecisionSplit, plan.Decision)
	parts, err := plan.Collect()
	require.NoError(t, err)
	require.Equal(t, plan.Len(), len(parts))
	for i, part := range parts {
		assert.LessOrEqual(t, len(part.Body), target)
		var marker struct {
			Chunk struct {
				ID    string `json:"id"`
				Index int    `json:"index"`
				Count int    `json:"count"`
			} `json:"_chunk"`
		}
		require.NoError(t, json.Unmarshal(part.Body, &marker))
		assert.Equal(t, i, marker.Chunk.Index)
		assert.Equal(t, len(parts), marker.Chunk.Count)
		assert.NotEmpty(t, marker.Chunk.ID)
	}
}

func BenchmarkSplit(b *testing.B) {
	p := largePayload(40, 50, 2000) // about 4 MiB
	body, err := p.MarshalJSON()
	require.NoError(b, err)
	g := sizeguard.New()
	pol := sizeguard.Policy{Target: 1 << 20, Mode: sizeguard.ModeReshape, MaxChunks: 32}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		plan, err := g.Evaluate(p, body, pol)
		if err != nil {
			b.Fatal(err)
		}
		if _, err := plan.Collect(); err != nil {
			b.Fatal(err)
		}
	}
}
