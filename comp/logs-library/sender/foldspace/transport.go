// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package foldspace

import (
	"context"
	"io"
	"sync"
	"time"

	"github.com/DataDog/datadog-agent/pkg/logs/message"
)

// Transport opens a stream for one sender generation.
type Transport interface {
	// OpenStream opens stream for sender, stamping its dd-content-encoding
	// header with encoding, the token Core.StreamContentEncoding settled for
	// it.
	OpenStream(ctx context.Context, sender SenderID, stream StreamID, encoding string) (Stream, error)
}

// CredentialGate is implemented by a Transport whose senders can be waiting for
// an API key that delegated auth has not written back yet.
type CredentialGate interface {
	// CredentialState reports whether sender's key is ready to dial with and,
	// when it is not, whether one is on its way.
	CredentialState(sender SenderID) (ready, awaiting bool)
}

// Stream is one bidirectional batch/ack connection.
type Stream interface {
	// Send must return once ctx is done, even while blocked on flow control.
	// The stream is unusable afterwards.
	//
	// Send must not retain data after it returns: data is a batch lease's
	// bytes, which the caller releases as soon as Send is done with them.
	Send(ctx context.Context, batchID uint32, data []byte) error
	Recv(ctx context.Context) (batchID uint32, status int32, err error)
	Close() error
	// CredentialsChanged reports whether the sender's API key differs from
	// the one this stream opened with. A stream authenticates only when it
	// opens, so a rotated key reaches the intake only on a new stream.
	CredentialsChanged() bool
}

// FakeTransport records sealed bytes per sender and acks OK in send order.
type FakeTransport struct {
	mu        sync.Mutex
	sent      [][][]byte
	openErr   []error
	ackOK     bool
	blockRecv bool
	// stallStreams is how many streams, in open order, block every Send until
	// its ctx ends.
	stallStreams int
	// muteStreams is how many streams, in open order, accept every Send but
	// never ack, as an intake whose transport is healthy but which stops
	// settling batches does.
	muteStreams int
	// ackDelay holds each ack back this long before Recv returns it.
	ackDelay time.Duration
	opens    int
	// dials counts every OpenStream call, including ones that fail or block.
	dials int
	// blockOpen makes every OpenStream wait until its ctx ends, as a dial to an
	// intake that never answers does.
	blockOpen bool
	streams   []*FakeStream
	// apiKey is the key every new stream opens with, and openedKeys the key
	// each stream opened with, in open order.
	apiKey     string
	openedKeys []string
	// dialed is every OpenStream call's stream and encoding, in call order.
	dialed []Dial
}

// Dial is one OpenStream call: the stream it opened and the encoding it
// stamped.
type Dial struct {
	Sender   SenderID
	Stream   StreamID
	Encoding string
}

// NewFakeTransport returns a transport with n senders that acks OK.
func NewFakeTransport(n int) *FakeTransport {
	sent := make([][][]byte, n)
	return &FakeTransport{sent: sent, ackOK: true}
}

// Sent returns a copy of the sealed bytes written to sender.
func (t *FakeTransport) Sent(sender SenderID) [][]byte {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([][]byte(nil), t.sent[sender]...)
}

// SetOpenError makes the next OpenStream for sender fail.
func (t *FakeTransport) SetOpenError(sender SenderID, err error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.openErr == nil {
		t.openErr = make([]error, len(t.sent))
	}
	t.openErr[sender] = err
}

// OpenStream returns a FakeStream that records writes and acks OK.
func (t *FakeTransport) OpenStream(ctx context.Context, sender SenderID, stream StreamID, encoding string) (Stream, error) {
	t.mu.Lock()
	t.dials++
	t.dialed = append(t.dialed, Dial{Sender: sender, Stream: stream, Encoding: encoding})
	if t.blockOpen {
		t.mu.Unlock()
		<-ctx.Done()
		return nil, ctx.Err()
	}
	defer t.mu.Unlock()
	if t.openErr != nil && t.openErr[sender] != nil {
		err := t.openErr[sender]
		t.openErr[sender] = nil
		return nil, err
	}
	t.opens++
	t.openedKeys = append(t.openedKeys, t.apiKey)
	s := &FakeStream{
		transport: t,
		sender:    sender,
		apiKey:    t.apiKey,
		acks:      make(chan ack, 64),
		ended:     make(chan struct{}),
		blockRecv: t.blockRecv,
		stallSend: t.opens <= t.stallStreams,
		mute:      t.opens <= t.muteStreams,
		ackDelay:  t.ackDelay,
	}
	t.streams = append(t.streams, s)
	return s, nil
}

