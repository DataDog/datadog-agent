// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && bpf

// Package agentprobes is the agent's half of the userspace Live Debugger
// probes. A process hands its probe runtime to the agent (package handoff);
// for each such process, the agent follows the process's Live Debugger
// configurations in Remote Config (package-level Tracker), compiles the
// probes against the executable the process passed, installs them through
// the runtime's shared memory, decodes the snapshots and uploads them, reports
// the probes' statuses, and uploads the program's symbols when asked to. The
// process itself only loads the runtime.
package agentprobes

import (
	"fmt"
	"log"
	"maps"
	"net/http"
	"net/url"
	"runtime/debug"
	"slices"
	"sync"
	"time"

	"github.com/DataDog/datadog-agent/pkg/dyninst/ir"
	"github.com/DataDog/datadog-agent/pkg/dyninst/rcjson"
	"github.com/DataDog/datadog-agent/pkg/dyninst/uploader"
	"github.com/DataDog/datadog-agent/pkg/dyninst/userspacepoc/handoff"
	"github.com/DataDog/datadog-agent/pkg/dyninst/userspacepoc/internal/driver"
	"github.com/DataDog/datadog-agent/pkg/dyninst/userspacepoc/internal/proto"
)

// Stats are the agent's counters over every process, for tests.
type Stats struct {
	Processes, Updates, Installs, Snapshots, DecodeErrors int
	Sites                                                 int
	SymbolUploads                                         int
	// Abandoned counts the sessions dropped by a runtime reset after a
	// failure.
	Abandoned int
}

var (
	statsMu sync.Mutex
	stats   Stats
)

// CurrentStats returns the counters.
func CurrentStats() Stats {
	statsMu.Lock()
	defer statsMu.Unlock()
	return stats
}

func bump(f func(*Stats)) {
	statsMu.Lock()
	f(&stats)
	statsMu.Unlock()
}

// lease is how long the runtime keeps the probes while the agent sends
// nothing: if the agent hangs, the probes go away by themselves (if it dies,
// they go when its connection ends).
const lease = 2 * time.Second

// Config is where a process's uploads go.
type Config struct {
	// AgentURL serves the debugger intake endpoints: the trace agent's.
	AgentURL   *url.URL
	HTTPClient *http.Client
}

// process is the agent's probes in one process.
type process struct {
	// mu serializes updates with the poller's use of the session.
	mu     sync.Mutex
	conn   *handoff.Conn
	hello  handoff.Hello
	cfg    Config
	client *proto.Client
	probes map[string]rcjson.Probe // By Remote Config path.
	// target is the process's executable, read at the first install and
	// kept for the life of the process: every update compiles against it.
	target *driver.Target

	ses  *driver.Session
	sink *driver.Sink
	// broken is set when probes may still be installed in a state this
	// agent cannot track: a removal failed, and so did the runtime reset
	// that followed. No probe is installed again.
	broken error
	// orphans are the sessions abandoned without a successful reset: their
	// leases still run, so that the runtime removes their probes once this
	// agent stops the pings, or the connection ends.
	orphans []*driver.Session
	// emitting has the probes that reported EMITTING.
	emitting map[string]bool

	logsFactory *uploader.LogsUploaderFactory
	logs        *uploader.LogsUploader
	diags       *uploader.DiagnosticsUploader

	stop chan struct{}
	done chan struct{}

	// files hashes the LIVE_DEBUGGING files in effect, by path.
	files        map[string][32]byte
	symdbEnabled bool
	// symdbCancel cancels the symbol upload in progress, if any.
	symdbCancel   func()
	symdbUploaded bool

	closeOnce sync.Once
}

