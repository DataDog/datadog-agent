// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build test

package test

import (
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"strings"
	"time"

	"go.uber.org/atomic"

	pb "github.com/DataDog/datadog-agent/pkg/proto/pbgo/trace"

	"github.com/DataDog/datadog-agent/pkg/zstd"
	"github.com/tinylib/msgp/msgp"
	"google.golang.org/protobuf/proto"
)

// defaultChannelSize is the default size of the buffered channel
// receiving any payloads sent by the trace-agent to the backend.
const defaultChannelSize = 100

type fakeBackend struct {
	started *atomic.Bool
	out     chan interface{} // payload output
	srv     http.Server
}

func newFakeBackend(channelSize int) *fakeBackend {
	size := defaultChannelSize
	if channelSize != 0 {
		size = channelSize
	}
	fb := fakeBackend{
		started: atomic.NewBool(false),
		out:     make(chan interface{}, size),
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v0.2/traces", fb.handleTraces)
	mux.HandleFunc("/api/v0.2/stats", fb.handleStats)
	mux.HandleFunc("/_health", fb.handleHealth)

	fb.srv = http.Server{
		Handler: mux,
	}
	return &fb
}

func (s *fakeBackend) Start() error {
	if s.started.Load() {
		// already running
		return nil
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return fmt.Errorf("server: %w", err)
	}
	s.srv.Addr = fmt.Sprintf("localhost:%d", ln.Addr().(*net.TCPAddr).Port)
	go func() {
		s.started.Store(true)
		defer s.started.Store(false)
		if err := s.srv.Serve(ln); err != nil && err != http.ErrServerClosed {
			log.Fatalf("server: %v", err)
		}
	}()

	timeout := time.After(5 * time.Second)
	for {
		select {
		case <-timeout:
			return errors.New("server: timed out out waiting for start")
		default:
			resp, err := http.Get(fmt.Sprintf("http://%s/_health", s.srv.Addr))
			if err == nil {
				resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					return nil
				}
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
}

func (s *fakeBackend) Out() <-chan interface{} { return s.out }

// Shutdown shuts down the backend and stops any running agent.
func (s *fakeBackend) Shutdown(wait time.Duration) error {
	defer close(s.out)

	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	return s.srv.Shutdown(ctx)
}

func (s *fakeBackend) handleHealth(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusOK)
}

func (s *fakeBackend) handleStats(_ http.ResponseWriter, req *http.Request) {
	var payload pb.StatsPayload
	if err := readMsgPRequest(req, &payload); err != nil {
		log.Println("server: error reading stats: ", err)
	}
	s.out <- &payload
}

func (s *fakeBackend) handleTraces(_ http.ResponseWriter, req *http.Request) {
	var payload pb.AgentPayload
	if err := readProtoRequest(req, &payload); err != nil {
		log.Println("server: error reading traces: ", err)
	}
	s.out <- &payload
}

func readMsgPRequest(req *http.Request, msg msgp.Decodable) error {
	rc, err := readCloserFromRequest(req)
	if err != nil {
		return err
	}
	defer rc.Close()
	return msgp.Decode(rc, msg)
}

func readProtoRequest(req *http.Request, msg proto.Message) error {
	rc, err := readCloserFromRequest(req)
	if err != nil {
		return err
	}
	slurp, err := io.ReadAll(rc)
	defer rc.Close()
	if err != nil {
		return err
	}
	return proto.Unmarshal(slurp, msg)
}

func readCloserFromRequest(req *http.Request) (io.ReadCloser, error) {
	rc := struct {
		io.Reader
		io.Closer
	}{
		Reader: req.Body,
		Closer: req.Body,
	}

	encoding := strings.ToLower(req.Header.Get("Content-Encoding"))
	switch encoding {
	case "zstd":
		return zstd.NewReader(req.Body)
	case "gzip":
		reader, err := gzip.NewReader(req.Body)
		if err != nil {
			return nil, fmt.Errorf("failed to create gzip reader: %w", err)
		}
		return reader, nil
	}
	return rc, nil
}
