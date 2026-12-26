// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && bpf

package agentprobes

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"google.golang.org/grpc"

	"github.com/DataDog/datadog-agent/pkg/config/remote/data"
	"github.com/DataDog/datadog-agent/pkg/dyninst/userspacepoc/handoff"
	pbgo "github.com/DataDog/datadog-agent/pkg/proto/pbgo/core"
)

// RemoteConfig is the part of the agent's Remote Config service the agent
// side uses: the subscription that relays what a tracer, identified by its
// runtime ID, receives when it polls for its configurations. system-probe
// follows tracers the same way.
type RemoteConfig interface {
	CreateConfigSubscription(ctx context.Context, opts ...grpc.CallOption) (
		pbgo.AgentSecure_CreateConfigSubscriptionClient, error)
}

// Serve takes the processes that connect to l, and runs their probes, as
// Remote Config gives them, until ctx is done. It returns ctx's error, or
// the listener's.
func Serve(ctx context.Context, l *handoff.Listener, rc RemoteConfig,
	cfg Config) error {
	s := &server{rc: rc, cfg: cfg, procs: map[string]*process{},
		starting: map[string]session{}, notify: make(chan struct{}, 1)}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var wg sync.WaitGroup
	defer wg.Wait()
	wg.Add(1)
	go func() {
		defer wg.Done()
		s.subscribe(ctx)
	}()
	go func() {
		<-ctx.Done()
		_ = l.Close()
	}()
	for {
		conn, err := l.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.run(ctx, conn)
		}()
	}
}

type server struct {
	rc  RemoteConfig
	cfg Config

	mu sync.Mutex
	// procs are the connected processes, by runtime ID.
	procs map[string]*process
	// starting has the runtime IDs whose handoff is in progress: between
	// the removal of the session it replaces and the insertion of its own.
	starting map[string]session
	// pending are the subscription requests to send.
	pending []*pbgo.ConfigSubscriptionRequest
	notify  chan struct{}
}

// run serves one process until it disconnects or ctx is done.
func (s *server) run(ctx context.Context, conn *handoff.Conn) {
	id := conn.Hello.RuntimeID
	if id == "" {
		log.Printf("agentprobes: pid %d sent no runtime ID", conn.PID)
		_ = conn.Close()
		return
	}
	// A process that reconnects, or another that claims its runtime ID,
	// replaces the session: the old one only closes its connection, and its
	// runtime removes the probes when it sees the connection end.
	// While the session's process is connected, only that process, the one
	// with the same PID, can replace it: any local user can connect, and one
	// claiming another process's runtime ID would otherwise take its probes
	// and upload snapshots in its name.
	// One handoff at a time per runtime ID: a second one would find no
	// session to compare its PID with while the first starts. The tracer
	// connects again a second later.
	s.mu.Lock()
	if _, ok := s.starting[id]; ok {
		s.mu.Unlock()
		log.Printf("agentprobes: pid %d: a handoff for its runtime ID is "+
			"in progress", conn.PID)
		_ = conn.Close()
		return
	}
	old := s.procs[id]
	if old != nil && old.conn.PID != conn.PID && !isDone(old.conn.Done()) {
		s.mu.Unlock()
		log.Printf("agentprobes: pid %d claims the runtime ID of pid %d",
			conn.PID, old.conn.PID)
		_ = conn.Close()
		return
	}
	self := session{id: id, pid: conn.PID, uid: conn.UID}
	if why := refusal(s.sessions(), self); why != "" {
		s.mu.Unlock()
		log.Printf("agentprobes: pid %d: %s", conn.PID, why)
		_ = conn.Close()
		return
	}
	delete(s.procs, id)
	s.starting[id] = self
	s.mu.Unlock()
	if old != nil {
		old.close(false /* detach */)
	}
	p, err := startProcess(conn, s.cfg)
	if err != nil {
		s.mu.Lock()
		delete(s.starting, id)
		s.mu.Unlock()
		log.Printf("agentprobes: pid %d: %v", conn.PID, err)
		_ = conn.Close()
		return
	}
	s.mu.Lock()
	delete(s.starting, id)
	s.procs[id] = p
	s.queue(&pbgo.ConfigSubscriptionRequest{
		RuntimeId: id, Action: pbgo.ConfigSubscriptionRequest_TRACK,
		Products: pbgo.ConfigSubscriptionProducts_LIVE_DEBUGGING,
	})
	s.mu.Unlock()
	// Probes are removed when the agent stops, not when the process exits.
	detach := false
	select {
	case <-conn.Done():
	case <-ctx.Done():
		detach = true
	}
	s.mu.Lock()
	if s.procs[id] == p {
		delete(s.procs, id)
		s.queue(&pbgo.ConfigSubscriptionRequest{
			RuntimeId: id, Action: pbgo.ConfigSubscriptionRequest_UNTRACK,
		})
	}
	s.mu.Unlock()
	p.close(detach)
}

// session is a handed-off process's session, connected or starting.
type session struct {
	id       string
	pid, uid int
}

// maxSessionsPerUID bounds the sessions of the processes of one user, and
// maxSessions those of all users.
const (
	maxSessionsPerUID = 1024
	maxSessions       = 4096
)