// startProcess takes over the runtime of the process behind conn and starts
// polling its output. It does not install anything until the first update.
func startProcess(conn *handoff.Conn, cfg Config) (*process, error) {
	c, err := driver.Open(int(conn.Shm.Fd()), conn.Requests())
	if err != nil {
		return nil, err
	}
	opts := []uploader.Option{}
	if cfg.HTTPClient != nil {
		opts = append(opts, uploader.WithClient(cfg.HTTPClient))
	}
	logsURL := *cfg.AgentURL
	logsURL.Path = "/debugger/v2/input"
	diagsURL := *cfg.AgentURL
	diagsURL.Path = "/debugger/v1/diagnostics"
	a := &process{
		conn: conn, hello: conn.Hello, cfg: cfg, client: c,
		probes:   map[string]rcjson.Probe{},
		emitting: map[string]bool{},
		files:    map[string][32]byte{},
		stop:     make(chan struct{}), done: make(chan struct{}),
	}
	a.logsFactory = uploader.NewLogsUploaderFactory(&logsURL, opts...)
	a.logs = a.logsFactory.GetUploader(uploader.LogsUploaderMetadata{Tags: tags(a.hello)})
	a.diags = uploader.NewDiagnosticsUploader(&diagsURL, opts...)
	go a.poll()
	bump(func(s *Stats) { s.Processes++ })
	log.Printf("agentprobes: pid %d (service %q, runtime %s) handed over "+
		"its runtime", conn.PID, a.hello.Service, a.hello.RuntimeID)
	return a, nil
}

func tags(h handoff.Hello) string {
	t := "runtime_id:" + h.RuntimeID
	if h.GitCommitSHA != "" {
		t += ",git.commit.sha:" + h.GitCommitSHA
	}
	if h.GitRepositoryURL != "" {
		t += ",git.repository_url:" + h.GitRepositoryURL
	}
	if h.Env != "" {
		t += ",env:" + h.Env
	}
	if h.AppVersion != "" {
		t += ",version:" + h.AppVersion
	}
	return t
}

// update applies the changed configurations of the LIVE_DEBUGGING product,
// keyed by Remote Config path; nil removes one. It returns an error for each
// configuration that does not parse.
func (a *process) update(configs map[string][]byte) (errs map[string]error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	// A Remote Config response can arrive after the session closed: nothing
	// would poll or remove what it installed.
	select {
	case <-a.stop:
		return nil
	default:
	}
	defer func() {
		if r := recover(); r != nil {
			err := fmt.Errorf("agentprobes: panic in update: %v\n%s", r,
				debug.Stack())
			log.Print(err)
			a.abandon(a.ses, err)
		}
	}()
	bump(func(s *Stats) { s.Updates++ })
	errs = map[string]error{}
	for path, raw := range configs {
		if raw == nil {
			delete(a.probes, path)
			continue
		}
		p, err := rcjson.UnmarshalProbe(raw)
		if err != nil {
			errs[path] = err
			delete(a.probes, path)
			continue
		}
		a.probes[path] = p
		a.diagnose(p, uploader.StatusReceived, nil)
	}
	// A probe that cannot be installed reports ERROR through its
	// diagnostics.
	t0 := time.Now()
	issues, err := a.reinstall()
	if err == nil {
		log.Printf("agentprobes: %d probes installed in %v (%d with issues)",
			len(a.probes), time.Since(t0).Round(time.Millisecond), len(issues))
	} else {
		log.Printf("agentprobes: installing probes: %v", err)
		for _, p := range a.probes {
			a.diagnose(p, uploader.StatusError, err)
		}
	}
	return errs
}

