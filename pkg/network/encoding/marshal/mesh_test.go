// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package marshal

import (
	"bytes"
	"testing"

	model "github.com/DataDog/agent-payload/v5/process"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/network"
	"github.com/DataDog/datadog-agent/pkg/process/util"
)

func TestMarshalConnectionsMeshAttributionRoundTrip(t *testing.T) {
	conns := &network.Connections{
		ProxyTunnels: []network.ProxyTunnel{
			{
				Source:             util.AddressFromString("100.64.69.250"),
				Dest:               util.AddressFromString("100.64.132.19"),
				SPort:              48406,
				DPort:              15008,
				Family:             network.AFINET,
				NetNS:              4026532672,
				Pid:                9729,
				ProxyType:          network.ProxyTypeZtunnel,
				Direction:          network.OUTGOING,
				StreamID:           3,
				TunnelDestination:  "172.20.24.198:8080",
				OriginalSource:     "100.64.69.250:51776",
				DestinationService: "sb2-server.sb2-servers.svc.cluster.local",
				SourceWorkload:     "sb2-client",
				SourceNamespace:    "sb2-clients",
				SourceCluster:      "Kubernetes",
				Traceparent:        "00-abc-def-01",
				InnerProtocol:      network.ProxyL7ProtocolHTTP1,
				OpenTimestampNs:    1000,
				CloseTimestampNs:   2000,
				Closed:             true,
				CloseReason:        network.ProxyTunnelCloseReasonEndStream,
				LastBytesSent:      10126,
				LastBytesReceived:  63246,
				PeerDestination:    "100.64.131.20:8078",
				PeerStreamID:       7,
				SourceContainerID:  "c0ffee",
			},
		},
		ProxyL7Requests: []network.ProxyL7Request{
			{
				Source:            util.AddressFromString("100.64.132.19"),
				Dest:              util.AddressFromString("100.64.69.250"),
				SPort:             15008,
				DPort:             48406,
				Family:            network.AFINET,
				NetNS:             4026532516,
				Pid:               9921,
				ProxyType:         network.ProxyTypeEnvoy,
				Direction:         network.INCOMING,
				Protocol:          network.ProxyL7ProtocolHTTP2,
				OuterStreamID:     7,
				StreamID:          1,
				Method:            "POST",
				Host:              "sb2-server.sb2-servers.svc.cluster.local:8079",
				Path:              "/grpc.health.v1.Health/Check",
				XForwardedFor:     "100.64.69.250",
				Traceparent:       "00-111-222-01",
				XRequestID:        "req-uuid-123",
				TimestampNs:       3000,
				Bytes:             256,
				RequestBytes:      256,
				ResponseBytes:     640,
				OriginalSource:    "100.64.69.242:51776",
				TunnelDestination: "100.64.131.20:8079",
				PeerOuterStreamID: 3,
			},
		},
	}

	var buf bytes.Buffer
	modeler, err := NewConnectionsModeler(conns)
	require.NoError(t, err)
	defer modeler.Close()
	m := GetMarshaler("application/protobuf")
	require.NoError(t, m.Marshal(conns, &buf, modeler))

	var decoded model.Connections
	require.NoError(t, decoded.Unmarshal(buf.Bytes()))

	require.Len(t, decoded.ProxyTunnels, 1)
	pt := decoded.ProxyTunnels[0]
	assert.Equal(t, "100.64.69.250", pt.Laddr.Ip)
	assert.Equal(t, int32(48406), pt.Laddr.Port)
	assert.Equal(t, "100.64.132.19", pt.Raddr.Ip)
	assert.Equal(t, int32(15008), pt.Raddr.Port)
	assert.Equal(t, model.ConnectionFamily_v4, pt.Family)
	assert.Equal(t, uint32(4026532672), pt.NetNS)
	assert.Equal(t, int32(9729), pt.Pid)
	assert.Equal(t, model.ProxyType_proxyTypeZtunnel, pt.ProxyType)
	assert.Equal(t, model.ConnectionDirection_outgoing, pt.Direction)
	assert.Equal(t, uint32(3), pt.StreamId)
	assert.Equal(t, "172.20.24.198:8080", pt.TunnelDestination)
	assert.Equal(t, "100.64.69.250:51776", pt.OriginalSource)
	assert.Equal(t, "sb2-server.sb2-servers.svc.cluster.local", pt.DestinationService)
	assert.Equal(t, "sb2-client", pt.SourceWorkload)
	assert.Equal(t, "sb2-clients", pt.SourceNamespace)
	assert.Equal(t, "Kubernetes", pt.SourceCluster)
	assert.Equal(t, "00-abc-def-01", pt.Traceparent)
	assert.Equal(t, model.ProxyL7Protocol_proxyL7ProtocolHTTP1, pt.InnerProtocol)
	assert.True(t, pt.Closed)
	assert.Equal(t, model.ProxyTunnelCloseReason_tunnelCloseReasonEndStream, pt.CloseReason)
	assert.Equal(t, uint64(10126), pt.LastBytesSent)
	assert.Equal(t, uint64(63246), pt.LastBytesReceived)
	assert.Equal(t, "100.64.131.20:8078", pt.PeerDestination)
	assert.Equal(t, uint32(7), pt.PeerStreamId)
	assert.Equal(t, "c0ffee", pt.SourceContainerId)

	require.Len(t, decoded.ProxyL7Requests, 1)
	l7 := decoded.ProxyL7Requests[0]
	assert.Equal(t, "100.64.132.19", l7.Laddr.Ip)
	assert.Equal(t, int32(15008), l7.Laddr.Port)
	assert.Equal(t, "100.64.69.250", l7.Raddr.Ip)
	assert.Equal(t, int32(48406), l7.Raddr.Port)
	assert.Equal(t, model.ProxyType_proxyTypeEnvoy, l7.ProxyType)
	assert.Equal(t, model.ProxyL7Protocol_proxyL7ProtocolHTTP2, l7.Protocol)
	assert.Equal(t, uint32(7), l7.OuterStreamId)
	assert.Equal(t, uint32(1), l7.StreamId)
	assert.Equal(t, "POST", l7.Method)
	assert.Equal(t, "sb2-server.sb2-servers.svc.cluster.local:8079", l7.Host)
	assert.Equal(t, "/grpc.health.v1.Health/Check", l7.Path)
	assert.Equal(t, "100.64.69.250", l7.XForwardedFor)
	assert.Equal(t, "00-111-222-01", l7.Traceparent)
	assert.Equal(t, "req-uuid-123", l7.XRequestId)
	assert.Equal(t, uint64(256), l7.Bytes)
	assert.Equal(t, uint64(256), l7.RequestBytes)
	assert.Equal(t, uint64(640), l7.ResponseBytes)
	assert.Equal(t, "100.64.69.242:51776", l7.OriginalSource)
	assert.Equal(t, "100.64.131.20:8079", l7.TunnelDestination)
	assert.Equal(t, uint32(3), l7.PeerOuterStreamId)
}
