// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package foldspace

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/encoding"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	secrets "github.com/DataDog/datadog-agent/comp/core/secrets/def"
)

// connIdleTimeout matches the HTTP logs transport's IdleConnTimeout. A
// connection that carried no stream for longer is redialed rather than reused.
const connIdleTimeout = 45 * time.Second

// streamCloseTimeout bounds how long closing a stream waits, once it has
// half-closed, for the intake to end the stream before cancelling it.
const streamCloseTimeout = time.Second

// GRPCTransport dials one ClientConn per sender and opens stream generations
// on that connection, each on the destination's StreamMethod.
type GRPCTransport struct {
	mu        sync.Mutex
	specs     []SenderSpec
	conns     []*grpc.ClientConn
	state     int
	enc       string
	method    string
	keepalive keepalive.ClientParameters
	// secrets is asked to refresh when the intake rejects a key resolved from
	// a secret. Nil disables the refresh.
	secrets secrets.Component
	// extra is validated metadata sent on every stream of every sender.
	extra map[string]string

	// idleTimeout drops a sender's ClientConn once it has carried no stream for
	// that long, so the next open redials and re-resolves the address.
	// Keepalive pings only while a stream is open, so between streams, as
	// during a reconnect backoff, nothing notices a peer that vanished without
	// FIN or RST: the connection stays READY and the next stream would be
	// opened on it, only to fail once TCP gives up and cost another backoff.
	// Zero keeps connections for the transport's life.
	idleTimeout time.Duration
	now         func() time.Time
	// open counts each sender's streams not yet closed; idleSince is when the
	// sender's connection was dialed or its count last fell to zero. Both are
	// guarded by mu.
	open      []int
	idleSince []time.Time

	// closeTimeout is how long a stream's Close waits, after half-closing, for
	// the intake to end the stream with its status before cancelling it. Zero
	// cancels right after the half-close.
	closeTimeout time.Duration
}

// NewGRPCTransport builds a transport for dest.
//
// The server→client direction carries only BatchStatus acks (a batch ID and a
// status code), capped at pipeline_depth outstanding per sender, so it never
// approaches even grpc-go's smallest flow-control window. The client→server
// direction, which does carry the multi-megabyte batches, is governed by the
// window the server grants; a client-side InitialWindowSize/InitialConnWindowSize
// has no effect on it. There is accordingly no window worth configuring here,
// and grpc-go's own dynamic (BDP-estimated) default applies.
//
// When secretsComp is backed by a real secrets backend, an intake rejecting a
// key resolved from a secret triggers an async refresh, as an HTTP 403 does.
func NewGRPCTransport(dest *DestinationConfig, secretsComp secrets.Component) *GRPCTransport {
	enc := EncodingName(dest.Core.Compression)
	method := dest.StreamMethod
	if method == "" {
		method = statefulStreamFullMethod
	}
	return &GRPCTransport{
		specs:        dest.Senders,
		conns:        make([]*grpc.ClientConn, len(dest.Senders)),
		state:        dest.StateRequestBytes,
		enc:          enc,
		method:       method,
		extra:        dest.ExtraHeaders,
		idleTimeout:  connIdleTimeout,
		now:          time.Now,
		open:         make([]int, len(dest.Senders)),
		idleSince:    make([]time.Time, len(dest.Senders)),
		closeTimeout: streamCloseTimeout,
		// Pings only while a stream is open: servers reject stream-less pings by
		// default, and between streams there is nothing to detect a stall in.
		keepalive: keepalive.ClientParameters{
			Time:    dest.KeepaliveTime,
			Timeout: dest.KeepaliveTimeout,
		},
		secrets: secretsComp,
	}
}

