// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package foldspace

import (
	"context"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	secrets "github.com/DataDog/datadog-agent/comp/core/secrets/def"
	secretsnoopimpl "github.com/DataDog/datadog-agent/comp/core/secrets/noop-impl"
)

type recordingIntake struct {
	UnimplementedStatefulIntakeServer
	mu   sync.Mutex
	got  [][]byte
	keys []string
}

func (r *recordingIntake) StatefulStream(stream grpc.BidiStreamingServer[StatefulBatch, BatchStatus]) error {
	key := HeaderAPIKey(stream.Context())
	r.mu.Lock()
	r.keys = append(r.keys, key)
	r.mu.Unlock()
	for {
		batch, err := stream.Recv()
		if err != nil {
			return nil
		}
		r.mu.Lock()
		r.got = append(r.got, append([]byte(nil), batch.Data...))
		r.mu.Unlock()
		if err := stream.Send(&BatchStatus{BatchID: batch.BatchID, Status: AckOK}); err != nil {
			return err
		}
	}
}

func (r *recordingIntake) payloads() [][]byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([][]byte(nil), r.got...)
}

func startBufIntake(t *testing.T) (*recordingIntake, *bufconn.Listener, *grpc.Server) {
	t.Helper()
	lis := bufconn.Listen(1 << 20)
	intake := &recordingIntake{}
	srv := NewStatefulIntakeServer(intake)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(func() {
		srv.Stop()
		_ = lis.Close()
	})
	return intake, lis, srv
}

// stalledIntake accepts a stream and never reads from it, so the client runs
// out of flow-control window.
type stalledIntake struct {
	UnimplementedStatefulIntakeServer
}

func (stalledIntake) StatefulStream(stream grpc.BidiStreamingServer[StatefulBatch, BatchStatus]) error {
	<-stream.Context().Done()
	return nil
}

// SendMsg waiting on flow-control window ignores every context but the
// stream's own, so a send deadline does nothing unless Send acts on it.
func TestGRPCSendHonorsContextWhenStalled(t *testing.T) {
	lis := bufconn.Listen(1 << 20)
	// A fixed window disables grpc-go's BDP growth, so the stall arrives after
	// 64KiB rather than after up to 16MiB.
	srv := NewStatefulIntakeServer(stalledIntake{}, grpc.InitialWindowSize(64<<10), grpc.InitialConnWindowSize(64<<10))
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(func() {
		srv.Stop()
		_ = lis.Close()
	})

	dialCtx, cancelDial := context.WithTimeout(context.Background(), time.Second)
	defer cancelDial()
	conn, err := grpc.DialContext(dialCtx, "buf", //nolint:staticcheck
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return lis.Dial() }),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithBlock(), //nolint:staticcheck
		grpc.WithDefaultCallOptions(grpc.ForceCodec(statefulCodec{})),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	transport := &GRPCTransport{
		specs:  []SenderSpec{{ID: 0, Address: "buf:1", Class: Reliable, APIKey: func() string { return "key" }}},
		conns:  []*grpc.ClientConn{conn},
		state:  1024,
		enc:    "identity",
		method: statefulStreamFullMethod,
	}
	stream, err := transport.OpenStream(dialCtx, 0, 1, "")
	require.NoError(t, err)
	t.Cleanup(func() { _ = stream.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		data := make([]byte, 256<<10)
		for id := uint32(1); ; id++ {
			if err := stream.Send(ctx, id, data); err != nil {
				done <- err
				return
			}
		}
	}()

	select {
	case err := <-done:
		assert.ErrorIs(t, err, context.DeadlineExceeded)
	case <-time.After(5 * time.Second):
		t.Fatal("Send ignored its context while blocked on flow control")
	}
}

