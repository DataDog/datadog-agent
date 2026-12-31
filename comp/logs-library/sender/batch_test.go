// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package sender

import (
	"bytes"
	"errors"
	"io"
	"math/rand"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/comp/logs-library/metrics"
	compressionfx "github.com/DataDog/datadog-agent/comp/serializer/logscompression/fx-mock"
	"github.com/DataDog/datadog-agent/pkg/logs/message"
	"github.com/DataDog/datadog-agent/pkg/util/compression"
	gzipimpl "github.com/DataDog/datadog-agent/pkg/util/compression/impl-gzip"
	zlibimpl "github.com/DataDog/datadog-agent/pkg/util/compression/impl-zlib"
	zstdimpl "github.com/DataDog/datadog-agent/pkg/util/compression/impl-zstd"
)

// trackingStreamCompressor wraps a bytes.Buffer to satisfy StreamCompressor
// and counts how many times Close was called.
type trackingStreamCompressor struct {
	*bytes.Buffer
	closeCount *atomic.Int32
}

func (t *trackingStreamCompressor) Close() error {
	t.closeCount.Add(1)
	return nil
}

func (t *trackingStreamCompressor) wasClosed() bool {
	return t.closeCount.Load() > 0
}

func (t *trackingStreamCompressor) Flush() error { return nil }

// trackingCompressor is a compression.Compressor that produces
// trackingStreamCompressor instances so tests can observe Close calls.
type trackingCompressor struct {
	lastCompressor *trackingStreamCompressor
}

func (tc *trackingCompressor) Compress(src []byte) ([]byte, error)   { return src, nil }
func (tc *trackingCompressor) Decompress(src []byte) ([]byte, error) { return src, nil }
func (tc *trackingCompressor) CompressBound(sourceLen int) int       { return sourceLen }
func (tc *trackingCompressor) ContentEncoding() string               { return "identity" }
func (tc *trackingCompressor) NewStreamCompressor(buf *bytes.Buffer) compression.StreamCompressor {
	sc := &trackingStreamCompressor{Buffer: buf, closeCount: &atomic.Int32{}}
	tc.lastCompressor = sc
	return sc
}

// errorSerializer always returns an error, used to trigger error-path resets.
type errorSerializer struct{}

func (e *errorSerializer) Serialize(_ *message.Message, _ io.Writer) error {
	return errors.New("synthetic serialization error")
}
func (e *errorSerializer) Finish(_ io.Writer) error {
	return errors.New("synthetic finish error")
}
func (e *errorSerializer) Reset() {}

type finishErrorSerializer struct{ Serializer }

func (s *finishErrorSerializer) Finish(io.Writer) error {
	return errors.New("synthetic finish error")
}

type closeErrorCompressor struct{ compression.StreamCompressor }

func (c *closeErrorCompressor) Close() error {
	_ = c.StreamCompressor.Close()
	return errors.New("synthetic close error")
}

func createTestBatch() *batch {
	return makeBatch(
		compressionfx.NewMockCompressor().NewCompressor(compression.NoneKind, 1),
		2,  // maxBatchSize
		10, // maxContentSize
		"test",
		NewMockServerlessMeta(false),
		metrics.NewNoopPipelineMonitor(""),
		metrics.NewNoopPipelineMonitor("").MakeUtilizationMonitor("test", "test"),
		"test",
	)
}

func TestBatchAddMessage(t *testing.T) {
	b := createTestBatch()

	msg := message.NewMessage([]byte("test"), nil, "", 0)
	added, err := b.addMessage(msg)

	assert.True(t, added)
	assert.NoError(t, err)
	assert.False(t, b.buffer.IsEmpty())
}

