// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && bpf

// Command fakeagent stands in for the Datadog agent in front of a program
// whose tracer hands its probe runtime to the agent (tracerprobes): it serves
// the probes through Remote Config, phase by phase, runs them as the agent
// would (agentprobes, on the probes socket, following the tracer's Remote
// Config subscription), and checks the snapshots and probe statuses that
// reach its intake.
package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"mime/multipart"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/DataDog/datadog-agent/pkg/dyninst/dyninsttest"
	"github.com/DataDog/datadog-agent/pkg/proto/pbgo/core"
)

var (
	addr   = flag.String("addr", "127.0.0.1:8126", "address to listen on")
	phases = flag.String("phases", "", "semicolon-separated phases, each "+
		"duration=probes, the probes comma-separated as function or "+
		"function@file:line; an empty list removes every probe, and a probe "+
		"prefixed with ! must fail to install")
	rate = flag.Float64("rate", 100, "snapshots per second per probe")
	out  = flag.String("out", "", "file to write the snapshots to, one per line")
	wait = flag.Duration("wait", 2*time.Second, "how long to keep taking "+
		"uploads after the last phase")
	done = flag.String("done", "", "file to create after the last phase, "+
		"for the target to stop")
	applyTimeout = flag.Duration("apply-timeout", 30*time.Second, "how long "+
		"the agent may take to install a phase's probes")
	probesSocket = flag.String("probes-socket", "", "Unix socket the "+
		"tracer hands its runtime to")
)

type phase struct {
	d     time.Duration
	specs []string
}

// state is what the tracer uploaded.
type state struct {
	mu sync.Mutex
	// phase is the current phase's index.
	phase     int
	snapshots map[int]map[string]int // Phase → probe ID → count.
	bad       int
	statuses  map[string][]string // Probe ID → statuses in order.
	rcPolls   int
	// applied is the last apply state the tracer reported for each config
	// ID through Remote Config.
	applied map[string]string
	outFile *os.File
}

// settled reports whether a probe status is final for an install: the probe
// is installed, or failed to be.
func settled(s string) bool {
	return s == "INSTALLED" || s == "EMITTING" || strings.HasPrefix(s, "ERROR")
}

