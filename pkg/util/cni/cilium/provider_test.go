// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package cilium

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/types/known/timestamppb"

	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/util/cilium/hubble"
	"github.com/DataDog/datadog-agent/pkg/util/cni/provider"
)

// fakeSink records what a provider feeds it.
type fakeSink struct {
	mu    sync.Mutex
	drops []provider.Drop
}

func (s *fakeSink) Drop(d provider.Drop) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.drops = append(s.drops, d)
}

func (s *fakeSink) dropCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.drops)
}

// tempSocketPath returns a unique unix-socket path. t.TempDir() is not used
// because sandboxed test runs can produce paths longer than the unix socket
// address limit (sun_path).
func tempSocketPath(t *testing.T) string {
	t.Helper()
	sockPath := filepath.Join(os.TempDir(), fmt.Sprintf("cni-cilium-test-%d.sock", time.Now().UnixNano()))
	t.Cleanup(func() { os.Remove(sockPath) })
	return sockPath
}

// serveObserver serves an Observer on the given unix socket.
func serveObserver(t *testing.T, sockPath string, srv hubble.ObserverServer) {
	t.Helper()
	lis, err := net.Listen("unix", sockPath)
	require.NoError(t, err)
	grpcServer := grpc.NewServer()
	hubble.RegisterObserverServer(grpcServer, srv)
	go func() { _ = grpcServer.Serve(lis) }()
	t.Cleanup(grpcServer.Stop)

	// Wait until the server is actually serving. Without this, a client
	// that connects before Serve() accepts can hang forever on the HTTP/2
	// handshake: a connection in the Ready state proves the handshake
	// completed.
	probe, err := grpc.NewClient("unix://"+sockPath, grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	probe.Connect()
	require.Eventually(t, func() bool { return probe.GetState() == connectivity.Ready }, 10*time.Second, 20*time.Millisecond, "fake Hubble server did not become ready")
	require.NoError(t, probe.Close())
}

// scriptedObserver serves, on its nth GetFlows call, the nth script of
// responses, and records every request. Every stream but the last one ends
// after its script; the last one stays open until the client goes away.
type scriptedObserver struct {
	hubble.UnimplementedObserverServer
	scripts  [][]*hubble.GetFlowsResponse
	requests chan *hubble.GetFlowsRequest

	mu    sync.Mutex
	calls int
}

func (s *scriptedObserver) GetFlows(req *hubble.GetFlowsRequest, srv hubble.Observer_GetFlowsServer) error {
	s.requests <- req
	s.mu.Lock()
	n := s.calls
	s.calls++
	s.mu.Unlock()

	if n < len(s.scripts) {
		for _, resp := range s.scripts[n] {
			if err := srv.Send(resp); err != nil {
				return err
			}
		}
	}
	if n < len(s.scripts)-1 {
		return nil
	}
	<-srv.Context().Done()
	return nil
}

func flowResponse(f *hubble.Flow) *hubble.GetFlowsResponse {
	return &hubble.GetFlowsResponse{ResponseTypes: &hubble.GetFlowsResponse_Flow{Flow: f}}
}

func nextRequest(t *testing.T, requests chan *hubble.GetFlowsRequest) *hubble.GetFlowsRequest {
	t.Helper()
	select {
	case req := <-requests:
		return req
	case <-time.After(10 * time.Second):
		t.Fatal("no GetFlows request")
		return nil
	}
}

func TestNewProvider(t *testing.T) {
	cfg := configmock.New(t)

	cfg.SetInTest("cni.cilium.hubble_socket_path", "/nonexistent/hubble.sock")
	_, err := newProvider(cfg)
	assert.Error(t, err, "Cilium is not detected without its Hubble socket")
	assert.NotErrorIs(t, err, provider.ErrPermaFail, "it is tried again: Cilium can start after the Agent")

	sockPath := tempSocketPath(t)
	require.NoError(t, os.WriteFile(sockPath, nil, 0o600))
	cfg.SetInTest("cni.cilium.hubble_socket_path", sockPath)
	p, err := newProvider(cfg)
	require.NoError(t, err)
	assert.False(t, p.Healthy(), "not healthy before it runs")
}

func TestRegistered(t *testing.T) {
	var names []string
	for _, f := range provider.Factories() {
		names = append(names, f.Name)
	}
	assert.Contains(t, names, Name)
}

// TestRunReconnects verifies that the provider retries the Hubble stream
// with backoff when it fails, instead of stopping.
func TestRunReconnects(t *testing.T) {
	// Point the provider at a socket where nothing listens yet.
	sockPath := tempSocketPath(t)
	p := &Provider{socketPath: sockPath, clock: time.Now}
	sink := &fakeSink{}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		p.Run(ctx, sink)
		close(done)
	}()

	// The first stream attempts fail against the dead socket; the provider
	// retries with backoff. Bring a server up on the same socket and the
	// next attempt must succeed and deliver the drop.
	serveObserver(t, sockPath, &scriptedObserver{
		scripts:  [][]*hubble.GetFlowsResponse{{flowResponse(dropFlow(hubble.TrafficDirection_INGRESS))}},
		requests: make(chan *hubble.GetFlowsRequest, 8),
	})

	assert.Eventually(t, func() bool { return sink.dropCount() == 1 }, 10*time.Second, 50*time.Millisecond)
	assert.True(t, p.Healthy(), "the stream is up")

	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return after its context was canceled")
	}
	assert.False(t, p.Healthy(), "not healthy once stopped")
}

// TestRunResumes verifies that a new stream resumes from just after the
// latest flow the previous one delivered.
func TestRunResumes(t *testing.T) {
	start := time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)
	flowTime := start.Add(time.Minute)
	flow := dropFlow(hubble.TrafficDirection_INGRESS)
	flow.Time = timestamppb.New(flowTime)
	// A flow that is not a drop of a local pod still moves the resume point.
	later := dropFlow(hubble.TrafficDirection_INGRESS)
	later.Verdict = hubble.Verdict_FORWARDED
	later.Time = timestamppb.New(flowTime.Add(time.Second))

	sockPath := tempSocketPath(t)
	requests := make(chan *hubble.GetFlowsRequest, 4)
	serveObserver(t, sockPath, &scriptedObserver{
		scripts: [][]*hubble.GetFlowsResponse{
			{flowResponse(flow), flowResponse(later)},
			{},
		},
		requests: requests,
	})

	p := &Provider{socketPath: sockPath, clock: func() time.Time { return start }}
	sink := &fakeSink{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go p.Run(ctx, sink)

	assert.True(t, start.Equal(nextRequest(t, requests).GetSince().AsTime()), "the first stream starts with the reader")
	resumed := nextRequest(t, requests).GetSince().AsTime()
	assert.True(t, flowTime.Add(time.Second+time.Nanosecond).Equal(resumed), "the second stream resumes after the latest flow, not at %v", resumed)
	assert.Equal(t, 1, sink.dropCount(), "only the drop is fed to the sink")
}
