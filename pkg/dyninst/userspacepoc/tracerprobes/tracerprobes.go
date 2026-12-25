// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

// Package tracerprobes is the tracer's half of the userspace Live Debugger
// probes, and all of it: importing it registers a hook with dd-trace-go
// that, when Dynamic Instrumentation is on, starts the probe runtime in the
// process and hands it to the agent (package handoff). The agent does the
// rest: it finds the probes through the tracer's own Remote Config
// subscription, compiles and installs them, and decodes and uploads the
// snapshots (package agentprobes).
//
// The runtime library is read from the file named by
// DD_LIVE_PROBES_RUNTIME; a tracer would embed it. The agent's socket is
// DD_LIVE_PROBES_SOCKET, by default DefaultSocket.
package tracerprobes

import (
	"context"
	"fmt"
	"log"
	"os"
	"sync"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer/liveprobes"

	"github.com/DataDog/datadog-agent/pkg/dyninst/userspacepoc/goload"
	"github.com/DataDog/datadog-agent/pkg/dyninst/userspacepoc/handoff"
)

const (
	// RuntimeEnv names the file holding libdynpoc.so.
	RuntimeEnv = "DD_LIVE_PROBES_RUNTIME"
	// SocketEnv names the agent's socket.
	SocketEnv = "DD_LIVE_PROBES_SOCKET"
	// DefaultSocket is the agent's socket when SocketEnv is not set.
	DefaultSocket = "/var/run/datadog/live-probes.sock"
)

func init() { liveprobes.Register(&hook{}) }

type hook struct {
	mu     sync.Mutex
	cancel context.CancelFunc
	done   chan struct{}
}

func (h *hook) Start(env liveprobes.Env) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.cancel != nil {
		return nil
	}
	path := os.Getenv(RuntimeEnv)
	if path == "" {
		return fmt.Errorf("%s is not set", RuntimeEnv)
	}
	image, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	// The runtime cannot be unloaded: a restarted tracer gets the same one
	// back.
	shm, err := goload.Start(image)
	if err != nil {
		return fmt.Errorf("starting the probe runtime: %w", err)
	}
	socket := os.Getenv(SocketEnv)
	if socket == "" {
		socket = DefaultSocket
	}
	hello := handoff.Hello{
		RuntimeID: env.RuntimeID, Service: env.Service, Env: env.Env,
		AppVersion: env.Version, GitRepositoryURL: env.GitRepositoryURL,
		GitCommitSHA: env.GitCommitSHA,
	}
	ctx, cancel := context.WithCancel(context.Background())
	h.cancel, h.done = cancel, make(chan struct{})
	go func() {
		defer close(h.done)
		_ = handoff.Offer(ctx, socket, hello, shm,
			func() { log.Printf("tracerprobes: runtime handed to the agent at %s", socket) },
			nil /* logf */)
	}()
	return nil
}

// Update acknowledges the configurations: the agent applies them, and
// reports each probe's status through its diagnostics.
func (h *hook) Update(map[string][]byte) map[string]error { return nil }

// Stop disconnects from the agent. The probes stay until the runtime's lease
// on the agent expires.
func (h *hook) Stop() {
	h.mu.Lock()
	cancel, done := h.cancel, h.done
	h.cancel = nil
	h.mu.Unlock()
	if cancel != nil {
		cancel()
		<-done
	}
}
