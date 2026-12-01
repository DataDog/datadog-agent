// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build !windows

package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"

	"github.com/DataDog/datadog-agent/pkg/fleet/installer/paths"
	"github.com/DataDog/datadog-agent/pkg/util/filesystem"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

const (
	socketName = "installer.sock"
)

// NewLocalAPI returns a new LocalAPI.
func NewLocalAPI(daemon Daemon) (LocalAPI, error) {
	socketPath := filepath.Join(paths.RunPath, socketName)
	err := os.RemoveAll(socketPath)
	if err != nil {
		return nil, fmt.Errorf("could not remove socket: %w", err)
	}
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		return nil, err
	}
	// Owner-only. On Linux the daemon runs with dd-agent as its effective user, so the socket is
	// created owned by dd-agent. On macOS the daemon runs as root, so the socket is handed to the
	// Agent's account, which can reach it as on Linux.
	if err := os.Chmod(socketPath, 0700); err != nil {
		return nil, fmt.Errorf("error setting socket permissions: %v", err)
	}
	if runtime.GOOS == "darwin" {
		perms, err := filesystem.NewPermission()
		if err != nil {
			return nil, err
		}
		if err := perms.RestrictAccessToUser(socketPath); err != nil {
			return nil, fmt.Errorf("error restricting socket access: %v", err)
		}
	}
	return newPeerCheckedLocalAPI(daemon, listener), nil
}

func newPeerCheckedLocalAPI(daemon Daemon, listener net.Listener) *localAPIImpl {
	api := &localAPIImpl{
		server:   &http.Server{ConnContext: withPeerUID},
		listener: listener,
		daemon:   daemon,
	}
	daemonRealUID := uint32(os.Getuid())
	api.server.Handler = requireAllowedPeer(func(peer uint32) bool {
		return isAllowedPeer(peer, daemonRealUID)
	}, api.handler())
	return api
}

type peerUIDKey struct{}

// withPeerUID records the effective uid of the process on the other end of the socket.
func withPeerUID(ctx context.Context, c net.Conn) context.Context {
	uc, ok := c.(*net.UnixConn)
	if !ok {
		return ctx
	}
	uid, err := peerUID(uc)
	if err != nil {
		log.Warnf("Could not read local API peer credentials: %v", err)
		return ctx
	}
	return context.WithValue(ctx, peerUIDKey{}, uid)
}

// isAllowedPeer reports whether a caller may use the API. The daemon drops only its effective uid to
// dd-agent, so its real uid is root on a standard install and the installing user with --no-root.
func isAllowedPeer(peer, daemonRealUID uint32) bool {
	return peer == 0 || peer == daemonRealUID
}

// requireAllowedPeer serves only requests whose peer uid is known and allowed.
func requireAllowedPeer(allowed func(peer uint32) bool, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		uid, ok := r.Context().Value(peerUIDKey{}).(uint32)
		if !ok || !allowed(uid) {
			if ok {
				log.Warnf("Rejected local API request %s %s from uid %d", r.Method, r.URL.Path, uid)
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(APIResponse{Error: &APIError{Message: "the installer daemon API requires root"}})
			return
		}
		next.ServeHTTP(w, r)
	})
}

// NewLocalAPIClient returns a new LocalAPIClient.
func NewLocalAPIClient() LocalAPIClient {
	return &localAPIClientImpl{
		addr: "daemon", // this has no meaning when using a unix socket
		client: &http.Client{
			Transport: &http.Transport{
				DialContext: func(_ context.Context, _, _ string) (net.Conn, error) {
					return net.Dial("unix", filepath.Join(paths.RunPath, socketName))
				},
			},
		},
	}
}
