// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux || (windows && npm)

package sender

import (
	"slices"
	"testing"

	model "github.com/DataDog/agent-payload/v5/process"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/network"
	"github.com/DataDog/datadog-agent/pkg/process/util"
)

func makeProxyTunnels(n int) []network.ProxyTunnel {
	out := make([]network.ProxyTunnel, n)
	for i := range n {
		out[i] = network.ProxyTunnel{
			Source:            util.AddressFromString("100.64.69.250"),
			Dest:              util.AddressFromString("100.64.132.19"),
			SPort:             48406,
			DPort:             15008,
			Family:            network.AFINET,
			NetNS:             4026532672,
			Pid:               9729,
			ProxyType:         network.ProxyTypeZtunnel,
			Direction:         network.OUTGOING,
			StreamID:          uint32(2*i + 1),
			TunnelDestination: "172.20.24.198:8080",
			OriginalSource:    "100.64.69.250:51776",
		}
	}
	return out
}

func makeProxyL7Requests(n int) []network.ProxyL7Request {
	out := make([]network.ProxyL7Request, n)
	for i := range n {
		out[i] = network.ProxyL7Request{
			Source:        util.AddressFromString("100.64.6.4"),
			Dest:          util.AddressFromString("100.64.1.68"),
			SPort:         51870,
			DPort:         8080,
			Family:        network.AFINET,
			Pid:           10763,
			ProxyType:     network.ProxyTypeEnvoy,
			Direction:     network.OUTGOING,
			Protocol:      network.ProxyL7ProtocolHTTP1,
			Method:        "GET",
			Host:          "sb1-server:8080",
			Path:          "/echo",
			XRequestID:    "req-1",
			OuterStreamID: uint32(i),
		}
	}
	return out
}

func TestDirectSenderMeshBatching(t *testing.T) {
	d := mockDirectSender(t, nil)
	d.maxConnsPerMessage = 2
	d.networkID = "nid"

	t.Run("zero connections with tunnels and L7 still emits batches", func(t *testing.T) {
		conns := &network.Connections{
			ProxyTunnels:    makeProxyTunnels(3),
			ProxyL7Requests: makeProxyL7Requests(2),
		}
		payloads := slices.Collect(d.batches(conns, 42))
		require.Len(t, payloads, 2)

		var totalTunnels, totalL7 int
		for _, p := range payloads {
			m, err := model.DecodeMessage(p)
			require.NoError(t, err)
			cc, ok := m.Body.(*model.CollectorConnections)
			require.True(t, ok)
			assert.Equal(t, int32(42), cc.GroupId)
			assert.Equal(t, int32(2), cc.GroupSize)
			assert.Empty(t, cc.Connections)
			totalTunnels += len(cc.ProxyTunnels)
			totalL7 += len(cc.ProxyL7Requests)
		}
		assert.Equal(t, 3, totalTunnels)
		assert.Equal(t, 2, totalL7)
	})

	t.Run("tunnels exceeding connection batch count extend groupSize", func(t *testing.T) {
		conns := &network.Connections{
			BufferedData:    network.BufferedData{Conns: makeConnections(1)},
			ProxyTunnels:    makeProxyTunnels(5),
			ProxyL7Requests: makeProxyL7Requests(3),
		}
		payloads := slices.Collect(d.batches(conns, 99))
		require.Len(t, payloads, 3)

		var totalConns, totalTunnels, totalL7 int
		for _, p := range payloads {
			m, err := model.DecodeMessage(p)
			require.NoError(t, err)
			cc, ok := m.Body.(*model.CollectorConnections)
			require.True(t, ok)
			assert.Equal(t, int32(99), cc.GroupId)
			assert.Equal(t, int32(3), cc.GroupSize)
			assert.LessOrEqual(t, len(cc.ProxyTunnels), 2)
			assert.LessOrEqual(t, len(cc.ProxyL7Requests), 2)
			totalConns += len(cc.Connections)
			totalTunnels += len(cc.ProxyTunnels)
			totalL7 += len(cc.ProxyL7Requests)
		}
		assert.Equal(t, 1, totalConns)
		assert.Equal(t, 5, totalTunnels)
		assert.Equal(t, 3, totalL7)
	})
}