// An intake that accepts the connection and never sends its HTTP/2 preface
// leaves the connection connecting, and NewStream waits on it under the
// stream's own context. OpenStream must give up when its own ctx does.
func TestGRPCOpenStreamHonorsContextWhenIntakeIsMute(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	var mu sync.Mutex
	var held []net.Conn
	go func() {
		for {
			c, err := lis.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			held = append(held, c)
			mu.Unlock()
		}
	}()
	t.Cleanup(func() {
		_ = lis.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, c := range held {
			_ = c.Close()
		}
	})

	transport := NewGRPCTransport(&DestinationConfig{
		Senders: []SenderSpec{{ID: 0, Address: lis.Addr().String(), Class: Reliable, APIKey: func() string { return "key" }}},
	}, secretsnoopimpl.NewComponent().Comp)
	t.Cleanup(transport.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := transport.OpenStream(ctx, 0, 1, "")
		done <- err
	}()

	select {
	case err := <-done:
		assert.ErrorIs(t, err, context.DeadlineExceeded)
	case <-time.After(5 * time.Second):
		t.Fatal("OpenStream ignored its context while the connection was connecting")
	}
}

// Keepalive is configured from the destination, and only while a stream is
// open: a stream-less ping counts as abuse under default server policy.
func TestGRPCTransportKeepalive(t *testing.T) {
	transport := NewGRPCTransport(&DestinationConfig{
		KeepaliveTime:    5 * time.Minute,
		KeepaliveTimeout: 20 * time.Second,
	}, secretsnoopimpl.NewComponent().Comp)
	assert.Equal(t, 5*time.Minute, transport.keepalive.Time)
	assert.Equal(t, 20*time.Second, transport.keepalive.Timeout)
	assert.False(t, transport.keepalive.PermitWithoutStream)
}

// The stream opens on the destination's method rather than the agent's own,
// so an intake serving the same messages under other names receives it.
func TestGRPCOpenStreamUsesConfiguredMethod(t *testing.T) {
	const method = "/datadog.intake.stateful.StatefulLogsService/LogsStream"
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	opened := make(chan string, 1)
	srv := grpc.NewServer(
		grpc.ForceServerCodec(statefulCodec{}),
		grpc.UnknownServiceHandler(func(_ any, stream grpc.ServerStream) error {
			name, _ := grpc.MethodFromServerStream(stream)
			opened <- name
			var batch StatefulBatch
			if err := stream.RecvMsg(&batch); err != nil {
				return err
			}
			return stream.SendMsg(&BatchStatus{BatchID: batch.BatchID, Status: AckOK})
		}),
	)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	transport := NewGRPCTransport(&DestinationConfig{
		Senders:      []SenderSpec{{ID: 0, Address: lis.Addr().String(), Class: Reliable, APIKey: func() string { return "key" }}},
		StreamMethod: method,
	}, secretsnoopimpl.NewComponent().Comp)
	t.Cleanup(transport.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	stream, err := transport.OpenStream(ctx, 0, 1, "")
	require.NoError(t, err)
	t.Cleanup(func() { _ = stream.Close() })
	require.NoError(t, stream.Send(ctx, 7, []byte("ping")))
	batchID, status, err := stream.Recv(ctx)
	require.NoError(t, err)
	assert.Equal(t, uint32(7), batchID)
	assert.Equal(t, AckOK, status)
	assert.Equal(t, method, <-opened)
}

// rejectingIntake fails every stream with code before reading from it, as an
// intake that refuses the stream's API key does.
type rejectingIntake struct {
	UnimplementedStatefulIntakeServer
	code codes.Code
}

func (r rejectingIntake) StatefulStream(grpc.BidiStreamingServer[StatefulBatch, BatchStatus]) error {
	return status.Error(r.code, "rejected")
}

// refreshRecorder counts Refresh calls and reports every value as secret-backed
// or none of them.
type refreshRecorder struct {
	secrets.Component
	fromSecret bool
	refreshes  atomic.Int32
}

func (r *refreshRecorder) IsValueFromSecret(string) bool { return r.fromSecret }

func (r *refreshRecorder) Refresh() bool {
	r.refreshes.Add(1)
	return true
}

// An intake rejecting a secret-backed key is answered with a secrets refresh,
// as an HTTP 403 is, so the stream the core reopens can carry a fresh key.
// Other failures, and keys that did not come from a secret, refresh nothing.
func TestGRPCRefreshesSecretsWhenIntakeRejectsKey(t *testing.T) {
	cases := []struct {
		name        string
		code        codes.Code
		fromSecret  bool
		wantRefresh int32
	}{
		{"unauthenticated secret key", codes.Unauthenticated, true, 1},
		{"permission denied secret key", codes.PermissionDenied, true, 1},
		{"permission denied plain key", codes.PermissionDenied, false, 0},
		{"unavailable secret key", codes.Unavailable, true, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			lis, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			srv := NewStatefulIntakeServer(rejectingIntake{code: c.code})
			go func() { _ = srv.Serve(lis) }()
			t.Cleanup(srv.Stop)

			recorder := &refreshRecorder{fromSecret: c.fromSecret}
			transport := NewGRPCTransport(&DestinationConfig{
				Senders: []SenderSpec{{ID: 0, Address: lis.Addr().String(), Class: Reliable, APIKey: func() string { return "key" }}},
			}, recorder)
			t.Cleanup(transport.Close)

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			stream, err := transport.OpenStream(ctx, 0, 1, "")
			require.NoError(t, err)
			t.Cleanup(func() { _ = stream.Close() })
			_ = stream.Send(ctx, 1, []byte("ping"))
			_, _, err = stream.Recv(ctx)
			require.Equal(t, c.code, status.Code(err))
			assert.Equal(t, c.wantRefresh, recorder.refreshes.Load())
		})
	}
}

