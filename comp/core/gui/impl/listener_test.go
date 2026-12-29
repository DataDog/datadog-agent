// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package guiimpl

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
)

type fakeListener struct {
	addr   net.Addr
	closed bool
}

func (f *fakeListener) Accept() (net.Conn, error) { return nil, net.ErrClosed }
func (f *fakeListener) Close() error              { f.closed = true; return nil }
func (f *fakeListener) Addr() net.Addr            { return f.addr }

func newFakeTCPAddr(ip string, port int) *net.TCPAddr {
	return &net.TCPAddr{IP: net.ParseIP(ip), Port: port}
}

func Test_localhostTargets(t *testing.T) {
	t.Run("deduplicates canonical loopback and ignores non-loopback", func(t *testing.T) {
		lookup := func(_ context.Context, _ string) ([]net.IP, error) {
			return []net.IP{
				net.ParseIP("127.0.0.1"),
				net.ParseIP("::1"),
				net.ParseIP("::ffff:127.0.0.1"),
				net.ParseIP("127.0.1.1"),
				net.ParseIP("10.0.0.1"),
			}, nil
		}

		targets := localhostTargets(context.Background(), lookup)
		assert.Equal(t, []listenTarget{
			{network: "tcp4", ip: "127.0.0.1"},
			{network: "tcp6", ip: "::1"},
			{network: "tcp4", ip: "127.0.1.1"},
		}, targets)
	})

	t.Run("falls back to canonical loopbacks on resolver error", func(t *testing.T) {
		lookup := func(_ context.Context, _ string) ([]net.IP, error) {
			return nil, errors.New("resolver unavailable")
		}

		targets := localhostTargets(context.Background(), lookup)
		assert.Equal(t, []listenTarget{
			{network: "tcp4", ip: "127.0.0.1"},
			{network: "tcp6", ip: "::1"},
		}, targets)
	})
}

func Test_listenLoopback_explicitIP(t *testing.T) {
	for _, host := range []string{"127.0.0.1", "::1"} {
		t.Run(host, func(t *testing.T) {
			var gotNetwork, gotAddr string
			lookupCalled := false
			listen := func(network, addr string) (net.Listener, error) {
				gotNetwork = network
				gotAddr = addr
				return &fakeListener{addr: newFakeTCPAddr(host, 5002)}, nil
			}
			lookup := func(_ context.Context, _ string) ([]net.IP, error) {
				lookupCalled = true
				return nil, nil
			}

			listeners, err := listenLoopback(context.Background(), host, "5002", listen, lookup)
			require.NoError(t, err)
			require.Len(t, listeners, 1)
			assert.Equal(t, "tcp", gotNetwork)
			assert.Equal(t, net.JoinHostPort(host, "5002"), gotAddr)
			assert.False(t, lookupCalled)
		})
	}
}

func Test_listenLoopback_localhostDualStack(t *testing.T) {
	type call struct {
		network string
		addr    string
	}
	var calls []call
	listen := func(network, addr string) (net.Listener, error) {
		calls = append(calls, call{network: network, addr: addr})
		host, _, err := net.SplitHostPort(addr)
		require.NoError(t, err)
		return &fakeListener{addr: newFakeTCPAddr(host, 5002)}, nil
	}

	listeners, err := listenLoopback(context.Background(), "localhost", "5002", listen, nil)
	require.NoError(t, err)
	require.Len(t, listeners, 2)
	assert.Equal(t, []call{
		{network: "tcp4", addr: "127.0.0.1:5002"},
		{network: "tcp6", addr: "[::1]:5002"},
	}, calls)
}

func Test_listenLoopback_localhostEphemeralPortShared(t *testing.T) {
	var addrs []string
	listen := func(_, addr string) (net.Listener, error) {
		addrs = append(addrs, addr)
		host, _, err := net.SplitHostPort(addr)
		require.NoError(t, err)
		return &fakeListener{addr: newFakeTCPAddr(host, 43210)}, nil
	}

	listeners, err := listenLoopback(context.Background(), "localhost", "0", listen, nil)
	require.NoError(t, err)
	require.Len(t, listeners, 2)
	assert.Equal(t, []string{"127.0.0.1:0", "[::1]:43210"}, addrs)
}