func TestBatchTerminalLossReportsDiscardedRecordIdentities(t *testing.T) {
	for _, tc := range []struct {
		name       string
		breakBatch func(*batch)
	}{
		{"serialization", func(b *batch) { b.serializer = &errorSerializer{} }},
		{"finish", func(b *batch) { b.serializer = &finishErrorSerializer{Serializer: b.serializer} }},
		{"compressor close", func(b *batch) { b.compressor = &closeErrorCompressor{StreamCompressor: b.compressor} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := createTestBatch()
			msg := message.NewMessage([]byte("a"), nil, "", 0)
			msg.SetRoutingToken(17)
			var lost []uint64
			b.terminalLoss = func(metas []*message.MessageMetadata) {
				for _, meta := range metas {
					lost = append(lost, meta.RoutingToken())
				}
			}
			output := make(chan *message.Payload, 1)
			if tc.name == "serialization" {
				tc.breakBatch(b)
				b.processMessage(msg, output)
			} else {
				if added, err := b.addMessage(msg); !added || err != nil {
					t.Fatalf("add message: %v", err)
				}
				tc.breakBatch(b)
				b.flushBuffer(output, "test")
			}
			if len(lost) != 1 || lost[0] != 17 {
				t.Fatalf("discarded record identities: %v", lost)
			}
			select {
			case <-output:
				t.Fatal("discarded batch reached sender")
			default:
			}
		})
	}
}

func TestBatchAddMessageOverflow(t *testing.T) {
	b := createTestBatch()

	// Add messages to fill buffer (maxBatchSize = 2)
	msg1 := message.NewMessage([]byte("a"), nil, "", 0)
	msg2 := message.NewMessage([]byte("b"), nil, "", 0)

	added1, err1 := b.addMessage(msg1)
	added2, err2 := b.addMessage(msg2)

	assert.True(t, added1)
	assert.True(t, added2)
	assert.NoError(t, err1)
	assert.NoError(t, err2)

	// Buffer should be full
	assert.True(t, b.buffer.IsFull())

	// Try to add another message - should not be added
	msg3 := message.NewMessage([]byte("c"), nil, "", 0)
	added3, err3 := b.addMessage(msg3)

	assert.False(t, added3)
	assert.NoError(t, err3)
}

func TestBatchAddMessageTooLarge(t *testing.T) {
	b := makeBatch(
		compressionfx.NewMockCompressor().NewCompressor(compression.NoneKind, 1),
		2,  // maxBatchSize
		10, // maxContentSize
		"test",
		NewMockServerlessMeta(false),
		metrics.NewNoopPipelineMonitor(""),
		metrics.NewNoopPipelineMonitor("").MakeUtilizationMonitor("test", "test"),
		"test",
	)

	// Send normal message
	normalMsg := message.NewMessage([]byte("test"), nil, "", 0)
	added, err := b.addMessage(normalMsg)
	assert.True(t, added)
	assert.NoError(t, err)

	// Create message larger than maxContentSize (10), should not be added
	largeMsg := message.NewMessage([]byte("this message is too large"), nil, "", 0)
	added, err = b.addMessage(largeMsg)

	assert.False(t, added)
	assert.NoError(t, err)
}

func TestBatchFlushBuffer(t *testing.T) {
	b := createTestBatch()
	output := make(chan *message.Payload, 1)

	// Add a message
	msg := message.NewMessage([]byte("test"), nil, "", 0)
	b.addMessage(msg)

	// Flush the buffer
	b.flushBuffer(output, "timer")

	// Should receive payload
	payload := <-output
	assert.Equal(t, 1, len(payload.MessageMetas))
	assert.Equal(t, &msg.MessageMetadata, payload.MessageMetas[0])
	assert.Equal(t, []byte(`[test]`), payload.Encoded)
	assert.Equal(t, "identity", payload.Encoding)

	// Buffer should be empty after flush
	assert.True(t, b.buffer.IsEmpty())
}

func TestBatchFlushEmptyBuffer(t *testing.T) {
	b := createTestBatch()
	output := make(chan *message.Payload, 1)

	// Flush empty buffer
	b.flushBuffer(output, "timer")

	// Should not receive anything
	select {
	case <-output:
		assert.Fail(t, "Should not receive payload from empty buffer")
	default:
		// Expected - no payload sent
	}
}

func TestBatchResetBatch(t *testing.T) {
	b := createTestBatch()

	// Add a message
	msg := message.NewMessage([]byte("test"), nil, "", 0)
	b.addMessage(msg)
	assert.False(t, b.buffer.IsEmpty())

	// Reset the batch
	b.resetBatch()

	// Buffer should be empty after reset
	assert.True(t, b.buffer.IsEmpty())

	// Should be able to add messages again
	newMsg := message.NewMessage([]byte("new"), nil, "", 0)
	added, err := b.addMessage(newMsg)
	assert.True(t, added)
	assert.NoError(t, err)
}

