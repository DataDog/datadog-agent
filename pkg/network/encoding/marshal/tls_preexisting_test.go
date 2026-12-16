// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package marshal

import (
	"runtime"
	"testing"

	model "github.com/DataDog/agent-payload/v5/process"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/network"
	"github.com/DataDog/datadog-agent/pkg/network/indexedset"
	"github.com/DataDog/datadog-agent/pkg/network/protocols"
	"github.com/DataDog/datadog-agent/pkg/network/protocols/tls"
)

var helloTags = tls.Tags{ChosenVersion: 0x0304, CipherSuite: 0x1301, OfferedVersions: tls.OfferedTLSVersion13}

func tlsConn(established uint16, tags tls.Tags) network.ConnectionStats {
	var c network.ConnectionStats
	c.Type = network.TCP
	c.ProtocolStack = protocols.Stack{Encryption: protocols.TLS}
	c.Monotonic.TCPEstablished = established
	c.TLSTags = tags
	return c
}

func formatConnectionTags(t *testing.T, conn *network.ConnectionStats, usmEncoders ...USMEncoder) []string {
	conns := &network.Connections{}
	ipc := make(ipCache)
	tagsSet := indexedset.New[string](0)
	streamer := NewProtoTestStreamer[*model.Connection]()
	builder := model.NewConnectionBuilder(streamer)
	FormatConnection(builder, conn, nil, usmEncoders, newDNSFormatter(conns, ipc), ipc, newResolvConfFormatter(conns), tagsSet, 0)
	got := streamer.Unwrap(t, &model.Connection{})
	idx := make([]int32, 0, len(got.Tags))
	for _, i := range got.Tags {
		idx = append(idx, int32(i))
	}
	return tagsSet.Subset(idx)
}

func TestFormatConnectionTLSPreexisting(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("pre-existing connections are not detected on Windows")
	}

	t.Run("pre-existing", func(t *testing.T) {
		conn := tlsConn(0, tls.Tags{})
		require.Contains(t, formatConnectionTags(t, &conn), tls.TagTLSPreexisting)

		// a later interval with new traffic keeps the tag
		conn.Last.SentBytes = 100
		conn.Monotonic.SentBytes += 100
		require.Contains(t, formatConnectionTags(t, &conn), tls.TagTLSPreexisting)
	})

	t.Run("new", func(t *testing.T) {
		conn := tlsConn(1, helloTags)
		tags := formatConnectionTags(t, &conn)
		require.NotContains(t, tags, tls.TagTLSPreexisting)
		require.Contains(t, tags, tls.VersionTags[0x0304])
	})
}
