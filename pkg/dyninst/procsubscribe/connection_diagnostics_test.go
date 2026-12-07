// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && bpf

package procsubscribe

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/benbjohnson/clock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"

	tracermetadata "github.com/DataDog/datadog-agent/pkg/discovery/tracermetadata/model"
	"github.com/DataDog/datadog-agent/pkg/dyninst/process"
	"github.com/DataDog/datadog-agent/pkg/dyninst/procsubscribe/procscan"
	pbgo "github.com/DataDog/datadog-agent/pkg/proto/pbgo/core"
)

func TestConnectionDiagnosticsAreBoundedAcrossFailures(t *testing.T) {
	clk := clock.NewMock()
	s := &Subscriber{clk: clk}
	start := clk.Now()
	for i, err := range []error{errors.New("Agent absent"), errors.New("authentication denied"), errors.New("RC disabled")} {
		s.warnConnectionError(err)
		require.Equal(t, start, s.lastConnectionWarning, "failure %d must share the warning budget", i)
		// Mock time advances; no connection or kernel is involved.
		clk.Add(time.Minute)
	}
	clk.Add(2 * time.Minute)
	s.warnConnectionError(errors.New("still unavailable"))
	require.Equal(t, clk.Now(), s.lastConnectionWarning)
}

// Exercise the stream manager itself: a disconnected-state test cannot catch
// marking the connection ready before the server sends its response headers.
func TestSubscriberDoesNotQueueProcessChurnBeforeHeaders(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stream := &delayedHeaderStream{
			headerEntered: make(chan struct{}),
			releaseHeader: make(chan struct{}),
			sent:          make(chan *pbgo.ConfigSubscriptionRequest, 1),
		}
		s := &Subscriber{
			client:         &delayedHeaderClient{stream: stream},
			clk:            clock.New(),
			wait:           defaultConfig.wait,
			notifyRequests: make(chan struct{}, 1),
		}
		s.mu.state = makeSubscriberState()
		s.mu.callback = func(process.ProcessesUpdate) {}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { defer close(done); s.runStreamManager(ctx) }()
		defer func() { cancel(); <-done }()
		<-stream.headerEntered

		for pid := uint32(1); pid <= 100; pid++ {
			s.withlocked(func(l *lockedSubscriber) {
				var removed []procscan.ProcessID
				if pid > 1 {
					removed = []procscan.ProcessID{procscan.ProcessID(pid - 1)}
				}
				l.mu.state.onScanUpdate([]procscan.DiscoveredProcess{{
					PID:            pid,
					TracerMetadata: tracermetadata.TracerMetadata{RuntimeID: fmt.Sprintf("runtime-%d", pid)},
				}}, removed, s.clk.Now(), l)
			})
		}
		s.withlocked(func(l *lockedSubscriber) {
			require.False(t, l.mu.state.streamEstablished)
			require.Empty(t, l.mu.pendingRequests, "waiting for headers must not retain process churn")
			require.Len(t, l.mu.state.tracked, 1)
		})

		close(stream.releaseHeader)
		req := <-stream.sent
		require.Equal(t, "runtime-100", req.RuntimeId)
		require.Equal(t, pbgo.ConfigSubscriptionRequest_TRACK, req.Action)
		synctest.Wait()
		require.Empty(t, stream.sent, "only the current live runtime should be sent")
	})
}

type delayedHeaderClient struct{ stream *delayedHeaderStream }

func (c *delayedHeaderClient) CreateConfigSubscription(ctx context.Context, _ ...grpc.CallOption) (pbgo.AgentSecure_CreateConfigSubscriptionClient, error) {
	c.stream.ctx = ctx
	return c.stream, nil
}

type delayedHeaderStream struct {
	grpc.ClientStream
	ctx           context.Context
	headerEntered chan struct{}
	releaseHeader chan struct{}
	sent          chan *pbgo.ConfigSubscriptionRequest
}

func (s *delayedHeaderStream) Header() (metadata.MD, error) {
	close(s.headerEntered)
	select {
	case <-s.releaseHeader:
		return metadata.MD{}, nil
	case <-s.ctx.Done():
		return nil, s.ctx.Err()
	}
}

func (s *delayedHeaderStream) Send(req *pbgo.ConfigSubscriptionRequest) error {
	select {
	case s.sent <- req:
		return nil
	case <-s.ctx.Done():
		return s.ctx.Err()
	}
}

func (s *delayedHeaderStream) Recv() (*pbgo.ConfigSubscriptionResponse, error) {
	<-s.ctx.Done()
	return nil, s.ctx.Err()
}

func TestDisconnectedSubscriberDoesNotQueueProcessChurn(t *testing.T) {
	s := &Subscriber{clk: clock.NewMock()}
	s.mu.state = makeSubscriberState()
	s.mu.callback = func(process.ProcessesUpdate) {}
	l := (*lockedSubscriber)(s)
	add := func(pid uint32, removed []procscan.ProcessID) {
		l.mu.state.onScanUpdate([]procscan.DiscoveredProcess{{
			PID:            pid,
			TracerMetadata: tracermetadata.TracerMetadata{RuntimeID: fmt.Sprintf("runtime-%d", pid)},
		}}, removed, s.clk.Now(), l)
	}
	add(1, nil)
	l.mu.state.onStreamEstablished(l)
	require.Len(t, l.mu.pendingRequests, 1)
	entry := l.mu.state.tracked["runtime-1"]
	entry.symdbEnabled = true

	l.mu.state.onStreamDisconnected(l)
	require.Empty(t, l.mu.pendingRequests)
	require.Same(t, entry, l.mu.state.tracked["runtime-1"], "disconnect must retain the last RC state")
	require.True(t, entry.symdbEnabled)
	for pid := uint32(2); pid <= 100; pid++ {
		add(pid, []procscan.ProcessID{procscan.ProcessID(pid - 1)})
		require.Empty(t, l.mu.pendingRequests, "offline churn must not accumulate TRACK/UNTRACK requests")
		require.Len(t, l.mu.state.tracked, 1)
	}
	l.mu.state.onStreamEstablished(l)
	require.Len(t, l.mu.pendingRequests, 1)
	require.Equal(t, "runtime-100", l.mu.pendingRequests[0].RuntimeId)
}