func TestGRPCStreamReportsChangedCredentials(t *testing.T) {
	_, lis, _ := startBufIntake(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	conn, err := grpc.DialContext(ctx, "buf", //nolint:staticcheck
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return lis.Dial() }),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithBlock(), //nolint:staticcheck
		grpc.WithDefaultCallOptions(grpc.ForceCodec(statefulCodec{})),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	var key atomic.Value
	key.Store("old-key")
	transport := &GRPCTransport{
		specs:  []SenderSpec{{ID: 0, Address: "buf:1", Class: Reliable, APIKey: func() string { return key.Load().(string) }}},
		conns:  []*grpc.ClientConn{conn},
		state:  1024,
		enc:    "identity",
		method: statefulStreamFullMethod,
	}
	stream, err := transport.OpenStream(ctx, 0, 1, "")
	require.NoError(t, err)
	t.Cleanup(func() { _ = stream.Close() })

	assert.False(t, stream.CredentialsChanged())
	key.Store("new-key")
	assert.True(t, stream.CredentialsChanged())
}

func TestGRPCStreamRoundTrip(t *testing.T) {
	intake, lis, _ := startBufIntake(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	conn, err := grpc.DialContext(ctx, "buf", //nolint:staticcheck
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return lis.Dial() }),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithBlock(), //nolint:staticcheck
		grpc.WithDefaultCallOptions(grpc.ForceCodec(statefulCodec{})),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	stream, err := conn.NewStream(ctx, &grpc.StreamDesc{
		StreamName:    statefulStreamName,
		ServerStreams: true,
		ClientStreams: true,
	}, statefulStreamFullMethod, grpc.ForceCodec(statefulCodec{}))
	require.NoError(t, err)
	require.NoError(t, stream.SendMsg(&StatefulBatch{BatchID: 1, Data: []byte("ping")}))
	var status BatchStatus
	require.NoError(t, stream.RecvMsg(&status))
	assert.Equal(t, uint32(1), status.BatchID)
	assert.Equal(t, AckOK, status.Status)
	assert.Equal(t, [][]byte{[]byte("ping")}, intake.payloads())
	require.NoError(t, stream.CloseSend())
}

