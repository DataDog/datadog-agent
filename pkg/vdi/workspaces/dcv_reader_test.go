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
	unknownNewBuild := strings.Replace(dcvUnknownClient, " 25352 ", " 25353 ", 1)
	complete := strings.Join([]string{dcvBindingLine, dcvOldConnect, ignored, dcvUnknownClient, unknownNewBuild, "invalid fixture", dcvPersonalConnect, dcvPersonalDisconnect}, "\r\n") + "\r\n"
	consumed, pending, lines := ScanDCVLog([]byte(complete+dcvOldDisconnect), false)
	require.Equal(t, int64(len(complete)), consumed)
	require.Equal(t, len(dcvOldDisconnect), pending)
	require.Equal(t, []DCVLine{{Record: &dcvLinkRecord}, {Record: &dcvAccepted[0].want}, {Skipped: 3, Build: "25353"}, {Record: &dcvPersonalConnectRecord}, {Record: &dcvPersonalDisconnectRecord}}, lines)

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
	require.True(t, validDCVChunk(DCVLogChunk{File: "fixture-log", Size: 20, Consumed: 10, Lines: []DCVLine{{Record: &dcvLinkRecord}}}, 20))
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
		{"record and skip", func(c *DCVLogChunk) { c.Lines[0].Skipped = 1 }},
		{"record and build", func(c *DCVLogChunk) { c.Lines[0].Build = "25353" }},
		{"build without a skip", func(c *DCVLogChunk) { c.Lines[0] = DCVLine{Build: "25353"} }},
		{"negative skip count", func(c *DCVLogChunk) { c.Lines[0] = DCVLine{Skipped: -1} }},
		{"non-numeric build", func(c *DCVLogChunk) { c.Lines[0] = DCVLine{Skipped: 1, Build: "bad-build"} }},
		{"oversized build", func(c *DCVLogChunk) { c.Lines[0] = DCVLine{Skipped: 1, Build: "12345678901"} }},
		{"skips and records exceed consumed bytes", func(c *DCVLogChunk) { c.Lines = append(c.Lines, DCVLine{Skipped: 10}) }},
		{"unknown kind", func(c *DCVLogChunk) { c.Lines[0].Record.Kind = 0 }},
		{"session with space", func(c *DCVLogChunk) { c.Lines[0].Record.DCVSessionID = "bad id" }},
		{"session with quote", func(c *DCVLogChunk) { c.Lines[0].Record.DCVSessionID = "bad'id" }},
		{"oversized session", func(c *DCVLogChunk) { c.Lines[0].Record.DCVSessionID = strings.Repeat("x", 129) }},
		{"non-hex key", func(c *DCVLogChunk) { c.Lines[0].Record.ConnectionKey = strings.Repeat("x", 32) }},
		{"short key", func(c *DCVLogChunk) { c.Lines[0].Record.ConnectionKey = strings.Repeat("a", 31) }},
		{"link with connection key", func(c *DCVLogChunk) {
			*c.Lines[0].Record = dcvLinkRecord
			c.Lines[0].Record.ConnectionKey = dcvPersonalConnectRecord.ConnectionKey
		}},
		{"link with connection ID", func(c *DCVLogChunk) {
			*c.Lines[0].Record = dcvLinkRecord
			c.Lines[0].Record.ConnectionID = 260
		}},
		{"link with a private-shaped session ID", func(c *DCVLogChunk) {
			*c.Lines[0].Record = dcvLinkRecord
			c.Lines[0].Record.DCVSessionID = "192.0.2.42"
		}},
		{"link without Windows session", func(c *DCVLogChunk) {
			*c.Lines[0].Record = dcvLinkRecord
			c.Lines[0].Record.WindowsSessionID = 0
		}},
		{"connection with Windows session", func(c *DCVLogChunk) { c.Lines[0].Record.WindowsSessionID = 2 }},
		{"unknown future kind", func(c *DCVLogChunk) { c.Lines[0].Record.Kind = 4 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			record := dcvPersonalConnectRecord
			chunk := DCVLogChunk{File: "fixture-log", Size: 20, Consumed: 10, Lines: []DCVLine{{Record: &record}}}
			require.True(t, validDCVChunk(chunk, 20))
			tc.change(&chunk)
			require.False(t, validDCVChunk(chunk, 20))
		})
	}
}

func TestServeDCVRead(t *testing.T) {
	log := strings.Join([]string{dcvBindingLine, dcvNewConnect, dcvPersonalConnect, dcvPersonalDisconnect, dcvPersonalReconnect, "invalid private fixture", ""}, "\n")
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
			for _, marker := range []string{"(user:", "PLACEHOLDER", "dcv-user-part", "192.0.2.10", "192.0.2.20", "wsp-fixture", "prod-placeholder", "evicted", "pid", "3001", "125000", "private", "server.log", dcvNewSuffix} {
				require.NotContains(t, response.Body.String(), marker)
			}
			if tc.status == http.StatusOK {
				var chunk DCVLogChunk
				require.NoError(t, json.Unmarshal(response.Body.Bytes(), &chunk))
				require.True(t, validDCVChunk(chunk, 4096))
				require.Equal(t, int64(len(log)), chunk.Consumed)
				require.Zero(t, chunk.Pending)
				require.Contains(t, response.Body.String(), `"WindowsSessionID":2`)
				require.NotContains(t, response.Body.String(), dcvBindingTime)
				want := make([]DCVLine, 0, 6)
				for _, record := range []DCVRecord{dcvLinkRecord, dcvAccepted[2].want, dcvPersonalConnectRecord, dcvPersonalDisconnectRecord, dcvPersonalReconnectRecord} {
					record.Time = ""
					want = append(want, DCVLine{Record: &record})
				}
				require.Equal(t, append(want, DCVLine{Skipped: 1}), chunk.Lines)
			}
		})
	}
}
