// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build test

package test

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/tinylib/msgp/msgp"

	pb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/trace"
	"github.com/DataDog/datadog-agent/pkg/proto/pbgo/trace/idx"
)

// ErrNotStarted is returned when attempting to operate an unstarted Runner.
var ErrNotStarted = errors.New("runner: not started")

// Runner can start an agent instance using a custom configuration, send payloads
// to it and act as a fake backend. Call Start first to initiate the fake backend,
// then RunAgent to start agent instances. Post may be used to send payloads to the
// agent and Out to receive its output.
type Runner struct {
	// Verbose will make the runner output more verbose, more specifically
	// around operations regarding the trace-agent process.
	Verbose bool

	// ChannelSize specifies the size of the payload buffer of the fake backend.
	// If reached, HTTP handlers will block until payloads are received from
	// the out channel. It defaults to 100.
	ChannelSize int

	agent   *agentRunner
	backend *fakeBackend
}

// Start initializes the runner and starts the fake backend.
func (s *Runner) Start() error {
	s.backend = newFakeBackend(s.ChannelSize)
	if !s.Verbose {
		// respect whatever the testing framework says
		s.Verbose = testing.Verbose()
	}
	if err := s.backend.Start(); err != nil {
		return err
	}
	agent, err := newAgentRunner(s.backend.srv.Addr, s.Verbose, false)
	if err != nil {
		_ = s.backend.Shutdown(time.Second)
		return err
	}
	s.agent = agent
	return nil
}

// StartAndBuildSecretBackend initializes the runner, creates the secret binary and starts the fake backend.
func (s *Runner) StartAndBuildSecretBackend() error {
	s.backend = newFakeBackend(s.ChannelSize)
	if !s.Verbose {
		// respect whatever the testing framework says
		s.Verbose = testing.Verbose()
	}
	if err := s.backend.Start(); err != nil {
		return err
	}
	agent, err := newAgentRunner(s.backend.srv.Addr, s.Verbose, true)
	if err != nil {
		_ = s.backend.Shutdown(time.Second)
		return err
	}
	s.agent = agent
	return nil
}

// BackendAddr returns the listening address (host:port) of the fake backend.
func (s *Runner) BackendAddr() string {
	if s.backend == nil {
		return ""
	}
	return s.backend.srv.Addr
}

// Shutdown stops any running agent and shuts down the fake backend.
func (s *Runner) Shutdown(wait time.Duration) error {
	if s.agent == nil || s.backend == nil {
		return ErrNotStarted
	}
	s.agent.cleanup() //nolint:errcheck
	if err := s.backend.Shutdown(wait); err != nil {
		return err
	}
	s.agent = nil
	s.backend = nil
	return nil
}

// RunAgent starts an agent instance using the given YAML configuration.
func (s *Runner) RunAgent(conf []byte) error {
	if s.agent == nil {
		return ErrNotStarted
	}
	return s.agent.Run(conf)
}

// AgentLog returns up to 1MB of tail from the trace agent log.
func (s *Runner) AgentLog() string {
	if s.agent == nil {
		return ""
	}
	return s.agent.Log()
}

// KillAgent kills any agent that was started by this runner.
func (s *Runner) KillAgent() {
	if s.agent == nil {
		return
	}
	s.agent.Kill()
}

// AgentExited reports non-blockingly whether the spawned trace-agent process
// has already exited (for example due to a crash or race detector halt).
func (s *Runner) AgentExited() (bool, error) {
	if s.agent == nil {
		return false, nil
	}
	return s.agent.Exited()
}

// Out returns a channel which will provide payloads received by the fake backend.
// They can be of type pb.AgentPayload or agent.StatsPayload.
func (s *Runner) Out() <-chan interface{} {
	if s.backend == nil {
		closedCh := make(chan interface{})
		close(closedCh)
		return closedCh
	}
	return s.backend.Out()
}

// BinDir return the binary directory where the binary, configuration and secret backend binary are stored.
func (s *Runner) BinDir() string {
	return s.agent.bindir
}

