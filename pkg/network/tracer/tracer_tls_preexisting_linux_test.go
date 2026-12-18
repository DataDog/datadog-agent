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
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/network"
	"github.com/DataDog/datadog-agent/pkg/network/ebpf/probes"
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

// tlsAppDataRecord is a TLS 1.2 application data record, which classifies a connection as TLS without a handshake
var tlsAppDataRecord = []byte{0x17, 0x03, 0x03, 0x00, 0x05, 'h', 'e', 'l', 'l', 'o'}

// TestTLSResumedAfterEviction checks that a TLS connection whose TCP handshake the tracer observed is not marked as
// pre-existing when getConnections evicts its stats while it is idle and without a conntrack entry, and they are
// recreated without TCPEstablished or handshake tags once traffic resumes, nor when it closes. It covers a connection
// with handshake tags, and one without, whose eviction is recorded from TCPEstablished alone.
func (s *TracerSuite) TestTLSResumedAfterEviction() {
	t := s.T()
	cfg := testConfig()
	if !kprobe.ClassificationSupported(cfg) {
		t.Skip("protocol classification not supported")
	}
	// with no conntracker, getConnections finds no conntrack entry for an expired connection and evicts it
	cfg.EnableConntrack = false

	tlsSrv := usmtestutil.NewTLSServerWithSpecificVersion("127.0.0.1:0", func(c net.Conn) {
		defer c.Close()
		tracertestutil.SetTestDeadline(c)
		_, _ = io.Copy(c, c)
	}, tls.VersionTLS12)
	done := make(chan struct{})
	require.NoError(t, tlsSrv.Run(done))
	t.Cleanup(func() { close(done) })

	tcpSrv := tracertestutil.NewTCPServer(func(c net.Conn) {
		defer c.Close()
		_, _ = io.Copy(c, c)
	})
	require.NoError(t, tcpSrv.Run())
	t.Cleanup(tcpSrv.Shutdown)

	tr := setupTracer(t, cfg)

	t.Run("handshake tags", func(t *testing.T) {
		c, err := tls.Dial("tcp4", tlsSrv.Address(), &tls.Config{
			MinVersion:             tls.VersionTLS12,
			MaxVersion:             tls.VersionTLS12,
			InsecureSkipVerify:     true,
			SessionTicketsDisabled: true,
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = c.Close() })
		testResumedAfterEviction(t, tr, c, true, func() { echo(t, c, 3) })
	})

	t.Run("established only", func(t *testing.T) {
		c, err := net.Dial("tcp4", tcpSrv.Address())
		require.NoError(t, err)
		t.Cleanup(func() { _ = c.Close() })
		testResumedAfterEviction(t, tr, c, false, func() {
			for range 3 {
				echoMessage(t, c, tlsAppDataRecord)
			}
		})
	})
}