func TestBatchProcessMessage(t *testing.T) {
	b := createTestBatch()
	output := make(chan *message.Payload, 10)

	// Process a single message (shouldn't flush yet)
	msg := message.NewMessage([]byte("test"), nil, "", 0)
	b.processMessage(msg, output)

	// Should not flush yet (buffer not full)
	select {
	case <-output:
		assert.Fail(t, "Should not flush with single message")
	default:
		// Expected
	}

	// Add second message to fill buffer (maxBatchSize = 2)
	msg2 := message.NewMessage([]byte("test2"), nil, "", 0)
	b.processMessage(msg2, output)

	// Should flush now
	payload := <-output
	assert.Equal(t, 2, len(payload.MessageMetas))
}

func TestBatchProcessMessageTooLarge(t *testing.T) {
	b := createTestBatch()
	output := make(chan *message.Payload, 10)

	// Process message too large for content size
	largeMsg := message.NewMessage([]byte("this message is way too large for the content size limit"), nil, "", 0)

	b.processMessage(largeMsg, output)

	// Should not receive any payload (message dropped)
	select {
	case <-output:
		assert.Fail(t, "Should not receive payload for dropped message")
	default:
		// Expected - message was dropped
	}
}

func TestBatchSendMessages(t *testing.T) {
	b := createTestBatch()
	output := make(chan *message.Payload, 1)

	// Create message metadata
	msg := message.NewMessage([]byte("test"), nil, "", 0)
	metadata := []*message.MessageMetadata{&msg.MessageMetadata}

	// Simulate serialization
	b.serializer.Serialize(msg, b.writeCounter)

	// Send messages
	b.sendMessages(metadata, output, "timer")

	// Should receive payload
	payload := <-output
	assert.Equal(t, metadata, payload.MessageMetas)
	assert.Equal(t, "identity", payload.Encoding)
}

func makeTrackingBatch() (*batch, *trackingCompressor) {
	tc := &trackingCompressor{}
	var encodedPayload bytes.Buffer
	compressor := tc.NewStreamCompressor(&encodedPayload)
	wc := newWriterWithCounter(compressor)

	b := &batch{
		buffer:          NewMessageBuffer(2, 10),
		serializer:      NewArraySerializer(),
		compression:     tc,
		compressor:      compressor,
		writeCounter:    wc,
		encodedPayload:  &encodedPayload,
		pipelineName:    "test",
		pipelineMonitor: metrics.NewNoopPipelineMonitor(""),
		instanceID:      "test",
		utilization:     metrics.NewNoopPipelineMonitor("").MakeUtilizationMonitor("test", "test"),
		serverlessMeta:  NewMockServerlessMeta(false),
	}
	return b, tc
}

func TestResetBatchClosesCompressorOnSerializeError(t *testing.T) {
	b, tc := makeTrackingBatch()
	originalCompressor := tc.lastCompressor

	b.serializer = &errorSerializer{}
	output := make(chan *message.Payload, 10)

	msg := message.NewMessage([]byte("test"), nil, "", 0)
	b.processMessage(msg, output)

	assert.True(t, originalCompressor.wasClosed(),
		"resetBatch must Close the old compressor when processMessage hits a serialize error")
	assert.NotEqual(t, originalCompressor, b.compressor,
		"resetBatch must replace the compressor with a new instance")
}

func TestResetBatchClosesCompressorOnFinishError(t *testing.T) {
	b, tc := makeTrackingBatch()

	msg := message.NewMessage([]byte("a"), nil, "", 0)
	b.addMessage(msg)

	compressorBeforeFlush := tc.lastCompressor

	b.serializer = &errorSerializer{}
	output := make(chan *message.Payload, 10)

	b.flushBuffer(output, "timer")

	assert.True(t, compressorBeforeFlush.wasClosed(),
		"resetBatch must Close the old compressor when flushBuffer hits a finish error")

	select {
	case <-output:
		t.Fatal("no payload should be sent when Finish fails")
	default:
	}
}

