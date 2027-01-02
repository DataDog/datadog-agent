// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package foldspace

import (
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/DataDog/datadog-agent/comp/logs-library/metrics"
	"github.com/DataDog/datadog-agent/pkg/logs/message"
)

// encodingIntake records the dd-content-encoding and the batches of every
// stream it is opened, and acks each batch. It refuses a stream stamped with
// an encoding in refuse as the reference intake refuses one it cannot decode:
// INVALID_ARGUMENT, before acknowledging anything.
type encodingIntake struct {
	UnimplementedStatefulIntakeServer
	refuse map[string]bool
	// failNext fails the stream that receives the next batch, without acking
	// or recording it, as an intake that goes away mid-stream does.
	failNext atomic.Bool

	mu      sync.Mutex
	streams []*intakeStream
}

// intakeStream is what one stream carried: the encoding it was stamped with,
// whether it was refused, and the body of every batch it acked, in order.
type intakeStream struct {
	encoding string
	refused  bool
	batches  [][]byte
}

func (i *encodingIntake) StatefulStream(stream grpc.BidiStreamingServer[StatefulBatch, BatchStatus]) error {
	md, _ := metadata.FromIncomingContext(stream.Context())
	rec := &intakeStream{}
	if values := md.Get("dd-content-encoding"); len(values) > 0 {
		rec.encoding = values[0]
	}
	rec.refused = i.refuse[rec.encoding]
	i.mu.Lock()
	i.streams = append(i.streams, rec)
	i.mu.Unlock()
	if rec.refused {
		return status.Errorf(codes.InvalidArgument, "unsupported content encoding %q", rec.encoding)
	}
	for {
		batch, err := stream.Recv()
		if err != nil {
			return nil
		}
		if i.failNext.CompareAndSwap(true, false) {
			return status.Error(codes.Unavailable, "the intake went away")
		}
		i.mu.Lock()
		rec.batches = append(rec.batches, append([]byte(nil), batch.Data...))
		i.mu.Unlock()
		if err := stream.Send(&BatchStatus{BatchID: batch.BatchID, Status: AckOK}); err != nil {
			return err
		}
	}
}

// snapshot copies what every stream carried so far, in open order.
func (i *encodingIntake) snapshot() []intakeStream {
	i.mu.Lock()
	defer i.mu.Unlock()
	out := make([]intakeStream, len(i.streams))
	for n, s := range i.streams {
		out[n] = intakeStream{encoding: s.encoding, refused: s.refused, batches: append([][]byte(nil), s.batches...)}
	}
	return out
}

// startEncodingIntake serves an encodingIntake refusing refuse, and returns a
// GRPCTransport whose one reliable sender dials it under compression.
func startEncodingIntake(t *testing.T, compression Compression, refuse ...string) (*encodingIntake, *GRPCTransport) {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = lis.Close() })
	intake := &encodingIntake{refuse: make(map[string]bool)}
	for _, encoding := range refuse {
		intake.refuse[encoding] = true
	}
	srv := NewStatefulIntakeServer(intake)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	transport := NewGRPCTransport(&DestinationConfig{
		Senders:           []SenderSpec{{ID: 0, Address: lis.Addr().String(), Class: Reliable, APIKey: func() string { return "key" }}},
		Core:              Config{Compression: compression},
		StateRequestBytes: jsplitStreamStateRequest,
	}, nil)
	t.Cleanup(transport.Close)
	return intake, transport
}

// startEncodingDriver starts a driver over core and transport that seals
// every 20ms, so a single record goes out without waiting out a batch.
func startEncodingDriver(t *testing.T, core Core, transport Transport, sink *channelSink) *Driver {
	t.Helper()
	d := NewDriver(DriverOptions{
		Core:            core,
		Transport:       transport,
		Sink:            sink,
		PipelineMonitor: metrics.NewNoopPipelineMonitor("test"),
		PipelineDepth:   4,
		ShutdownTimeout: 500 * time.Millisecond,
		BatchWait:       20 * time.Millisecond,
	})
	d.Start()
	t.Cleanup(d.Stop)
	return d
}

// waitDurable waits up to 10s for n payloads on sink, which a native core
// reaches only after a reconnect backoff.
func waitDurable(t *testing.T, sink *channelSink, n int) []*message.Payload {
	t.Helper()
	var out []*message.Payload
	deadline := time.After(10 * time.Second)
	for len(out) < n {
		select {
		case p := <-sink.ch:
			out = append(out, p)
		case <-deadline:
			t.Fatalf("timed out waiting for %d durable payloads, got %d", n, len(out))
		}
	}
	return out
}

