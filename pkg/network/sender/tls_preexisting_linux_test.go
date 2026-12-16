// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux

package sender

import (
	"slices"
	"testing"

	model "github.com/DataDog/agent-payload/v5/process"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/network"
	"github.com/DataDog/datadog-agent/pkg/network/protocols/tls"
)

// TestNetworkConnectionTagsTLSPreexistingUSMTag checks that direct send tags a connection known as TLS only from a USM
// library tag when its handshake was not observed, and not when it was.
func TestNetworkConnectionTagsTLSPreexistingUSMTag(t *testing.T) {
	p := makeConnections(2)
	for i := range p {
		p[i].Type = network.TCP
		p[i].StaticTags = tls.ConnTagGo
	}
	p[1].Monotonic.TCPEstablished = 1

	d := mockDirectSender(t, nil)
	conns := &network.Connections{BufferedData: network.BufferedData{Conns: p}}
	payloads := slices.Collect(d.batches(conns, 1))
	require.Len(t, payloads, 1)
	m, err := model.DecodeMessage(payloads[0])
	require.NoError(t, err)
	c, ok := m.Body.(*model.CollectorConnections)
	require.True(t, ok)
	require.Len(t, c.Connections, 2)

	assert.Contains(t, c.GetConnectionsTags(c.Connections[0].TagsIdx), tls.TagTLSPreexisting)
	assert.NotContains(t, c.GetConnectionsTags(c.Connections[1].TagsIdx), tls.TagTLSPreexisting)
}
