// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build clusterchecks && test

package clusterchecksimpl

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/comp/core/config"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	forwarderimpl "github.com/DataDog/datadog-agent/comp/forwarder/defaultforwarder/impl"
	metricscompressionimpl "github.com/DataDog/datadog-agent/comp/serializer/metricscompression/impl"
	configutils "github.com/DataDog/datadog-agent/pkg/config/utils"
	"github.com/DataDog/datadog-agent/pkg/serializer"
	"github.com/DataDog/datadog-agent/test/fakeintake/aggregator"
	"github.com/DataDog/datadog-agent/test/fakeintake/api"
	fakeintakeclient "github.com/DataDog/datadog-agent/test/fakeintake/client"
	fakeintakeserver "github.com/DataDog/datadog-agent/test/fakeintake/server"
)

const metadataRoute = "/api/v1/metadata"

// TestSplitAgainstEnforcingIntake sends an oversized cluster checks payload through the real
// serializer and forwarder to an intake enforcing a limit. The intake rejects the payload with
// HTTP 413 until the Agent learns the limit from the response header, then receives the payload
// split under the limit.
func TestSplitAgainstEnforcingIntake(t *testing.T) {
	const limit = 1 << 20

	ready := make(chan bool, 1)
	intake := fakeintakeserver.NewServer(
		fakeintakeserver.WithAddress("127.0.0.1:0"),
		fakeintakeserver.WithReadyChannel(ready),
	)
	intake.Start()
	require.True(t, <-ready, "fakeintake did not start")
	t.Cleanup(func() { require.NoError(t, intake.Stop()) })
	client := fakeintakeclient.NewClient(intake.URL())
	require.NoError(t, client.ConfigureMetadataLimit(api.MetadataLimit{
		Endpoint: metadataRoute, Uncompressed: limit, Mode: api.MetadataLimitModeEnforce,
	}))

	cfg := config.NewMockWithOverrides(t, map[string]any{
		"dd_url":                     intake.URL(),
		"api_key":                    "test-api-key",
		"serializer_compressor_kind": "gzip",
	})
	logger := logmock.New(t)
	endpoints, err := configutils.GetMultipleEndpoints(cfg)
	require.NoError(t, err)
	options, err := forwarderimpl.NewOptionsWithOPW(cfg, logger, endpoints)
	require.NoError(t, err)
	options.DisableAPIKeyChecking = true
	forwarder := forwarderimpl.NewDefaultForwarder(cfg, logger, options)
	compressor := metricscompressionimpl.NewComponent(metricscompressionimpl.Requires{Cfg: cfg}).Comp
	s := serializer.NewSerializer(forwarder, nil, compressor, cfg, logger, "cluster-agent")
	require.NoError(t, forwarder.Start())
	t.Cleanup(forwarder.Stop)

	p := largePayload(20, 30, 2000)
	full, err := p.MarshalJSON()
	require.NoError(t, err)
	require.Greater(t, len(full), limit)

	require.NoError(t, s.SendMetadata(p))
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		stats, err := client.GetMetadataLimitStats(metadataRoute)
		require.NoError(c, err)
		require.Equal(c, 1, stats.Rejected)
	}, 10*time.Second, 10*time.Millisecond)

	// Until the forwarder has handled the response, the payload is sent whole and rejected again.
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		require.NoError(c, s.SendMetadata(p))
		stats, err := client.GetMetadataLimitStats(metadataRoute)
		require.NoError(c, err)
		require.Positive(c, stats.Accepted)
	}, 10*time.Second, 100*time.Millisecond)

	// Retries may have stored several splits of the payload: check the first complete one.
	var chunks [][]byte
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		byID := map[string][][]byte{}
		var order []string
		for _, b := range rawMetadataPayloads(c, intake.URL()) {
			var marker struct {
				Chunk struct {
					ID    string `json:"id"`
					Count int    `json:"count"`
				} `json:"_chunk"`
			}
			require.NoError(c, json.Unmarshal(b, &marker))
			require.Greater(c, marker.Chunk.Count, 1, "every stored payload is a chunk")
			if _, ok := byID[marker.Chunk.ID]; !ok {
				order = append(order, marker.Chunk.ID)
			}
			byID[marker.Chunk.ID] = append(byID[marker.Chunk.ID], b)
			if len(byID[marker.Chunk.ID]) == marker.Chunk.Count && chunks == nil {
				chunks = byID[marker.Chunk.ID]
			}
		}
		require.NotEmpty(c, order)
		require.NotNil(c, chunks)
	}, 10*time.Second, 10*time.Millisecond)

	// The forwarder sends chunks concurrently: they may arrive in any order.
	ordered := make([][]byte, len(chunks))
	for _, b := range chunks {
		var marker struct {
			Chunk struct {
				Index int `json:"index"`
			} `json:"_chunk"`
		}
		require.NoError(t, json.Unmarshal(b, &marker))
		require.Less(t, marker.Chunk.Index, len(chunks))
		ordered[marker.Chunk.Index] = b
	}

	want := decode(t, full)
	merged := map[string][]metadata{}
	for _, b := range ordered {
		require.NotNil(t, b, "every chunk index is received once")
		assert.LessOrEqual(t, len(b), limit)
		var chunk decodedChunk
		require.NoError(t, json.Unmarshal(b, &chunk))
		assert.Equal(t, want.ClusterID, chunk.ClusterID)
		for k, v := range chunk.ClusterCheckMetadata {
			merged[k] = append(merged[k], v...)
		}
	}
	assert.Equal(t, want.ClusterCheckMetadata, merged)
}

// rawMetadataPayloads returns the decompressed bodies the fakeintake stored on the metadata route.
func rawMetadataPayloads(t require.TestingT, url string) [][]byte {
	resp, err := http.Get(url + "/fakeintake/payloads?endpoint=" + metadataRoute)
	require.NoError(t, err)
	defer resp.Body.Close()
	var raw api.APIFakeIntakePayloadsRawGETResponse
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&raw))
	bodies := make([][]byte, 0, len(raw.Payloads))
	for _, p := range raw.Payloads {
		b, err := aggregator.Inflate(p.Data, p.Encoding)
		require.NoError(t, err)
		bodies = append(bodies, b)
	}
	return bodies
}