// The driver asks the core for each stream's encoding before it dials it, and
// stamps the stream with the answer. An intake that refuses the stream-scoped
// token fails that stream before acknowledging anything, and the core's
// fallback reaches the intake as the JSON split on the next stream.
func TestDriverFallsBackWhenIntakeRefusesStreamEncoding(t *testing.T) {
	intake, transport := startEncodingIntake(t, JSplitStream, EncodingName(JSplitStream))
	core := NewFakeCore(FakeCoreConfig{Classes: []SenderClass{Reliable}, Compression: JSplitStream})
	sink := newChannelSink()
	d := startEncodingDriver(t, core, transport, sink)

	// FakeCore, unlike the library, does not replay what a failed stream
	// carried, so the record sent onto the refused stream is never durable.
	d.Offer(testMessage("sent onto the refused stream"))
	require.Eventually(t, func() bool { return len(intake.snapshot()) == 2 }, 5*time.Second, 5*time.Millisecond,
		"a stream refused before any ack must be replaced")

	d.Offer(testMessage("carried under the fallback"))
	waitDurable(t, sink, 1)

	streams := intake.snapshot()
	require.Len(t, streams, 2)
	assert.Equal(t, EncodingName(JSplitStream), streams[0].encoding)
	assert.True(t, streams[0].refused)
	assert.Empty(t, streams[0].batches)
	assert.Equal(t, EncodingName(JSplit), streams[1].encoding)
	assert.False(t, streams[1].refused)
	assert.Equal(t, [][]byte{[]byte("carried under the fallback")}, streams[1].batches)

	assert.Equal(t, []EncodingCall{
		{Sender: 0, Stream: 1, Encoding: EncodingName(JSplitStream)},
		{Sender: 0, Stream: 2, Encoding: EncodingName(JSplit)},
	}, core.EncodingCalls(), "each stream's encoding is asked for once, before it is dialed")
}

// Every dial stamps what the core settled for that stream, including a redial
// after a failed dial, which is a new stream the core answers afresh.
func TestDriverStampsEveryDialWithItsStreamEncoding(t *testing.T) {
	core := NewFakeCore(FakeCoreConfig{Classes: []SenderClass{Reliable}, Compression: JSplitStream})
	transport := NewFakeTransport(1)
	transport.SetOpenError(0, status.Error(codes.Unavailable, "connection refused"))
	sink := newChannelSink()
	d := startDriver(t, core, transport, sink, false)

	d.Offer(testMessage("after a failed dial"))
	waitPayloads(t, sink, 1)

	// The failed dial asked for the stream-scoped token and never had an ack,
	// so the library's rule, which FakeCore follows, falls back.
	assert.Equal(t, []Dial{
		{Sender: 0, Stream: 1, Encoding: EncodingName(JSplitStream)},
		{Sender: 0, Stream: 2, Encoding: EncodingName(JSplit)},
	}, transport.Dialed())
	assert.Equal(t, []EncodingCall{
		{Sender: 0, Stream: 1, Encoding: EncodingName(JSplitStream)},
		{Sender: 0, Stream: 2, Encoding: EncodingName(JSplit)},
	}, core.EncodingCalls())
}

// Under any other compression every stream carries the configured token.
func TestDriverStampsConfiguredEncodingOutsideJSplitStream(t *testing.T) {
	core := NewFakeCore(FakeCoreConfig{Classes: []SenderClass{Reliable}, Compression: JSplit})
	transport := NewFakeTransport(1)
	transport.SetOpenError(0, status.Error(codes.Unavailable, "connection refused"))
	sink := newChannelSink()
	d := startDriver(t, core, transport, sink, false)

	d.Offer(testMessage("jsplit"))
	waitPayloads(t, sink, 1)
	assert.Equal(t, []Dial{
		{Sender: 0, Stream: 1, Encoding: EncodingName(JSplit)},
		{Sender: 0, Stream: 2, Encoding: EncodingName(JSplit)},
	}, transport.Dialed())
}

// A dial abandoned for want of a delegated-auth key never reaches the intake,
// so it must not settle the stream's encoding: asked for and then abandoned,
// the stream would start JSplitStream's fallback, and the first stream the
// intake does see would carry the JSON split.
func TestAbandonedDialDoesNotSettleStreamEncoding(t *testing.T) {
	shortenCredentialWait(t)
	fake := NewFakeCore(FakeCoreConfig{Classes: []SenderClass{Reliable}, Compression: JSplitStream})
	core := &streamErrorCore{Core: fake}
	transport := &gatedTransport{FakeTransport: NewFakeTransport(1)}
	sink := newChannelSink()
	d := startDriver(t, core, transport, sink, false)

	d.Offer(testMessage("no key yet"))
	require.Eventually(t, func() bool { return core.abandoned.Load() > 0 }, 2*time.Second, 5*time.Millisecond)

	transport.set(true, false)
	require.Eventually(t, func() bool { return transport.Opens() > 0 }, 2*time.Second, 5*time.Millisecond)
	d.Offer(testMessage("with a key"))
	waitPayloads(t, sink, 1)

	dialed := transport.Dialed()
	require.Len(t, dialed, 1)
	assert.Equal(t, EncodingName(JSplitStream), dialed[0].Encoding, "the first stream the intake sees carries the configured token")
	assert.Equal(t, []EncodingCall{{Sender: 0, Stream: dialed[0].Stream, Encoding: EncodingName(JSplitStream)}}, fake.EncodingCalls(),
		"only the stream that was dialed was asked for its encoding")
}