// Opens returns how many streams have been opened across all senders.
func (t *FakeTransport) Opens() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.opens
}

// Dialed returns every OpenStream call's sender, stream and encoding, in call
// order.
func (t *FakeTransport) Dialed() []Dial {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]Dial(nil), t.dialed...)
}

// Dials returns how many OpenStream calls have been made across all senders.
func (t *FakeTransport) Dials() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.dials
}

// EndStreams ends every stream opened so far, whose Recv then returns io.EOF
// once it has delivered the acks already queued, as a proxy closing an idle
// connection does.
func (t *FakeTransport) EndStreams() {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, s := range t.streams {
		s.endOnce.Do(func() { close(s.ended) })
	}
}

// SetAPIKey sets the key streams opened from here on carry, which makes every
// stream opened with another key report CredentialsChanged.
func (t *FakeTransport) SetAPIKey(key string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.apiKey = key
}

// OpenedKeys returns the key each stream opened with, in open order.
func (t *FakeTransport) OpenedKeys() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]string(nil), t.openedKeys...)
}

type ack struct {
	id     uint32
	status int32
}

// FakeStream is one FakeTransport connection.
type FakeStream struct {
	transport *FakeTransport
	sender    SenderID
	apiKey    string
	acks      chan ack
	ended     chan struct{}
	endOnce   sync.Once
	blockRecv bool
	stallSend bool
	mute      bool
	ackDelay  time.Duration
}

// Send records the bytes and queues an OK ack. When stallSend is set it waits
// until ctx ends, as a send blocked on flow control does. When mute is set it
// records the bytes and queues no ack.
func (s *FakeStream) Send(ctx context.Context, batchID uint32, data []byte) error {
	if s.stallSend {
		<-ctx.Done()
		return ctx.Err()
	}
	s.transport.mu.Lock()
	s.transport.sent[s.sender] = append(s.transport.sent[s.sender], append([]byte(nil), data...))
	s.transport.mu.Unlock()
	if s.mute {
		return nil
	}
	status := int32(0)
	if s.transport.ackOK {
		status = AckOK
	}
	s.acks <- ack{id: batchID, status: status}
	return nil
}

// Recv returns the next queued ack. When blockRecv is set it waits until ctx
// ends. Once EndStreams has ended the stream it returns io.EOF in place of
// waiting for another ack.
func (s *FakeStream) Recv(ctx context.Context) (uint32, int32, error) {
	if s.blockRecv {
		<-ctx.Done()
		return 0, 0, ctx.Err()
	}
	var a ack
	select {
	case <-ctx.Done():
		return 0, 0, ctx.Err()
	case a = <-s.acks:
	case <-s.ended:
		select {
		case a = <-s.acks:
		default:
			return 0, 0, io.EOF
		}
	}
	if s.ackDelay > 0 {
		select {
		case <-ctx.Done():
			return 0, 0, ctx.Err()
		case <-time.After(s.ackDelay):
		}
	}
	return a.id, a.status, nil
}

// Close is a no-op.
func (s *FakeStream) Close() error { return nil }

// CredentialsChanged reports whether the transport's key has moved off the
// one this stream opened with.
func (s *FakeStream) CredentialsChanged() bool {
	s.transport.mu.Lock()
	defer s.transport.mu.Unlock()
	return s.transport.apiKey != s.apiKey
}

// recordFromMessage maps a processed message onto a foldspace Record. It follows
// the intake encoders: the timestamp comes from LogTimestamp, and both tag lists
// pass through the source's tag filter.
func recordFromMessage(msg *message.Message, useContainerTimestamp bool) Record {
	r := Record{
		Body:            append([]byte(nil), msg.GetContent()...),
		TimestampMillis: msg.LogTimestamp(useContainerTimestamp).UnixMilli(),
		Status:          msg.Status,
		Hostname:        msg.GetHostname(),
		MRFAllowed:      msg.ParsingExtra.IsMRFAllow,
	}
	if msg.Origin != nil {
		r.Service = msg.Origin.Service()
		r.Source = msg.Origin.Source()
		r.Tags = append([]string(nil), msg.Origin.TransportTags()...)
	}
	if processing := msg.ParsingExtra.Tags; len(processing) > 0 {
		if msg.Origin != nil && msg.Origin.LogSource != nil {
			if f, _ := msg.Origin.LogSource.TagFilter(); f != nil {
				processing = f.Keep(processing)
			}
		}
		if len(processing) > 0 {
			r.ProcessingTags = append([]string(nil), processing...)
		}
	}
	return r
}