func TestTwoGRPCIntakesReceiveSameBytes(t *testing.T) {
	a, lisA, _ := startBufIntake(t)
	b, lisB, _ := startBufIntake(t)

	dial := func(lis *bufconn.Listener) *grpc.ClientConn {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		conn, err := grpc.DialContext(ctx, "buf", //nolint:staticcheck
			grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return lis.Dial() }),
			grpc.WithTransportCredentials(insecure.NewCredentials()),
			grpc.WithBlock(), //nolint:staticcheck
			grpc.WithDefaultCallOptions(grpc.ForceCodec(statefulCodec{})),
		)
		require.NoError(t, err)
		t.Cleanup(func() { _ = conn.Close() })
		return conn
	}

	transport := &GRPCTransport{
		specs: []SenderSpec{
			{ID: 0, Address: "a:1", Class: Reliable, APIKey: func() string { return "key-a" }},
			{ID: 1, Address: "b:1", Class: Reliable, APIKey: func() string { return "key-b" }},
		},
		conns:  []*grpc.ClientConn{dial(lisA), dial(lisB)},
		state:  1024,
		enc:    "identity",
		method: statefulStreamFullMethod,
	}

	core := NewFakeCore(FakeCoreConfig{Classes: []SenderClass{Reliable, Reliable}})
	sink := newChannelSink()
	d := startDriver(t, core, transport, sink, false)
	d.Offer(testMessage("shared-bytes"))
	waitPayloads(t, sink, 1)

	require.Eventually(t, func() bool { return len(a.payloads()) == 1 && len(b.payloads()) == 1 }, time.Second, 10*time.Millisecond)
	assert.Equal(t, a.payloads()[0], b.payloads()[0])
	assert.Equal(t, []byte("shared-bytes"), a.payloads()[0])
	a.mu.Lock()
	assert.Equal(t, []string{"key-a"}, a.keys)
	a.mu.Unlock()
	b.mu.Lock()
	assert.Equal(t, []string{"key-b"}, b.keys)
	b.mu.Unlock()
}

// The intake decodes a batch body by its dd-content-encoding, so each
// encoding has to go out under the name foldspace itself gives it.
func TestEncodingName(t *testing.T) {
	assert.Equal(t, "identity", EncodingName(Default))
	assert.Equal(t, "identity", EncodingName(Identity))
	assert.Equal(t, "zstd", EncodingName(Zstd))
	assert.Equal(t, "fs-jsplit", EncodingName(JSplit))
	assert.Equal(t, "fs-jsplit-stream;w=20;u=92682", EncodingName(JSplitStream))
}

// Each stream carries the encoding it was opened with, which under
// JSplitStream can be the JSON split's fallback rather than the configured
// token. An open that names none stamps the configured one.
func TestGRPCStampsEachStreamsEncoding(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = lis.Close() })
	intake := &metadataIntake{headers: make(chan metadata.MD, 3)}
	srv := NewStatefulIntakeServer(intake)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	transport := NewGRPCTransport(&DestinationConfig{
		Senders: []SenderSpec{{ID: 0, Address: lis.Addr().String(), Class: Reliable, APIKey: func() string { return "key" }}},
		Core:    Config{Compression: JSplitStream},
	}, nil)
	t.Cleanup(transport.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for i, encoding := range []string{EncodingName(JSplitStream), EncodingName(JSplit), ""} {
		stream, err := transport.OpenStream(ctx, 0, StreamID(i+1), encoding)
		require.NoError(t, err)
		require.NoError(t, stream.Send(ctx, 1, []byte("ping")))
		_, _, err = stream.Recv(ctx)
		require.NoError(t, err)
		require.NoError(t, stream.Close())
		var md metadata.MD
		select {
		case md = <-intake.headers:
		case <-ctx.Done():
			t.Fatal("the intake did not receive stream metadata")
		}
		want := encoding
		if want == "" {
			want = EncodingName(JSplitStream)
		}
		assert.Equal(t, []string{want}, md.Get("dd-content-encoding"), "stream %d", i+1)
	}
}

