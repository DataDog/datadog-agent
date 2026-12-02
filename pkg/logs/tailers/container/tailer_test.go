// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubelet || docker

// Package container provides container-related log tailers
package container

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	dockerclient "github.com/moby/moby/client"
	"go.uber.org/atomic"

	"github.com/DataDog/datadog-agent/comp/logs/agent/config"
	"github.com/DataDog/datadog-agent/pkg/logs/internal/decoder"
	"github.com/DataDog/datadog-agent/pkg/logs/internal/tag"
	"github.com/DataDog/datadog-agent/pkg/logs/message"
	"github.com/DataDog/datadog-agent/pkg/logs/sources"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	auditorMock "github.com/DataDog/datadog-agent/comp/logs/auditor/mock"
)

const testReadTimeout = 10 * time.Millisecond

type mockReaderNoSleep struct{}

func (m *mockReaderNoSleep) Read(p []byte) (int, error) {
	s := strings.NewReader("Some bytes")
	n, _ := io.ReadFull(s, p)
	return n, nil
}

func (m *mockReaderNoSleep) Close() error {
	return nil
}

type mockReaderSleep struct {
	ctx     context.Context
	timeout time.Duration
}

func newMockReaderSleep(ctx context.Context) *mockReaderSleep {
	return &mockReaderSleep{ctx: ctx, timeout: 2 * testReadTimeout}
}

// Read mocks the Docker CLI read function
func (m *mockReaderSleep) Read(p []byte) (int, error) {
	s := strings.NewReader("Some bytes")
	var n int
	var err error
	wg := sync.WaitGroup{}
	wg.Add(1)
	time.AfterFunc(m.timeout, func() {
		select {
		case <-m.ctx.Done():
			err = m.ctx.Err()
		default:
			n, err = io.ReadFull(s, p)
		}
		wg.Done()
	})
	wg.Wait()
	return n, err
}

func (m *mockReaderSleep) Close() error {
	return nil
}

func NewTestTailer(reader io.ReadCloser, unsafeReader io.ReadCloser, cancelFunc context.CancelFunc) *Tailer {
	containerID := "1234567890abcdef"
	source := sources.NewLogSource("foo", nil)
	tailer := &Tailer{
		ContainerID: containerID,
		outputChan:  make(chan *message.Message, 100),
		decoder:     decoder.NewMockDecoder(),
		unsafeLogReader: func(ctx context.Context, t time.Time) (io.ReadCloser, error) { //nolint
			return unsafeReader, nil
		},
		Source:             source,
		tagProvider:        tag.NewLocalProvider([]string{}),
		readTimeout:        time.Millisecond,
		sleepDuration:      time.Second,
		stop:               make(chan struct{}, 1),
		stopping:           atomic.NewBool(false),
		done:               make(chan struct{}, 1),
		erroredContainerID: make(chan string, 1),
		reader:             newSafeReader(),
		readerCancelFunc:   cancelFunc,
		registry:           auditorMock.NewMockRegistry(),
	}
	tailer.reader.setUnsafeReader(reader)

	return tailer
}

func TestTailerIdentifier(t *testing.T) {
	tailer := &Tailer{ContainerID: "test"}
	assert.Equal(t, "docker:test", tailer.Identifier())
}

func TestGetLastSince(t *testing.T) {
	_time := time.Date(2008, 1, 12, 1, 1, 1, 1, time.UTC)
	tailer := &Tailer{lastSince: _time.Format(config.DateFormat)}
	assert.Equal(t, _time.Add(time.Nanosecond), tailer.getLastSince())
}

