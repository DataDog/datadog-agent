// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux

package marshal

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/network/protocols"
	"github.com/DataDog/datadog-agent/pkg/network/protocols/tls"
)

// TestFormatConnectionTLSPreexistingUSMTag checks that a connection known as TLS only from a USM library tag is tagged
// when its handshake was not observed, and not when it was.
func TestFormatConnectionTLSPreexistingUSMTag(t *testing.T) {
	conn := tlsConn(0, tls.Tags{})
	conn.ProtocolStack = protocols.Stack{}
	conn.StaticTags = tls.ConnTagGo
	require.Contains(t, formatConnectionTags(t, &conn), tls.TagTLSPreexisting)

	conn.Monotonic.TCPEstablished = 1
	require.NotContains(t, formatConnectionTags(t, &conn), tls.TagTLSPreexisting)
}
