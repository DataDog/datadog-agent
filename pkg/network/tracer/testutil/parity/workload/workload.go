// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && test

// Package workload generates deterministic network traffic for tracer parity
// tests, and records what it knows it sent so that divergences between tracers
// can be attributed (see parity.Oracle).
//
// Each case uses its own ephemeral ports, so every connection it creates is
// attributable to it. Cases record expectations only for values they know
// exactly (bytes, and UDP datagram counts); everything else is left to the
// tracer-vs-tracer comparison.
package workload

import (
	"errors"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"os"
	"slices"
	"sync"
	"testing"

	"github.com/DataDog/datadog-agent/pkg/network"
	"github.com/DataDog/datadog-agent/pkg/network/tracer/testutil/parity"
)

// Case is a single traffic pattern
type Case struct {
	Name string
	// Run generates the traffic, recording expectations and ports in rec. It
	// must not return until all data has been sent and received, so that the
	// recorded expectations hold when the tracers are read afterwards.
	// Connections meant to be compared while still open must be closed with
	// rec.Defer, not tb.Cleanup: Run is called in a subtest, whose cleanups
	// run before the tracers are read.
	Run func(tb testing.TB, rec *Recorder)
}

// Expectation is what a case knows about one side of a connection, as the
// tracer would report it: Local is the connection's source, Remote its
// destination. Every expectation must be reported by each tracer, even one
// with an empty Want.
type Expectation struct {
	Type          network.ConnectionType
	Local, Remote netip.AddrPort
	Want          parity.Expected
	// Open is true if the connection is still open when the tracers are read,
	// so that it must be reported as active
	Open bool
	// Check, if set, validates every connection reported for this side, for
	// properties the comparison alone can't catch when both tracers are
	// wrong, e.g. that a TLS connection got TLS tags
	Check func(c *network.ConnectionStats) error
}

// Recorder collects the expectations and ports used by cases
type Recorder struct {
	mu           sync.Mutex
	expectations []Expectation
	ports        map[uint16]struct{}
	deferred     []func()
	failures     map[int32]uint64
}

// NewRecorder returns an empty Recorder
func NewRecorder() *Recorder {
	return &Recorder{ports: make(map[uint16]struct{}), failures: make(map[int32]uint64)}
}

// Expect records an expectation and marks its ports as belonging to the workload
func (r *Recorder) Expect(e Expectation) {
	e.Local, e.Remote = unmap(e.Local), unmap(e.Remote)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.expectations = append(r.expectations, e)
	r.ports[e.Local.Port()] = struct{}{}
	r.ports[e.Remote.Port()] = struct{}{}
}

// ExpectPair records both sides of a connection between client and server:
// the client side sends sent and receives recv, and the server side the reverse
func (r *Recorder) ExpectPair(typ network.ConnectionType, client, server netip.AddrPort, sent, recv parity.Expected) {
	r.Expect(Expectation{Type: typ, Local: client, Remote: server, Want: sent})
	r.Expect(Expectation{Type: typ, Local: server, Remote: client, Want: recv})
}

// ExpectOpenPair is ExpectPair for a connection left open until the tracers
// have been read (see Defer)
func (r *Recorder) ExpectOpenPair(typ network.ConnectionType, client, server netip.AddrPort, sent, recv parity.Expected) {
	r.Expect(Expectation{Type: typ, Local: client, Remote: server, Want: sent, Open: true})
	r.Expect(Expectation{Type: typ, Local: server, Remote: client, Want: recv, Open: true})
}

// ExpectFailureTelemetry records that the workload made n TCP connections fail
// with errno, an error the tracers don't attach to connections but count in
// their unsupported-failure telemetry
func (r *Recorder) ExpectFailureTelemetry(errno int32, n uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.failures[errno] += n
}

// FailureTelemetry returns, per errno, the minimum number of failures that
// each tracer's unsupported-failure telemetry must have counted during the
// workload
func (r *Recorder) FailureTelemetry() map[int32]uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return maps.Clone(r.failures)
}

// Defer registers f to run when the test that called Run finishes, i.e. after
// the tracers have been read. Use it to close connections that must be
// compared while open.
func (r *Recorder) Defer(f func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.deferred = append(r.deferred, f)
}

func (r *Recorder) runDeferred() {
	r.mu.Lock()
	fs := r.deferred
	r.deferred = nil
	r.mu.Unlock()
	for i := len(fs) - 1; i >= 0; i-- {
		fs[i]()
	}
}

// UsePorts marks ports as belonging to the workload without recording an
// expectation, e.g. for failed connections whose counters aren't known
func (r *Recorder) UsePorts(ports ...uint16) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, p := range ports {
		r.ports[p] = struct{}{}
	}
}

// Expectations returns the recorded expectations
func (r *Recorder) Expectations() []Expectation {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]Expectation(nil), r.expectations...)
}

