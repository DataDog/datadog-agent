// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubelet

package cilium

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// identityB is the identity of pod b in the fixtures.
const identityB identityID = 7497

// fixtureFiles maps each API path to its fixture file name in testdata/<node>/.
// The fixtures were captured from a kind cluster running Cilium 1.20.3, with
// pod a on node worker, b on worker2, and one replica of c plus coredns on
// control-plane.
var fixtureFiles = map[string]string{
	endpointPath: "endpoint.json",
	ipPath:       "ip.json",
}

// newFixtureServer serves the fixtures of a node on a unix socket and returns
// the socket path. overrides replaces the handler of the given API paths.
func newFixtureServer(t *testing.T, node string, overrides map[string]http.HandlerFunc) string {
	t.Helper()

	mux := http.NewServeMux()
	for path, file := range fixtureFiles {
		handler := overrides[path]
		if handler == nil {
			content, err := os.ReadFile(filepath.Join("testdata", node, file))
			require.NoError(t, err)
			handler = func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write(content)
			}
		}
		mux.HandleFunc("/v1"+path, handler)
	}

	// Directly under os.TempDir(), not in a directory of its own:
	// t.TempDir() can exceed the unix socket path length limit on macOS, and
	// sandboxed test runs refuse connections to sockets in nested temporary
	// directories.
	socketPath := filepath.Join(os.TempDir(), fmt.Sprintf("cilium-%d.sock", time.Now().UnixNano()))
	t.Cleanup(func() { os.Remove(socketPath) })

	listener, err := net.Listen("unix", socketPath)
	require.NoError(t, err)
	server := httptest.NewUnstartedServer(mux)
	server.Listener = listener
	server.Start()
	t.Cleanup(server.Close)

	return socketPath
}

// loadSnapshot reads the fixtures of a node through the client.
func loadSnapshot(t *testing.T, node string) snapshot {
	t.Helper()
	s, err := newClient(newFixtureServer(t, node, nil), 5*time.Second).fetchSnapshot(context.Background())
	require.NoError(t, err)
	return s
}

func TestFetchSnapshot(t *testing.T) {
	s := loadSnapshot(t, "worker2")

	// Endpoint of pod b.
	i := slices.IndexFunc(s.endpoints, func(e endpoint) bool { return e.ID == 2413 })
	require.NotEqual(t, -1, i, "endpoint 2413 not found")
	b := s.endpoints[i].Status
	assert.Equal(t, identityB, b.Identity.ID)
	require.Len(t, b.Networking.Addressing, 1)
	assert.Equal(t, "10.244.3.104", b.Networking.Addressing[0].IPv4)

	// ipcache: b's IP maps to its pod and identity.
	i = slices.IndexFunc(s.ips, func(e ipEntry) bool { return e.CIDR == "10.244.3.104/32" })
	require.NotEqual(t, -1, i, "ipcache entry of pod b not found")
	assert.Equal(t, ipMetadata{Name: "b-f759d8cf8-xkjk4", Namespace: "cilium-demo"}, s.ips[i].Metadata)
	assert.Equal(t, identityB, s.ips[i].Identity)
}

func TestFetchSnapshotFixtures(t *testing.T) {
	for _, node := range []string{"worker", "worker2", "control-plane"} {
		t.Run(node, func(t *testing.T) {
			s := loadSnapshot(t, node)
			assert.NotEmpty(t, s.endpoints)
			assert.NotEmpty(t, s.ips)
		})
	}
}

