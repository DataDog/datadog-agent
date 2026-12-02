// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package hpflareextension

import (
	"crypto/tls"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	ipcmock "github.com/DataDog/datadog-agent/comp/core/ipc/mock"
)

// TestFlareServerRequiresClientCertificate checks that the flare server
// rejects TLS handshakes without a client certificate.
func TestFlareServerRequiresClientCertificate(t *testing.T) {
	m := ipcmock.New(t)

	srv, err := newServer("localhost:0", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}), m)
	require.NoError(t, err)
	go func() { _ = srv.start() }()
	t.Cleanup(func() { _ = srv.shutdown(t.Context()) })

	url := "https://" + srv.listener.Addr().String()
	authHeader := http.Header{"Authorization": []string{"Bearer " + m.GetAuthToken()}}

	// Client with the IPC certificate: accepted
	serverCert := m.GetTLSServerConfig().Certificates[0]
	withCert := &http.Client{Transport: &http.Transport{
		TLSClientConfig: &tls.Config{
			InsecureSkipVerify: true, //nolint:gosec // test server certificate is self-signed
			Certificates:       []tls.Certificate{serverCert},
		},
	}}
	req, err := http.NewRequest(http.MethodGet, url, nil)
	require.NoError(t, err)
	req.Header = authHeader
	resp, err := withCert.Do(req)
	require.NoError(t, err)
	resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode)

	// Client without a certificate: handshake rejected
	withoutCert := &http.Client{Transport: &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // test server certificate is self-signed
	}}
	req, err = http.NewRequest(http.MethodGet, url, nil)
	require.NoError(t, err)
	req.Header = authHeader
	_, err = withoutCert.Do(req) //nolint:bodyclose // handshake fails, no body
	require.ErrorContains(t, err, "certificate required")
}