func Test_listenLoopback_conflictClosesPriorListeners(t *testing.T) {
	first := &fakeListener{addr: newFakeTCPAddr("127.0.0.1", 5002)}
	listen := func(network, _ string) (net.Listener, error) {
		if network == "tcp4" {
			return first, nil
		}
		return nil, errors.New("address already in use")
	}

	listeners, err := listenLoopback(context.Background(), "localhost", "5002", listen, nil)
	assert.Error(t, err)
	assert.Nil(t, listeners)
	assert.True(t, first.closed, "already-opened listener must be closed when another loopback bind fails")
}

func Test_guiStartStop_localhostRealSockets(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	g := &gui{
		logger:       logmock.New(t),
		host:         "localhost",
		port:         "0",
		address:      "localhost:0",
		router:       mux,
		intentTokens: make(map[string]time.Time),
	}

	require.NoError(t, g.start(context.Background()))
	t.Cleanup(func() {
		_ = g.stop(context.Background())
	})

	require.True(t, g.running.Load())
	require.NotEmpty(t, g.listeners)

	// Every bound loopback listener must serve the GUI router.
	for _, ln := range g.listeners {
		resp, err := http.Get("http://" + ln.Addr().String() + "/health")
		require.NoError(t, err)
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		resp.Body.Close()
	}

	// Intent tokens are issued while running.
	rr := httptest.NewRecorder()
	g.getIntentToken(rr, httptest.NewRequest(http.MethodGet, "/gui/intent", nil))
	assert.Equal(t, http.StatusOK, rr.Code)

	// Stopping closes listeners and disables intent token issuance.
	require.NoError(t, g.stop(context.Background()))
	assert.False(t, g.running.Load())

	rrStopped := httptest.NewRecorder()
	g.getIntentToken(rrStopped, httptest.NewRequest(http.MethodGet, "/gui/intent", nil))
	assert.Equal(t, http.StatusServiceUnavailable, rrStopped.Code)
}

func reserveDualStackPortOccupiedOnIPv6(t *testing.T) (net.Listener, string) {
	t.Helper()
	var lastErr error
	for range 10 {
		v4Probe, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			if isAddrFamilyUnavailable(err) {
				t.Skip("IPv4 loopback unavailable in this environment")
			}
			require.NoError(t, err)
		}

		_, port, err := net.SplitHostPort(v4Probe.Addr().String())
		require.NoError(t, err)

		v6Occupant, err := net.Listen("tcp6", net.JoinHostPort("::1", port))
		if err != nil {
			v4Probe.Close()
			if isAddrFamilyUnavailable(err) {
				t.Skip("IPv6 loopback unavailable in this environment")
			}
			lastErr = err
			continue
		}

		// Release the IPv4 probe so g.start binds 127.0.0.1:<port>, hits the
		// conflict on [::1]:<port>, and rolls back the IPv4 listener.
		require.NoError(t, v4Probe.Close())
		return v6Occupant, port
	}
	require.NoError(t, lastErr, "failed to reserve a dual-stack port")
	return nil, ""
}

func Test_guiStart_localhostFailsClosedWhenIPv6PortOccupied(t *testing.T) {
	v6Occupant, port := reserveDualStackPortOccupiedOnIPv6(t)
	defer v6Occupant.Close()

	g := &gui{
		logger:       logmock.New(t),
		host:         "localhost",
		port:         port,
		address:      net.JoinHostPort("localhost", port),
		router:       http.NewServeMux(),
		intentTokens: make(map[string]time.Time),
	}

	// start returns nil by design (GUI failure does not abort Agent startup),
	// but must not leave the IPv4 listener open or accept intent token requests.
	require.NoError(t, g.start(context.Background()))
	assert.False(t, g.running.Load())
	assert.Empty(t, g.listeners)

	rr := httptest.NewRecorder()
	g.getIntentToken(rr, httptest.NewRequest(http.MethodGet, "/gui/intent", nil))
	assert.Equal(t, http.StatusServiceUnavailable, rr.Code)

	// Verify IPv4 port was not left bound.
	v4Check, err := net.Listen("tcp4", net.JoinHostPort("127.0.0.1", port))
	require.NoError(t, err)
	v4Check.Close()
}
