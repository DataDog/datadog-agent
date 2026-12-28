// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package cilium is the CNI provider of Cilium. It reads the local Hubble
// gRPC API, which streams the packets Cilium drops on this node.
package cilium

import (
	"context"
	"fmt"
	"os"
	"sync/atomic"
	"time"

	"github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/util/cilium/hubble"
	"github.com/DataDog/datadog-agent/pkg/util/cni/provider"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// Name is the name of the CNI, the value of the cni tag.
const Name = "cilium"

func init() {
	provider.Register(provider.Factory{
		Name:        Name,
		DisplayName: "Cilium",
		Constructor: newProvider,
	})
}

// newProvider returns the provider when the Hubble socket exists: Cilium
// creates it on every node it runs on, with Hubble enabled.
func newProvider(cfg model.Reader) (provider.Provider, error) {
	socketPath := cfg.GetString("cni.cilium.hubble_socket_path")
	if _, err := os.Stat(socketPath); err != nil {
		return nil, fmt.Errorf("no Hubble socket: %w", err)
	}
	return &Provider{socketPath: socketPath, clock: time.Now}, nil
}

// Provider reads the drops of the local Hubble API.
type Provider struct {
	socketPath string
	// clock is injectable for tests; defaults to time.Now.
	clock func() time.Time
	// streamUp tracks the health of the Hubble drops stream.
	streamUp atomic.Bool
}

// Healthy reports whether the Hubble drops stream is up.
func (p *Provider) Healthy() bool {
	return p.streamUp.Load()
}

// Run maintains the drops stream to Hubble, reconnecting with backoff until
// ctx is canceled.
//
// A new stream resumes where the previous one stopped, so that Hubble's ring
// buffer replays the drops of the gap: from just after the latest flow
// delivered, or from the start of the reader if none was. A flow is never
// counted twice, as every flow delivered is at or before that time. The
// replay is partial when the ring buffer no longer holds the start of the
// gap, which Hubble does not report; and a flow Hubble stores after a later
// one, which the parallel datapath can cause, is skipped if the stream ends
// in between. The reader does not resume across restarts of the provider:
// the drops a previous one reported are not known.
func (p *Provider) Run(ctx context.Context, sink provider.Sink) {
	defer p.streamUp.Store(false)

	hub, err := hubble.NewClient(p.socketPath)
	if err != nil {
		log.Errorf("Cannot create the Hubble client: %v", err)
		return
	}
	defer hub.Close()

	start := p.clock()
	var latestFlow time.Time
	lost := lostEventWatermark{latest: start}
	handle := func(resp *hubble.GetFlowsResponse) {
		if f := resp.GetFlow(); f != nil {
			if ts := f.GetTime(); ts != nil && ts.AsTime().After(latestFlow) {
				latestFlow = ts.AsTime()
			}
			if n, ok := notificationOf(f); ok {
				sink.DropNotification(n)
			}
			if d, ok := dropOf(f); ok {
				sink.Drop(d)
			}
			return
		}
		if l := resp.GetLostEvents(); l != nil && lost.isNew(l, resp.GetTime()) {
			sink.LostEvents(lostEventSourceString(l.GetSource()), l.GetNumEventsLost())
		}
	}

	var backoff hubble.Backoff
	for {
		since := start
		if resume := latestFlow.Add(time.Nanosecond); resume.After(since) {
			since = resume
		}
		open := func(streamCtx context.Context) (hubble.Observer_GetFlowsClient, error) {
			return hub.StreamDrops(streamCtx, since)
		}
		received, err := streamOnce(ctx, open, handle, &p.streamUp)
		if ctx.Err() != nil {
			return
		}
		p.streamUp.Store(false)
		delay := backoff.Next(received)
		log.Warnf("Hubble drop stream ended: %v; retrying in %s", err, delay)

		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return
		}
	}
}

// streamOnce opens a stream and feeds every received response to handle
// until the stream fails or ctx is canceled. It reports whether the stream
// delivered any message: opening a stream alone proves little, as a server
// that rejects the call only fails it on the first receive.
func streamOnce(ctx context.Context, open func(context.Context) (hubble.Observer_GetFlowsClient, error), handle func(*hubble.GetFlowsResponse), up *atomic.Bool) (received bool, err error) {
	stream, err := open(ctx)
	if err != nil {
		return false, err
	}
	up.Store(true)

	for {
		resp, err := stream.Recv()
		if err != nil {
			return received, err
		}
		received = true
		handle(resp)
	}
}