func TestResetBatchClosesCompressorOnRetryError(t *testing.T) {
	tc := &trackingCompressor{}
	var encodedPayload bytes.Buffer
	compressor := tc.NewStreamCompressor(&encodedPayload)
	wc := newWriterWithCounter(compressor)

	b := &batch{
		buffer:          NewMessageBuffer(1, 100),
		serializer:      NewArraySerializer(),
		compression:     tc,
		compressor:      compressor,
		writeCounter:    wc,
		encodedPayload:  &encodedPayload,
		pipelineName:    "test",
		pipelineMonitor: metrics.NewNoopPipelineMonitor(""),
		instanceID:      "test",
		utilization:     metrics.NewNoopPipelineMonitor("").MakeUtilizationMonitor("test", "test"),
		serverlessMeta:  NewMockServerlessMeta(false),
	}

	msg1 := message.NewMessage([]byte("a"), nil, "", 0)
	b.addMessage(msg1)

	b.serializer = &errorSerializer{}

	msg2 := message.NewMessage([]byte("b"), nil, "", 0)
	output := make(chan *message.Payload, 10)

	compressorBeforeProcess := tc.lastCompressor
	b.processMessage(msg2, output)

	assert.True(t, compressorBeforeProcess.wasClosed(),
		"resetBatch must Close the old compressor when the retry path hits an error")
}

func TestSendMessagesDoesNotDoubleClose(t *testing.T) {
	b, tc := makeTrackingBatch()

	msg := message.NewMessage([]byte("a"), nil, "", 0)
	b.addMessage(msg)
	b.serializer.Finish(b.writeCounter)

	compressorUsed := tc.lastCompressor
	output := make(chan *message.Payload, 10)

	b.sendMessages(b.buffer.GetMessages(), output, "timer")

	assert.Equal(t, int32(1), compressorUsed.closeCount.Load(),
		"compressor must be closed exactly once; sendMessages closes it and defer resetBatch must skip it")
}

// TestBatchBufferingKeepsPayloadBytes asserts that buffering the compressor's input does not change its output.
func TestBatchBufferingKeepsPayloadBytes(t *testing.T) {
	const count = 3000
	for _, compressor := range []compression.Compressor{
		zstdimpl.New(zstdimpl.Requires{Level: 1}),
		gzipimpl.New(gzipimpl.Requires{Level: 6}),
		zlibimpl.New(),
	} {
		t.Run(compressor.ContentEncoding(), func(t *testing.T) {
			monitor := metrics.NewNoopPipelineMonitor("")
			b := makeBatch(compressor, count, 1<<30, "test", NewMockServerlessMeta(false), monitor, monitor.MakeUtilizationMonitor("test", "test"), "test")

			var want bytes.Buffer
			stream := compressor.NewStreamCompressor(&want)
			serializer := NewArraySerializer()
			unencodedSize := 1 // the closing bracket
			output := make(chan *message.Payload, 1)
			r := rand.New(rand.NewSource(1))
			for i := range count {
				size := r.Intn(300)
				if i%500 == 0 {
					size = 200_000 // larger than the write buffer and a zstd block
				}
				content := make([]byte, size)
				for j := range content {
					content[j] = byte('a' + r.Intn(8))
				}
				msg := message.NewMessage(content, nil, "", 0)
				require.NoError(t, serializer.Serialize(msg, stream))
				unencodedSize += 1 + size
				b.processMessage(msg, output)
			}
			require.NoError(t, serializer.Finish(stream))
			require.NoError(t, stream.Close())

			payload := <-output
			assert.True(t, bytes.Equal(want.Bytes(), payload.Encoded))
			assert.Equal(t, unencodedSize, payload.UnencodedSize)
		})
	}
}

type writeErrorCompressor struct{ compression.StreamCompressor }

func (writeErrorCompressor) Write([]byte) (int, error) {
	return 0, errors.New("synthetic write error")
}

// TestBatchDropsPayloadOnBufferedWriteError covers a write error that only surfaces when the buffer is flushed.
func TestBatchDropsPayloadOnBufferedWriteError(t *testing.T) {
	b, tc := makeTrackingBatch()
	failing := tc.lastCompressor
	b.writeCounter = newWriterWithCounter(writeErrorCompressor{failing})
	var lost int
	b.terminalLoss = func(metas []*message.MessageMetadata) { lost += len(metas) }
	output := make(chan *message.Payload, 1)

	b.processMessage(message.NewMessage([]byte("a"), nil, "", 0), output)
	b.flushBuffer(output, "timer")

	assert.Empty(t, output)
	assert.Equal(t, 1, lost)
	assert.Equal(t, int32(1), failing.closeCount.Load())

	// The next batch is not affected.
	b.processMessage(message.NewMessage([]byte("b"), nil, "", 0), output)
	b.flushBuffer(output, "timer")
	assert.Len(t, output, 1)
}
