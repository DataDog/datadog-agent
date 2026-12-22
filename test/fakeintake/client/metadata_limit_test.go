// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// TODO investigate flaky unit tests on windows
//go:build !windows

package client

import (
	"bytes"
	"compress/zlib"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/test/fakeintake/api"
	"github.com/DataDog/datadog-agent/test/fakeintake/server"
)

// metadataResponse is the status and headers of a response; its body is read and closed.
type metadataResponse struct {
	StatusCode int
	Header     http.Header
}

func postMetadata(t *testing.T, url string, body []byte) metadataResponse {
	t.Helper()
	var buf bytes.Buffer
	w := zlib.NewWriter(&buf)
	_, err := w.Write(body)
	require.NoError(t, err)
	require.NoError(t, w.Close())
	req, err := http.NewRequest(http.MethodPost, url+metadataEndpoint, &buf)
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Content-Encoding", "deflate")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	return metadataResponse{StatusCode: resp.StatusCode, Header: resp.Header}
}

func TestMetadataLimit(t *testing.T) {
	small := bytes.Repeat([]byte("a"), 100)
	large := bytes.Repeat([]byte("a"), 300)

	t.Run("no header without a limit", func(t *testing.T) {
		fi, _ := server.InitialiseForTests(t)
		defer fi.Stop()

		resp := postMetadata(t, fi.URL(), large)
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Empty(t, resp.Header.Get(api.MetadataLimitHeader))
		_, err := NewClient(fi.URL()).GetMetadataLimitStats(metadataEndpoint)
		assert.Error(t, err)
	})

	t.Run("enforce mode rejects payloads over the limit without storing them", func(t *testing.T) {
		fi, _ := server.InitialiseForTests(t)
		defer fi.Stop()
		c := NewClient(fi.URL())
		require.NoError(t, c.ConfigureMetadataLimit(api.MetadataLimit{
			Endpoint: metadataEndpoint, Uncompressed: 200, Compressed: 1000, Mode: api.MetadataLimitModeEnforce,
		}))

		resp := postMetadata(t, fi.URL(), small)
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, "uncompressed=200,compressed=1000,mode=enforce", resp.Header.Get(api.MetadataLimitHeader))

		resp = postMetadata(t, fi.URL(), large)
		assert.Equal(t, http.StatusRequestEntityTooLarge, resp.StatusCode)
		assert.Equal(t, "uncompressed=200,compressed=1000,mode=enforce", resp.Header.Get(api.MetadataLimitHeader))

		stats, err := c.GetMetadataLimitStats(metadataEndpoint)
		require.NoError(t, err)
		assert.Equal(t, 1, stats.Accepted)
		assert.Equal(t, 1, stats.Rejected)
		assert.Equal(t, 1, stats.OverLimit)
		assert.Equal(t, len(large), stats.MaxUncompressed)

		payloads, err := c.getFakePayloads(metadataEndpoint)
		require.NoError(t, err)
		assert.Len(t, payloads, 1)
	})

	t.Run("report mode stores payloads over the limit", func(t *testing.T) {
		fi, _ := server.InitialiseForTests(t)
		defer fi.Stop()
		c := NewClient(fi.URL())
		require.NoError(t, c.ConfigureMetadataLimit(api.MetadataLimit{
			Endpoint: metadataEndpoint, Uncompressed: 200, Mode: api.MetadataLimitModeReport,
		}))

		resp := postMetadata(t, fi.URL(), large)
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, "uncompressed=200,mode=report", resp.Header.Get(api.MetadataLimitHeader))

		stats, err := c.GetMetadataLimitStats(metadataEndpoint)
		require.NoError(t, err)
		assert.Equal(t, api.MetadataLimitStats{Endpoint: metadataEndpoint, Accepted: 1, OverLimit: 1,
			MaxUncompressed: len(large), MaxCompressed: stats.MaxCompressed}, stats)
	})

	t.Run("raw header and removal", func(t *testing.T) {
		fi, _ := server.InitialiseForTests(t)
		defer fi.Stop()
		c := NewClient(fi.URL())
		require.NoError(t, c.ConfigureMetadataLimit(api.MetadataLimit{Endpoint: metadataEndpoint, Header: "uncompressed=oops"}))

		resp := postMetadata(t, fi.URL(), large)
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, "uncompressed=oops", resp.Header.Get(api.MetadataLimitHeader))

		require.NoError(t, c.ConfigureMetadataLimit(api.MetadataLimit{Endpoint: metadataEndpoint}))
		resp = postMetadata(t, fi.URL(), large)
		assert.Empty(t, resp.Header.Get(api.MetadataLimitHeader))
	})

	t.Run("response override headers", func(t *testing.T) {
		fi, _ := server.InitialiseForTests(t)
		defer fi.Stop()
		c := NewClient(fi.URL())
		require.NoError(t, c.ConfigureOverride(api.ResponseOverride{
			Endpoint: metadataEndpoint, StatusCode: http.StatusAccepted,
			Headers: map[string]string{api.MetadataLimitHeader: "uncompressed=1048576,mode=enforce"},
		}))

		resp := postMetadata(t, fi.URL(), small)
		assert.Equal(t, "uncompressed=1048576,mode=enforce", resp.Header.Get(api.MetadataLimitHeader))
	})

	t.Run("the configured limit wins over an override header in another case", func(t *testing.T) {
		fi, _ := server.InitialiseForTests(t)
		defer fi.Stop()
		c := NewClient(fi.URL())
		require.NoError(t, c.ConfigureOverride(api.ResponseOverride{
			Endpoint: metadataEndpoint, StatusCode: http.StatusAccepted,
			Headers: map[string]string{"dd-max-metadata-payload-size": "uncompressed=1048576,mode=report"},
		}))
		require.NoError(t, c.ConfigureMetadataLimit(api.MetadataLimit{
			Endpoint: metadataEndpoint, Uncompressed: 200, Mode: api.MetadataLimitModeEnforce,
		}))

		for range 20 { // map order would make a clash show up within a few tries
			resp := postMetadata(t, fi.URL(), small)
			assert.Equal(t, []string{"uncompressed=200,mode=enforce"}, resp.Header.Values(api.MetadataLimitHeader))
		}
	})

	t.Run("an undecodable payload gets the header", func(t *testing.T) {
		fi, _ := server.InitialiseForTests(t)
		defer fi.Stop()
		c := NewClient(fi.URL())
		require.NoError(t, c.ConfigureMetadataLimit(api.MetadataLimit{
			Endpoint: metadataEndpoint, Uncompressed: 200, Mode: api.MetadataLimitModeEnforce,
		}))

		req, err := http.NewRequest(http.MethodPost, fi.URL()+metadataEndpoint, bytes.NewReader([]byte("not deflate")))
		require.NoError(t, err)
		req.Header.Set("Content-Encoding", "deflate")
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
		assert.Equal(t, "uncompressed=200,mode=enforce", resp.Header.Get(api.MetadataLimitHeader))
	})
}
