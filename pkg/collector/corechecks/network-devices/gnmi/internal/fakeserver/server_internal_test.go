// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package fakeserver

import (
	"sync"
	"sync/atomic"
	"testing"

	gnmipb "github.com/openconfig/gnmi/proto/gnmi"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

// recordingStream counts Send calls, including those made after the handler returned.
type recordingStream struct {
	grpc.BidiStreamingServer[gnmipb.SubscribeRequest, gnmipb.SubscribeResponse]
	returned        atomic.Bool
	sends           atomic.Int32
	sendsAfterClose atomic.Int32
}

func (r *recordingStream) Send(*gnmipb.SubscribeResponse) error {
	r.sends.Add(1)
	if r.returned.Load() {
		r.sendsAfterClose.Add(1)
	}
	return nil
}

func newTestServer() *Server {
	return &Server{streams: make(map[int]*streamState)}
}

func TestSendAfterUnregisterIsRejected(t *testing.T) {
	s := newTestServer()
	stream := &recordingStream{}
	id, state := s.registerStream(stream, false)

	require.NoError(t, s.SendSyncResponse(id))
	require.EqualValues(t, 1, stream.sends.Load())

	s.unregisterStream(id, state)
	err := state.send(id, &gnmipb.SubscribeResponse{})
	require.ErrorContains(t, err, "closed")
	require.EqualValues(t, 1, stream.sends.Load())
	require.Zero(t, s.ActiveStreamCount())
}

func TestConcurrentSendDuringUnregister(t *testing.T) {
	s := newTestServer()
	stream := &recordingStream{}
	id, state := s.registerStream(stream, false)

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 200 {
				_ = s.SendUpdate(id, InterfaceNameUpdate("eth0"))
			}
		}()
	}

	s.unregisterStream(id, state)
	stream.returned.Store(true)
	wg.Wait()

	require.Zero(t, stream.sendsAfterClose.Load())
}