// waitInstalled waits until the agent reports each probe of the phase as
// installed or failed: with a status after mark (the statuses each probe had
// reported when the phase began), or, for a probe the previous phase had
// too, with its last status, since an unchanged probe need not report
// again. It returns how long that took, or false on timeout.
func (st *state) waitInstalled(ids []string, carried map[string]bool,
	mark map[string]int, timeout time.Duration) (time.Duration, bool) {
	start := time.Now()
	for time.Since(start) < timeout {
		st.mu.Lock()
		ok := true
		for _, id := range ids {
			ss := st.statuses[id]
			switch {
			case carried[id]:
				ok = ok && len(ss) > 0 && settled(ss[len(ss)-1])
			default:
				ok = ok && slices.ContainsFunc(ss[mark[id]:], settled)
			}
		}
		st.mu.Unlock()
		if ok {
			return time.Since(start), true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return time.Since(start), false
}

var applyStates = map[uint64]string{0: "unknown", 1: "unacknowledged",
	2: "acknowledged", 3: "error"}

// recordApplied reads the apply states in a Remote Config request.
func (st *state) recordApplied(body []byte) {
	var req core.ClientGetConfigsRequest
	if json.Unmarshal(body, &req) != nil || req.Client == nil || req.Client.State == nil {
		return
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	for _, cs := range req.Client.State.ConfigStates {
		if cs.Product != "LIVE_DEBUGGING" {
			continue
		}
		v := applyStates[cs.ApplyState]
		if cs.ApplyError != "" {
			v += " (" + cs.ApplyError + ")"
		}
		st.applied[cs.Id] = v
	}
}

func probeID(spec string) string {
	r := strings.NewReplacer(".", "-", "@", "-", ":", "-", "/", "-", "!", "")
	return "p-" + r.Replace(spec)
}

// mustFail reports whether a spec is of a probe that must fail to install.
func mustFail(spec string) bool { return strings.HasPrefix(spec, "!") }

func probeJSON(spec string) []byte {
	spec = strings.TrimPrefix(spec, "!")
	where := map[string]any{"methodName": spec}
	if fn, loc, ok := strings.Cut(spec, "@"); ok {
		file, line, _ := strings.Cut(loc, ":")
		where = map[string]any{"methodName": fn, "sourceFile": file, "lines": []string{line}}
	}
	b, err := json.Marshal(map[string]any{
		"id":              probeID(spec),
		"version":         1,
		"type":            "LOG_PROBE",
		"where":           where,
		"captureSnapshot": true,
		"sampling":        map[string]any{"snapshotsPerSecond": *rate},
		"template":        "hit " + spec,
		"segments":        []any{map[string]any{"str": "hit " + spec}},
	})
	if err != nil {
		log.Fatal(err)
	}
	return b
}

func rcEntries(specs []string) map[string][]byte {
	m := map[string][]byte{}
	for _, s := range specs {
		b := probeJSON(s)
		h := sha256.Sum256(b)
		m[fmt.Sprintf("datadog/2/LIVE_DEBUGGING/%s/%s", probeID(s), hex.EncodeToString(h[:]))] = b
	}
	return m
}

func (st *state) snapshotsHandler(w http.ResponseWriter, r *http.Request) {
	var batch []json.RawMessage
	if err := json.NewDecoder(r.Body).Decode(&batch); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	for _, raw := range batch {
		var s struct {
			Debugger struct {
				Snapshot struct {
					Probe struct {
						ID string `json:"id"`
					} `json:"probe"`
					Captures json.RawMessage `json:"captures"`
					Stack    []any           `json:"stack"`
				} `json:"snapshot"`
			} `json:"debugger"`
			Service string `json:"service"`
		}
		if err := json.Unmarshal(raw, &s); err != nil ||
			s.Debugger.Snapshot.Probe.ID == "" || len(s.Debugger.Snapshot.Captures) == 0 {
			st.bad++
			continue
		}
		id := s.Debugger.Snapshot.Probe.ID
		if st.snapshots[st.phase] == nil {
			st.snapshots[st.phase] = map[string]int{}
		}
		st.snapshots[st.phase][id]++
		if st.outFile != nil {
			_, _ = st.outFile.Write(append(raw, '\n'))
		}
	}
}

func (st *state) diagnosticsHandler(w http.ResponseWriter, r *http.Request) {
	mr, err := r.MultipartReader()
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	for {
		p, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		st.diagnosticsPart(p)
	}
}

func (st *state) diagnosticsPart(p *multipart.Part) {
	var msgs []struct {
		Debugger struct {
			Diagnostics struct {
				ProbeID   string `json:"probeId"`
				Status    string `json:"status"`
				Exception *struct {
					Message string `json:"message"`
				} `json:"exception"`
			} `json:"diagnostics"`
		} `json:"debugger"`
	}
	if err := json.NewDecoder(p).Decode(&msgs); err != nil {
		log.Printf("diagnostics: %v", err)
		return
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	for _, m := range msgs {
		d := m.Debugger.Diagnostics
		s := d.Status
		if d.Exception != nil {
			s += " (" + d.Exception.Message + ")"
		}
		st.statuses[d.ProbeID] = append(st.statuses[d.ProbeID], s)
	}
}

func main() {
	flag.Parse()
	var ps []phase
	for _, p := range strings.Split(*phases, ";") {
		ds, list, ok := strings.Cut(p, "=")
		if !ok {
			log.Fatalf("phase %q is not duration=probes", p)
		}
		d, err := time.ParseDuration(ds)
		if err != nil {
			log.Fatal(err)
		}
		var specs []string
		if list != "" {
			specs = strings.Split(list, ",")
		}
		ps = append(ps, phase{d, specs})
	}
	st := &state{snapshots: map[int]map[string]int{},
		statuses: map[string][]string{}, applied: map[string]string{}}
	if *out != "" {
		f, err := os.Create(*out)
		if err != nil {
			log.Fatal(err)
		}
		defer f.Close()
		st.outFile = f
	}
	rc := dyninsttest.NewMockAgentRCServer()
	mux := http.NewServeMux()
	mux.HandleFunc("/info", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"version": "7.99.0-fake",
			"endpoints": []string{"/v0.4/traces", "/v0.6/stats", "/v0.7/config",
				"/debugger/v1/input", "/debugger/v1/diagnostics",
				"/debugger/v2/input", "/telemetry/proxy/"},
			"client_drop_p0s": true,
		})
	})
	mux.HandleFunc("/v0.7/config", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		st.recordApplied(body)
		st.mu.Lock()
		st.rcPolls++
		st.mu.Unlock()
		r.Body = io.NopCloser(bytes.NewReader(body))
		rc.ServeHTTP(w, r)
	})
	mux.HandleFunc("/debugger/v2/input", st.snapshotsHandler)
	mux.HandleFunc("/debugger/v1/diagnostics", st.diagnosticsHandler)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusOK)
	})
	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		log.Fatal(err)
	}
	go func() { _ = http.Serve(ln, mux) }()
	fmt.Printf("fake agent on %s\n", ln.Addr())

	if *probesSocket != "" {
		if err := serveProbes(rc, *probesSocket, ln.Addr().String()); err != nil {
			log.Fatal(err)
		}
	}

	// A phase lasts p.d from when the agent has installed it, so that how
	// long installing takes does not change what the phase checks.
	fail := false
	for i, p := range ps {
		ids := make([]string, len(p.specs))
		carried, mark := map[string]bool{}, map[string]int{}
		st.mu.Lock()
		st.phase = i
		for j, s := range p.specs {
			ids[j] = probeID(s)
			carried[ids[j]] = i > 0 && slices.Contains(ps[i-1].specs, s)
			mark[ids[j]] = len(st.statuses[ids[j]])
		}
		st.mu.Unlock()
		rc.UpdateRemoteConfig(rcEntries(p.specs))
		took, ok := st.waitInstalled(ids, carried, mark, *applyTimeout)
		if !ok {
			fmt.Printf("  FAIL: phase %d not installed after %v\n", i, took.Round(time.Millisecond))
			fail = true
		}
		fmt.Printf("phase %d: %d probes %v, installed in %v, for %v\n", i, len(p.specs),
			p.specs, took.Round(time.Millisecond), p.d)
		time.Sleep(p.d)
	}
	st.mu.Lock()
	st.phase = len(ps)
	st.mu.Unlock()
	if *done != "" {
		if err := os.WriteFile(*done, nil, 0o644); err != nil {
			log.Fatal(err)
		}
	}
	time.Sleep(*wait)

	st.mu.Lock()
	defer st.mu.Unlock()
	fmt.Printf("remote config polls %d, malformed snapshots %d\n", st.rcPolls, st.bad)
	for i, p := range ps {
		want := map[string]bool{}
		for _, s := range p.specs {
			if !mustFail(s) {
				want[probeID(s)] = true
			}
		}
		got := st.snapshots[i]
		fmt.Printf("phase %d snapshots: %v\n", i, got)
		for id := range want {
			if got[id] == 0 {
				fmt.Printf("  FAIL: no snapshot from %s\n", id)
				fail = true
			}
		}
		// A removed probe's last snapshots can arrive in the next phase's
		// first second: the tracer gets an update on its next poll, which
		// the agent then sees, and the agent uploads in batches.
		for id, n := range got {
			if !want[id] && (i == 0 || !slices.Contains(ps[i-1].specs, specOf(ps, id))) {
				fmt.Printf("  FAIL: %d snapshots from %s, not in this phase\n", n, id)
				fail = true
			}
		}
	}
	if n := st.snapshots[len(ps)]; len(n) > 0 {
		fmt.Printf("after the last phase: %v\n", n)
	}
	ids := make([]string, 0, len(st.statuses))
	for id := range st.statuses {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	failing := map[string]bool{}
	for _, p := range ps {
		for _, s := range p.specs {
			if mustFail(s) {
				failing[probeID(s)] = true
			}
		}
	}
	for _, id := range ids {
		ss := st.statuses[id]
		fmt.Printf("statuses %s: %s\n", id, compact(ss))
		emitting := slices.Contains(ss, "EMITTING")
		errored := slices.ContainsFunc(ss, func(s string) bool { return strings.HasPrefix(s, "ERROR") })
		switch {
		case failing[id] && (emitting || !errored):
			fmt.Printf("  FAIL: %s should have reported ERROR and nothing else\n", id)
			fail = true
		case !failing[id] && (!emitting || errored):
			fmt.Printf("  FAIL: %s should have reported EMITTING and no ERROR\n", id)
			fail = true
		}
	}
	// The last apply state of each config the tracer still had.
	appliedIDs := make([]string, 0, len(st.applied))
	for id := range st.applied {
		appliedIDs = append(appliedIDs, id)
	}
	slices.Sort(appliedIDs)
	for _, id := range appliedIDs {
		fmt.Printf("remote config apply state %s: %s\n", id, st.applied[id])
		// The tracer acknowledges every configuration: the agent reports a
		// probe's failure through its diagnostics.
		if !strings.HasPrefix(st.applied[id], "acknowledged") {
			fmt.Printf("  FAIL: unexpected apply state for %s\n", id)
			fail = true
		}
	}
	if len(appliedIDs) == 0 {
		fmt.Println("  FAIL: the tracer reported no apply states")
		fail = true
	}
	if st.bad > 0 {
		fail = true
	}
	if fail {
		fmt.Println("fake agent FAIL")
		os.Exit(1)
	}
	fmt.Println("fake agent OK")
}

// specOf finds the spec of a probe ID in any phase.
func specOf(ps []phase, id string) string {
	for _, p := range ps {
		for _, s := range p.specs {
			if probeID(s) == id {
				return s
			}
		}
	}
	return ""
}

// compact collapses runs of the same status: "INSTALLED x3".
func compact(ss []string) string {
	var b strings.Builder
	for i := 0; i < len(ss); {
		j := i
		for j < len(ss) && ss[j] == ss[i] {
			j++
		}
		if b.Len() > 0 {
			b.WriteString(", ")
		}
		b.WriteString(ss[i])
		if j-i > 1 {
			fmt.Fprintf(&b, " x%d", j-i)
		}
		i = j
	}
	return b.String()
}
