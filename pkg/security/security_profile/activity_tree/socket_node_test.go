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

// TestSocketNodeBaseRoundTrip checks that the encoding carries the base node of a socket: its own seen elements, per
// image tag, and its last anomaly sent.
func TestSocketNodeBaseRoundTrip(t *testing.T) {
	bind := &BindNode{NodeBase: NewNodeBase(), IP: "0.0.0.0", Port: 6379}
	bind.RecordWithTimestamps(1, time.Unix(100, 0), time.Unix(100, 0))
	socket := &SocketNode{NodeBase: NewNodeBase(), Family: "AF_INET", Bind: []*BindNode{bind}}
	socket.RecordWithTimestamps(1, time.Unix(100, 0), time.Unix(900, 0))
	socket.RecordWithTimestamps(2, time.Unix(1000, 0), time.Unix(2000, 0))
	socket.RecordAnomalySent(time.Unix(950, 0))

	tags := map[uint64]string{1: "7.2", 2: "7.4"}
	ids := map[string]uint64{"7.2": 1, "7.4": 2}
	decoded := protoDecodeProtoSocket(socketNodeToProto(socket, func(id uint64) string { return tags[id] }), func(tag string) uint64 { return ids[tag] })

	for _, id := range []uint64{1, 2} {
		wantFirst, wantLast, _ := socket.GetSeenTimes(id)
		first, last, ok := decoded.GetSeenTimes(id)
		require.True(t, ok, "image tag %s", tags[id])
		assert.Equal(t, wantFirst, first, "the socket keeps its own first seen, not the one of its children")
		assert.Equal(t, wantLast, last, "the socket keeps its own last seen, not the one of its children")
	}
	lastAnomalySent, sent := decoded.GetLastAnomalySent()
	require.True(t, sent)
	assert.Equal(t, time.Unix(950, 0).UnixNano(), lastAnomalySent.UnixNano())
}

// TestSocketDecodeDerivesSeen checks that a socket written before sockets had a base node holds the seen elements of
// its bind and connect nodes once decoded: a parent holds every image tag of its children, at least as recently as
// they do.
func TestSocketDecodeDerivesSeen(t *testing.T) {
	bind := &BindNode{NodeBase: NewNodeBase(), IP: "0.0.0.0", Port: 6379}
	bind.AppendImageTagID(1, time.Unix(1000, 0))
	conn := &ConnectNode{NodeBase: NewNodeBase(), IP: "10.0.1.8", Port: 6379}
	conn.AppendImageTagID(1, time.Unix(500, 0))
	conn.AppendImageTagID(2, time.Unix(2000, 0))
	socket := &SocketNode{NodeBase: NewNodeBase(), Family: "AF_INET", Bind: []*BindNode{bind}, Connect: []*ConnectNode{conn}}

	tags := map[uint64]string{1: "7.2", 2: "7.4"}
	ids := map[string]uint64{"7.2": 1, "7.4": 2}
	encoded := socketNodeToProto(socket, func(id uint64) string { return tags[id] })
	encoded.NodeBase = nil // written before sockets had a base node
	decoded := protoDecodeProtoSocket(encoded, func(tag string) uint64 { return ids[tag] })

	firstSeen, lastSeen, ok := decoded.GetSeenTimes(1)
	require.True(t, ok)
	assert.Equal(t, time.Unix(500, 0).UnixNano(), firstSeen, "first seen of the earliest child")
	assert.Equal(t, time.Unix(1000, 0).UnixNano(), lastSeen, "last seen of the most recent child")
	firstSeen, lastSeen, ok = decoded.GetSeenTimes(2)
	require.True(t, ok)
	assert.Equal(t, time.Unix(2000, 0).UnixNano(), firstSeen)
	assert.Equal(t, time.Unix(2000, 0).UnixNano(), lastSeen)
}
