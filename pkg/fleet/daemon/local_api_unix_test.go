// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build !windows

package daemon

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pbgo "github.com/DataDog/datadog-agent/pkg/proto/pbgo/core"
)

// shortTempDir keeps unix socket paths under the 104-byte limit on macOS.
func shortTempDir(t *testing.T) string {
	dir, err := os.MkdirTemp("/tmp", "dapi")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

func unixSocketClient(socketPath string) *localAPIClientImpl {
	return &localAPIClientImpl{
		addr: "daemon",
		client: &http.Client{Transport: &http.Transport{
			DialContext: func(_ context.Context, _, _ string) (net.Conn, error) {
				return net.Dial("unix", socketPath)
			},
		}},
	}
}

func TestLocalAPIPeerCheck(t *testing.T) {
	socketPath := filepath.Join(shortTempDir(t), "api.sock")
	l, err := net.Listen("unix", socketPath)
	require.NoError(t, err)

	var allow atomic.Bool
	var seenUID atomic.Int64
	seenUID.Store(-1)
	daemon := &testDaemon{}
	api := &localAPIImpl{
		server:   &http.Server{ConnContext: withPeerUID},
		listener: l,
		daemon:   daemon,
	}
	api.server.Handler = requireAllowedPeer(func(peer uint32) bool {
		seenUID.Store(int64(peer))
		return allow.Load()
	}, api.handler())
	require.NoError(t, api.Start(context.Background()))
	defer api.Stop(context.Background())

	t.Run("rejected caller", func(t *testing.T) {
		allow.Store(false)
		c := unixSocketClient(socketPath)

		_, err := c.Status()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "requires root")
		assert.Equal(t, int64(os.Geteuid()), seenUID.Load())

		assert.ErrorContains(t, c.SetCatalog(`{"packages":[]}`), "requires root")
		assert.ErrorContains(t, c.Install("datadog-agent", "7.0.0"), "requires root")

		resp, err := c.client.Get("http://daemon/debug/pprof/cmdline")
		require.NoError(t, err)
		resp.Body.Close()
		assert.Equal(t, http.StatusForbidden, resp.StatusCode)

		daemon.AssertNotCalled(t, "GetRemoteConfigState")
		daemon.AssertNotCalled(t, "SetCatalog")
		daemon.AssertNotCalled(t, "GetPackage")
		daemon.AssertNotCalled(t, "Install")
	})

	t.Run("allowed caller", func(t *testing.T) {
		allow.Store(true)
		daemon.On("GetRemoteConfigState").Return(&pbgo.ClientUpdater{}).Once()

		_, err := unixSocketClient(socketPath).Status()
		require.NoError(t, err)
		daemon.AssertExpectations(t)
	})
}

func TestIsAllowedPeer(t *testing.T) {
	const ddAgent, other = 998, 1000
	assert.True(t, isAllowedPeer(0, 0), "root caller, root daemon")
	assert.False(t, isAllowedPeer(ddAgent, 0), "dd-agent caller, root daemon")
	assert.True(t, isAllowedPeer(0, ddAgent), "root caller, --no-root daemon")
	assert.True(t, isAllowedPeer(ddAgent, ddAgent), "same user as a --no-root daemon")
	assert.False(t, isAllowedPeer(other, ddAgent), "other user, --no-root daemon")
}

func TestNewLocalAPIChecksPeer(t *testing.T) {
	socketPath := filepath.Join(shortTempDir(t), "api.sock")
	l, err := net.Listen("unix", socketPath)
	require.NoError(t, err)

	daemon := &testDaemon{}
	daemon.On("GetRemoteConfigState").Return(&pbgo.ClientUpdater{}).Once()
	api := newPeerCheckedLocalAPI(daemon, l)
	require.NoError(t, api.Start(context.Background()))
	defer api.Stop(context.Background())

	// The test process is the daemon's own real uid, or root.
	_, err = unixSocketClient(socketPath).Status()
	require.NoError(t, err)
	daemon.AssertExpectations(t)

	// A connection without peer credentials is refused.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/status", nil)
	req.Header.Set("Content-Type", "application/json")
	api.server.Handler.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusForbidden, rec.Code)
	var resp APIResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&resp))
	require.NotNil(t, resp.Error)
}
