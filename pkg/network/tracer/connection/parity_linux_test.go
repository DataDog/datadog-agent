// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && bpf

package connection

import (
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	manager "github.com/DataDog/ebpf-manager"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/ebpf/ebpftest"
	"github.com/DataDog/datadog-agent/pkg/network"
	"github.com/DataDog/datadog-agent/pkg/network/config"
	"github.com/DataDog/datadog-agent/pkg/network/tracer/connection/fentry"
	"github.com/DataDog/datadog-agent/pkg/network/tracer/testutil/parity"
	"github.com/DataDog/datadog-agent/pkg/network/tracer/testutil/parity/workload"
)

// parityArm describes one side of a parity comparison
type parityArm struct {
	label string
	// fentry selects the fentry tracer, sk the SK tracer, else the CO-RE kprobe tracer
	fentry bool
	sk     bool
	// socketCounters selects the fentry tracer's TCP socket-counters mode, with
	// the given sent_bytes and recv_bytes semantics ("" = default)
	socketCounters bool
	sentBytes      string
	recvBytes      string
	pid            string
}

func (a parityArm) tracerType() TracerType {
	if a.sk {
		return TracerTypeSK
	}
	if a.fentry {
		return TracerTypeFentry
	}
	return TracerTypeKProbeCORE
}

var (
	kprobeArm = parityArm{label: "kprobe"}
	fentryArm = parityArm{label: "fentry", fentry: true}
)

// socketCountersArm returns the fentry socket-counters arm. PARITY_SC_SENT and
// PARITY_SC_RECV select the byte semantics (default "app"), PARITY_SC_PID the pid
// mode (default "connect").
func socketCountersArm() parityArm {
	a := parityArm{label: "fentry-sc", fentry: true, socketCounters: true, sentBytes: os.Getenv("PARITY_SC_SENT"), recvBytes: os.Getenv("PARITY_SC_RECV"), pid: os.Getenv("PARITY_SC_PID")}
	if a.sentBytes != "" || a.recvBytes != "" || a.pid != "" {
		a.label += "(" + a.sentBytes + "," + a.recvBytes + "," + a.pid + ")"
	}
	return a
}

// parityTracer is a connection tracer plus the closed connections it delivered
type parityTracer struct {
	tr     Tracer
	mu     sync.Mutex
	closed []network.ConnectionStats
}

// newParityConfig returns a CO-RE config for one arm. Each tracer gets its own
// config, since newEbpfTracer mutates the one it is given.
func newParityConfig(arm parityArm) *config.Config {
	cfg := config.New()
	cfg.EnableEbpfless = false
	cfg.EnableSKTracer = arm.sk
	if arm.sk {
		// not supported by the SK tracer
		cfg.ProtocolClassificationEnabled = false
	}
	cfg.EnableFentry = arm.fentry
	cfg.AllowKprobeFallback = false
	cfg.EnableCORE = true
	cfg.EnableCORETracer = true
	cfg.EnableRuntimeCompiler = false
	cfg.AllowRuntimeCompiledFallback = false
	cfg.AllowPrebuiltFallback = false
	// keep the TLS-cert uprobe attacher (shared process monitor) out of the
	// first coexistence run
	cfg.EnableCertCollection = false
	cfg.AttachKprobesWithKprobeEventsABI = false
	cfg.TCPStatsSource = config.TCPStatsSourceSyscallProbes
	if arm.socketCounters {
		cfg.TCPStatsSource = config.TCPStatsSourceSocketCounters
		cfg.TCPSocketCountersSentBytes = arm.sentBytes
		cfg.TCPSocketCountersRecvBytes = arm.recvBytes
		cfg.TCPSocketCountersPid = arm.pid
	}
	return cfg
}

func startParityTracer(t *testing.T, arm parityArm) *parityTracer {
	tr, err := NewTracer(newParityConfig(arm), nil)
	require.NoError(t, err)
	t.Cleanup(tr.Stop)
	// a misconfigured arm would silently load a different tracer
	require.Equal(t, arm.tracerType(), tr.Type(), "unexpected tracer type for %s", arm.label)
	if arm.fentry {
		requireSocketCountersMode(t, tr, arm.socketCounters)
	}

	p := &parityTracer{tr: tr}
	require.NoError(t, tr.Start(func(c *network.ConnectionStats) {
		if c == nil {
			return
		}
		// the struct is pooled; IsClosed is normally set by the outer tracer
		cs := *c
		cs.IsClosed = true
		p.mu.Lock()
		p.closed = append(p.closed, cs)
		p.mu.Unlock()
	}))
	return p
}