func testResumedAfterEviction(t *testing.T, tr *Tracer, c net.Conn, handshakeTags bool, send func()) {
	send()

	var key network.ConnectionTuple
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		conns, cleanup := getConnections(ct, tr)
		defer cleanup()
		stats, ok := findConnection(c.LocalAddr(), c.RemoteAddr(), conns)
		require.True(ct, ok, "connection not found")
		require.NotZero(ct, stats.Monotonic.TCPEstablished)
		require.Equal(ct, handshakeTags, stats.TLSTags.HasHandshakeTags(), "handshake tags")
		require.Equal(ct, protocols.TLS, stats.ProtocolStack.Encryption, "connection not classified as TLS")
		key = handshakeKey(stats)
	}, 3*time.Second, 100*time.Millisecond)

	// expire every connection on the next fetch, as an idle timeout does
	timeout := tr.config.TCPConnTimeout
	tr.config.TCPConnTimeout = time.Duration(-1)
	_, cleanup := getConnections(t, tr)
	cleanup()
	tr.config.TCPConnTimeout = timeout
	require.True(t, tr.evictedHandshakes.contains(key), "evicted connection not remembered")

	// the TLS tags entry ages out while a connection idles, so the recreated stats get no handshake tags
	tagsMap, err := tr.GetMap(probes.EnhancedTLSTagsMap)
	require.NoError(t, err)
	tagsKey := normalizedClassificationKey(c.LocalAddr(), c.RemoteAddr())
	_ = tagsMap.Delete(unsafe.Pointer(&tagsKey))

	send()
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		conns, cleanup := getConnections(ct, tr)
		defer cleanup()
		stats, ok := findConnection(c.LocalAddr(), c.RemoteAddr(), conns)
		require.True(ct, ok, "resumed connection not found")
		require.Zero(ct, stats.Monotonic.TCPEstablished, "stats were not recreated")
		require.False(ct, stats.TLSTags.HasHandshakeTags(), "recreated stats have handshake tags")
		require.Equal(ct, protocols.TLS, stats.ProtocolStack.Encryption, "resumed connection not classified as TLS")
		assert.True(ct, stats.HandshakeObserved, "resumed connection not flagged")
		assert.False(ct, stats.IsPreexistingTLS(stats.StaticTags), "resumed connection marked as pre-existing")
	}, 3*time.Second, 100*time.Millisecond)

	laddr, raddr := c.LocalAddr(), c.RemoteAddr()
	require.NoError(t, c.Close())
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		conns, cleanup := getConnections(ct, tr)
		defer cleanup()
		stats, ok := findConnection(laddr, raddr, conns)
		require.True(ct, ok, "closed connection not found")
		require.True(ct, stats.IsClosed, "connection not closed yet")
		assert.True(ct, stats.HandshakeObserved, "closed connection not flagged")
		assert.False(ct, stats.IsPreexistingTLS(stats.StaticTags), "closed connection marked as pre-existing")
	}, 3*time.Second, 100*time.Millisecond)
	assert.False(t, tr.evictedHandshakes.contains(key), "closed connection still remembered")
}

// TestTLSSharedSocket checks that the stats of a process sending on a TLS socket that another process established
// after the tracer started are not marked as pre-existing: only the first process's stats record the handshake.
func (s *TracerSuite) TestTLSSharedSocket() {
	t := s.T()
	cfg := testConfig()
	if !kprobe.ClassificationSupported(cfg) {
		t.Skip("protocol classification not supported")
	}

	srv := tracertestutil.NewTCPServer(func(c net.Conn) {
		defer c.Close()
		_, _ = io.Copy(c, c)
	})
	require.NoError(t, srv.Run())
	t.Cleanup(srv.Shutdown)

	tr := setupTracer(t, cfg)

	c, err := net.Dial("tcp4", srv.Address())
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	for range 3 {
		echoMessage(t, c, tlsAppDataRecord)
	}

	byPid := func(conns *network.Connections, pid int) *network.ConnectionStats {
		return network.FirstConnection(conns, network.ByTuple(c.LocalAddr(), c.RemoteAddr()), func(cs network.ConnectionStats) bool {
			return cs.Pid == uint32(pid)
		})
	}
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		conns, cleanup := getConnections(ct, tr)
		defer cleanup()
		stats := byPid(conns, os.Getpid())
		require.NotNil(ct, stats, "connection not found")
		require.NotZero(ct, stats.Monotonic.TCPEstablished)
		require.Equal(ct, protocols.TLS, stats.ProtocolStack.Encryption, "connection not classified as TLS")
	}, 3*time.Second, 100*time.Millisecond)

	// a child process sends a record on the socket, as fd 3
	f, err := c.(*net.TCPConn).File()
	require.NoError(t, err)
	defer f.Close()
	cmd := exec.Command("/bin/sh", "-c", `printf '\027\003\003\000\005hello' >&3`)
	cmd.ExtraFiles = []*os.File{f}
	require.NoError(t, cmd.Run())
	child := cmd.Process.Pid
	buf := make([]byte, len(tlsAppDataRecord))
	_, err = io.ReadFull(c, buf)
	require.NoError(t, err)

	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		conns, cleanup := getConnections(ct, tr)
		defer cleanup()
		stats := byPid(conns, child)
		require.NotNil(ct, stats, "child's stats not found")
		require.Zero(ct, stats.Monotonic.TCPEstablished, "child's stats recorded the handshake")
		require.Equal(ct, protocols.TLS, stats.ProtocolStack.Encryption, "child's stats not classified as TLS")
		assert.True(ct, stats.HandshakeObserved, "child's stats not flagged")
		assert.False(ct, stats.IsPreexistingTLS(stats.StaticTags), "child's stats marked as pre-existing")
	}, 3*time.Second, 100*time.Millisecond)
}