// Filter returns a parity.Options.Filter that keeps only connections on ports
// used by the workload, from this process or between loopback addresses
func (r *Recorder) Filter() func(c *network.ConnectionStats) bool {
	pid := uint32(os.Getpid())
	return func(c *network.ConnectionStats) bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		_, s := r.ports[c.SPort]
		_, d := r.ports[c.DPort]
		if c.Pid == pid {
			// a tracer bug can report one of the workload's connections with
			// mangled addresses or a wrong port, so keep this process's
			// flows on any workload port
			return s || d
		}
		// Other flows (no pid, e.g. kernel context, or another one) must be
		// loopback on two workload ports, which every workload connection
		// records. The workload's ports are ephemeral, so another process's
		// flow can share one of them by chance, and change between the two
		// tracers' reads.
		return s && d && c.Source.Addr.Unmap().IsLoopback() && c.Dest.Addr.Unmap().IsLoopback()
	}
}

// Oracle returns a parity.Oracle backed by the recorded expectations
func (r *Recorder) Oracle() parity.Oracle {
	byKey := make(map[expectationKey]parity.Expected)
	for _, e := range r.Expectations() {
		byKey[e.key()] = e.Want
	}
	return func(c *network.ConnectionStats) (parity.Expected, bool) {
		k, ok := connKey(c)
		if !ok {
			return nil, false
		}
		want, ok := byKey[k]
		return want, ok
	}
}

// Unmet describes each expectation that conns doesn't satisfy: no connection
// matches it, an open one is reported only as closed, a counter differs from
// what the workload counted, or its Check fails. A tracer that reported the
// whole workload correctly has none.
func (r *Recorder) Unmet(conns []network.ConnectionStats) []string {
	byKey := make(map[expectationKey][]*network.ConnectionStats)
	for i := range conns {
		if k, ok := connKey(&conns[i]); ok {
			byKey[k] = append(byKey[k], &conns[i])
		}
	}
	var unmet []string
	for _, e := range r.Expectations() {
		matched := byKey[e.key()]
		if len(matched) == 0 {
			unmet = append(unmet, fmt.Sprintf("%s: not reported", e))
			continue
		}
		var active, closed bool
		for _, c := range matched {
			active = active || !c.IsClosed
			closed = closed || c.IsClosed
		}
		if e.Open && !active {
			unmet = append(unmet, fmt.Sprintf("%s: reported only as closed", e))
			continue
		}
		// the workload closed every TCP connection it doesn't keep open, so
		// each must have been reported as closed. UDP has no close.
		if !e.Open && e.Type == network.TCP && !closed {
			unmet = append(unmet, fmt.Sprintf("%s: not reported as closed", e))
			continue
		}
		var errs []error
		// a connection can be reported in several records (e.g. a reused
		// tuple), so check the known counters against their sum
		for _, name := range slices.Sorted(maps.Keys(e.Want)) {
			var got uint64
			for _, c := range matched {
				v, ok := parity.Counter(c, name)
				if !ok {
					errs = append(errs, fmt.Errorf("%s is not a counter", name))
					break
				}
				got += v
			}
			if want := e.Want[name]; got != want {
				errs = append(errs, fmt.Errorf("%s = %d, the workload counted %d", name, got, want))
			}
		}
		if e.Check != nil {
			for _, c := range matched {
				errs = append(errs, e.Check(c))
			}
		}
		if err := errors.Join(errs...); err != nil {
			unmet = append(unmet, fmt.Sprintf("%s: %v", e, err))
		}
	}
	return unmet
}

func (e Expectation) String() string {
	state := ""
	if e.Open {
		state = " (open)"
	}
	return fmt.Sprintf("%s %s -> %s%s", e.Type, e.Local, e.Remote, state)
}

// expectationKey identifies one side of a connection. The family is part of
// it so that an IPv4 flow reported on an IPv6 tuple doesn't match.
type expectationKey struct {
	typ           network.ConnectionType
	family        network.ConnectionFamily
	local, remote netip.AddrPort
}

func (e Expectation) key() expectationKey {
	family := network.AFINET6
	if e.Local.Addr().Is4() {
		family = network.AFINET
	}
	return expectationKey{e.Type, family, e.Local, e.Remote}
}

func connKey(c *network.ConnectionStats) (expectationKey, bool) {
	if !c.Source.Addr.IsValid() || !c.Dest.Addr.IsValid() {
		return expectationKey{}, false
	}
	return expectationKey{
		typ:    c.Type,
		family: c.Family,
		local:  netip.AddrPortFrom(c.Source.Addr.Unmap(), c.SPort),
		remote: netip.AddrPortFrom(c.Dest.Addr.Unmap(), c.DPort),
	}, true
}

// Run runs each case as a subtest and returns the populated Recorder.
// Connections that cases left open with rec.Defer are closed when t finishes.
func Run(t *testing.T, cases []Case) *Recorder {
	rec := NewRecorder()
	t.Cleanup(rec.runDeferred)
	for _, c := range cases {
		t.Run(c.Name, func(t *testing.T) {
			c.Run(t, rec)
		})
	}
	return rec
}

func unmap(ap netip.AddrPort) netip.AddrPort {
	return netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port())
}

func netipAddrPort(ip string, port uint16) netip.AddrPort {
	return netip.AddrPortFrom(netip.MustParseAddr(ip), port)
}

func addrPort(a net.Addr) netip.AddrPort {
	switch v := a.(type) {
	case *net.TCPAddr:
		return unmap(v.AddrPort())
	case *net.UDPAddr:
		return unmap(v.AddrPort())
	default:
		return netip.MustParseAddrPort(a.String())
	}
}
