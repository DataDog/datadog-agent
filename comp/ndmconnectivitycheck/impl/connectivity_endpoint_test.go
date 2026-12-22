// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package ndmconnectivitycheckimpl

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	"github.com/DataDog/datadog-agent/pkg/networkdevices/connectivity"
)

func TestConnectivityCheckEndpointHandler(t *testing.T) {
	cases := []struct {
		name           string
		body           string
		expectedStatus int
	}{
		{
			name:           "rejects a malformed body",
			body:           "not-json",
			expectedStatus: http.StatusBadRequest,
		},
		{
			name:           "accepts a request with only unsupported checks",
			body:           `{"targets":["10.0.0.1"],"checks":["telnet"]}`,
			expectedStatus: http.StatusOK,
		},
		{
			name:           "still rejects a malformed supported check beside an unsupported one",
			body:           `{"targets":["10.0.0.1"],"checks":["ssh","snmp"],"snmpOptions":{"port":65536}}`,
			expectedStatus: http.StatusBadRequest,
		},
		{
			name:           "rejects an out-of-range snmp port",
			body:           `{"targets":["10.0.0.1"],"checks":["snmp"],"snmpOptions":{"port":65536}}`,
			expectedStatus: http.StatusBadRequest,
		},
		{
			name:           "accepts a request with no checks",
			body:           `{"targets":["10.0.0.1"],"checks":[]}`,
			expectedStatus: http.StatusOK,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newImpl(logmock.New(t))

			w := httptest.NewRecorder()
			r := httptest.NewRequest(http.MethodPost, "/agent/networkdevices/connectivity-check", strings.NewReader(tc.body))
			c.ConnectivityCheckEndpointHandler()(w, r)

			require.Equal(t, tc.expectedStatus, w.Code)
		})
	}
}

// A newer backend can send checks, options and credentials this Agent does not
// know. The Agent must still run and answer the checks it supports.
func TestConnectivityCheckEndpointRunsTheSupportedChecksOfANewerRequest(t *testing.T) {
	body := `{
		"checks": ["ping-v2", "snmp", "ssh"],
		"snmpOptions": {"port": 1, "timeoutMs": 200, "retries": 0},
		"sshOptions": {"port": 22, "timeoutMs": 1000, "insecureSkipVerify": true},
		"credentials": [{"id": "snmp-1", "version": "2c", "community": "public"}],
		"sshCredentials": [{"id": "ssh-1", "username": "netops", "password": "not-a-real-secret"}],
		"targetGroups": [
			{"targetIPs": ["127.0.0.1"], "credentialIDs": ["snmp-1"], "sshCredentialIDs": ["ssh-1"]}
		],
		"someFutureField": {"nested": [1, 2, 3]}
	}`
	c := newImpl(logmock.New(t))

	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/agent/networkdevices/connectivity-check", strings.NewReader(body))
	c.ConnectivityCheckEndpointHandler()(w, r)

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.NotContains(t, w.Body.String(), "not-a-real-secret")

	var res connectivity.Result
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &res))
	require.Len(t, res.Devices, 1)
	d := res.Devices[0]
	assert.Equal(t, "127.0.0.1", d.IPAddress)
	require.NotNil(t, d.SNMPResult, "the supported snmp check still runs")
	assert.False(t, d.SNMPResult.Success, "nothing answers SNMP on port 1")
	assert.Equal(t, connectivity.FailureConnectionRefused, d.SNMPResult.FailureReason)
	assert.Nil(t, d.PingResult, "ping was not requested")
	assert.Equal(t, []string{"ping-v2", "ssh"}, res.UnsupportedChecks)
}

func TestConnectivityCheckEndpointReportsUnsupportedChecksOnlyWhenThereAreSome(t *testing.T) {
	cases := map[string]struct {
		body        string
		unsupported []string
	}{
		"all checks known": {
			body: `{"targets":["127.0.0.1"],"checks":["snmp"],"snmpOptions":{"port":1,"timeoutMs":200},` +
				`"credentials":[{"id":"snmp-1","version":"2c","community":"public"}]}`,
		},
		"no checks": {
			body: `{"targets":["127.0.0.1"],"checks":[]}`,
		},
		"only unknown checks": {
			body:        `{"targets":["127.0.0.1"],"checks":["ssh","telnet","ssh"]}`,
			unsupported: []string{"ssh", "telnet"},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			c := newImpl(logmock.New(t))

			w := httptest.NewRecorder()
			r := httptest.NewRequest(http.MethodPost, "/agent/networkdevices/connectivity-check", strings.NewReader(tc.body))
			c.ConnectivityCheckEndpointHandler()(w, r)
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())

			var raw map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &raw))
			if tc.unsupported == nil {
				assert.NotContains(t, raw, "unsupportedChecks", "the field is omitted when every check is known")
			} else {
				var got []string
				require.NoError(t, json.Unmarshal(raw["unsupportedChecks"], &got))
				assert.Equal(t, tc.unsupported, got)
			}
		})
	}
}