func TestIsContextCanceled(t *testing.T) {
	assert.True(t, isContextCanceled(context.Canceled))
	assert.True(t, isContextCanceled(fmt.Errorf("read: %w", context.Canceled)))
	assert.True(t, isContextCanceled(context.DeadlineExceeded))
	assert.False(t, isContextCanceled(errors.New("this is a random error")))
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// blockingBody blocks reads until the request is canceled.
type blockingBody struct{ ctx context.Context }

func (b blockingBody) Read(_ []byte) (int, error) {
	<-b.ctx.Done()
	return 0, b.ctx.Err()
}

func (blockingBody) Close() error { return nil }

func TestIsTimeoutErr(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := http.Client{
			Timeout: 30 * time.Second,
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Body: blockingBody{req.Context()}, Request: req}, nil
			}),
		}
		resp, err := client.Get("http://kubelet/containerLogs/ns/pod/container?follow=true")
		require.NoError(t, err)
		defer resp.Body.Close()
		_, readErr := io.ReadAll(resp.Body)
		require.Error(t, readErr)

		assert.True(t, isTimeoutErr(readErr), "http.Client.Timeout while reading a body must be a timeout: %v", readErr)
	})

	assert.False(t, isTimeoutErr(errors.New("this is a random error")))
	assert.False(t, isTimeoutErr(io.EOF))
	assert.False(t, isTimeoutErr(net.ErrClosed))
}

// TestBuildMessageAdvancesLastSince covers the auditor-side half of
// multi-line offset tracking: the docker tailer commits whatever
// ParsingExtra.Timestamp sits on the emitted message. Combined with the
// aggregator carrying the LAST aggregated line's timestamp on combined
// messages, this guarantees the lastSince offset advances past every line
// of a multi-line group, so a reader restart resumes after the group
// instead of replaying lines 2..N as duplicates.
func TestBuildMessageAdvancesLastSince(t *testing.T) {
	const aggregatedTimestamp = "2026-05-11T10:00:00.000000003Z"

	source := sources.NewLogSource("foo", nil)
	tailer := &Tailer{
		ContainerID: "test",
		Source:      source,
		tagProvider: tag.NewLocalProvider(nil),
	}

	output := message.NewMessageWithParsingExtra(
		[]byte("line1\\nline2\\nline3"),
		message.NewOrigin(source),
		message.StatusInfo,
		0,
		message.ParsingExtra{Timestamp: aggregatedTimestamp},
	)

	built := buildMessage(tailer, output)

	assert.Equal(t, aggregatedTimestamp, tailer.lastSince,
		"buildMessage must commit the emitted message's ParsingExtra.Timestamp to lastSince so the next reader restart resumes past the multi-line group")
	assert.Equal(t, aggregatedTimestamp, built.Origin.Offset)

	// Verify the +1ns resume offset is anchored on the LAST line's timestamp.
	expected, err := time.Parse(config.DateFormat, aggregatedTimestamp)
	assert.NoError(t, err)
	assert.Equal(t, expected.Add(time.Nanosecond), tailer.getLastSince())
}

func TestRead(t *testing.T) {
	tailer := NewTestTailer(&mockReaderNoSleep{}, nil, func() {})
	inBuf := make([]byte, 4096)

	n, err := tailer.read(inBuf, testReadTimeout)

	assert.Nil(t, err)
	assert.Equal(t, 10, n)
}

func TestReadTimeout(t *testing.T) {
	ctx, cancelFunc := context.WithCancel(context.Background())
	reader := newMockReaderSleep(ctx)
	// The reader should timout after testReadTimeout (10ms).
	reader.timeout = 2 * time.Second

	tailer := NewTestTailer(reader, nil, cancelFunc)
	inBuf := make([]byte, 4096)

	n, err := tailer.read(inBuf, testReadTimeout)

	assert.NotNil(t, err)
	assert.Equal(t, 0, n)
}

func TestTailerCanStopWithNilReader(t *testing.T) {
	ctx, cancelFunc := context.WithCancel(context.Background())
	tailer := NewTestTailer(newMockReaderSleep(ctx), nil, cancelFunc)

	// Simulate error in tailer.setupReader()
	tailer.reader = newSafeReader()
	tailer.done <- struct{}{}

	tailer.Stop()

	assert.True(t, true)
}

