// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && bpf

// Package tracerprobes runs Live Debugger probes inside a program that uses
// dd-trace-go, without system-probe. Importing it registers an applier with
// the tracer: when Dynamic Instrumentation is on, the tracer hands it the
// probe configurations it receives through Remote Config, and the applier
// starts the probe runtime in the process, compiles the probes from the
// program's own executable, installs them, decodes the snapshots and uploads
// them, and reports the probes' statuses, through the agent's debugger
// endpoints.
//
// The runtime library is read from the file named by
// DD_LIVE_PROBES_RUNTIME; a tracer would embed it.
package tracerprobes

import (
	"errors"
	"fmt"
	"log"
	"maps"
	"net/url"
	"os"
	"runtime/debug"
	"slices"
	"sync"
	"time"

	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer/liveprobes"

	"github.com/DataDog/datadog-agent/pkg/dyninst/ir"
	"github.com/DataDog/datadog-agent/pkg/dyninst/rcjson"
	"github.com/DataDog/datadog-agent/pkg/dyninst/uploader"
	"github.com/DataDog/datadog-agent/pkg/dyninst/userspacepoc/goload"
	"github.com/DataDog/datadog-agent/pkg/dyninst/userspacepoc/internal/driver"
	"github.com/DataDog/datadog-agent/pkg/dyninst/userspacepoc/internal/proto"
)

// RuntimeEnv names the file holding libdynpoc.so.
const RuntimeEnv = "DD_LIVE_PROBES_RUNTIME"

func init() { liveprobes.Register(&applier{}) }

// Stats are the applier's counters, for tests.
type Stats struct {
	Updates, Installs, Snapshots, DecodeErrors int
	Sites                                      int
	SymbolUploads                              int
	// Abandoned counts the sessions dropped by a runtime reset after a
	// failure.
	Abandoned int
}

var (
	statsMu sync.Mutex
	stats   Stats
)

// CurrentStats returns the applier's counters.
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

type applier struct {
	// mu serializes updates with the poller's use of the session.
	mu     sync.Mutex
	env    liveprobes.Env
	client *proto.Client
	probes map[string]rcjson.Probe // By Remote Config path.
	// target is this process's executable, read at the first install and
	// kept for the life of the process: every update compiles against it.
	target *driver.Target

	ses  *driver.Session
	sink *driver.Sink
	// broken is set when probes may still be installed in a state this
	// applier cannot track: a removal failed, and so did the runtime reset
	// that followed. No probe is installed again.
	broken error
	// emitting has the probes that reported EMITTING.
	emitting map[string]bool

	logsFactory *uploader.LogsUploaderFactory
	logs        *uploader.LogsUploader
	diags       *uploader.DiagnosticsUploader

	stop chan struct{}
	done chan struct{}

	// symdbCancel cancels the symbol upload in progress, if any.
	symdbCancel   func()
	symdbUploaded bool
}

// started is set once the runtime is in the process: it cannot be unloaded,
// so a restarted applier reuses it.
var started bool

func (a *applier) Start(env liveprobes.Env) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !started {
		path := os.Getenv(RuntimeEnv)
		if path == "" {
			return fmt.Errorf("%s is not set", RuntimeEnv)
		}
		image, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if err := goload.Start(image); err != nil {
			return fmt.Errorf("starting the probe runtime: %w", err)
		}
		started = true
	}
	c, err := driver.Open(os.Getpid(), 5*time.Second)
	if err != nil {
		return err
	}
	if env.AgentURL == nil {
		return errors.New("no agent URL")
	}
	opts := []uploader.Option{}
	if env.HTTPClient != nil {
		opts = append(opts, uploader.WithClient(env.HTTPClient))
	}
	logsURL := *env.AgentURL
	logsURL.Path = "/debugger/v2/input"
	diagsURL := *env.AgentURL
	diagsURL.Path = "/debugger/v1/diagnostics"
	a.env, a.client = env, c
	a.probes = map[string]rcjson.Probe{}
	a.emitting = map[string]bool{}
	a.logsFactory = uploader.NewLogsUploaderFactory(&logsURL, opts...)
	a.logs = a.logsFactory.GetUploader(uploader.LogsUploaderMetadata{Tags: tags(env)})
	a.diags = uploader.NewDiagnosticsUploader(&diagsURL, opts...)
	a.stop, a.done = make(chan struct{}), make(chan struct{})
	go a.poll()
	log.Printf("tracerprobes: started for service %q (agent %s)", env.Service,
		redact(env.AgentURL))
	return nil
}

func tags(env liveprobes.Env) string {
	t := "runtime_id:" + env.RuntimeID
	if env.GitCommitSHA != "" {
		t += ",git.commit.sha:" + env.GitCommitSHA
	}
	if env.GitRepositoryURL != "" {
		t += ",git.repository_url:" + env.GitRepositoryURL
	}
	if env.Env != "" {
		t += ",env:" + env.Env
	}
	if env.Version != "" {
		t += ",version:" + env.Version
	}
	return t
}

func redact(u *url.URL) string {
	v := *u
	v.User = nil
	return v.String()
}