// OpenStream dials if needed and starts a stream, giving up when ctx
// ends. NewStream waits under the stream's own context for the connection to
// become ready, which an intake that accepts TCP and never sends its HTTP/2
// preface leaves pending, so ctx is bound to that context only for the open.
//
// encoding is the stream's dd-content-encoding, as the core settled it for
// this stream. Empty stamps the configured compression's token.
func (t *GRPCTransport) OpenStream(ctx context.Context, sender SenderID, _ StreamID, encoding string) (Stream, error) {
	conn, err := t.conn(ctx, sender)
	if err != nil {
		return nil, err
	}
	if encoding == "" {
		encoding = t.enc
	}
	spec := t.specs[sender]
	apiKey := spec.APIKey()
	md := metadata.Pairs(
		"dd-api-key", apiKey,
		"dd-content-encoding", encoding,
		"dd-state-request-bytes", strconv.Itoa(t.state),
	)
	for k, v := range t.extra {
		md.Set(k, v)
	}
	streamCtx, cancel := context.WithCancel(metadata.NewOutgoingContext(context.Background(), md))
	stop := context.AfterFunc(ctx, cancel)
	clientStream, err := conn.NewStream(streamCtx, &grpc.StreamDesc{
		StreamName:    path.Base(t.method),
		ServerStreams: true,
		ClientStreams: true,
	}, t.method, grpc.ForceCodec(statefulCodec{}))
	if !stop() {
		cancel()
		return nil, fmt.Errorf("open stream: %w", ctx.Err())
	}
	if err != nil {
		cancel()
		t.refreshIfRejected(err, apiKey)
		return nil, classifyGRPC(err)
	}
	t.streamOpened(sender)
	return &grpcStream{
		stream:       clientStream,
		cancel:       cancel,
		apiKey:       apiKey,
		currentKey:   spec.APIKey,
		onError:      func(err error) { t.refreshIfRejected(err, apiKey) },
		release:      func() { t.streamClosed(sender) },
		closeTimeout: t.closeTimeout,
		ended:        make(chan struct{}),
	}, nil
}

// refreshIfRejected asks the secrets backend for a fresh key when the intake
// rejected apiKey and apiKey came from a secret. The core reconnects with
// backoff either way, and the next stream reads whatever key the endpoint
// then holds.
func (t *GRPCTransport) refreshIfRejected(err error, apiKey string) {
	if t.secrets == nil {
		return
	}
	switch status.Code(err) {
	case codes.Unauthenticated, codes.PermissionDenied:
		if t.secrets.IsValueFromSecret(apiKey) {
			t.secrets.Refresh()
		}
	}
}

// CredentialState reports the delegated-auth state of sender's endpoint key.
func (t *GRPCTransport) CredentialState(sender SenderID) (ready, awaiting bool) {
	state := t.specs[sender].CredentialState
	if state == nil {
		return true, false
	}
	return state()
}

func (t *GRPCTransport) conn(ctx context.Context, sender SenderID) (*grpc.ClientConn, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if conn := t.conns[sender]; conn != nil {
		if !t.idleExpired(sender) {
			return conn, nil
		}
		_ = conn.Close()
		t.conns[sender] = nil
	}
	spec := t.specs[sender]
	opts := []grpc.DialOption{
		grpc.WithDefaultCallOptions(grpc.ForceCodec(statefulCodec{})),
	}
	if t.keepalive.Time > 0 {
		opts = append(opts, grpc.WithKeepaliveParams(t.keepalive))
	}
	if spec.UseTLS {
		host, _, _ := net.SplitHostPort(spec.Address)
		opts = append(opts, grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{
			ServerName: host,
			MinVersion: tls.VersionTLS12,
		})))
	} else {
		opts = append(opts, grpc.WithTransportCredentials(insecure.NewCredentials()))
	}
	conn, err := grpc.DialContext(ctx, spec.Address, opts...) //nolint:staticcheck // DialContext matches the connect-timeout ctx
	if err != nil {
		return nil, err
	}
	t.conns[sender] = conn
	if t.idleTimeout > 0 {
		t.idleSince[sender] = t.now()
	}
	return conn, nil
}

// idleExpired reports whether sender's connection has gone longer than
// idleTimeout without a stream. t.mu must be held.
func (t *GRPCTransport) idleExpired(sender SenderID) bool {
	return t.idleTimeout > 0 && t.open[sender] == 0 && t.now().Sub(t.idleSince[sender]) > t.idleTimeout
}