// reinstall removes the installed probes and installs the current set. It
// returns the problems of the probes that could not be installed, by probe
// ID.
//
// The runtime has one program at a time, so every update compiles all the
// probes again.
func (a *process) reinstall() (map[string]error, error) {
	var ts driver.Timings
	t0 := time.Now()
	if a.broken != nil {
		return nil, a.broken
	}
	if a.ses != nil {
		if err := a.ses.Detach(a.handle); err != nil {
			a.abandon(a.ses, err)
			if a.broken != nil {
				return nil, a.broken
			}
		} else {
			a.sink.Flush()
			a.ses, a.sink = nil, nil
		}
		ts.Mark("detach", &t0)
	}
	if len(a.probes) == 0 {
		return nil, nil
	}
	paths := slices.Sorted(maps.Keys(a.probes))
	defs := make([]ir.ProbeDefinition, 0, len(paths))
	for _, path := range paths {
		defs = append(defs, a.probes[path])
	}
	if a.target == nil {
		t, err := driver.OpenTarget(a.conn.ExePath(), a.client.S.ExeBias)
		if err != nil {
			return nil, err
		}
		a.target = t
		ts = append(ts, t.Times...)
		t0 = time.Now()
	}
	cp, err := a.target.Compile(defs)
	if err != nil {
		return nil, err
	}
	ts = append(ts, cp.Times...)
	t0 = time.Now()
	issues := map[string]error{}
	for _, is := range cp.IR.Issues {
		id := is.ProbeDefinition.GetID()
		issues[id] = fmt.Errorf("%v: %s", is.Issue.Kind, is.Issue.Message)
		for _, p := range a.probes {
			if p.GetID() == id {
				a.diagnose(p, uploader.StatusError, issues[id])
			}
		}
	}
	if len(issues) == len(a.probes) {
		return issues, nil
	}
	sink, err := a.target.NewSink(cp.IR, a.hello.Service)
	if err != nil {
		return nil, err
	}
	sink.Out = a.snapshot
	ts.Mark("decoder", &t0)
	ses, err := driver.Attach(a.client, cp, driver.Options{
		FaultLimit: 1, Lease: lease,
	})
	if err != nil {
		if ses != nil {
			// Some sites are still patched.
			a.abandon(ses, err)
		}
		return nil, err
	}
	ses.OnDrop = a.handleDrop
	ts = append(ts, ses.Times...)
	log.Printf("agentprobes: install steps: %v", ts)
	a.ses, a.sink = ses, sink
	bump(func(s *Stats) { s.Installs++; s.Sites = ses.Sites() })
	for _, p := range a.probes {
		if issues[p.GetID()] == nil {
			a.diagnose(p, uploader.StatusInstalled, nil)
		}
	}
	return issues, nil
}

// abandon drops ses, whose state is unknown after err, by resetting the
// runtime, which restores every patched site. ses may be nil: a panic can
// come before or between sessions. If the reset fails too, the process is
// broken: probes may stay installed, and no more are installed. a.mu is
// held.
func (a *process) abandon(ses *driver.Session, err error) {
	a.ses, a.sink = nil, nil
	bump(func(s *Stats) { s.Abandoned++ })
	reset := func() (int, error) { return driver.Reset(a.client) }
	if ses != nil {
		reset = ses.Abandon
	}
	if _, rerr := reset(); rerr != nil {
		a.broken = fmt.Errorf("probes could not be removed (%v), and "+
			"resetting the runtime failed: %w", err, rerr)
		log.Printf("agentprobes: %v", a.broken)
		if ses != nil {
			a.orphans = append(a.orphans, ses)
		}
	}
}

// handle decodes a record of the output ring. a.mu is held.
func (a *process) handle(rec []byte) {
	if a.sink == nil {
		return
	}
	before := a.sink.DecodeErrs
	a.sink.Handle(rec)
	if a.sink.DecodeErrs != before {
		bump(func(s *Stats) { s.DecodeErrors++ })
	}
}

// handleDrop takes a record of the drop notification ring. a.mu is held.
func (a *process) handleDrop(rec []byte) {
	if a.sink == nil {
		return
	}
	before := a.sink.DecodeErrs
	a.sink.HandleDrop(rec)
	if a.sink.DecodeErrs != before {
		bump(func(s *Stats) { s.DecodeErrors++ })
	}
}

// snapshot uploads a decoded snapshot. a.mu is held.
func (a *process) snapshot(probeID string, _, snapshot []byte) {
	a.logs.Enqueue(append([]byte(nil), snapshot...))
	bump(func(s *Stats) { s.Snapshots++ })
	if a.emitting[probeID] {
		return
	}
	a.emitting[probeID] = true
	for _, p := range a.probes {
		if p.GetID() == probeID {
			a.diagnose(p, uploader.StatusEmitting, nil)
		}
	}
}