// PostMsgpack encodes data using msgpack and posts it to the given path. The agent
// must be started using RunAgent.
//
// Example: r.PostMsgpack("/v0.5/stats", pb.ClientStatsPayload{})
func (s *Runner) PostMsgpack(path string, data msgp.Marshaler) (err error) {
	var b []byte
	if b, err = data.MarshalMsg(nil); err != nil {
		return err
	}
	return s.PostBinary(path, b)
}

// PostBinary takes messagepack encoded data and posts it to the given path. The agent
// must be started using RunAgent.
//
// Example: r.PostBinary("/v0.5/traces", []byte])
func (s *Runner) PostBinary(path string, data []byte) (err error) {
	if s.agent == nil {
		return ErrNotStarted
	}
	if s.agent.PID() == 0 {
		return errors.New("post: trace-agent not running")
	}
	buf := bytes.NewBuffer(data)
	addr := fmt.Sprintf("http://%s%s", s.agent.Addr(), path)
	req, err := http.NewRequest("POST", addr, buf)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/msgpack")
	req.Header.Set("Content-Length", strconv.Itoa(buf.Len()))
	req.Header.Set("Datadog-Meta-Tracer-Version", "0.2.0")
	req.Header.Set("Datadog-Meta-Lang", "go")

	return s.doRequest(req)
}

// Post posts the given list of traces to the trace agent. Before posting, agent must
// be started. You can start an agent using RunAgent.
func (s *Runner) Post(traceList pb.Traces) error {
	if s.agent == nil {
		return ErrNotStarted
	}
	if s.agent.PID() == 0 {
		return errors.New("post: trace-agent not running")
	}

	bts, err := traceList.MarshalMsg(nil)
	if err != nil {
		return err
	}
	addr := fmt.Sprintf("http://%s/v0.4/traces", s.agent.Addr())
	req, err := http.NewRequest("POST", addr, bytes.NewReader(bts))
	if err != nil {
		return err
	}
	req.Header.Set("X-Datadog-Trace-Count", strconv.Itoa(len(traceList)))
	req.Header.Set("Content-Type", "application/msgpack")
	req.Header.Set("Content-Length", strconv.Itoa(len(bts)))

	return s.doRequest(req)
}

// PostV1 posts the given list of traces to the trace agent. Before posting, agent must
// be started. You can start an agent using RunAgent.
func (s *Runner) PostV1(tracerPayload *idx.InternalTracerPayload) error {
	if s.agent == nil {
		return ErrNotStarted
	}
	if s.agent.PID() == 0 {
		return errors.New("post: trace-agent not running")
	}

	bts, err := tracerPayload.MarshalMsg(nil)
	if err != nil {
		return err
	}
	addr := fmt.Sprintf("http://%s/v1.0/traces", s.agent.Addr())
	req, err := http.NewRequest("POST", addr, bytes.NewReader(bts))
	if err != nil {
		return err
	}
	req.Header.Set("X-Datadog-Trace-Count", strconv.Itoa(len(tracerPayload.Chunks)))
	req.Header.Set("Content-Type", "application/msgpack")
	req.Header.Set("Content-Length", strconv.Itoa(len(bts)))

	return s.doRequest(req)
}

// DoReq posts the given payload to the trace agent and posts it to the given path.
// Before posting, agent must be started. You can start an agent using RunAgent.
func (s *Runner) DoReq(url, method string, payload []byte) (*http.Response, error) {
	if s.agent == nil {
		return nil, ErrNotStarted
	}
	if s.agent.PID() == 0 {
		return nil, errors.New("post: trace-agent not running")
	}
	addr := fmt.Sprintf("http://%s/%s", s.agent.Addr(), url)
	req, err := http.NewRequest(method, addr, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Length", strconv.Itoa(len(payload)))
	return http.DefaultClient.Do(req)
}

func (s *Runner) doRequest(req *http.Request) error {
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		slurp, err := io.ReadAll(resp.Body)
		if err != nil {
			return fmt.Errorf("%s (error reading response body: %v)", resp.Status, err)
		}
		return fmt.Errorf("%s: %s", resp.Status, slurp)
	}
	return nil
}
