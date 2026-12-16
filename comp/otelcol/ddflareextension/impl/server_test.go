// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build test

// Package ddflareextensionimpl defines the OpenTelemetry Extension implementation.
package ddflareextensionimpl

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	ipc "github.com/DataDog/datadog-agent/comp/core/ipc/def"
	ipcmock "github.com/DataDog/datadog-agent/comp/core/ipc/mock"
	"github.com/DataDog/datadog-agent/pkg/util/option"
)

// generateUntrustedClientCert returns a self-signed certificate fit for client
// authentication, but not signed by the IPC certificate the server trusts.
func generateUntrustedClientCert(t *testing.T) tls.Certificate {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{Organization: []string{"Untrusted"}},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	keyDER, err := x509.MarshalECPrivateKey(key)
	require.NoError(t, err)
	cert, err := tls.X509KeyPair(
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}),
	)
	require.NoError(t, err)
	return cert
}

// TestFlareServerRequiresClientCertificate checks that the flare server only
// accepts clients presenting the IPC certificate.
func TestFlareServerRequiresClientCertificate(t *testing.T) {
	m := ipcmock.New(t)

	srv, err := newServer("localhost:0", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}), option.New[ipc.Component](m))
	require.NoError(t, err)
	go func() { _ = srv.start() }()
	t.Cleanup(func() { _ = srv.shutdown(t.Context()) })

	url := "https://" + srv.listener.Addr().String()
	authHeader := http.Header{"Authorization": []string{"Bearer " + m.GetAuthToken()}}

	// The IPC HTTP client, as used by the flare and status providers: accepted
	_, err = m.GetClient().Get(url)
	require.NoError(t, err)

	// Untrusted certificate: handshake rejected. The callback is required to
	// present it: the static Certificates list drops certificates whose CA is
	// not among the server's AcceptableCAs. The certificate is generated up
	// front because the callback runs on a transport goroutine, where testify
	// must not be used.
	untrustedCert := generateUntrustedClientCert(t)
	untrusted := &http.Client{Transport: &http.Transport{
		TLSClientConfig: &tls.Config{
			InsecureSkipVerify: true, //nolint:gosec // test server certificate is self-signed
			GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
				return &untrustedCert, nil
			},
		},
	}}
	req, err := http.NewRequest(http.MethodGet, url, nil)
	require.NoError(t, err)
	req.Header = authHeader
	_, err = untrusted.Do(req) //nolint:bodyclose // handshake fails, no body
	require.ErrorContains(t, err, "unknown certificate authority")

	// No certificate: handshake rejected
	withoutCert := &http.Client{Transport: &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // test server certificate is self-signed
	}}
	req, err = http.NewRequest(http.MethodGet, url, nil)
	require.NoError(t, err)
	req.Header = authHeader
	_, err = withoutCert.Do(req) //nolint:bodyclose // handshake fails, no body
	require.ErrorContains(t, err, "certificate required")
}
