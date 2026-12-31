// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package demultiplexerendpointimpl

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
)

const topDump = `{"Name":"req","MetricTags":["pod:a","env:prod"]}
{"Name":"req","MetricTags":["pod:b","env:prod"]}
{"Name":"lat","MetricTags":["pod:a"]}
{"Name":"up","MetricTags":[]}
`

func topEndpoint(t *testing.T, dumper contextDumperFunc) *demultiplexerEndpoint {
	return &demultiplexerEndpoint{runPath: t.TempDir(), demux: dumper, log: logmock.New(t)}
}

func callTop(e *demultiplexerEndpoint, query string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	e.topDogstatsdContexts(rec, httptest.NewRequest(http.MethodPost, "/dogstatsd-contexts-top"+query, nil))
	return rec
}

func TestTopDogstatsdContexts(t *testing.T) {
	e := topEndpoint(t, func(w io.Writer) error {
		_, err := io.WriteString(w, topDump)
		return err
	})

	rec := callTop(e, "?num_metrics=1&num_tags=1")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var got map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	require.NotEmpty(t, got["captured_at"])
	delete(got, "captured_at")
	require.Equal(t, map[string]any{
		"total_contexts": 4.0,
		"total_metrics":  3.0,
		"metrics": []any{map[string]any{
			"name":       "req",
			"contexts":   2.0,
			"tags":       []any{map[string]any{"key": "pod", "values": 2.0}},
			"other_tags": map[string]any{"count": 1.0, "total": 1.0},
		}},
		"other_metrics": map[string]any{"count": 2.0, "total": 2.0},
	}, got)

	requireRunPathEmpty(t, e)
}

func TestTopDogstatsdContextsRejectsWhenDataPlaneOwnsDogstatsd(t *testing.T) {
	e := &demultiplexerEndpoint{dogstatsdOnDataPlane: true}

	rec := callTop(e, "")

	require.Equal(t, http.StatusNotFound, rec.Code)
	require.Contains(t, rec.Body.String(), "Agent Data Plane")
}

func TestTopDogstatsdContextsValidatesLimits(t *testing.T) {
	e := topEndpoint(t, func(io.Writer) error {
		t.Fatal("dump must not run for invalid limits")
		return nil
	})

	for _, q := range []string{"?num_metrics=0", "?num_metrics=51", "?num_tags=21", "?num_tags=x"} {
		rec := callTop(e, q)
		require.Equal(t, http.StatusBadRequest, rec.Code, q)
	}
}

func requireRunPathEmpty(t *testing.T, e *demultiplexerEndpoint) {
	t.Helper()
	entries, err := os.ReadDir(e.runPath)
	require.NoError(t, err)
	require.Empty(t, entries)
}

func TestTopDogstatsdContextsDumpError(t *testing.T) {
	e := topEndpoint(t, func(w io.Writer) error {
		_, _ = io.WriteString(w, `{"Name":"req"}`+"\n")
		return errors.New("boom")
	})

	rec := callTop(e, "")

	require.Equal(t, http.StatusInternalServerError, rec.Code)
	require.Contains(t, rec.Body.String(), "boom")
	requireRunPathEmpty(t, e)
}

func TestTopDogstatsdContextsDecodeError(t *testing.T) {
	e := topEndpoint(t, func(w io.Writer) error {
		_, err := io.WriteString(w, "{not json\n")
		return err
	})

	rec := callTop(e, "")

	require.Equal(t, http.StatusInternalServerError, rec.Code)
	requireRunPathEmpty(t, e)
}
