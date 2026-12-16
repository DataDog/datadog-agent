// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && bpf

package tracer

import (
	"crypto/tls"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/network"
	"github.com/DataDog/datadog-agent/pkg/network/protocols"
	usmtestutil "github.com/DataDog/datadog-agent/pkg/network/protocols/http/testutil"
	"github.com/DataDog/datadog-agent/pkg/network/tracer/connection/kprobe"
	tracertestutil "github.com/DataDog/datadog-agent/pkg/network/tracer/testutil"
)

// TestTLSPreexisting checks that a TLS connection whose handshake happened before the tracer started is marked as
// pre-existing once its application data is classified, and that a connection opened after the start is not.
// TLS 1.0 is covered because its record header carries the negotiated version, which must not clear the mark.
func (s *TracerSuite) TestTLSPreexisting() {
	t := s.T()
	cfg := testConfig()
	if !kprobe.ClassificationSupported(cfg) {
		t.Skip("protocol classification not supported")
	}

	type versionCase struct {
		version uint16
		addr    string
		pre     net.Conn
	}
	cases := []*versionCase{{version: tls.VersionTLS12}, {version: tls.VersionTLS10}}

	dial := func(t *testing.T, addr string, version uint16) net.Conn {
		c, err := tls.Dial("tcp4", addr, &tls.Config{
			MinVersion:             version,
			MaxVersion:             version,
			InsecureSkipVerify:     true,
			SessionTicketsDisabled: true,
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = c.Close() })
		return c
	}

	// each version gets its own server, so a case cannot pass on another case's connection
	for _, tc := range cases {
		srv := usmtestutil.NewTLSServerWithSpecificVersion("127.0.0.1:0", func(c net.Conn) {
			defer c.Close()
			tracertestutil.SetTestDeadline(c)
			_, _ = io.Copy(c, c)
		}, tc.version)
		done := make(chan struct{})
		require.NoError(t, srv.Run(done))
		t.Cleanup(func() { close(done) })
		tc.addr = srv.Address()
		tc.pre = dial(t, tc.addr, tc.version)
	}

	tr := setupTracer(t, cfg)

	for _, tc := range cases {
		t.Run(strings.ReplaceAll(tls.VersionName(tc.version), " ", "-"), func(t *testing.T) {
			echo(t, tc.pre, 3)
			post := dial(t, tc.addr, tc.version)
			echo(t, post, 3)

			find := func(ct *assert.CollectT, conns *network.Connections, c net.Conn) *network.ConnectionStats {
				stats, ok := findConnection(c.LocalAddr(), c.RemoteAddr(), conns)
				require.True(ct, ok, "connection %s -> %s not found", c.LocalAddr(), c.RemoteAddr())
				require.Equal(ct, protocols.TLS, stats.ProtocolStack.Encryption, "connection not classified as TLS")
				return stats
			}
			check := func() {
				require.EventuallyWithT(t, func(ct *assert.CollectT) {
					conns, cleanup := getConnections(ct, tr)
					defer cleanup()

					preStats := find(ct, conns, tc.pre)
					assert.Zero(ct, preStats.Monotonic.TCPEstablished)
					assert.False(ct, preStats.TLSTags.HasHandshakeTags(), "pre-existing connection has handshake tags")
					if tc.version == tls.VersionTLS10 {
						// the record header version is reported alongside the mark
						assert.Equal(ct, uint16(tls.VersionTLS10), preStats.TLSTags.ChosenVersion)
					}
					assert.True(ct, preStats.IsPreexistingTLS(preStats.StaticTags), "pre-existing connection not marked")

					postStats := find(ct, conns, post)
					assert.True(ct, postStats.TLSTags.HasHandshakeTags(), "new connection has no handshake tags")
					assert.False(ct, postStats.IsPreexistingTLS(postStats.StaticTags), "new connection marked as pre-existing")
				}, 3*time.Second, 100*time.Millisecond)
			}

			check()
			// the mark holds in a later interval
			echo(t, tc.pre, 1)
			echo(t, post, 1)
			check()
		})
	}
}

// TestTLSResumedAfterEviction checks that a TLS connection whose handshake was observed is not marked as pre-existing
// when its stats are evicted while idle and recreated without TCPEstablished once traffic resumes.
func (s *TracerSuite) TestTLSResumedAfterEviction() {
	t := s.T()
	cfg := testConfig()
	if !kprobe.ClassificationSupported(cfg) {
		t.Skip("protocol classification not supported")
	}

	srv := usmtestutil.NewTLSServerWithSpecificVersion("127.0.0.1:0", func(c net.Conn) {
		defer c.Close()
		tracertestutil.SetTestDeadline(c)
		_, _ = io.Copy(c, c)
	}, tls.VersionTLS12)
	done := make(chan struct{})
	require.NoError(t, srv.Run(done))
	t.Cleanup(func() { close(done) })

	tr := setupTracer(t, cfg)

	c, err := tls.Dial("tcp4", srv.Address(), &tls.Config{
		MinVersion:         tls.VersionTLS12,
		MaxVersion:         tls.VersionTLS12,
		InsecureSkipVerify: true,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	echo(t, c, 3)

	var observed network.ConnectionStats
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		conns, cleanup := getConnections(ct, tr)
		defer cleanup()
		stats, ok := findConnection(c.LocalAddr(), c.RemoteAddr(), conns)
		require.True(ct, ok, "connection not found")
		require.NotZero(ct, stats.Monotonic.TCPEstablished)
		require.Equal(ct, protocols.TLS, stats.ProtocolStack.Encryption, "connection not classified as TLS")
		observed = *stats
	}, 3*time.Second, 100*time.Millisecond)

	// evict the stats as an idle expiry without a conntrack entry does
	tr.bufferLock.Lock()
	tr.evictedHandshakes.evicted(&observed)
	tr.removeEntries([]network.ConnectionStats{observed})
	tr.bufferLock.Unlock()

	echo(t, c, 3)
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		conns, cleanup := getConnections(ct, tr)
		defer cleanup()
		stats, ok := findConnection(c.LocalAddr(), c.RemoteAddr(), conns)
		require.True(ct, ok, "resumed connection not found")
		require.Zero(ct, stats.Monotonic.TCPEstablished, "stats were not recreated")
		assert.True(ct, stats.HandshakeSeenBeforeEviction, "resumed connection not flagged")
		assert.False(ct, stats.IsPreexistingTLS(stats.StaticTags), "resumed connection marked as pre-existing")
	}, 3*time.Second, 100*time.Millisecond)
}
