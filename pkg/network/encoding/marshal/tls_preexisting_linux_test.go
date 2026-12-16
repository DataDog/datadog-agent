// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && bpf

package marshal

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/network/protocols"
	"github.com/DataDog/datadog-agent/pkg/network/protocols/http"
	"github.com/DataDog/datadog-agent/pkg/network/protocols/tls"
	"github.com/DataDog/datadog-agent/pkg/process/util"
)

// TestFormatConnectionTLSPreexistingUSMTag checks that a connection known as TLS only from the TLS library tag a USM
// encoder returns is tagged when its handshake was not observed, and not when it was.
func TestFormatConnectionTLSPreexistingUSMTag(t *testing.T) {
	conn := tlsConn(0, tls.Tags{})
	conn.ProtocolStack = protocols.Stack{}
	conn.Source = util.AddressFromString("10.1.1.1")
	conn.Dest = util.AddressFromString("10.2.2.2")
	conn.SPort = 60000
	conn.DPort = 443

	stats := http.NewRequestStats()
	stats.AddRequest(200, 10, tls.ConnTagGo, nil)
	key := http.NewKey(conn.Source, conn.Dest, conn.SPort, conn.DPort, []byte("/"), true, http.MethodGet)
	usmData := map[http.Key]*http.RequestStats{key: stats}

	require.Zero(t, conn.StaticTags)
	require.Contains(t, formatConnectionTags(t, &conn, newHTTPEncoder(usmData)), tls.TagTLSPreexisting)
	require.NotContains(t, formatConnectionTags(t, &conn), tls.TagTLSPreexisting, "tagged without the encoder's tag")

	conn.Monotonic.TCPEstablished = 1
	require.NotContains(t, formatConnectionTags(t, &conn, newHTTPEncoder(usmData)), tls.TagTLSPreexisting)
}

