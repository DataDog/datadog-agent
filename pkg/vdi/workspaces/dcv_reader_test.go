// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package workspaces

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestScanDCVLog(t *testing.T) {
	ignored := strings.Replace(dcvOldConnect, "session-manager", "ipc", 1)
	unsupported := strings.Replace(dcvOldConnect, "25352", "25353", 1)
	complete := strings.Join([]string{dcvOldConnect, ignored, unsupported, "invalid fixture", dcvBindingLine}, "\r\n") + "\r\n"
	consumed, pending, lines := ScanDCVLog([]byte(complete+dcvOldDisconnect), false)
	require.Equal(t, int64(len(complete)), consumed)
	require.Equal(t, len(dcvOldDisconnect), pending)
	require.Equal(t, []DCVLine{{Record: &dcvAccepted[0].want}, {Invalid: true}, {Record: &dcvAccepted[1].want}}, lines)

	consumed, pending, lines = ScanDCVLog([]byte("skipped fixture\n"+dcvOldConnect+"\n"), true)
	require.Equal(t, int64(len("skipped fixture\n"+dcvOldConnect+"\n")), consumed)
	require.Zero(t, pending)
	require.Equal(t, []DCVLine{{Record: &dcvAccepted[0].want}}, lines)
}

func TestReadDCVChunk(t *testing.T) {
	log := "!" + dcvOldConnect + "\n" + dcvOldDisconnect
	const file = "fixture-log"
	size := int64(len(log))
	chunk, err := ReadDCVChunk(strings.NewReader(log), file, size, DCVReadRequest{Offset: 1, Limit: int64(len(dcvOldConnect) + 5)})
	require.NoError(t, err)
	require.Equal(t, DCVLogChunk{
		File:     file,
		Size:     size,
		Consumed: int64(len(dcvOldConnect) + 1),
		Pending:  4,
		Lines:    []DCVLine{{Record: &dcvAccepted[0].want}},
	}, chunk)

	chunk, err = ReadDCVChunk(strings.NewReader(log), file, size+5, DCVReadRequest{Offset: size - 1, Limit: 6})
	require.NoError(t, err)
	require.Equal(t, DCVLogChunk{File: file, Size: size + 5, Pending: 1}, chunk)

	chunk, err = ReadDCVChunk(nil, file, size, DCVReadRequest{Offset: size + 1, Limit: maxDCVRead})
	require.NoError(t, err)
	require.Equal(t, DCVLogChunk{File: file, Size: size}, chunk)

	_, err = ReadDCVChunk(nil, file, size, DCVReadRequest{Limit: maxDCVRead + 1})
	require.ErrorIs(t, err, ErrDCVRead)
}

func TestValidDCVChunk(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*DCVLogChunk)
	}{
		{"no file identity", func(c *DCVLogChunk) { c.File = "" }},
		{"oversized file identity", func(c *DCVLogChunk) { c.File = strings.Repeat("a", maxDCVFileID+1) }},
		{"negative size", func(c *DCVLogChunk) { c.Size = -1 }},
		{"negative consumed", func(c *DCVLogChunk) { c.Consumed = -1 }},
		{"negative pending", func(c *DCVLogChunk) { c.Pending = -1 }},
		{"too many bytes", func(c *DCVLogChunk) { c.Pending = 11 }},
		{"too many lines", func(c *DCVLogChunk) { c.Consumed = 0 }},
		{"empty line", func(c *DCVLogChunk) { c.Lines[0] = DCVLine{} }},
		{"both record and invalid", func(c *DCVLogChunk) { c.Lines[0].Invalid = true }},
		{"unknown kind", func(c *DCVLogChunk) { c.Lines[0].Record.Kind = 0 }},
		{"invalid session", func(c *DCVLogChunk) { c.Lines[0].Record.DCVSessionID = "prefix-" + dcvSession }},
		{"invalid suffix", func(c *DCVLogChunk) { c.Lines[0].Record.ConnectionSuffix = dcvOldSuffix + "-tail" }},
		{"client with binding fields", func(c *DCVLogChunk) { c.Lines[0].Record.WindowsSessionID = 2 }},
		{"binding with client fields", func(c *DCVLogChunk) { c.Lines[0].Record.Kind = DCVAgentBinding }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			record := dcvAccepted[0].want
			chunk := DCVLogChunk{File: "fixture-log", Size: 20, Consumed: 10, Lines: []DCVLine{{Record: &record}}}
			require.True(t, validDCVChunk(chunk, 20))
			tc.change(&chunk)
			require.False(t, validDCVChunk(chunk, 20))
		})
	}
}

func TestServeDCVRead(t *testing.T) {
	log := strings.Join([]string{dcvNewConnect, "invalid private fixture", dcvBindingLine, ""}, "\n")
	for _, tc := range []struct {
		name    string
		body    string
		status  int
		readErr error
	}{
		{"records", `{"offset":0,"limit":4096}`, http.StatusOK, nil},
		{"unavailable", `{"offset":0,"limit":4096}`, http.StatusServiceUnavailable, errors.New("private source error in server.log")},
		{"unknown field", `{"path":"server.log"}`, http.StatusBadRequest, nil},
		{"too many bytes", `{}` + strings.Repeat(" ", maxDCVRequestBody), http.StatusBadRequest, nil},
		{"trailing JSON", `{} {}`, http.StatusBadRequest, nil},
		{"null", `null`, http.StatusBadRequest, nil},
		{"negative offset", `{"offset":-1}`, http.StatusBadRequest, nil},
		{"negative limit", `{"limit":-1}`, http.StatusBadRequest, nil},
		{"oversized limit", `{"limit":262145}`, http.StatusBadRequest, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			called := false
			handler := ServeDCVRead(func(req DCVReadRequest) (DCVLogChunk, error) {
				called = true
				if tc.readErr != nil {
					return DCVLogChunk{}, tc.readErr
				}
				return ReadDCVChunk(strings.NewReader(log), "fixture-log", int64(len(log)), req)
			})
			response := httptest.NewRecorder()
			handler(response, httptest.NewRequest(http.MethodPost, "/dcv/read", strings.NewReader(tc.body)))
			require.Equal(t, tc.status, response.Code)
			require.Equal(t, tc.status != http.StatusBadRequest, called)
			for _, marker := range []string{"(user:", "PLACEHOLDER", "dcv-user-part", "192.0.2.10", "wsp-fixture", "pid", "3001", "125000", "private", "server.log"} {
				require.NotContains(t, response.Body.String(), marker)
			}
			if tc.status == http.StatusOK {
				var chunk DCVLogChunk
				require.NoError(t, json.Unmarshal(response.Body.Bytes(), &chunk))
				require.True(t, validDCVChunk(chunk, 4096))
				connection, binding := dcvAccepted[3].want, dcvAccepted[1].want
				connection.Time, binding.Time = "", ""
				require.Equal(t, []DCVLine{{Record: &connection}, {Invalid: true}, {Record: &binding}}, chunk.Lines)
			}
		})
	}
}
