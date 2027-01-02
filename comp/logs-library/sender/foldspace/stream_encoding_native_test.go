// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build foldspace

package foldspace

import (
	"bytes"
	"encoding/binary"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// zstdMagic opens a zstd frame. An fs-jsplit-stream body runs every block of
// a stream through one zstd frame, so the magic opens the first batch a cold
// encoder writes and no other batch of the stream.
var zstdMagic = []byte{0x28, 0xb5, 0x2f, 0xfd}

// opensColdStream reports whether an fs-jsplit-stream body is the first its
// stream's encoder wrote: past the ten varint frame lengths, the first
// non-empty block, which no empty frame before it displaces, opens a zstd
// frame.
func opensColdStream(t *testing.T, body []byte) bool {
	t.Helper()
	rest := body
	for frame := 0; frame < 10; frame++ {
		_, n := binary.Uvarint(rest)
		require.Positive(t, n, "frame %d's length is not a varint", frame)
		rest = rest[n:]
	}
	require.NotEmpty(t, rest, "a batch carries at least one block")
	return bytes.HasPrefix(rest, zstdMagic)
}

// nativeStreamConfig is a JSplitStream core that reconnects within 50ms.
func nativeStreamConfig() Config {
	cfg := nativeTestConfig()
	cfg.Compression = JSplitStream
	cfg.ReconnectBackoffBase = 10 * time.Millisecond
	cfg.ReconnectBackoffCap = 50 * time.Millisecond
	return cfg
}

// The library's token for each compression is the one EncodingName gives it,
// which is what the transport stamps when the driver names none. Under
// JSplitStream a first stream asks for the stream-scoped token.
func TestNativeStreamContentEncoding(t *testing.T) {
	for _, compression := range []Compression{Identity, Zstd, JSplit, JSplitStream} {
		cfg := nativeTestConfig()
		cfg.Compression = compression
		if compression == Zstd {
			cfg.ZstdLevel = 3
		}
		core, err := NewNativeCore(cfg)
		require.NoError(t, err)
		assert.Equal(t, EncodingName(compression), core.StreamContentEncoding(0, 1), "compression %d", compression)
		core.Close()
	}
}

// Against the real library, a stream refused for its stream-scoped token is
// replaced by one carrying the JSON split, and the record the refused stream
// was to carry is replayed on it and made durable.
func TestNativeDriverFallsBackWhenIntakeRefusesStreamEncoding(t *testing.T) {
	intake, transport := startEncodingIntake(t, JSplitStream, EncodingName(JSplitStream))
	core, err := NewNativeCore(nativeStreamConfig())
	require.NoError(t, err)
	sink := newChannelSink()
	d := startEncodingDriver(t, core, transport, sink)

	d.Offer(testMessage("refused, then replayed under the JSON split"))
	waitDurable(t, sink, 1)

	streams := intake.snapshot()
	require.Len(t, streams, 2)
	assert.Equal(t, EncodingName(JSplitStream), streams[0].encoding)
	assert.True(t, streams[0].refused)
	assert.Equal(t, EncodingName(JSplit), streams[1].encoding)
	assert.NotEmpty(t, streams[1].batches, "the fallback stream carries the replayed record")
}

// A stream the intake accepted keeps one zstd stream across its batches. When
// it fails, the replacement starts cold: its first batch opens a new zstd
// frame rather than continuing the failed stream's, and it carries the
// stream-scoped token again, because the intake had acknowledged the token on
// the failed stream.
func TestNativeJSplitStreamRedialStartsCold(t *testing.T) {
	intake, transport := startEncodingIntake(t, JSplitStream)
	core, err := NewNativeCore(nativeStreamConfig())
	require.NoError(t, err)
	sink := newChannelSink()
	d := startEncodingDriver(t, core, transport, sink)

	d.Offer(testMessage("request 1 served in 5 ms by 3f0c2a4e-8d1b-4c6a-9e2f-7b5d1a0c9e84"))
	waitDurable(t, sink, 1)
	d.Offer(testMessage("request 2 served in 7 ms by 3f0c2a4e-8d1b-4c6a-9e2f-7b5d1a0c9e84"))
	waitDurable(t, sink, 1)

	streams := intake.snapshot()
	require.Len(t, streams, 1)
	first := streams[0].batches
	require.GreaterOrEqual(t, len(first), 2, "both records went out on the first stream")
	assert.True(t, opensColdStream(t, first[0]), "the first stream's first batch opens its zstd frame")
	for i, batch := range first[1:] {
		assert.False(t, opensColdStream(t, batch), "batch %d continues the stream's zstd frame", i+1)
	}

	intake.failNext.Store(true)
	d.Offer(testMessage("request 3 served in 9 ms by 3f0c2a4e-8d1b-4c6a-9e2f-7b5d1a0c9e84"))
	waitDurable(t, sink, 1)

	streams = intake.snapshot()
	require.Len(t, streams, 2, "the failed stream was replaced")
	assert.Equal(t, EncodingName(JSplitStream), streams[1].encoding,
		"a stream the intake acknowledged the token on does not start the fallback")
	require.NotEmpty(t, streams[1].batches)
	assert.True(t, opensColdStream(t, streams[1].batches[0]), "the replacement stream's first batch opens a new zstd frame")
	for i, batch := range streams[1].batches[1:] {
		assert.False(t, opensColdStream(t, batch), "replacement batch %d continues its own zstd frame", i+1)
	}
}