func (a *process) diagnose(p rcjson.Probe, st uploader.Status, err error) {
	d := uploader.Diagnostic{
		RuntimeID:    a.hello.RuntimeID,
		ProbeID:      p.GetID(),
		Status:       st,
		ProbeVersion: p.GetVersion(),
	}
	if err != nil {
		d.DiagnosticException = &uploader.DiagnosticException{
			Type: "Error", Message: err.Error(),
		}
	}
	if err := a.diags.Enqueue(uploader.NewDiagnosticMessage(a.hello.Service, d)); err != nil {
		log.Printf("agentprobes: diagnostic for %s: %v", p.GetID(), err)
	}
}

// maxPollIdle is the longest that poll waits between looks at an empty ring:
// it takes 500MB/s of events to fill the 8MiB output ring in that time.
const maxPollIdle = 16 * time.Millisecond

// poll drains the output ring until Stop. While the ring stays empty, it
// looks at it less and less often, from every millisecond up to every
// maxPollIdle, so that an idle process costs the agent few wakeups.
func (a *process) poll() {
	defer close(a.done)
	idle := time.Millisecond
	t := time.NewTimer(idle)
	defer t.Stop()
	for {
		select {
		case <-a.stop:
			return
		default:
		}
		if a.pollOnce() > 0 {
			idle = time.Millisecond
			continue
		}
		t.Reset(idle)
		select {
		case <-a.stop:
			return
		case <-t.C:
		}
		idle = min(2*idle, maxPollIdle)
	}
}

// pollOnce drains up to a batch of records and returns how many it
// consumed. A panic while decoding abandons the session rather than the
// process.
func (a *process) pollOnce() (n int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	defer func() {
		if r := recover(); r != nil {
			err := fmt.Errorf("panic while polling: %v\n%s", r, debug.Stack())
			log.Printf("agentprobes: %v", err)
			a.abandon(a.ses, err)
			n = 0
		}
	}()
	if a.ses == nil {
		return 0
	}
	n, err := a.ses.Poll(4096, a.handle)
	if err != nil {
		// Poll fails only when a patch could not be changed, after which
		// the session's patches are unknown.
		log.Printf("agentprobes: poll: %v", err)
		a.abandon(a.ses, err)
	}
	return n
}

// close stops the uploads and, with detach, removes the probes. Without
// detach, it only closes the connection, and the runtime removes the probes
// when it sees the connection end: for a process that exited, where nothing
// would execute the removal, or one that connected again. Only the first
// call does anything.
func (a *process) close(detach bool) {
	a.closeOnce.Do(func() { a.doClose(detach) })
}

func (a *process) doClose(detach bool) {
	a.mu.Lock()
	close(a.stop)
	if a.symdbCancel != nil {
		a.symdbCancel()
		a.symdbCancel = nil
	}
	a.mu.Unlock()
	<-a.done
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.ses != nil && !detach {
		// The runtime removes the probes when the connection closes.
		a.ses.EndHeartbeat()
		a.sink.Flush()
		a.ses, a.sink = nil, nil
	}
	if a.ses != nil {
		if err := a.ses.Detach(a.handle); err != nil {
			log.Printf("agentprobes: removing probes: %v", err)
			a.abandon(a.ses, err)
		} else {
			a.sink.Flush()
			a.ses, a.sink = nil, nil
		}
	}
	for _, ses := range a.orphans {
		ses.EndHeartbeat()
	}
	a.orphans = nil
	// Nothing uses the client or the target any more: the poller has
	// exited, the leases' goroutines too, and update returns once stop is
	// closed.
	if a.target != nil {
		if err := a.target.Close(); err != nil {
			log.Printf("agentprobes: closing the executable: %v", err)
		}
		a.target = nil
	}
	if err := a.client.Close(); err != nil {
		log.Printf("agentprobes: closing the connection: %v", err)
	}
	a.logs.Close()
	a.logsFactory.Stop()
	a.diags.Stop()
	_ = a.conn.Close()
	log.Printf("agentprobes: pid %d: stopped", a.conn.PID)
}
