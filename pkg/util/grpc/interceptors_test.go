// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2024-present Datadog, Inc.

package grpc

import (
	"context"
	"net"
	"testing"

	"github.com/stretchr/testify/assert"
	"google.golang.org/grpc/peer"
)

type mockAddr struct {
	network string
	addr    string
}

func (m *mockAddr) Network() string { return m.network }
func (m *mockAddr) String() string  { return m.addr }

var _ net.Addr = (*mockAddr)(nil)

func TestExtractPeerInfo(t *testing.T) {
	tests := []struct {
		name string
		addr net.Addr
		want string
	}{
		{
			name: "TCP address strips port",
			addr: &mockAddr{network: "tcp", addr: "1.2.3.4:12345"},
			want: "1.2.3.4",
		},
		{
			name: "Unix socket returns path",
			addr: &mockAddr{network: "unix", addr: "/var/run/datadog/security-agent.sock"},
			want: "/var/run/datadog/security-agent.sock",
		},
		{
			name: "vsock normalizes ephemeral microVM context ID to fixed label",
			addr: &mockAddr{network: "vsock", addr: "vm(1780711038):12345"},
			want: "vsock",
		},
		{
			name: "vsock with different context ID also normalizes",
			addr: &mockAddr{network: "vsock", addr: "vm(42):7777"},
			want: "vsock",
		},
		{
			name: "no peer returns unknown",
			addr: nil,
			want: "unknown",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			if tt.addr != nil {
				ctx = peer.NewContext(ctx, &peer.Peer{Addr: tt.addr})
			}
			got := extractPeerInfo(ctx)
			assert.Equal(t, tt.want, got)
		})
	}
}