func TestFetchSnapshotErrors(t *testing.T) {
	tests := []struct {
		name      string
		overrides map[string]http.HandlerFunc
		wantErr   string
	}{
		{
			name: "error status",
			overrides: map[string]http.HandlerFunc{
				ipPath: func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusInternalServerError)
				},
			},
			wantErr: "querying /ip: unexpected status 500",
		},
		{
			name: "invalid body",
			overrides: map[string]http.HandlerFunc{
				endpointPath: func(w http.ResponseWriter, _ *http.Request) {
					_, _ = w.Write([]byte(`{`))
				},
			},
			wantErr: "decoding response from /endpoint",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			socketPath := newFixtureServer(t, "worker2", tt.overrides)
			_, err := newClient(socketPath, 5*time.Second).fetchSnapshot(context.Background())
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestFetchSnapshotNoSocket(t *testing.T) {
	_, err := newClient("/nonexistent/cilium.sock", time.Second).fetchSnapshot(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "querying /endpoint")
}

// TestEndpointCIDRs covers the ipcache keys derived from local endpoints,
// which are what bounds the ipcache decode to this node.
func TestEndpointCIDRs(t *testing.T) {
	endpoints := []endpoint{
		newEndpointWithAddresses(1, "10.0.0.1", ""),
		newEndpointWithAddresses(2, "", "fd00::2"),
		newEndpointWithAddresses(3, "10.0.0.3", "fd00::3"),
		newEndpointWithAddresses(4, "", ""), // host endpoint, no addresses
	}
	assert.Equal(t, map[string]struct{}{
		"10.0.0.1/32": {},
		"fd00::2/128": {},
		"10.0.0.3/32": {},
		"fd00::3/128": {},
	}, endpointCIDRs(endpoints))
}

// TestDecodeIPs covers the filtering ipcache decode: the ipcache is
// cluster-wide, and only this node's endpoint addresses are retained.
func TestDecodeIPs(t *testing.T) {
	const body = `[
		{"cidr":"10.0.0.1/32","identity":100,"metadata":{"name":"mine","namespace":"ns"}},
		{"cidr":"10.9.9.9/32","identity":200,"metadata":{"name":"other-node-pod","namespace":"ns"}},
		{"cidr":"10.0.0.2/32","identity":300,"metadata":{}},
		{"cidr":"0.0.0.0/0","identity":2},
		{"cidr":"fd00::1/128","identity":101,"metadata":{"name":"mine6","namespace":"ns"}}
	]`
	wanted := map[string]struct{}{
		"10.0.0.1/32": {},
		"10.0.0.2/32": {},
		"fd00::1/128": {},
	}

	kept, err := decodeIPs(strings.NewReader(body), wanted)
	require.NoError(t, err)

	// A pod on another node is dropped even though the ipcache lists it, and
	// an entry naming no pod is dropped even when its CIDR is wanted.
	require.Len(t, kept, 2)
	assert.Equal(t, "10.0.0.1/32", kept[0].CIDR)
	assert.Equal(t, "mine", kept[0].Metadata.Name)
	assert.Equal(t, "fd00::1/128", kept[1].CIDR)
	assert.Equal(t, "mine6", kept[1].Metadata.Name)
}

func TestDecodeIPsErrors(t *testing.T) {
	wanted := map[string]struct{}{"10.0.0.1/32": {}}

	_, err := decodeIPs(strings.NewReader(`{"not":"an array"}`), wanted)
	assert.Error(t, err, "an object where an array is expected")

	_, err = decodeIPs(strings.NewReader(`[{"cidr":"10.0.0.1/32"`), wanted)
	assert.Error(t, err, "a truncated array")

	// An empty wanted set short-circuits in getIPs, but decodeIPs itself
	// still handles it without keeping anything.
	kept, err := decodeIPs(strings.NewReader(`[{"cidr":"10.0.0.1/32","metadata":{"name":"p"}}]`), nil)
	require.NoError(t, err)
	assert.Empty(t, kept)
}

func newEndpointWithAddresses(id endpointID, ipv4, ipv6 string) endpoint {
	return endpoint{
		ID: id,
		Status: endpointStatus{
			Networking: endpointNetworking{
				Addressing: []endpointAddress{{IPv4: ipv4, IPv6: ipv6}},
			},
		},
	}
}