// requireSocketCountersMode checks that a fentry tracer loaded the TCP programs
// of the mode it was configured with
func requireSocketCountersMode(t *testing.T, tr Tracer, want bool) {
	et, ok := tr.(*ebpfTracer)
	require.True(t, ok, "not an ebpf tracer")
	require.Equal(t, want, et.socketCountersSync != nil, "socket counters sync iterator attached")
	_, sendLoaded, _ := et.m.Manager.GetProgram(managerID("tcp_sendmsg_exit"))
	require.Equal(t, !want, sendLoaded, "fexit/tcp_sendmsg loaded")
	_, iterLoaded, _ := et.m.Manager.GetProgram(managerID(fentry.SocketCountersSyncIter))
	require.Equal(t, want, iterLoaded, "%s loaded", fentry.SocketCountersSyncIter)
}

// snapshot returns every connection the tracer has reported that passes filter:
// closed connections delivered so far plus currently active ones
func (p *parityTracer) snapshot(t *testing.T, filter func(*network.ConnectionStats) bool) []network.ConnectionStats {
	p.tr.FlushPending()
	buf := network.NewConnectionBuffer(512, 512)
	require.NoError(t, p.tr.GetConnections(buf, filter))

	p.mu.Lock()
	defer p.mu.Unlock()
	conns := slices.DeleteFunc(slices.Clone(p.closed), func(c network.ConnectionStats) bool { return !filter(&c) })
	// a connection that closed after GetConnections read it is in both lists: keep the closed one
	closed := make(map[network.ConnectionTuple]struct{}, len(conns))
	for _, c := range conns {
		closed[c.ConnectionTuple] = struct{}{}
	}
	for _, c := range buf.Connections() {
		if _, ok := closed[c.ConnectionTuple]; !ok {
			conns = append(conns, c)
		}
	}
	return conns
}

// hasAll reports whether every expected connection side appears in conns. It counts distinct sides, so that
// a side reported twice (e.g. under two pids) doesn't stand in for one still missing.
func hasAll(conns []network.ConnectionStats, rec *workload.Recorder) bool {
	type side struct {
		typ           network.ConnectionType
		local, remote netip.AddrPort
	}
	want := make(map[side]struct{})
	for _, e := range rec.Expectations() {
		want[side{e.Type, e.Local, e.Remote}] = struct{}{}
	}
	seen := make(map[side]struct{})
	for i := range conns {
		c := &conns[i]
		k := side{c.Type, netip.AddrPortFrom(c.Source.Addr.Unmap(), c.SPort), netip.AddrPortFrom(c.Dest.Addr.Unmap(), c.DPort)}
		if _, ok := want[k]; ok {
			seen[k] = struct{}{}
		}
	}
	return len(seen) == len(want)
}