// A connection left without a stream past idleTimeout, as through a reconnect
// backoff, may lead to a peer that vanished without FIN or RST while nothing
// pinged it. The next open must redial rather than reuse it; a shorter gap, or
// one with a stream still open, keeps it.
func TestGRPCRedialsConnectionIdlePastTimeout(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = lis.Close() })
	srv := NewStatefulIntakeServer(&recordingIntake{})
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	now := time.Unix(0, 0)
	transport := &GRPCTransport{
		specs:       []SenderSpec{{ID: 0, Address: lis.Addr().String(), Class: Reliable, APIKey: func() string { return "key" }}},
		conns:       make([]*grpc.ClientConn, 1),
		state:       1024,
		enc:         "identity",
		method:      statefulStreamFullMethod,
		idleTimeout: 45 * time.Second,
		now:         func() time.Time { return now },
		open:        make([]int, 1),
		idleSince:   make([]time.Time, 1),
	}
	t.Cleanup(transport.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	open := func() Stream {
		t.Helper()
		stream, err := transport.OpenStream(ctx, 0, 1, "")
		require.NoError(t, err)
		return stream
	}

	first := open()
	conn := transport.conns[0]
	require.NoError(t, first.Close())
	require.NoError(t, first.Close(), "a second Close must not count the stream twice")

	now = now.Add(30 * time.Second)
	second := open()
	assert.Same(t, conn, transport.conns[0], "idle under the timeout keeps the connection")

	now = now.Add(time.Minute)
	third := open()
	assert.Same(t, conn, transport.conns[0], "a connection with an open stream is not idle")
	require.NoError(t, second.Close())
	require.NoError(t, third.Close())

	now = now.Add(46 * time.Second)
	fourth := open()
	t.Cleanup(func() { _ = fourth.Close() })
	assert.NotSame(t, conn, transport.conns[0], "idle past the timeout redials")
	assert.Equal(t, connectivity.Shutdown, conn.GetState())
}

// The transport the provider builds redials idle connections; a zero timeout
// would silently restore the dead-peer reuse the redial exists to prevent.
func TestNewGRPCTransportRedialsIdleConnections(t *testing.T) {
	transport := NewGRPCTransport(&DestinationConfig{Senders: []SenderSpec{{}, {}}}, nil)
	assert.Equal(t, connIdleTimeout, transport.idleTimeout)
	assert.Len(t, transport.open, 2)
	assert.Len(t, transport.idleSince, 2)
	assert.NotNil(t, transport.now)
	assert.Equal(t, streamCloseTimeout, transport.closeTimeout, "streams wait for the intake to end them before cancelling")
}

// metadataIntake acks every batch and reports each stream's metadata.
type metadataIntake struct {
	UnimplementedStatefulIntakeServer
	headers chan metadata.MD
}

func (m *metadataIntake) StatefulStream(stream grpc.BidiStreamingServer[StatefulBatch, BatchStatus]) error {
	md, _ := metadata.FromIncomingContext(stream.Context())
	m.headers <- md
	for {
		batch, err := stream.Recv()
		if err != nil {
			return nil
		}
		if err := stream.Send(&BatchStatus{BatchID: batch.BatchID, Status: AckOK}); err != nil {
			return err
		}
	}
}

// Extra headers reach the intake on every sender's stream, without displacing
// the agent's own metadata.
func TestGRPCExtraHeaders(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = lis.Close() })
	intake := &metadataIntake{headers: make(chan metadata.MD, 2)}
	srv := NewStatefulIntakeServer(intake)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	addr := lis.Addr().String()
	transport := NewGRPCTransport(&DestinationConfig{
		Senders: []SenderSpec{
			{ID: 0, Address: addr, Class: Reliable, APIKey: func() string { return "main-key" }},
			{ID: 1, Address: addr, Class: Reliable, APIKey: func() string { return "extra-key" }},
		},
		StateRequestBytes: 4096,
		ExtraHeaders:      map[string]string{"x-dd-logs-shadow": "true"},
	}, nil)
	t.Cleanup(transport.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, spec := range transport.specs {
		stream, err := transport.OpenStream(ctx, spec.ID, 1, "")
		require.NoError(t, err)
		t.Cleanup(func() { _ = stream.Close() })
		require.NoError(t, stream.Send(ctx, 7, []byte("ping")))
		_, _, err = stream.Recv(ctx)
		require.NoError(t, err)
		var md metadata.MD
		select {
		case md = <-intake.headers:
		case <-ctx.Done():
			t.Fatal("the intake did not receive stream metadata")
		}
		assert.Equal(t, []string{"true"}, md.Get("x-dd-logs-shadow"), "sender %d", spec.ID)
		assert.Equal(t, []string{spec.APIKey()}, md.Get("dd-api-key"), "sender %d", spec.ID)
		assert.Equal(t, []string{"4096"}, md.Get("dd-state-request-bytes"), "sender %d", spec.ID)
	}
}