// sessions returns the sessions that are starting, or connected and not
// yet ended. s.mu is held.
func (s *server) sessions() []session {
	var out []session
	for id, p := range s.procs {
		if !isDone(p.conn.Done()) {
			out = append(out, session{id: id, pid: p.conn.PID, uid: p.conn.UID})
		}
	}
	for _, ss := range s.starting {
		out = append(out, ss)
	}
	return out
}

// refusal says why the process of session c may not start it, given the
// sessions live, or returns "". A process has one session at a time, a
// user at most maxSessionsPerUID, and the agent at most maxSessions: any
// local user can connect, with any
// runtime ID, and each session costs the agent a connection, goroutines, a
// Remote Config subscription and, once it has probes, a parse of the
// process's executable. The session that c replaces (its runtime ID) does
// not count.
func refusal(live []session, c session) string {
	n, all := 0, 0
	for _, l := range live {
		if l.id == c.id {
			continue
		}
		if l.pid == c.pid {
			return fmt.Sprintf("it has a session already, with runtime ID %s", l.id)
		}
		all++
		if l.uid == c.uid {
			n++
		}
	}
	if n >= maxSessionsPerUID {
		return fmt.Sprintf("its user (UID %d) has %d sessions already", c.uid, n)
	}
	if all >= maxSessions {
		return fmt.Sprintf("the agent has %d sessions already", all)
	}
	return ""
}

// queue adds a subscription request. s.mu is held.
func (s *server) queue(r *pbgo.ConfigSubscriptionRequest) {
	s.pending = append(s.pending, r)
	select {
	case s.notify <- struct{}{}:
	default:
	}
}

// subscribe keeps the subscription stream up until ctx is done. Each new
// stream tracks every connected process again.
func (s *server) subscribe(ctx context.Context) {
	for ctx.Err() == nil {
		err := s.stream(ctx)
		if ctx.Err() != nil {
			return
		}
		log.Printf("agentprobes: Remote Config subscription: %v", err)
		select {
		case <-ctx.Done():
		case <-time.After(time.Second):
		}
	}
}

func (s *server) stream(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	st, err := s.rc.CreateConfigSubscription(ctx)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.pending = s.pending[:0]
	for id := range s.procs {
		s.queue(&pbgo.ConfigSubscriptionRequest{
			RuntimeId: id, Action: pbgo.ConfigSubscriptionRequest_TRACK,
			Products: pbgo.ConfigSubscriptionProducts_LIVE_DEBUGGING,
		})
	}
	s.mu.Unlock()
	sendErr := make(chan error, 1)
	go func() {
		for {
			s.mu.Lock()
			// A stream that ended leaves the requests to the next one.
			if ctx.Err() != nil {
				s.mu.Unlock()
				return
			}
			reqs := s.pending
			s.pending = nil
			s.mu.Unlock()
			for _, r := range reqs {
				if err := st.Send(r); err != nil {
					sendErr <- err
					return
				}
			}
			select {
			case <-ctx.Done():
				return
			case <-s.notify:
			}
		}
	}()
	for {
		resp, err := st.Recv()
		if err != nil {
			select {
			case serr := <-sendErr:
				return errors.Join(err, serr)
			default:
			}
			return err
		}
		id := resp.GetClient().GetClientTracer().GetRuntimeId()
		s.mu.Lock()
		p := s.procs[id]
		s.mu.Unlock()
		if p != nil {
			p.onConfigs(resp.MatchedConfigs, resp.TargetFiles)
		}
	}
}

// onConfigs takes what the process received when it last polled Remote
// Config: the paths of every configuration that applies to it, and the files
// it did not have yet. It turns them into the probe updates and the symbol
// upload setting.
func (a *process) onConfigs(matched []string, files []*pbgo.File) {
	a.mu.Lock()
	changes := map[string][]byte{}
	matchedSet := map[string]bool{}
	symdbMatched := false
	for _, path := range matched {
		matchedSet[path] = true
		if cp, err := data.ParseConfigPath(path); err == nil &&
			cp.Product == data.ProductLiveDebuggingSymbolDB {
			symdbMatched = true
		}
	}
	symdb := a.symdbEnabled
	for _, f := range files {
		cp, err := data.ParseConfigPath(f.GetPath())
		if err != nil || !matchedSet[f.GetPath()] {
			continue
		}
		switch cp.Product {
		case data.ProductLiveDebugging:
			h := sha256.Sum256(f.GetRaw())
			if a.files[f.GetPath()] != h {
				a.files[f.GetPath()] = h
				changes[f.GetPath()] = f.GetRaw()
			}
		case data.ProductLiveDebuggingSymbolDB:
			var v struct {
				UploadSymbols bool `json:"upload_symbols"`
			}
			symdb = json.Unmarshal(f.GetRaw(), &v) == nil && v.UploadSymbols
		}
	}
	for path := range a.files {
		if !matchedSet[path] {
			delete(a.files, path)
			changes[path] = nil
		}
	}
	if !symdbMatched {
		symdb = false
	}
	symdbChanged := symdb != a.symdbEnabled
	a.symdbEnabled = symdb
	a.mu.Unlock()
	if len(changes) > 0 {
		for path, err := range a.update(changes) {
			log.Printf("agentprobes: pid %d: %s: %v", a.conn.PID, path, err)
		}
	}
	if symdbChanged {
		a.setSymbolUpload(symdb)
	}
}

func isDone(c <-chan struct{}) bool {
	select {
	case <-c:
		return true
	default:
		return false
	}
}
