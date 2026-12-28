// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubelet

package cilium

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"
)

const (
	// The host is ignored: requests go to the unix socket.
	baseURL = "http://cilium/v1"

	endpointPath = "/endpoint"
	ipPath       = "/ip"
)

// client reads the Cilium agent API over its unix socket.
type client struct {
	httpClient *http.Client
}

func newClient(socketPath string, timeout time.Duration) *client {
	return &client{
		httpClient: &http.Client{
			Timeout: timeout,
			Transport: &http.Transport{
				DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					var d net.Dialer
					return d.DialContext(ctx, "unix", socketPath)
				},
				IdleConnTimeout: 30 * time.Second,
			},
		},
	}
}

// fetchSnapshot reads the local endpoints and the ipcache entries of their
// addresses.
func (c *client) fetchSnapshot(ctx context.Context) (snapshot, error) {
	var s snapshot
	if err := c.get(ctx, endpointPath, &s.endpoints); err != nil {
		return snapshot{}, err
	}
	ips, err := c.getIPs(ctx, endpointCIDRs(s.endpoints))
	if err != nil {
		return snapshot{}, err
	}
	s.ips = ips
	return s, nil
}

// endpointCIDRs returns the ipcache keys of the local endpoints' addresses.
func endpointCIDRs(endpoints []endpoint) map[string]struct{} {
	wanted := make(map[string]struct{}, 2*len(endpoints))
	for _, e := range endpoints {
		for _, addr := range e.Status.Networking.Addressing {
			if addr.IPv4 != "" {
				wanted[addr.IPv4+"/32"] = struct{}{}
			}
			if addr.IPv6 != "" {
				wanted[addr.IPv6+"/128"] = struct{}{}
			}
		}
	}
	return wanted
}

// getIPs reads the ipcache, keeping only the entries for the given CIDRs.
//
// The ipcache is cluster-wide: it holds an entry per pod in the whole
// cluster, plus node and CIDR entries, while the collector only ever looks up
// the addresses of this node's own endpoints. Decoding the array element by
// element and discarding the rest keeps the retained set proportional to the
// node rather than to the cluster.
func (c *client) getIPs(ctx context.Context, wanted map[string]struct{}) ([]ipEntry, error) {
	if len(wanted) == 0 {
		return nil, nil
	}

	resp, err := c.do(ctx, ipPath)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	return decodeIPs(resp.Body, wanted)
}

// decodeIPs decodes an ipcache array element by element, keeping only the
// entries for the given CIDRs that name a pod.
func decodeIPs(r io.Reader, wanted map[string]struct{}) ([]ipEntry, error) {
	dec := json.NewDecoder(r)
	if _, err := dec.Token(); err != nil { // opening '['
		return nil, fmt.Errorf("decoding response from %s: %w", ipPath, err)
	}
	kept := make([]ipEntry, 0, len(wanted))
	for dec.More() {
		var e ipEntry
		if err := dec.Decode(&e); err != nil {
			return nil, fmt.Errorf("decoding response from %s: %w", ipPath, err)
		}
		if _, ok := wanted[e.CIDR]; ok && e.Metadata.Name != "" {
			kept = append(kept, e)
		}
	}
	return kept, nil
}

func (c *client) get(ctx context.Context, path string, out any) error {
	resp, err := c.do(ctx, path)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("decoding response from %s: %w", path, err)
	}
	return nil
}

// do issues the GET and checks the status. The caller closes the body.
func (c *client) do(ctx context.Context, path string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+path, nil)
	if err != nil {
		return nil, fmt.Errorf("building request for %s: %w", path, err)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("querying %s: %w", path, err)
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("querying %s: unexpected status %s", path, resp.Status)
	}
	return resp, nil
}
