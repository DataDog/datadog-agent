// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && bpf

package connection

import (
	"bytes"
	"context"
	"flag"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/ebpf/ebpftest"
	"github.com/DataDog/datadog-agent/pkg/network"
	"github.com/DataDog/datadog-agent/pkg/network/config"
	"github.com/DataDog/datadog-agent/pkg/network/tracer/testutil/parity"
	"github.com/DataDog/datadog-agent/pkg/network/tracer/testutil/parity/workload"
)

// parityTracer is a connection tracer plus the closed connections it delivered
type parityTracer struct {
	tr     Tracer
	mu     sync.Mutex
	closed []network.ConnectionStats
}

// newParityConfig returns a config selecting the fentry tracer, or the kprobe
// tracer in the given build mode. Each tracer gets its own config, since
// newEbpfTracer mutates the one it is given.
func newParityConfig(fentry bool, mode ebpftest.BuildMode) *config.Config {
	cfg := config.New()
	cfg.EnableEbpfless = false
	cfg.EnableSKTracer = false
	cfg.EnableFentry = fentry
	cfg.EnableCORE = fentry || mode == ebpftest.CORE
	cfg.EnableCORETracer = cfg.EnableCORE
	cfg.EnableRuntimeCompiler = !fentry && mode == ebpftest.RuntimeCompiled
	cfg.AllowRuntimeCompiledFallback = false
	cfg.AllowPrebuiltFallback = false
	// TLS certificate collection attaches uprobes to OpenSSL, which no
	// workload case links, through a process monitor both tracers would share
	cfg.EnableCertCollection = false
	cfg.AttachKprobesWithKprobeEventsABI = false
	// fail with the fentry load error rather than load a second kprobe tracer
	cfg.AllowKprobeFallback = false
	return cfg
}

