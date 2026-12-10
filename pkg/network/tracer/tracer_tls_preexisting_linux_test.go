// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && bpf

package tracer

import (
	"crypto/tls"
	"net"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/network"
	"github.com/DataDog/datadog-agent/pkg/network/encoding/marshal"
	"github.com/DataDog/datadog-agent/pkg/network/protocols"
	"github.com/DataDog/datadog-agent/pkg/network/tracer/connection/kprobe"
)

// TestTLSPreexisting checks that a TLS connection whose handshake happened before the tracer started is marked as
// pre-existing once its application data is classified, and that a connection opened after the start is not.
func (s *TracerSuite) TestTLSPreexisting() {
	t := s.T()
	cfg := testConfig()
	if !kprobe.ClassificationSupported(cfg) {
		t.Skip("protocol classification not supported")
	}

	addr := startTLSEchoServer(t)
	dial := func() net.Conn {
		c, err := tls.Dial("tcp4", addr, &tls.Config{
			MinVersion:             tls.VersionTLS12,
			MaxVersion:             tls.VersionTLS12,
			InsecureSkipVerify:     true,
			SessionTicketsDisabled: true,
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = c.Close() })
		return c
	}

	pre := dial()
	tr := setupTracer(t, cfg)
	echo(t, pre, 3)
	post := dial()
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

			preStats := find(ct, conns, pre)
			assert.Zero(ct, preStats.Monotonic.TCPEstablished)
			assert.True(ct, preStats.TLSTags.IsEmpty(), "pre-existing connection has hello tags")
			assert.True(ct, marshal.IsPreexistingTLS(preStats, preStats.StaticTags), "pre-existing connection not marked")

			postStats := find(ct, conns, post)
			assert.False(ct, postStats.TLSTags.IsEmpty(), "new connection has no hello tags")
			assert.False(ct, marshal.IsPreexistingTLS(postStats, postStats.StaticTags), "new connection marked as pre-existing")
		}, 3*time.Second, 100*time.Millisecond)
	}

	check()
	// the mark holds in a later interval
	echo(t, pre, 1)
	echo(t, post, 1)
	check()
}