func (a *applier) Update(configs map[string][]byte) (errs map[string]error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	defer func() {
		if r := recover(); r != nil {
			err := fmt.Errorf("tracerprobes: panic in update: %v\n%s", r,
				debug.Stack())
			log.Print(err)
			a.abandon(err)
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
	// A configuration that parses is acknowledged, as other tracers do: a
	// probe that cannot be installed reports ERROR through its diagnostics.
	t0 := time.Now()
	issues, err := a.reinstall()
	if err == nil {
		log.Printf("tracerprobes: %d probes installed in %v (%d with issues)",
			len(a.probes), time.Since(t0).Round(time.Millisecond), len(issues))
	} else {
		log.Printf("tracerprobes: installing probes: %v", err)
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
func (a *applier) reinstall() (map[string]error, error) {
	var ts driver.Timings
	t0 := time.Now()
	if a.broken != nil {
		return nil, a.broken
	}
	if a.ses != nil {
		if err := a.ses.Detach(a.handle); err != nil {
			a.abandon(err)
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
		t, err := driver.OpenTarget(os.Getpid())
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
	sink, err := a.target.NewSink(cp.IR, a.env.Service)
	if err != nil {
		return nil, err
	}
	sink.Out = a.snapshot
	ts.Mark("decoder", &t0)
	ses, err := driver.Attach(a.client, cp, driver.Options{FaultLimit: 1})
	if err != nil {
		if ses != nil {
			// Some sites are still patched.
			a.abandon(err)
		}
		return nil, err
	}
	ses.OnDrop = a.handleDrop
	ts = append(ts, ses.Times...)
	log.Printf("tracerprobes: install steps: %v", ts)
	a.ses, a.sink = ses, sink
	bump(func(s *Stats) { s.Installs++; s.Sites = ses.Sites() })
	for _, p := range a.probes {
		if issues[p.GetID()] == nil {
			a.diagnose(p, uploader.StatusInstalled, nil)
		}
	}
	return issues, nil
}

// abandon drops the current session, whose state is unknown after err,
// by resetting the runtime, which restores every patched site. If the reset
// fails too, the applier is broken: probes may stay installed, and no more
// are installed. a.mu is held.
func (a *applier) abandon(err error) {
	a.ses, a.sink = nil, nil
	bump(func(s *Stats) { s.Abandoned++ })
	if _, rerr := driver.Reset(a.client); rerr != nil {
		a.broken = fmt.Errorf("probes could not be removed (%v), and "+
			"resetting the runtime failed: %w", err, rerr)
		log.Printf("tracerprobes: %v", a.broken)
	}
}

// handle decodes a record of the output ring. a.mu is held.
func (a *applier) handle(rec []byte) {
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
func (a *applier) handleDrop(rec []byte) {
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
func (a *applier) snapshot(probeID string, _, snapshot []byte) {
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

func (a *applier) diagnose(p rcjson.Probe, st uploader.Status, err error) {
	d := uploader.Diagnostic{
		RuntimeID:    a.env.RuntimeID,
		ProbeID:      p.GetID(),
		Status:       st,
		ProbeVersion: p.GetVersion(),
	}
	if err != nil {
		d.DiagnosticException = &uploader.DiagnosticException{
			Type: "Error", Message: err.Error(),
		}
	}
	if err := a.diags.Enqueue(uploader.NewDiagnosticMessage(a.env.Service, d)); err != nil {
		log.Printf("tracerprobes: diagnostic for %s: %v", p.GetID(), err)
	}
}

// poll drains the output ring until Stop.
func (a *applier) poll() {
	defer close(a.done)
	for {
		select {
		case <-a.stop:
			return
		default:
		}
		if a.pollOnce() == 0 {
			time.Sleep(time.Millisecond)
		}
	}
}

// pollOnce drains up to a batch of records and returns how many it
// consumed. A panic while decoding abandons the session rather than the
// process.
func (a *applier) pollOnce() (n int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	defer func() {
		if r := recover(); r != nil {
			err := fmt.Errorf("panic while polling: %v\n%s", r, debug.Stack())
			log.Printf("tracerprobes: %v", err)
			a.abandon(err)
			n = 0
		}
	}()
	if a.ses == nil {
		return 0
	}
	n, err := a.ses.Poll(4096, a.handle)
	if err != nil {
		log.Printf("tracerprobes: poll: %v", err)
	}
	return n
}

func (a *applier) Stop() {
	a.mu.Lock()
	if a.stop == nil {
		a.mu.Unlock()
		return
	}
	close(a.stop)
	if a.symdbCancel != nil {
		a.symdbCancel()
		a.symdbCancel = nil
	}
	a.mu.Unlock()
	<-a.done
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.ses != nil {
		if err := a.ses.Detach(a.handle); err != nil {
			log.Printf("tracerprobes: removing probes: %v", err)
			a.abandon(err)
		} else {
			a.sink.Flush()
			a.ses, a.sink = nil, nil
		}
	}
	a.logs.Close()
	a.logsFactory.Stop()
	a.diags.Stop()
	a.stop = nil
	log.Printf("tracerprobes: stopped")
}
