// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package network

import (
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/network/protocols"
	"github.com/DataDog/datadog-agent/pkg/network/protocols/tls"
)

func preexistingTestConn(established uint16, encryption protocols.ProtocolType, tags tls.Tags) ConnectionStats {
	var c ConnectionStats
	c.Type = TCP
	c.ProtocolStack = protocols.Stack{Encryption: encryption}
	c.Monotonic.TCPEstablished = established
	c.TLSTags = tags
	return c
}

func TestIsPreexistingTLS(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("pre-existing connections are not detected on Windows")
	}

	helloTags := tls.Tags{ChosenVersion: 0x0304, CipherSuite: 0x1301, OfferedVersions: tls.OfferedTLSVersion13}
	udp := preexistingTestConn(0, protocols.TLS, tls.Tags{})
	udp.Type = UDP
	plain := preexistingTestConn(0, protocols.Unknown, tls.Tags{})
	plain.ProtocolStack.Application = protocols.HTTP
	resumed := preexistingTestConn(0, protocols.TLS, tls.Tags{})
	resumed.HandshakeSeenBeforeEviction = true

	tests := []struct {
		desc string
		conn ConnectionStats
		want bool
	}{
		{desc: "pre-existing TLS", conn: preexistingTestConn(0, protocols.TLS, tls.Tags{}), want: true},
		{desc: "pre-existing TLS with hello tags", conn: preexistingTestConn(0, protocols.TLS, helloTags), want: false},
		{desc: "pre-existing TLS with a record header version", conn: preexistingTestConn(0, protocols.TLS, tls.Tags{ChosenVersion: 0x0301}), want: true},
		{desc: "pre-existing TLS with an alert", conn: preexistingTestConn(0, protocols.TLS, tls.Tags{AlertDescription: 40}), want: false},
		{desc: "new TLS with hello tags", conn: preexistingTestConn(1, protocols.TLS, helloTags), want: false},
		{desc: "new TLS without hello tags", conn: preexistingTestConn(1, protocols.TLS, tls.Tags{}), want: false},
		{desc: "TLS resumed after its stats were evicted", conn: resumed, want: false},
		{desc: "pre-existing non-TLS", conn: plain, want: false},
		{desc: "UDP", conn: udp, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			require.Equal(t, tt.want, tt.conn.IsPreexistingTLS(tt.conn.StaticTags))
		})
	}
}
