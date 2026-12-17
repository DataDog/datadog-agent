// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && nvml

package nvidia

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	sysprobeclient "github.com/DataDog/datadog-agent/pkg/system-probe/api/client"
)

func TestNVSDMCacheRefreshSuccessAndPartialError(t *testing.T) {
	socketPath, _ := startPRMTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/debug/stats":
			_, _ = w.Write([]byte(`{}`))
		case "/gpu/nvlink-switch-topology":
			_, _ = w.Write([]byte(`{"switches":[{"guid":"0x3c6d6603002f6800","firmware_version":"1.2.3","links":[{"port":12,"remote_type":"gpu","remote_device_guid":"0x1234","remote_port":0}]},{"guid":"0x3c6d6603002f6801","error":"port read failed"}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))

	cache := NewNVSDMCache(sysprobeclient.GetCheckClient(sysprobeclient.WithSocketPath(socketPath)))
	require.NoError(t, cache.Refresh())

	topo := cache.Topology()
	require.NotNil(t, topo)
	require.Len(t, topo.Switches, 2)
	assert.Equal(t, "0x3c6d6603002f6800", topo.Switches[0].GUID)
	assert.Equal(t, "1.2.3", topo.Switches[0].FirmwareVersion)
	assert.Empty(t, topo.Switches[0].Error)
	assert.Equal(t, "port read failed", topo.Switches[1].Error)
}

func TestNVSDMCacheClearsStateOnError(t *testing.T) {
	fail := false
	socketPath, _ := startPRMTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/debug/stats":
			_, _ = w.Write([]byte(`{}`))
		case "/gpu/nvlink-switch-topology":
			if fail {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`unavailable`))
				return
			}
			_, _ = w.Write([]byte(`{"switches":[{"guid":"0x3c6d6603002f6800"}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))

	cache := NewNVSDMCache(sysprobeclient.GetCheckClient(sysprobeclient.WithSocketPath(socketPath)))
	require.NoError(t, cache.Refresh())
	require.NotNil(t, cache.Topology())

	fail = true
	err := cache.Refresh()
	require.Error(t, err)
	assert.Nil(t, cache.Topology(), "stale topology must be cleared on refresh error")
}