// closeIntake reports, once per stream, how the stream ended as the intake saw
// it. It acks each batch as it arrives, or with holdAcks only once the client
// half-closes, as batches still in flight when the client closes are. After the
// half-close it lingers, then ends the stream with OK; mute never ends it.
type closeIntake struct {
	UnimplementedStatefulIntakeServer
	holdAcks bool
	linger   time.Duration
	mute     bool
	ended    chan closeObservation
}

type closeObservation struct {
	received []uint32
	// endedBy is what ended the intake's reading: io.EOF is the client's
	// END_STREAM, a clean half-close; a Canceled status is its RST_STREAM.
	endedBy error
	// ackErr is the first ack the intake failed to send.
	ackErr error
	// cancelledBeforeStatus reports an RST_STREAM reaching the intake before
	// it returned its status.
	cancelledBeforeStatus bool
	// cancelledAfter is how long a mute intake waited, after reading the
	// half-close, for the client to cancel the stream.
	cancelledAfter time.Duration
}

func (c *closeIntake) StatefulStream(stream grpc.BidiStreamingServer[StatefulBatch, BatchStatus]) error {
	var obs closeObservation
	defer func() { c.ended <- obs }()
	ack := func(id uint32) {
		if err := stream.Send(&BatchStatus{BatchID: id, Status: AckOK}); err != nil && obs.ackErr == nil {
			obs.ackErr = err
		}
	}
	for {
		batch, err := stream.Recv()
		if err != nil {
			obs.endedBy = err
			break
		}
		obs.received = append(obs.received, batch.BatchID)
		if !c.holdAcks {
			ack(batch.BatchID)
		}
	}
	halfClosed := time.Now()
	if c.mute {
		<-stream.Context().Done()
		obs.cancelledAfter = time.Since(halfClosed)
		return nil
	}
	select {
	case <-time.After(c.linger):
	case <-stream.Context().Done():
	}
	if c.holdAcks {
		for _, id := range obs.received {
			ack(id)
		}
	}
	obs.cancelledBeforeStatus = stream.Context().Err() != nil
	return nil
}

// startCloseIntake serves intake over TCP and returns a transport dialing it
// whose streams wait up to closeTimeout for the intake to end them.
func startCloseIntake(t *testing.T, intake StatefulIntakeServer, closeTimeout time.Duration) *GRPCTransport {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = lis.Close() })
	srv := NewStatefulIntakeServer(intake)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	transport := NewGRPCTransport(&DestinationConfig{
		Senders: []SenderSpec{{ID: 0, Address: lis.Addr().String(), Class: Reliable, APIKey: func() string { return "key" }}},
		Core:    Config{Compression: JSplit},
	}, nil)
	transport.closeTimeout = closeTimeout
	t.Cleanup(transport.Close)
	return transport
}

func awaitCloseObservation(t *testing.T, intake *closeIntake) closeObservation {
	t.Helper()
	select {
	case obs := <-intake.ended:
		return obs
	case <-time.After(5 * time.Second):
		t.Fatal("the intake never finished the stream")
		return closeObservation{}
	}
}

// Close half-closes before it cancels: the intake reads END_STREAM, still
// acknowledges the batches it had in flight, and ends the stream with its
// status before any RST_STREAM reaches it. Cancelling first would end the
// intake's reading with CANCELLED and fail those acks.
func TestGRPCStreamCloseHalfClosesBeforeCancelling(t *testing.T) {
	const linger = 200 * time.Millisecond
	intake := &closeIntake{holdAcks: true, linger: linger, ended: make(chan closeObservation, 1)}
	transport := startCloseIntake(t, intake, 5*time.Second)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	stream, err := transport.OpenStream(ctx, 0, 1, "")
	require.NoError(t, err)
	for id := uint32(1); id <= 3; id++ {
		require.NoError(t, stream.Send(ctx, id, []byte("in flight")))
	}

	start := time.Now()
	require.NoError(t, stream.Close())
	elapsed := time.Since(start)

	obs := awaitCloseObservation(t, intake)
	assert.ErrorIs(t, obs.endedBy, io.EOF, "the intake must read a half-close, not a cancellation")
	assert.Equal(t, []uint32{1, 2, 3}, obs.received)
	assert.NoError(t, obs.ackErr, "the intake must be able to acknowledge what was in flight")
	assert.False(t, obs.cancelledBeforeStatus, "no RST_STREAM may reach the intake before its status")
	assert.GreaterOrEqual(t, elapsed, linger, "Close must wait for the intake to end the stream")
	assert.Less(t, elapsed, 5*time.Second, "the intake's status, not the timeout, must end the wait")
}