func startParityTracer(t *testing.T, fentry bool, mode ebpftest.BuildMode, want TracerType) *parityTracer {
	tr, err := NewTracer(newParityConfig(fentry, mode), nil)
	require.NoError(t, err)
	t.Cleanup(tr.Stop)
	// a misconfigured arm would silently load a different tracer
	require.Equal(t, want, tr.Type(), "unexpected tracer type")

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

// snapshot returns every connection the tracer has reported that passes filter:
// closed connections delivered so far plus currently active ones
func (p *parityTracer) snapshot(filter func(*network.ConnectionStats) bool) ([]network.ConnectionStats, error) {
	p.tr.FlushPending()
	buf := network.NewConnectionBuffer(512, 512)
	if err := p.tr.GetConnections(buf, filter); err != nil {
		return nil, err
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	conns := slices.DeleteFunc(slices.Clone(p.closed), func(c network.ConnectionStats) bool { return !filter(&c) })
	return append(conns, buf.Connections()...), nil
}

// failureTelemetry returns the tracer's running count of TCP failures it
// doesn't attach to connections, per errno
func (p *parityTracer) failureTelemetry(t *testing.T) map[int32]uint64 {
	et, ok := p.tr.(*ebpfTracer)
	require.True(t, ok, "not an eBPF tracer: %T", p.tr)
	return et.getTCPFailureTelemetry()
}

// delta returns after - before for every key of after
func delta(before, after map[int32]uint64) map[int32]uint64 {
	d := make(map[int32]uint64, len(after))
	for k, v := range after {
		if v > before[k] {
			d[k] = v - before[k]
		}
	}
	return d
}

// childTimeoutMargin is how much sooner than the parent test the child
// process must finish
const childTimeoutMargin = 30 * time.Second

// parityChildEnv marks a copy of the test binary started by
// TestKprobeFentryParity to run one comparison arm
const parityChildEnv = "DD_TEST_KPROBE_FENTRY_PARITY_CHILD"

// TestKprobeFentryParity loads a kprobe connection tracer and the fentry one
// side by side, runs the same workload under both, and compares what they
// report. It runs once per kprobe build mode that ships: CO-RE and runtime
// compiled.
//
// Each arm runs in a fresh copy of the test binary. The eBPF errors telemetry
// is a process-wide registry keyed by module name, and both tracers register as
// "network", so they can only load side by side in a process where nothing has
// turned that telemetry on. Other tests in this package turn it on, as
// system-probe does, and it can't be turned off again.
func TestKprobeFentryParity(t *testing.T) {
	modes := ebpftest.SupportedBuildModes()
	if !slices.Contains(modes, ebpftest.Fentry) {
		t.Skip("fentry not supported on this kernel (set TEST_FENTRY_OVERRIDE=true to force)")
	}
	for _, arm := range []struct {
		name string
		mode ebpftest.BuildMode
		typ  TracerType
	}{
		{"kprobe_core", ebpftest.CORE, TracerTypeKProbeCORE},
		{"kprobe_runtime_compiled", ebpftest.RuntimeCompiled, TracerTypeKProbeRuntimeCompiled},
	} {
		t.Run(arm.name, func(t *testing.T) {
			if !slices.Contains(modes, arm.mode) {
				t.Skipf("%s not supported on this kernel", arm.mode)
			}
			if os.Getenv(parityChildEnv) != "" {
				testKprobeFentryParity(t, arm.mode, arm.typ)
				return
			}
			runInChildProcess(t)
		})
	}
}

// runInChildProcess runs the calling test, and only it, in a new copy of the
// test binary, and reports the result as its own. The child's output is
// logged rather than streamed, so that its test events aren't parsed as the
// parent's.
func runInChildProcess(t *testing.T) {
	parts := strings.Split(t.Name(), "/")
	for i, p := range parts {
		parts[i] = "^" + regexp.QuoteMeta(p) + "$"
	}
	args := []string{"-test.run=" + strings.Join(parts, "/"), "-test.v", "-test.count=1"}
	// the workload cases exist only in the child, so pass on the flags that
	// select or stop them, e.g. a skip of one case on one kernel
	for _, name := range []string{"test.skip", "test.short", "test.failfast"} {
		if f := flag.Lookup(name); f != nil && f.Value.String() != f.DefValue {
			args = append(args, "-"+name+"="+f.Value.String())
		}
	}

	// Bound the child by the parent's deadline, with a margin to log its
	// output, so that a hung child fails this test with whatever it printed
	// instead of the parent's timeout killing the package and orphaning a
	// child with two tracers loaded
	ctx := context.Background()
	if deadline, ok := t.Deadline(); ok {
		timeout := time.Until(deadline) - childTimeoutMargin
		if timeout <= 0 {
			t.Fatal("not enough time left to run the child process")
		}
		args = append(args, "-test.timeout="+timeout.String())
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout+childTimeoutMargin/2)
		defer cancel()
	}
	cmd := exec.CommandContext(ctx, os.Args[0], args...)
	cmd.Env = append(os.Environ(), parityChildEnv+"=1")
	// also kill the child if this process dies
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	cmd.WaitDelay = 5 * time.Second
	out, err := cmd.CombinedOutput()
	t.Logf("child process output:\n%s", out)
	switch {
	case err != nil:
		t.Fatalf("child process failed: %v", err)
	case bytes.Contains(out, []byte("--- SKIP: "+t.Name()+" ")):
		t.Skip("skipped in the child process")
	case !bytes.Contains(out, []byte("--- PASS: "+t.Name()+" ")):
		t.Fatal("child process didn't run the test")
	}
}

func testKprobeFentryParity(t *testing.T, mode ebpftest.BuildMode, typ TracerType) {
	kprobe := startParityTracer(t, false, mode, typ)
	fentry := startParityTracer(t, true, mode, TracerTypeFentry)
	kprobeFailures, fentryFailures := kprobe.failureTelemetry(t), fentry.failureTelemetry(t)

	rec := workload.Run(t, workload.Default())
	require.False(t, t.Failed(), "workload failed")
	// skipped cases don't fail the test, so make sure something ran
	require.NotEmpty(t, rec.Expectations(), "every workload case was skipped")
	filter := rec.Filter()

	// closed connections arrive asynchronously; wait until both tracers have
	// reported every connection side the workload knows about
	snapshots := func() (a, b []network.ConnectionStats, err error) {
		if a, err = kprobe.snapshot(filter); err != nil {
			return nil, nil, err
		}
		b, err = fentry.snapshot(filter)
		return a, b, err
	}
	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		a, b, err := snapshots()
		if !assert.NoError(c, err) {
			return
		}
		assert.Empty(c, rec.Unmet(a))
		assert.Empty(c, rec.Unmet(b))
	}, 10*time.Second, 200*time.Millisecond, "the tracers didn't report the whole workload in time")
	a, b, err := snapshots()
	require.NoError(t, err)
	unmetA, unmetB := rec.Unmet(a), rec.Unmet(b)
	if len(unmetA)+len(unmetB) > 0 {
		for _, c := range a {
			t.Logf("kprobe record: %s closed=%v pid=%d netns=%d %+v", c.ConnectionTuple, c.IsClosed, c.Pid, c.NetNS, c.Monotonic)
		}
		for _, c := range b {
			t.Logf("fentry record: %s closed=%v pid=%d netns=%d %+v", c.ConnectionTuple, c.IsClosed, c.Pid, c.NetNS, c.Monotonic)
		}
	}

	// No PacketSlack: packet counts of closed connections must match exactly.
	// That relies on the workload closing sockets with nothing in flight. The
	// kprobe handler and the fentry trampoline read the socket's segment
	// counters one after the other at tcp_close, so a close that races in-flight
	// segments makes fentry report a few more packets (seen in 3/8 runs before
	// the workload ordered its closes, never when pinned to one CPU).
	report := parity.Compare(a, b, parity.Options{
		LabelA:           "kprobe",
		LabelB:           "fentry",
		CounterTolerance: 0.01,
		RTTTolerance:     0.5,
		Filter:           filter,
		Oracle:           rec.Oracle(),
	})
	t.Log(report.String())
	require.Positive(t, report.Matched, "neither tracer reported any workload connection")
	// a connection both tracers missed, or got wrong the same way, is no
	// divergence, so check each tracer against the workload too
	assert.Empty(t, unmetA, "kprobe tracer didn't report the workload correctly")
	assert.Empty(t, unmetB, "fentry tracer didn't report the workload correctly")
	assert.True(t, report.OK(), "kprobe and fentry tracers diverged:\n%s", report)

	// failures the tracers don't attach to connections (e.g. EPIPE) are only
	// counted, system-wide, so check that each tracer counted at least the ones
	// the workload caused. The counts aren't compared between the tracers:
	// they are read one after the other, and the kprobe tracer starts counting
	// before the fentry one has loaded, so another process's failures can
	// reach one delta and not the other.
	kprobeDelta := delta(kprobeFailures, kprobe.failureTelemetry(t))
	fentryDelta := delta(fentryFailures, fentry.failureTelemetry(t))
	t.Logf("unsupported TCP failures during the workload: kprobe %v, fentry %v", kprobeDelta, fentryDelta)
	for errno, n := range rec.FailureTelemetry() {
		assert.GreaterOrEqual(t, kprobeDelta[errno], n, "kprobe counted too few failures with errno %d", errno)
		assert.GreaterOrEqual(t, fentryDelta[errno], n, "fentry counted too few failures with errno %d", errno)
	}
}
