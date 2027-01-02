// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

// Package activitytree holds activitytree related files
package activitytree

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestSocketNodeRoundTrip checks that the encoding of a socket carries the seen elements and the last anomaly sent of
// its bind and connect nodes, which hold them: the socket only groups them.
func TestSocketNodeRoundTrip(t *testing.T) {
	bind := &BindNode{NodeBase: NewNodeBase(), IP: "0.0.0.0", Port: 6379}
	bind.RecordWithTimestamps(1, time.Unix(100, 0), time.Unix(900, 0))
	bind.RecordAnomalySentForImageTag(1, time.Unix(950, 0))
	conn := &ConnectNode{NodeBase: NewNodeBase(), IP: "10.0.1.8", Port: 6379}
	conn.RecordWithTimestamps(1, time.Unix(500, 0), time.Unix(500, 0))
	conn.RecordWithTimestamps(2, time.Unix(1000, 0), time.Unix(2000, 0))
	socket := &SocketNode{Family: "AF_INET", Bind: []*BindNode{bind}, Connect: []*ConnectNode{conn}}

	tags := map[uint64]string{1: "7.2", 2: "7.4"}
	ids := map[string]uint64{"7.2": 1, "7.4": 2}
	decoded := protoDecodeProtoSocket(socketNodeToProto(socket, tagEncoding{tagName: func(id uint64) string { return tags[id] }}), func(tag string) uint64 { return ids[tag] })

	require.Len(t, decoded.Bind, 1)
	require.Len(t, decoded.Connect, 1)
	for _, pair := range []struct{ want, got *NodeBase }{{&bind.NodeBase, &decoded.Bind[0].NodeBase}, {&conn.NodeBase, &decoded.Connect[0].NodeBase}} {
		for _, id := range []uint64{1, 2} {
			wantFirst, wantLast, wantOK := pair.want.GetSeenTimes(id)
			first, last, ok := pair.got.GetSeenTimes(id)
			require.Equal(t, wantOK, ok, "image tag %s", tags[id])
			assert.Equal(t, wantFirst, first)
			assert.Equal(t, wantLast, last)
		}
	}
	lastAnomalySent, sent := decoded.Bind[0].GetLastAnomalySent()
	require.True(t, sent)
	assert.Equal(t, time.Unix(950, 0).UnixNano(), lastAnomalySent.UnixNano())
	_, sent = decoded.Connect[0].GetLastAnomalySent()
	assert.False(t, sent)
}
