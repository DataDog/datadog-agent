// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux

package pinger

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

	"github.com/DataDog/datadog-agent/pkg/system-probe/api/module"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestGetPingHostIsSingleRouteSegment(t *testing.T) {
	hosts := []string{
		"192.0.2.1",
		"fe80::1%eth0",
		"a/b",
		"../../config",
		"../../debug/vars?x=1&",
		"x?count=1",
		"100%",
		"%2e%2e",
	}
	for _, host := range hosts {
		t.Run(host, func(t *testing.T) {
			var calls int
			mux := http.NewServeMux()
			mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
				t.Errorf("request served outside the module route: %s", r.URL)
				w.WriteHeader(http.StatusTeapot)
			})
			module.NewRouter("ping", mux).HandleFunc("/ping/{host}", func(w http.ResponseWriter, r *http.Request) {
				calls++
				assert.Equal(t, host, r.PathValue("host"))
				assert.Equal(t, []string{"3"}, r.URL.Query()["count"])
				assert.Equal(t, []string{clientID}, r.URL.Query()["client_id"])
				w.Write([]byte("{}"))
			})
			srv := httptest.NewServer(mux)
			t.Cleanup(srv.Close)
			client := &http.Client{Transport: &http.Transport{
				DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					return (&net.Dialer{}).DialContext(ctx, "tcp", srv.Listener.Addr().String())
				},
			}}

			_, err := getPing(context.Background(), client, clientID, host, 3, time.Millisecond, time.Second)
			require.NoError(t, err)
			assert.Equal(t, 1, calls)
		})
	}
}

func TestGetPingRejectsHostsWithoutAPathSegment(t *testing.T) {
	for _, host := range []string{"", ".", ".."} {
		t.Run(host, func(t *testing.T) {
			client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				t.Errorf("unexpected request to %s", req.URL)
				return nil, errors.New("unexpected request")
			})}
			_, err := getPing(context.Background(), client, clientID, host, 3, time.Millisecond, time.Second)
			require.ErrorContains(t, err, "invalid host")
		})
	}
}