func TestTailer_readForever(t *testing.T) {
	tests := []struct {
		name      string
		newTailer func() *Tailer
		wantFunc  func(tailer *Tailer) error
	}{
		{
			name: "The reader has been closed during the shut down process",
			newTailer: func() *Tailer {
				_, cancelFunc := context.WithCancel(context.Background())
				reader := NewTestReader("", errors.New("http: read on closed response body"), nil)
				tailer := NewTestTailer(reader, reader, cancelFunc)
				// The reader-closed error here is the result of Stop() closing
				// the reader, so the tailer is already stopping.
				tailer.stopping.Store(true)
				return tailer
			},
			wantFunc: func(tailer *Tailer) error {
				if len(tailer.erroredContainerID) != 0 {
					return fmt.Errorf("tailer.erroredContainerID should be empty, current len: %d", len(tailer.erroredContainerID))
				}
				return nil
			},
		},
		{
			name: "The agent is stopping",
			newTailer: func() *Tailer {
				_, cancelFunc := context.WithCancel(context.Background())
				reader := NewTestReader("", net.ErrClosed, nil)
				tailer := NewTestTailer(reader, reader, cancelFunc)
				tailer.stopping.Store(true)
				return tailer
			},
			wantFunc: func(tailer *Tailer) error {
				if len(tailer.erroredContainerID) != 0 {
					return fmt.Errorf("tailer.erroredContainerID should be empty, current len: %d", len(tailer.erroredContainerID))
				}
				return nil
			},
		},
		{
			name: "reader io.EOF error",
			newTailer: func() *Tailer {
				_, cancelFunc := context.WithCancel(context.Background())
				// init the fake reader with an io.EOF
				initialReader := NewTestReader("", io.EOF, nil)
				// then the new reader return by the unsafeReader client will return close network connection to simulate stop agent
				connectionCloseReader := NewTestReader("", net.ErrClosed, nil)
				tailer := NewTestTailer(initialReader, connectionCloseReader, cancelFunc)
				tailer.sleepDuration = time.Millisecond
				// The EOF triggers a restart onto connectionCloseReader; the
				// connection-close that reader then returns represents the agent
				// stopping mid-restart, so readForever terminates without
				// flagging the container as errored.
				tailer.stopping.Store(true)
				return tailer
			},
			wantFunc: func(tailer *Tailer) error {
				if len(tailer.erroredContainerID) != 0 {
					return fmt.Errorf("tailer.erroredContainerID should be empty, current value: %d", len(tailer.erroredContainerID))
				}
				return nil
			},
		},
		{
			name: "default case with random error",
			newTailer: func() *Tailer {
				_, cancelFunc := context.WithCancel(context.Background())
				reader := NewTestReader("", errors.New("this is a random error"), nil)
				tailer := NewTestTailer(reader, reader, cancelFunc)
				return tailer
			},
			wantFunc: func(tailer *Tailer) error {
				if len(tailer.erroredContainerID) != 1 {
					return fmt.Errorf("tailer.erroredContainerID should contains one ID, current value: %d", len(tailer.erroredContainerID))
				}
				containerID := <-tailer.erroredContainerID
				if containerID != "1234567890abcdef" {
					return fmt.Errorf("wront containerID, current: %s", containerID)
				}
				return nil
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tailer := tt.newTailer()

			// Run readForever under a watchdog. Every case here is expected to
			// terminate (either by reconnecting onto a reader that then signals
			// a stop, or by erroring out), so if readForever does not return
			// promptly it has regressed into an infinite restart loop
			// (AGENT-16261). Fail fast with a clear message instead of letting
			// the whole package hang until the test binary's global timeout.
			done := make(chan struct{})
			go func() {
				tailer.readForever()
				close(done)
			}()
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("readForever did not return; it likely spun in an infinite restart loop")
			}

			if err := tt.wantFunc(tailer); err != nil {
				t.Error(err)
			}
		})
	}
}