func (t *GRPCTransport) streamOpened(sender SenderID) {
	if t.idleTimeout <= 0 {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.open[sender]++
}

func (t *GRPCTransport) streamClosed(sender SenderID) {
	if t.idleTimeout <= 0 {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.open[sender]--
	if t.open[sender] == 0 {
		t.idleSince[sender] = t.now()
	}
}

// Close tears down every ClientConn.
func (t *GRPCTransport) Close() {
	t.mu.Lock()
	defer t.mu.Unlock()
	for i, conn := range t.conns {
		if conn != nil {
			_ = conn.Close()
			t.conns[i] = nil
		}
	}
}

type grpcStream struct {
	stream     grpc.ClientStream
	cancel     context.CancelFunc
	apiKey     string
	currentKey func() string
	onError    func(error)
	// release tells the transport the stream is done, once.
	release func()
	// closeTimeout bounds Close's wait for the intake to end the stream.
	closeTimeout time.Duration

	// recvMu serializes RecvMsg between Recv and Close's drain: grpc-go allows
	// one receiver at a time.
	recvMu sync.Mutex
	// ended is closed once RecvMsg has returned the stream's end: io.EOF after
	// the intake's OK status, or the status or cancellation that ended it.
	ended     chan struct{}
	endOnce   sync.Once
	closeOnce sync.Once
}

// Send gives up when ctx ends by cancelling the whole stream: SendMsg ignores
// any context but the stream's own, and is otherwise released from a
// flow-control wait only by the intake granting window.
func (s *grpcStream) Send(ctx context.Context, batchID uint32, data []byte) error {
	stop := context.AfterFunc(ctx, s.cancel)
	err := s.stream.SendMsg(&StatefulBatch{BatchID: batchID, Data: data})
	if !stop() {
		return fmt.Errorf("send batch %d: %w", batchID, ctx.Err())
	}
	return s.classify(err)
}

func (s *grpcStream) Recv(_ context.Context) (uint32, int32, error) {
	s.recvMu.Lock()
	defer s.recvMu.Unlock()
	var statusMsg BatchStatus
	if err := s.stream.RecvMsg(&statusMsg); err != nil {
		s.markEnded()
		return 0, 0, s.classify(err)
	}
	return statusMsg.BatchID, statusMsg.Status, nil
}

// Close half-closes the stream, waits up to closeTimeout for the intake to end
// it, and only then cancels it. Cancelling first would put an RST_STREAM on
// the wire just ahead of the END_STREAM, so the intake would see the stream
// cancelled rather than completed, and drop the acks of anything it had not
// yet acknowledged. The cancel that ends the wait, however it ends, is what
// keeps Close from hanging on an intake that never answers.
//
// Close must not be called concurrently with Send, which grpc-go forbids for
// CloseSend. It may be called while a Recv is blocked: the wait then leaves the
// reading to that Recv, which returns the stream's end.
func (s *grpcStream) Close() error {
	var err error
	s.closeOnce.Do(func() {
		err = s.stream.CloseSend()
		if err == nil {
			s.awaitEnd()
		}
		if s.cancel != nil {
			s.cancel()
		}
		if s.release != nil {
			s.release()
		}
	})
	return err
}

// awaitEnd waits up to closeTimeout for the stream to end. What the intake
// still sends meanwhile, the acks of batches it was processing and then its
// status, is read and discarded: the caller has finished with the stream.
func (s *grpcStream) awaitEnd() {
	if s.closeTimeout <= 0 || s.ended == nil {
		return
	}
	select {
	case <-s.ended:
		return
	default:
	}
	// The cancel after the wait releases the drain if the intake never ends
	// the stream, so it cannot outlive Close by more than that.
	go s.drain()
	timer := time.NewTimer(s.closeTimeout)
	defer timer.Stop()
	select {
	case <-s.ended:
	case <-timer.C:
	}
}

// drain reads until the stream ends. It takes recvMu, so a Recv blocked on the
// stream keeps reading and the drain only picks up after it.
func (s *grpcStream) drain() {
	s.recvMu.Lock()
	defer s.recvMu.Unlock()
	for {
		select {
		case <-s.ended:
			return
		default:
		}
		var discard BatchStatus
		if err := s.stream.RecvMsg(&discard); err != nil {
			s.markEnded()
			return
		}
	}
}

func (s *grpcStream) markEnded() {
	if s.ended != nil {
		s.endOnce.Do(func() { close(s.ended) })
	}
}

func (s *grpcStream) CredentialsChanged() bool {
	return s.currentKey != nil && s.currentKey() != s.apiKey
}

func (s *grpcStream) classify(err error) error {
	if err != nil && s.onError != nil {
		s.onError(err)
	}
	return classifyGRPC(err)
}

func classifyGRPC(err error) error {
	if err == nil {
		return nil
	}
	if status.Code(err) == codes.FailedPrecondition {
		return fmt.Errorf("stateful encoding disabled: %w", err)
	}
	return err
}

// Ensure encoding.Codec is referenced so ForceCodec type-checks.
var _ encoding.Codec = statefulCodec{}

// StatefulIntakeServer is the gRPC service mock intakes implement.
type StatefulIntakeServer interface {
	StatefulStream(grpc.BidiStreamingServer[StatefulBatch, BatchStatus]) error
	mustEmbedUnimplementedStatefulIntakeServer()
}

// UnimplementedStatefulIntakeServer is embedded for forward compatibility.
type UnimplementedStatefulIntakeServer struct{}

func (UnimplementedStatefulIntakeServer) StatefulStream(grpc.BidiStreamingServer[StatefulBatch, BatchStatus]) error {
	return status.Error(codes.Unimplemented, "method StatefulStream not implemented")
}
func (UnimplementedStatefulIntakeServer) mustEmbedUnimplementedStatefulIntakeServer() {}
func (UnimplementedStatefulIntakeServer) testEmbeddedByValue()                        {}

// RegisterStatefulIntakeServer registers the service on s.
func RegisterStatefulIntakeServer(s grpc.ServiceRegistrar, srv StatefulIntakeServer) {
	if t, ok := srv.(interface{ testEmbeddedByValue() }); ok {
		t.testEmbeddedByValue()
	}
	s.RegisterService(&statefulIntakeServiceDesc, srv)
}

func statefulStreamHandler(srv any, stream grpc.ServerStream) error {
	return srv.(StatefulIntakeServer).StatefulStream(&grpc.GenericServerStream[StatefulBatch, BatchStatus]{ServerStream: stream})
}

var statefulIntakeServiceDesc = grpc.ServiceDesc{
	ServiceName: statefulServiceName,
	HandlerType: (*StatefulIntakeServer)(nil),
	Streams: []grpc.StreamDesc{
		{
			StreamName:    statefulStreamName,
			Handler:       statefulStreamHandler,
			ServerStreams: true,
			ClientStreams: true,
		},
	},
}

// NewStatefulIntakeServer returns a grpc.Server that speaks StatefulStream
// with the foldspace codec.
func NewStatefulIntakeServer(srv StatefulIntakeServer, opts ...grpc.ServerOption) *grpc.Server {
	opts = append([]grpc.ServerOption{grpc.ForceServerCodec(statefulCodec{})}, opts...)
	s := grpc.NewServer(opts...)
	RegisterStatefulIntakeServer(s, srv)
	return s
}

// jsplitStreamEncoding is JSplitStream's token. Its parameters are the
// library's: a 2^20-byte (1 MiB) zstd window and a UUID table of 92682
// entries.
const jsplitStreamEncoding = "fs-jsplit-stream;w=20;u=92682"

// EncodingName is the dd-content-encoding header value, which is the name
// foldspace_content_encoding gives the encoding. Under JSplitStream a stream
// carries what Core.StreamContentEncoding settles for it instead, which can
// fall back to JSplit's.
func EncodingName(c Compression) string {
	switch c {
	case Zstd:
		return "zstd"
	case JSplit:
		return "fs-jsplit"
	case JSplitStream:
		return jsplitStreamEncoding
	default:
		return "identity"
	}
}

// HeaderAPIKey reads dd-api-key from incoming metadata.
func HeaderAPIKey(ctx context.Context) string {
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return ""
	}
	vals := md.Get("dd-api-key")
	if len(vals) == 0 {
		return ""
	}
	return strings.TrimSpace(vals[0])
}