// The driver's receive loop is usually blocked in Recv when the stream is
// closed. grpc-go allows one receiver at a time, so Close leaves the reading to
// that Recv, which returns the stream's clean end.
func TestGRPCStreamCloseWaitsOutBlockedRecv(t *testing.T) {
	intake := &closeIntake{holdAcks: true, linger: 100 * time.Millisecond, ended: make(chan closeObservation, 1)}
	transport := startCloseIntake(t, intake, 5*time.Second)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	stream, err := transport.OpenStream(ctx, 0, 1, "")
	require.NoError(t, err)
	recvEnd := make(chan error, 1)
	go func() {
		for {
			if _, _, err := stream.Recv(ctx); err != nil {
				recvEnd <- err
				return
			}
		}
	}()
	require.NoError(t, stream.Send(ctx, 1, []byte("one")))
	require.NoError(t, stream.Send(ctx, 2, []byte("two")))
	require.NoError(t, stream.Close())

	obs := awaitCloseObservation(t, intake)
	assert.ErrorIs(t, obs.endedBy, io.EOF)
	assert.NoError(t, obs.ackErr)
	assert.False(t, obs.cancelledBeforeStatus)
	select {
	case err := <-recvEnd:
		assert.ErrorIs(t, err, io.EOF, "the blocked Recv must return the intake's OK status as io.EOF")
	case <-time.After(5 * time.Second):
		t.Fatal("the blocked Recv never returned")
	}
}

// An intake that never ends the stream cannot hold Close: the wait ends in the
// cancel once closeTimeout passes, and the half-close still goes out first.
func TestGRPCStreamCloseGivesUpOnSilentIntake(t *testing.T) {
	const closeTimeout = 300 * time.Millisecond
	for _, tc := range []struct {
		name   string
		intake StatefulIntakeServer
	}{
		{"reads the half-close and never answers", &closeIntake{mute: true, ended: make(chan closeObservation, 1)}},
		{"never reads", stalledIntake{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			transport := startCloseIntake(t, tc.intake, closeTimeout)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			stream, err := transport.OpenStream(ctx, 0, 1, "")
			require.NoError(t, err)
			require.NoError(t, stream.Send(ctx, 1, []byte("unanswered")))

			closed := make(chan time.Duration, 1)
			go func() {
				start := time.Now()
				_ = stream.Close()
				closed <- time.Since(start)
			}()
			select {
			case elapsed := <-closed:
				assert.GreaterOrEqual(t, elapsed, closeTimeout)
				assert.Less(t, elapsed, closeTimeout+time.Second)
			case <-time.After(5 * time.Second):
				t.Fatal("Close hung on an intake that never ends the stream")
			}

			if intake, ok := tc.intake.(*closeIntake); ok {
				obs := awaitCloseObservation(t, intake)
				assert.ErrorIs(t, obs.endedBy, io.EOF, "the half-close must precede the cancel")
				assert.Greater(t, obs.cancelledAfter, closeTimeout/2, "the cancel must come only once the wait is over")
			}
		})
	}
}

// The driver closes its streams through the same path, with its receive loop
// running: stopping it half-closes its stream cleanly.
func TestDriverStopHalfClosesItsStream(t *testing.T) {
	intake := &closeIntake{ended: make(chan closeObservation, 1)}
	transport := startCloseIntake(t, intake, 5*time.Second)
	core := NewFakeCore(FakeCoreConfig{Classes: []SenderClass{Reliable}, Compression: JSplit})
	sink := newChannelSink()
	d := startEncodingDriver(t, core, transport, sink)

	d.Offer(testMessage("before stopping"))
	waitDurable(t, sink, 1)
	d.Stop()

	obs := awaitCloseObservation(t, intake)
	assert.ErrorIs(t, obs.endedBy, io.EOF)
	assert.NoError(t, obs.ackErr)
	assert.False(t, obs.cancelledBeforeStatus)
}