// cancelSurfacingReader blocks until its context is cancelled, modeling a read
// that is in flight when readForever's read timeout fires. When cancelled it
// returns onCancel, modeling how the moby client (which closes the HTTP body on
// context cancellation) surfaces a cancelled read as a closed-stream error
// instead of context.Canceled.
type cancelSurfacingReader struct {
	ctx      context.Context
	onCancel error
}

func (r *cancelSurfacingReader) Read(_ []byte) (int, error) {
	<-r.ctx.Done()
	return 0, r.onCancel
}

func (r *cancelSurfacingReader) Close() error { return nil }

// TestTailer_readForeverReconnectsOnStreamCloseWhenNotStopping is the
// regression test for AGENT-16261. The moby client surfaces a read whose
// context was cancelled by our read timeout as either "http: read on closed
// response body" or "use of closed network connection". Before the fix,
// readForever returned on those errors, silently killing the tailer with no
// restart, no erroredContainerID signal, and no further "Stop tailing
// container" log. The fix makes it reconnect unless the tailer is stopping.
func TestTailer_readForeverReconnectsOnStreamCloseWhenNotStopping(t *testing.T) {
	for _, tErr := range []error{
		errors.New("http: read on closed response body"), // isReaderClosed
		net.ErrClosed, // isClosedConnError
	} {
		t.Run(tErr.Error(), func(t *testing.T) {
			_, cancelFunc := context.WithCancel(context.Background())
			reader := NewTestReader("", tErr, nil)
			tailer := NewTestTailer(reader, reader, cancelFunc)
			tailer.sleepDuration = time.Millisecond

			// Count reconnects (tryRestartReader -> setupReader ->
			// unsafeLogReader). Allow the first reconnect to prove recovery,
			// then mark the tailer stopping so the next closed-stream error
			// terminates the loop instead of spinning forever.
			var restarts atomic.Int64
			tailer.unsafeLogReader = func(_ context.Context, _ time.Time) (io.ReadCloser, error) {
				restarts.Add(1)
				tailer.stopping.Store(true)
				return reader, nil
			}

			done := make(chan struct{})
			go func() {
				tailer.readForever()
				close(done)
			}()

			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("readForever did not return; the closed-stream error likely still bare-returns or spins")
			}

			assert.GreaterOrEqual(t, restarts.Load(), int64(1),
				"a closed-stream error while not stopping must trigger a reconnect (tryRestartReader), not a silent return")
			assert.Equal(t, 0, len(tailer.erroredContainerID),
				"a recoverable stream close must not be reported as a fatally errored container")
		})
	}
}

// TestTailer_readForeverReconnectsAfterReadTimeoutCancel reproduces the
// AGENT-16261 mechanism end-to-end at the read() boundary: a read that is in
// flight when the read timeout fires has its context cancelled, and the moby
// client surfaces that cancelled read as a closed-stream error rather than
// context.Canceled. readForever must reconnect, not die.
func TestTailer_readForeverReconnectsAfterReadTimeoutCancel(t *testing.T) {
	ctx, cancelFunc := context.WithCancel(context.Background())
	blocked := &cancelSurfacingReader{ctx: ctx, onCancel: net.ErrClosed}
	restartReader := NewTestReader("", net.ErrClosed, nil)
	tailer := NewTestTailer(blocked, restartReader, cancelFunc)
	tailer.sleepDuration = time.Millisecond

	var restarts atomic.Int64
	tailer.unsafeLogReader = func(_ context.Context, _ time.Time) (io.ReadCloser, error) {
		restarts.Add(1)
		tailer.stopping.Store(true)
		return restartReader, nil
	}

	done := make(chan struct{})
	go func() {
		tailer.readForever()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("readForever did not return after a read-timeout-driven stream close")
	}

	assert.GreaterOrEqual(t, restarts.Load(), int64(1),
		"a read cancelled by the read timeout that surfaces as a closed-stream error must trigger a reconnect")
	assert.Equal(t, 0, len(tailer.erroredContainerID))
}