// runParity loads two tracers side by side, runs the same workload under both,
// and compares what they report.
//
// Opt-in knobs, for measurements rather than CI:
//   - PARITY_HEAVY=1 appends workload.Heavy();
//   - PARITY_POLL=1 reads both tracers every 200 ms during the workload, like
//     system-probe's periodic reads;
//   - PARITY_SNAP_DIR (+ PARITY_SNAP_LABEL) saves `bpftool prog/link show -j`
//     before and after the workload, and the report.
func runParity(t *testing.T, armA, armB parityArm, extra ...func(*parity.Options)) {
	if !slices.Contains(ebpftest.SupportedBuildModes(), ebpftest.Fentry) {
		t.Skip("fentry not supported on this kernel (set TEST_FENTRY_OVERRIDE=true to force)")
	}
	if (armA.socketCounters || armB.socketCounters) && fentry.SocketCountersSupported() != nil {
		t.Skipf("socket counters not supported on this kernel: %s", fentry.SocketCountersSupported())
	}

	a := startParityTracer(t, armA)
	b := startParityTracer(t, armB)

	cases := append(workload.Default(), workload.Semantics()...)
	if os.Getenv("PARITY_HEAVY") != "" {
		cases = append(cases, workload.Heavy()...)
	}
	paritySnap(t, "before")
	stopPoll := make(chan struct{})
	pollDone := make(chan struct{})
	go func() {
		defer close(pollDone)
		if os.Getenv("PARITY_POLL") == "" {
			return
		}
		tick := time.NewTicker(200 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-stopPoll:
				return
			case <-tick.C:
				for _, p := range []*parityTracer{a, b} {
					buf := network.NewConnectionBuffer(512, 512)
					_ = p.tr.GetConnections(buf, func(*network.ConnectionStats) bool { return true })
				}
			}
		}
	}()
	rec := workload.Run(t, cases)
	close(stopPoll)
	<-pollDone
	paritySnap(t, "after")
	require.False(t, t.Failed(), "workload failed")
	filter := rec.Filter()

	// closed connections arrive asynchronously; wait until both tracers have
	// reported every connection side the workload knows about
	var ca, cb []network.ConnectionStats
	deadline := time.After(30 * time.Second)
	retry := time.NewTicker(200 * time.Millisecond)
	defer retry.Stop()
waitAll:
	for {
		ca, cb = a.snapshot(t, filter), b.snapshot(t, filter)
		if hasAll(ca, rec) && hasAll(cb, rec) {
			break
		}
		select {
		case <-deadline:
			break waitAll
		case <-retry.C:
		}
	}

	// No PacketSlack: packet counts of closed connections must match exactly.
	// That relies on the workload closing sockets with nothing in flight. Two
	// tracers read the socket's segment counters one after the other at
	// tcp_close, so a close that races in-flight segments makes the second one
	// report a few more packets (seen in 3/8 kprobe vs fentry runs before the
	// workload ordered its closes, never when pinned to one CPU).
	opts := parity.Options{
		LabelA:           armA.label,
		LabelB:           armB.label,
		CounterTolerance: 0.01,
		RTTTolerance:     0.5,
		Filter:           filter,
		Oracle:           rec.Oracle(),
	}
	for _, f := range extra {
		f(&opts)
	}
	report := parity.Compare(ca, cb, opts)
	t.Log(report.String())
	if dir := os.Getenv("PARITY_SNAP_DIR"); dir != "" {
		_ = os.WriteFile(filepath.Join(dir, os.Getenv("PARITY_SNAP_LABEL")+".report.txt"), []byte(report.String()), 0o644)
	}
	require.True(t, report.OK(), "%s and %s tracers diverged:\n%s", armA.label, armB.label, report)
}

// paritySnap saves bpftool prog/link state while both tracers are loaded, for
// per-program run and miss diffs
func paritySnap(t *testing.T, phase string) {
	dir := os.Getenv("PARITY_SNAP_DIR")
	if dir == "" {
		return
	}
	base := filepath.Join(dir, os.Getenv("PARITY_SNAP_LABEL")+"."+phase)
	for suffix, args := range map[string][]string{
		"prog.json": {"bpftool", "prog", "show", "-j"},
		"link.json": {"bpftool", "link", "show", "-j"},
	} {
		out, err := exec.Command(args[0], args[1:]...).Output()
		if err != nil {
			t.Logf("snap %v: %v", args, err)
		}
		_ = os.WriteFile(base+"."+suffix, out, 0o644)
	}
}

// TestKprobeFentryParity compares the kprobe and fentry connection tracers
func TestKprobeFentryParity(t *testing.T) {
	runParity(t, kprobeArm, fentryArm)
}

// TestFentrySocketCountersParity compares the fentry tracer's two TCP stats
// sources: syscall probes and socket counters
func TestFentrySocketCountersParity(t *testing.T) {
	runParity(t, fentryArm, socketCountersArm(), func(o *parity.Options) {
		// socket counters sample an active connection's packets and RTT at the poll, the syscall probes
		// at its last send or receive
		o.ActivePacketSlack = 2
		o.ActiveRTTTolerance = 1
	})
}

func managerID(funcName string) manager.ProbeIdentificationPair {
	return manager.ProbeIdentificationPair{EBPFFuncName: funcName, UID: "net"}
}
