// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build windows && npm

package tracer

import (
	"bufio"
	"crypto/tls"
	"crypto/x509"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"

	"github.com/DataDog/datadog-agent/pkg/network"
	"github.com/DataDog/datadog-agent/pkg/network/config"
	"github.com/DataDog/datadog-agent/pkg/network/driver"
	ddtls "github.com/DataDog/datadog-agent/pkg/network/protocols/tls"
	"github.com/DataDog/datadog-agent/pkg/network/testutil"
)

func platformInit() {
	_ = driver.Init()
}

func httpSupported() bool {
	return false
}

func testConfig() *config.Config {
	cfg := config.New()
	return cfg
}

func TestTracerSuite(t *testing.T) {
	suite.Run(t, new(TracerSuite))
}

// TestTLSOfferedVersions exercises the installed network driver's ClientHello
// parsing and the Agent's conversion of its version bits into shared TLS tags.
func (s *TracerSuite) TestTLSOfferedVersions() {
	t := s.T()
	// Keep the loopback fixture small: Go 1.28 adds a dummy ECH extension by default.
	t.Setenv("GODEBUG", os.Getenv("GODEBUG")+",tlsechgrease=0")
	cfg := testConfig()
	cfg.NPMEnabled = true
	cfg.CollectTCPv4Conns = true
	cfg.ProtocolClassificationEnabled = true // TLS ClientHello parsing is part of driver classification.
	tr := setupTracer(t, cfg)

	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	// Negotiate 1.2 while the client offers both 1.2 and 1.3, so the
	// offered bits cannot be mistaken for the chosen version.
	helloVersions := make(chan []uint16, 1)
	server.TLS = &tls.Config{
		MinVersion: tls.VersionTLS12,
		MaxVersion: tls.VersionTLS12,
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			helloVersions <- append([]uint16(nil), hello.SupportedVersions...)
			return nil, nil
		},
	}
	server.StartTLS()
	t.Cleanup(server.Close)

	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	require.NotEmpty(t, server.Certificate().DNSNames)
	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 3 * time.Second}, "tcp", server.Listener.Addr().String(), &tls.Config{
		MinVersion: tls.VersionTLS12,
		MaxVersion: tls.VersionTLS13,
		// Keep the ClientHello small enough for the installed ddnpm parser:
		// Go's default ML-KEM key share (or a similarly large ALPN extension)
		// makes ddnpm 2.14 report zero offered versions, even though it
		// classifies the connection as TLS. This test targets the Agent's
		// translation of the nonzero driver bits, not that driver limitation.
		CurvePreferences: []tls.CurveID{tls.X25519, tls.CurveP256},
		RootCAs:          roots,
		ServerName:       server.Certificate().DNSNames[0],
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	require.Equal(t, uint16(tls.VersionTLS12), conn.ConnectionState().Version)
	require.ElementsMatch(t, []uint16{tls.VersionTLS12, tls.VersionTLS13}, <-helloVersions)

	_, err = io.WriteString(conn, "GET / HTTP/1.1\r\nHost: localhost\r\n\r\n")
	require.NoError(t, err)
	response, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodGet})
	require.NoError(t, err)
	_, err = io.Copy(io.Discard, response.Body)
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())

	// GetActiveConnections returns deltas, so remember the latest snapshot of
	// this socket even when a later poll has no updates. Keep it open while
	// polling for the driver's ClientHello data.
	var observed *network.ConnectionStats
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		connections, cleanup := getConnections(ct, tr)
		defer cleanup()
		if flow, ok := findConnection(conn.LocalAddr(), conn.RemoteAddr(), connections); ok {
			observed = flow
		}
		require.NotNil(ct, observed, "TLS client connection %s -> %s not reported", conn.LocalAddr(), conn.RemoteAddr())
		assert.Equal(ct, ddtls.OfferedTLSVersion12|ddtls.OfferedTLSVersion13, observed.TLSTags.OfferedVersions)
		tags := observed.TLSTags.GetDynamicTags()
		assert.Contains(ct, tags, "tls.client_version:tls_1.2")
		assert.Contains(ct, tags, "tls.client_version:tls_1.3")
		assert.NotContains(ct, tags, "tls.client_version:tls_1.0")
		assert.NotContains(ct, tags, "tls.client_version:tls_1.1")
	}, 5*time.Second, 100*time.Millisecond)
}

// nolint:unused   // this function currently unused but will be.
func setupDropTrafficRule(tb testing.TB) (ns string) {
	//
	// note.  This does not seem to function as advertised; localhost traffic is not being
	// blocked.  More testing is necessary.
	tb.Cleanup(func() {
		cmds := []string{
			"powershell -c \"Remove-NetFirewallRule -DisplayName 'Datadog Test Rule'\"",
		}
		testutil.RunCommands(tb, cmds, false)
	})
	cmds := []string{
		"powershell -c \"New-NetFirewallRule -DisplayName 'Datadog Test Rule' -Direction Outbound -Action Block -Profile Any -RemotePort 10000 -Protocol TCP\"",
	}
	testutil.RunCommands(tb, cmds, false)
	return
}

func checkSkipFailureConnectionsTests(_ *testing.T) {
}