// testTimeoutError mimics an http.Client.Timeout error.
type testTimeoutError struct{}

func (testTimeoutError) Error() string {
	return "net/http: request canceled (Client.Timeout or context cancellation while reading body)"
}
func (testTimeoutError) Timeout() bool   { return true }
func (testTimeoutError) Temporary() bool { return true }

// TestTailer_readForeverReconnectsOnTimeout is the regression test for
// CONS-12020: a timeout must reconnect in place from lastSince.
func TestTailer_readForeverReconnectsOnTimeout(t *testing.T) {
	const lastSince = "2026-10-08T08:34:34.464291043Z"
	expectedSince := time.Date(2026, 10, 8, 8, 34, 34, 464291043, time.UTC).Add(time.Nanosecond)

	for _, tErr := range []error{
		testTimeoutError{},
		context.DeadlineExceeded,
		fmt.Errorf("read: %w", context.Canceled),
	} {
		t.Run(tErr.Error(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				_, cancelFunc := context.WithCancel(context.Background())
				reader := NewTestReader("", tErr, nil)
				tailer := NewTestTailer(reader, reader, cancelFunc)
				tailer.lastSince = lastSince

				var restarts atomic.Int64
				var resumedFrom time.Time
				tailer.unsafeLogReader = func(_ context.Context, since time.Time) (io.ReadCloser, error) {
					restarts.Add(1)
					resumedFrom = since
					tailer.stopping.Store(true)
					return reader, nil
				}

				done := make(chan struct{})
				go func() {
					tailer.readForever()
					close(done)
				}()

				select {
				case <-done:
				case <-time.After(time.Minute):
					t.Fatal("readForever did not return after a timeout")
				}

				assert.Equal(t, int64(1), restarts.Load(), "a timeout must trigger an in-place reconnect")
				assert.Equal(t, expectedSince, resumedFrom, "the reconnect must resume from the in-memory lastSince")
				assert.Equal(t, 0, len(tailer.erroredContainerID), "a timeout must not be reported as an errored container")
			})
		})
	}
}

func TestTailer_readForeverDoesNotReconnectWhenStopping(t *testing.T) {
	for _, tErr := range []error{context.Canceled, testTimeoutError{}} {
		t.Run(tErr.Error(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				_, cancelFunc := context.WithCancel(context.Background())
				reader := NewTestReader("", tErr, nil)
				tailer := NewTestTailer(reader, reader, cancelFunc)
				tailer.stopping.Store(true)

				var restarts atomic.Int64
				tailer.unsafeLogReader = func(_ context.Context, _ time.Time) (io.ReadCloser, error) {
					restarts.Add(1)
					return reader, nil
				}

				done := make(chan struct{})
				go func() {
					tailer.readForever()
					close(done)
				}()

				select {
				case <-done:
				case <-time.After(time.Minute):
					t.Fatal("readForever did not return while stopping")
				}

				assert.Equal(t, int64(0), restarts.Load(), "a stopping tailer must not open a new reader")
				assert.Equal(t, 0, len(tailer.erroredContainerID))
			})
		})
	}
}

type closeTrackingReader struct {
	closed atomic.Bool
}

func (r *closeTrackingReader) Read(_ []byte) (int, error) { return 0, io.EOF }

func (r *closeTrackingReader) Close() error {
	r.closed.Store(true)
	return nil
}

// TestTailer_tryRestartReaderClosesReaderOpenedDuringStop checks that a reader
// opened while Stop() runs is not leaked.
func TestTailer_tryRestartReaderClosesReaderOpenedDuringStop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, cancelFunc := context.WithCancel(context.Background())
		previous := &closeTrackingReader{}
		tailer := NewTestTailer(previous, nil, cancelFunc)

		opened := &closeTrackingReader{}
		tailer.unsafeLogReader = func(_ context.Context, _ time.Time) (io.ReadCloser, error) {
			tailer.stopping.Store(true)
			return opened, nil
		}

		err := tailer.tryRestartReader("test")

		assert.ErrorIs(t, err, errTailerStopping)
		assert.True(t, previous.closed.Load(), "the previous reader must be closed before reconnecting")
		assert.True(t, opened.closed.Load(), "a reader opened during Stop() must be closed")
		assert.Equal(t, 0, len(tailer.erroredContainerID))
	})
}

