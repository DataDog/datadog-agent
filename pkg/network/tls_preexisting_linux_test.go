// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux

package network

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/network/protocols"
	"github.com/DataDog/datadog-agent/pkg/network/protocols/tls"
)

func TestIsPreexistingTLSFromUSMTag(t *testing.T) {
	c := preexistingTestConn(0, protocols.Unknown, tls.Tags{})
	require.False(t, c.IsPreexistingTLS(0))
	require.True(t, c.IsPreexistingTLS(tls.ConnTagGo))

	c.Monotonic.TCPEstablished = 1
	require.False(t, c.IsPreexistingTLS(tls.ConnTagGo))
}
