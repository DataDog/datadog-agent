// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package remote

import (
	"context"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"

	ipcmock "github.com/DataDog/datadog-agent/comp/core/ipc/mock"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/config/model"
)

// flakyClient records when it opens streams, which send responses messages and
// fail after lifetime, as a server lacking the service does. Quiet streams wait
// for their context instead.
type flakyClient struct {
	responses int
	lifetime  time.Duration
	quiet     bool

	mu     sync.Mutex
	opened []time.Time
}

func (c *flakyClient) StreamEntities(ctx context.Context) (Stream, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	// After 1000 streams, a spin, block until the test cancels.
	if len(c.opened) == 1000 {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	c.opened = append(c.opened, time.Now())
	return &flakyStream{ctx: ctx, done: ctx.Done(), responses: c.responses, lifetime: c.lifetime, quiet: c.quiet}, nil
}

func (c *flakyClient) gaps() []time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	var gaps []time.Duration
	for i := 1; i < len(c.opened); i++ {
		gaps = append(gaps, c.opened[i].Sub(c.opened[i-1]))
	}
	return gaps
}

type flakyStream struct {
	ctx       context.Context
	done      <-chan struct{} // of ctx, taken as the stream opens, as gRPC does
	responses int
	lifetime  time.Duration
	quiet     bool
}

func (s *flakyStream) Recv() (interface{}, error) {
	if s.quiet {
		<-s.done
		return nil, status.FromContextError(s.ctx.Err()).Err()
	}
	if s.responses == 0 {
		time.Sleep(s.lifetime)
		return nil, status.Error(codes.Unimplemented, "unknown service")
	}
	s.responses--
	return struct{}{}, nil
}

type nopHandler struct{}

func (nopHandler) Port() int                                                          { return 0 }
func (nopHandler) Address() string                                                    { return "" }
func (nopHandler) IsEnabled() bool                                                    { return true }
func (nopHandler) Credentials() credentials.TransportCredentials                      { return nil }
func (nopHandler) NewClient(grpc.ClientConnInterface) GrpcClient                      { return nil }
func (nopHandler) IsResyncComplete(interface{}) bool                                  { return true }
func (nopHandler) HandleResync(workloadmeta.Component, []workloadmeta.CollectorEvent) {}

func (nopHandler) HandleResponse(workloadmeta.Component, interface{}) ([]workloadmeta.CollectorEvent, error) {
	return nil, nil
}

// runFor runs a collector with cfg streaming from client for d of fake time
// and returns the delays between the streams it opened.
func runFor(t *testing.T, cfg model.Reader, client *flakyClient, d time.Duration) []time.Duration {
	ipc := ipcmock.New(t)
	var gaps []time.Duration
	synctest.Test(t, func(*testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		collector := &GenericCollector{
			CollectorID:   "test",
			StreamHandler: nopHandler{},
			Config:        cfg,
			IPC:           ipc,
			client:        client,
			ctx:           ctx,
			cancel:        cancel,
			// as after a reconnect, so that responses go to HandleResync
			resyncNeeded: true,
		}
		done := make(chan struct{})
		go func() {
			collector.Run()
			close(done)
		}()

		time.Sleep(d)
		cancel()
		<-done
		gaps = client.gaps()
	})
	return gaps
}

func TestRunBacksOffFailingStreams(t *testing.T) {
	gaps := runFor(t, configmock.New(t), &flakyClient{}, time.Minute)

	require.GreaterOrEqual(t, len(gaps), 4)
	assert.GreaterOrEqual(t, slices.Min(gaps), 250*time.Millisecond)
	assert.Greater(t, gaps[len(gaps)-1], gaps[0])
}

func TestRunResetsBackoffOnResponse(t *testing.T) {
	gaps := runFor(t, configmock.New(t), &flakyClient{responses: 1}, time.Minute)

	require.GreaterOrEqual(t, len(gaps), 60)
	assert.LessOrEqual(t, slices.Max(gaps), 750*time.Millisecond)
}

// TestRunResetsBackoffAfterLongStream checks that a stream outliving the longest
// delay restarts the delays, as a quiet stream that breaks now and then does.
func TestRunResetsBackoffAfterLongStream(t *testing.T) {
	gaps := runFor(t, configmock.New(t), &flakyClient{lifetime: 10 * time.Minute}, 2*time.Hour)

	require.GreaterOrEqual(t, len(gaps), 10)
	assert.LessOrEqual(t, slices.Max(gaps), 10*time.Minute+750*time.Millisecond)
}

// TestRunTimesOutQuietStreams checks that a stream quiet for the receive
// timeout gives way to the next one, as with
// workloadmeta.remote.recv_without_timeout false.
func TestRunTimesOutQuietStreams(t *testing.T) {
	cfg := configmock.New(t)
	cfg.SetInTest("workloadmeta.remote.recv_without_timeout", false)
	gaps := runFor(t, cfg, &flakyClient{quiet: true}, 25*time.Minute)

	require.Len(t, gaps, 2)
	for _, gap := range gaps {
		assert.GreaterOrEqual(t, gap, streamRecvTimeout)
		assert.Less(t, gap, streamRecvTimeout+time.Second)
	}
}