func NewTestReader(data string, err, closeErr error) *testIOReadCloser { //nolint:revive
	entries := []testIOReaderEntry{
		{
			data: data,
			err:  err,
		},
	}
	return &testIOReadCloser{
		entries:  entries,
		closeErr: closeErr,
	}

}

type testIOReadCloser struct {
	entries []testIOReaderEntry
	counter int

	closeErr error
}

type testIOReaderEntry struct {
	data string
	err  error
}

func (tr *testIOReadCloser) AddEntry(data string, err error) {
	tr.entries = append(tr.entries, testIOReaderEntry{
		data: data,
		err:  err,
	})
}

func (tr *testIOReadCloser) Read(p []byte) (int, error) {
	if tr.counter >= len(tr.entries) {
		tr.counter = 0
	}
	entry := tr.entries[tr.counter]
	s := strings.NewReader(entry.data)
	n, _ := io.ReadFull(s, p)
	tr.counter++
	return n, entry.err
}

func (tr *testIOReadCloser) Close() error {
	return tr.closeErr
}

func NewTestDockerClient(reader io.ReadCloser, err error) *fakeDockerClient { //nolint:revive
	client := &fakeDockerClient{}
	client.AddEntry(reader, err)
	return client
}

type fakeDockerClient struct {
	entries []fakeDockerClientEntry
	counter int
}

type fakeDockerClientEntry struct {
	reader io.ReadCloser
	err    error
}

func (c *fakeDockerClient) AddEntry(testIOReader io.ReadCloser, err error) {
	c.entries = append(c.entries, fakeDockerClientEntry{
		reader: testIOReader,
		err:    err,
	})
}

func (c *fakeDockerClient) ContainerLogs(context.Context, string, dockerclient.ContainerLogsOptions) (io.ReadCloser, error) {
	if c.counter >= len(c.entries) {
		c.counter = 0
	}
	entry := c.entries[c.counter]
	c.counter++
	return entry.reader, entry.err
}

func TestContainerForwardersSuppressCheckpointOnly(t *testing.T) {
	for _, mode := range []string{"docker", "kubelet"} {
		t.Run(mode, func(t *testing.T) {
			const prior = "2024-01-01T00:00:00.000000000Z"
			const timestamp = "2024-01-01T00:00:01.000000000Z"
			d := decoder.NewMockDecoder()
			tailer := &Tailer{
				ContainerID: "checkpoint",
				Source:      sources.NewLogSource("test", &config.LogsConfig{}),
				outputChan:  make(chan *message.Message, 3),
				decoder:     d,
				done:        make(chan struct{}, 1),
				tagProvider: tag.NewLocalProvider([]string{"test:tag"}),
				lastSince:   prior,
			}
			kept := message.NewMessage([]byte("kept"), nil, message.StatusInfo, 0)
			kept.ParsingExtra.Timestamp = timestamp
			d.OutputChan() <- message.NewCheckpointOnlyMessage(17)
			d.OutputChan() <- kept
			d.OutputChan() <- message.NewCheckpointOnlyMessage(29)
			close(d.OutputChan())
			if mode == "docker" {
				(&dockerMessageForwarder{tailer: tailer}).forward()
			} else {
				(&kubeletMessageForwarder{tailer: tailer}).forward()
			}
			require.Len(t, tailer.outputChan, 1)
			m := <-tailer.outputChan
			require.Equal(t, "kept", string(m.GetContent()))
			require.Equal(t, timestamp, m.Origin.Offset)
			require.Equal(t, tailer.Identifier(), m.Origin.Identifier)
			require.Equal(t, timestamp, tailer.lastSince)
		})
	}
}
