// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && bpf

package tracer

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"math/rand"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unsafe"

	manager "github.com/DataDog/ebpf-manager"
	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/asm"
	"github.com/cilium/ebpf/btf"
	"github.com/cilium/ebpf/features"
	"github.com/cilium/ebpf/rlimit"
	"github.com/miekg/dns"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/shirou/gopsutil/v4/process"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
	vnetns "github.com/vishvananda/netns"
	"go.uber.org/mock/gomock"
	"go4.org/intern"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"
	"golang.org/x/sys/unix"

	telemetryimpl "github.com/DataDog/datadog-agent/comp/core/telemetry/impl"
	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/config/env"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	ddebpf "github.com/DataDog/datadog-agent/pkg/ebpf"
	ddbtf "github.com/DataDog/datadog-agent/pkg/ebpf/btf"
	"github.com/DataDog/datadog-agent/pkg/ebpf/ebpftest"
	ebpftelemetry "github.com/DataDog/datadog-agent/pkg/ebpf/telemetry"
	"github.com/DataDog/datadog-agent/pkg/network"
	"github.com/DataDog/datadog-agent/pkg/network/config"
	"github.com/DataDog/datadog-agent/pkg/network/config/sysctl"
	netebpf "github.com/DataDog/datadog-agent/pkg/network/ebpf"
	"github.com/DataDog/datadog-agent/pkg/network/ebpf/probes"
	"github.com/DataDog/datadog-agent/pkg/network/events"
	"github.com/DataDog/datadog-agent/pkg/network/netlink"
	netlinktestutil "github.com/DataDog/datadog-agent/pkg/network/netlink/testutil"
	"github.com/DataDog/datadog-agent/pkg/network/protocols"
	usmtestutil "github.com/DataDog/datadog-agent/pkg/network/protocols/http/testutil"
	ddtls "github.com/DataDog/datadog-agent/pkg/network/protocols/tls"
	"github.com/DataDog/datadog-agent/pkg/network/testutil"
	"github.com/DataDog/datadog-agent/pkg/network/tracer/connection"
	"github.com/DataDog/datadog-agent/pkg/network/tracer/connection/kprobe"
	"github.com/DataDog/datadog-agent/pkg/network/tracer/connection/sk"
	ssluprobes "github.com/DataDog/datadog-agent/pkg/network/tracer/connection/ssl-uprobes"
	"github.com/DataDog/datadog-agent/pkg/network/tracer/offsetguess"
	tracertestutil "github.com/DataDog/datadog-agent/pkg/network/tracer/testutil"
	"github.com/DataDog/datadog-agent/pkg/network/tracer/testutil/testdns"
	usmconfig "github.com/DataDog/datadog-agent/pkg/network/usm/config"
	usmutils "github.com/DataDog/datadog-agent/pkg/network/usm/utils"
	"github.com/DataDog/datadog-agent/pkg/process/util"
	"github.com/DataDog/datadog-agent/pkg/util/kernel"
	"github.com/DataDog/datadog-agent/pkg/util/kernel/netns"
	"github.com/DataDog/datadog-agent/pkg/util/testutil/flake"
)

var kv470 = kernel.VersionCode(4, 7, 0)
var kv = kernel.MustHostVersion()

func platformInit() {
	// linux-specific tasks here
}

func supportedNetworkBuildModes() []ebpftest.BuildMode {
	modes := ebpftest.SupportedBuildModes()
	if !slices.Contains(modes, ebpftest.Ebpfless) {
		modes = append(modes, ebpftest.Ebpfless)
	}
	if !slices.Contains(modes, ebpftest.SK) && sk.KernelSupported() {
		modes = append(modes, ebpftest.SK)
	}
	return modes
}

func TestTracerSuite(t *testing.T) {
	ebpftest.TestBuildModes(t, supportedNetworkBuildModes(), "", func(t *testing.T) {
		suite.Run(t, new(TracerSuite))
	})
}

func (s *TracerSuite) TestTCPRemoveEntries() {
	t := s.T()
	config := testConfig()
	config.TCPConnTimeout = 100 * time.Millisecond
	tr := setupTracer(t, config)
	// Create a dummy TCP Server
	server := tracertestutil.NewTCPServer(func(_ net.Conn) {
	})
	t.Cleanup(server.Shutdown)
	require.NoError(t, server.Run())

	// Connect to server
	c, err := server.Dial()
	require.NoError(t, err)
	defer c.Close()

	// Write a message
	_, err = c.Write(genPayload(clientMessageSize))
	require.NoError(t, err)

	// Write a bunch of messages with blocking iptable rule to create retransmits
	iptablesWrapper(t, func() {
		for i := 0; i < 99; i++ {
			// Send a bunch of messages
			c.Write(genPayload(clientMessageSize))
		}
		time.Sleep(time.Second)
	})

	c.Close()

	// Create a new client
	c2, err := server.Dial()
	require.NoError(t, err)

	// Send a messages
	_, err = c2.Write(genPayload(clientMessageSize))
	require.NoError(t, err)
	defer c2.Close()

	assert.EventuallyWithT(t, func(ct *assert.CollectT) {
		conns, cleanup := getConnections(ct, tr)
		defer cleanup()
		conn, ok := findConnection(c2.LocalAddr(), c2.RemoteAddr(), conns)
		require.True(ct, ok)
		assert.Equal(ct, clientMessageSize, int(conn.Monotonic.SentBytes))
		assert.Equal(ct, 0, int(conn.Monotonic.RecvBytes))
		assert.Equal(ct, 0, int(conn.Monotonic.Retransmits))
		if !tr.config.EnableEbpfless {
			assert.Equal(ct, os.Getpid(), int(conn.Pid))
		}
		assert.Equal(ct, addrPort(server.Address()), int(conn.DPort))
	}, 3*time.Second, 100*time.Millisecond)

	// Make sure the first connection got cleaned up
	assert.EventuallyWithT(t, func(ct *assert.CollectT) {
		connections, cleanup := getConnections(ct, tr)
		defer cleanup()
		_, ok := findConnection(c.LocalAddr(), c.RemoteAddr(), connections)
		require.False(ct, ok)
	}, 5*time.Second, 100*time.Millisecond)

}

func (s *TracerSuite) TestTCPRetransmit() {
	t := s.T()
	cfg := testConfig()
	// Enable BPF-based system probe
	tr := setupTracer(t, cfg)

	// Create TCP Server which sends back serverMessageSize bytes
	server := tracertestutil.NewTCPServer(func(c net.Conn) {
		r := bufio.NewReader(c)
		r.ReadBytes(byte('\n'))
		c.Write(genPayload(serverMessageSize))
		// if we close the socket before the test is finished writing to the other end,
		// linux will soon reset the connection. read the data instead
		io.Copy(io.Discard, c)
		c.Close()
	})
	t.Cleanup(server.Shutdown)
	require.NoError(t, server.Run())

	// Connect to server
	c, err := server.Dial()
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	// Write clientMessageSize to server, and read response
	if _, err = c.Write(genPayload(clientMessageSize)); err != nil {
		t.Fatal(err)
	}
	r := bufio.NewReader(c)
	r.ReadBytes(byte('\n'))

	rawConn, err := c.(*net.TCPConn).SyscallConn()
	require.NoError(t, err)
	// outq returns the bytes written to the client socket but not yet acknowledged, both the
	// unacked in-flight ones and those still queued unsent (SIOCOUTQ: write_seq - snd_una)
	outq := func() (int, error) {
		var n int
		var ioctlErr error
		if err := rawConn.Control(func(fd uintptr) {
			n, ioctlErr = unix.IoctlGetInt(int(fd), unix.SIOCOUTQ)
		}); err != nil {
			return 0, err
		}
		return n, ioctlErr
	}

	iptablesWrapper(t, func() {
		for i := 0; i < 99; i++ {
			// Send a bunch of messages
			c.Write(genPayload(clientMessageSize))
		}
		// Keep dropping until the retransmission timer has fired and retransmitted, instead of
		// for a fixed time: the first RTO is at least 200ms and depends on the measured RTT, so a
		// fixed window can end before any retransmission on a slow VM. tcpi_retransmits counts the
		// RTOs of the current loss episode, and tcpi_total_retrans the segments actually resent.
		require.EventuallyWithT(t, func(ct *assert.CollectT) {
			info, err := offsetguess.TCPGetInfo(c)
			require.NoError(ct, err)
			assert.Positive(ct, info.Retransmits, "tcpi_retransmits")
			assert.Positive(ct, info.Total_retrans, "tcpi_total_retrans")
		}, 10*time.Second, 10*time.Millisecond, "no retransmission while packets were dropped")
	})

	// Once the rule is gone, the data is only delivered at the next RTO, which is backed off by
	// then. Wait until the kernel has sent everything written and seen it acknowledged, so that
	// the eBPF-less tracer, which counts bytes from the packets it captures, can count them all.
	// tcpi_unacked alone isn't enough: after the losses the congestion window is small, so part
	// of the data can still be queued unsent while nothing is in flight.
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		n, err := outq()
		require.NoError(ct, err)
		assert.Zero(ct, n, "bytes not yet acknowledged")
	}, 15*time.Second, 50*time.Millisecond, "data not acknowledged after packets stopped being dropped")

	// A client only gets an active connection whose stats changed since its last fetch, so keep the
	// latest copy: once the connection is idle, it is in one fetch only.
	var conn *network.ConnectionStats
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		connections, cleanup := getConnections(ct, tr)
		// findConnection returns a copy, which stays valid after cleanup
		if found, ok := findConnection(c.LocalAddr(), c.RemoteAddr(), connections); ok {
			conn = found
		}
		cleanup()
		require.NotNil(ct, conn, "connection not found")

		assert.GreaterOrEqual(ct, int(conn.Monotonic.SentBytes), 100*clientMessageSize)
		assert.Equal(ct, serverMessageSize, int(conn.Monotonic.RecvBytes))
		// confirm at least one retransmission
		assert.Positive(ct, conn.Monotonic.Retransmits)
		if !tr.config.EnableEbpfless {
			assert.Equal(ct, os.Getpid(), int(conn.Pid))
		}
		// Every retransmitted segment is also a sent one, so a wrapped count shows up here. Compare
		// against the kernel's live count, read after the fetch: SentPackets is a snapshot from the
		// last send or receive, and RTOs after the last write still resend. tcpi_segs_out is 4.2+;
		// prebuilt counts tcp_retransmit_skb's segs argument, which can exceed the segments sent.
		if !tr.config.EnableEbpfless && ebpftest.GetBuildMode() != ebpftest.Prebuilt && kv >= kernel.VersionCode(4, 2, 0) {
			info, err := offsetguess.TCPGetInfo(c)
			require.NoError(ct, err)
			assert.LessOrEqual(ct, conn.Monotonic.Retransmits, info.Segs_out, "retransmits above tcpi_segs_out")
		}

		assert.Equal(ct, addrPort(server.Address()), int(conn.DPort))
	}, 3*time.Second, 100*time.Millisecond)
}

// TestTCPRetransmitManySockets retransmits on many sockets at once, so retransmissions run concurrently in
// timer context on several CPUs, and checks the tracer's counts against the kernel's own. Per connection the
// count must never exceed tcpi_total_retrans: the kernel counts every segment resent, including tail loss
// probes, which don't go through tcp_retransmit_skb. In total it must come close, so a regression that drops
// retransmits fails too. The loss stays on for a while after the writers stop, so RTOs fire on idle CPUs,
// where the retransmit runs as pid_tgid 0 and is only told apart from other CPUs' calls by the CPU.
func (s *TracerSuite) TestTCPRetransmitManySockets() {
	t := s.T()
	cfg := testConfig()
	skipOnEbpflessNotSupported(t, cfg)
	switch ebpftest.GetBuildMode() {
	case ebpftest.SK:
		t.Skip("SK counts retransmits from tcp_sock, which this doesn't exercise")
	case ebpftest.Prebuilt:
		// segs is the most the call may resend; it sends fewer when the skb holds fewer segments
		t.Skip("prebuilt counts tcp_retransmit_skb's segs argument, which can exceed the segments resent")
	}
	if kv < kv470 {
		t.Skip("before 4.7 the kernel's total_retrans counts tcp_retransmit_skb calls, not segments")
	}
	tr := setupTracer(t, cfg)

	env := setupNetemTestEnv(t, func(c net.Conn) {
		io.Copy(io.Discard, c) //nolint:errcheck
	})
	// a fresh netns loopback has a 64KiB MTU; lower it so each write is many segments in flight
	env.setLoopbackMTU(t, 1500)

	const numConns = 32
	conns := make([]net.Conn, 0, numConns)
	for i := 0; i < numConns; i++ {
		c := env.dialInNs(t)
		t.Cleanup(func() { c.Close() })
		conns = append(conns, c)
	}

	env.addNetem(t, "delay", "10ms", "loss", "20%")
	var wg sync.WaitGroup
	stop := time.Now().Add(4 * time.Second)
	for _, c := range conns {
		wg.Add(1)
		go func(c net.Conn) {
			defer wg.Done()
			payload := make([]byte, 16*1024)
			for time.Now().Before(stop) {
				c.SetWriteDeadline(time.Now().Add(time.Second))
				if _, err := c.Write(payload); err != nil && !errors.Is(err, os.ErrDeadlineExceeded) {
					return
				}
			}
		}(c)
	}
	wg.Wait()
	// The writers are idle now; what's still unacknowledged is resent from timers on idle CPUs
	time.Sleep(2 * time.Second)
	env.delNetem(t)

	// Read the tracer's counts first and the kernel's after: the kernel keeps counting in between, so a
	// correct count can't be above it, and the connections don't have to go idle first.
	// A fetch only reports a connection whose stats changed since the last one, so keep the latest copy.
	latest := make(map[string]*network.ConnectionStats, numConns)
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		active, cleanup := getConnections(ct, tr)
		defer cleanup()
		for _, c := range conns {
			if found, ok := findConnection(c.LocalAddr(), c.RemoteAddr(), active); ok {
				latest[c.LocalAddr().String()] = found
			}
		}
		assert.Len(ct, latest, numConns, "connections found")
	}, 10*time.Second, 200*time.Millisecond)

	kernel := make(map[string]uint32, numConns)
	for _, c := range conns {
		info, err := offsetguess.TCPGetInfo(c)
		require.NoError(t, err)
		kernel[c.LocalAddr().String()] = info.Total_retrans
	}

	var ours, theirs uint64
	for addr, conn := range latest {
		ours += uint64(conn.Monotonic.Retransmits)
		theirs += uint64(kernel[addr])
		assert.LessOrEqual(t, conn.Monotonic.Retransmits, kernel[addr], "%s: retransmits above the kernel's count", addr)
	}
	t.Logf("retransmits: tracer %d, kernel %d", ours, theirs)
	require.Positive(t, theirs, "no retransmissions happened")
	// Tail loss probes are the only resends the tracer doesn't see, and they're a small share under steady
	// loss; the kernel also keeps counting after the tracer's fetch
	assert.GreaterOrEqual(t, float64(ours), 0.9*float64(theirs), "the tracer missed more than a tenth of the kernel's retransmits")
}

func (s *TracerSuite) TestTCPRetransmitSharedSocket() {
	t := s.T()
	cfg := testConfig()
	// ebpfless does not support tracing PIDs such as this test
	skipOnEbpflessNotSupported(t, cfg)
	if ebpftest.GetBuildMode() == ebpftest.SK {
		t.Skip("SK doesn't support shared socket yet")
	}

	// Create TCP Server that simply "drains" connection until receiving an EOF
	server := tracertestutil.NewTCPServer(func(c net.Conn) {
		io.Copy(io.Discard, c)
		c.Close()
	})
	t.Cleanup(server.Shutdown)
	require.NoError(t, server.Run())

	// Connect to server
	c, err := server.Dial()
	require.NoError(t, err)
	defer c.Close()

	socketFile, err := c.(*net.TCPConn).File()
	require.NoError(t, err)
	defer socketFile.Close()

	// Enable BPF-based system probe.
	// normally this is done first thing in a test
	// to collect all test traffic, but
	// this is done late here so that the server
	// incoming/outgoing connection is not recorded.
	// if this connection is recorded, it can lead
	// to 11 connections being reported below instead
	// of 10, since tcp stats can get attached to
	// this connection (if there are pid collisions,
	// we assign the tcp stats to one connection randomly,
	// which is the point of this test)
	tr := setupTracer(t, cfg)

	const numProcesses = 10
	iptablesWrapper(t, func() {
		for i := 0; i < numProcesses; i++ {
			// Establish one connection per process, all sharing the same socket represented by fd=3
			// https://github.com/golang/go/blob/release-branch.go1.10/src/os/exec/exec.go#L111-L114
			msg := genPayload(clientMessageSize)
			cmd := exec.Command("bash", "-c", fmt.Sprintf("echo -ne %q >&3", msg))
			cmd.ExtraFiles = []*os.File{socketFile}
			err := cmd.Run()
			require.NoError(t, err)
		}
		time.Sleep(time.Second)
	})

	t.Logf("local=%s remote=%s", c.LocalAddr(), c.RemoteAddr())

	// Fetch all connections matching source and target address
	allConnections, cleanup := getConnections(t, tr)
	defer cleanup()
	conns := network.FilterConnections(allConnections, network.ByTuple(c.LocalAddr(), c.RemoteAddr()))
	require.Len(t, conns, numProcesses)

	totalSent := 0
	for _, c := range conns {
		totalSent += int(c.Monotonic.SentBytes)
	}
	assert.Equal(t, numProcesses*clientMessageSize, totalSent)

	// Since we can't reliably identify the PID associated to a retransmit, we have opted
	// to report the total number of retransmits for *one* of the connections sharing the
	// same socket
	connsWithRetransmits := 0
	for _, c := range conns {
		if c.Monotonic.Retransmits > 0 {
			connsWithRetransmits++
		}
	}
	assert.Equal(t, 1, connsWithRetransmits)

	// Test if telemetry measuring PID collisions is correct
	// >= because there can be other connections going on during CI that increase pidCollisions
	assert.GreaterOrEqual(t, connection.EbpfTracerTelemetry.PidCollisions.Load(), int64(numProcesses-1))
}

func (s *TracerSuite) TestTCPRTT() {
	t := s.T()
	// mark as flaky since the offset for RTT can be incorrectly guessed on prebuilt
	if ebpftest.GetBuildMode() == ebpftest.Prebuilt {
		flake.Mark(t)
	}
	cfg := testConfig()
	// Enable BPF-based system probe
	tr := setupTracer(t, cfg)
	// Create TCP Server that simply "drains" connection until receiving an EOF
	server := tracertestutil.NewTCPServer(func(c net.Conn) {
		io.Copy(io.Discard, c)
		c.Close()
	})
	t.Cleanup(server.Shutdown)
	require.NoError(t, server.Run())

	c, err := server.Dial()
	require.NoError(t, err)
	defer c.Close()

	// Wait for a second so RTT can stabilize
	time.Sleep(1 * time.Second)

	// Write something to socket to ensure connection is tracked
	// This will trigger the collection of TCP stats including RTT
	_, err = c.Write([]byte("foo"))
	require.NoError(t, err)

	// Obtain information from a TCP socket via GETSOCKOPT(2) system call.
	tcpInfo, err := offsetguess.TCPGetInfo(c)
	require.NoError(t, err)

	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		// Fetch connection matching source and target address
		allConnections, cleanup := getConnections(ct, tr)
		defer cleanup()
		conn, ok := findConnection(c.LocalAddr(), c.RemoteAddr(), allConnections)
		require.True(ct, ok)

		if cfg.EnableEbpfless {
			timeoutUs := uint32((10 * time.Second).Microseconds())
			// On ebpfless, we don't have the same timestamps as the kernel so all
			// we can do is sanity check that RTT is nonzero and not huge
			assert.Greater(ct, int(conn.RTT), 0)
			assert.Less(ct, conn.RTT, timeoutUs)
			assert.Greater(ct, int(conn.RTTVar), 0)
			assert.Less(ct, conn.RTTVar, timeoutUs)
		} else {
			// Assert that values returned from syscall match ones generated by eBPF program
			assert.EqualValues(ct, int(tcpInfo.Rtt), int(conn.RTT))
			assert.EqualValues(ct, int(tcpInfo.Rttvar), int(conn.RTTVar))
		}
	}, 3*time.Second, 100*time.Millisecond)
}

func (s *TracerSuite) TestTCPMiscount() {
	t := s.T()
	t.Skip("skipping because this test will pass/fail depending on host performance")
	tr := setupTracer(t, testConfig())
	// Create a dummy TCP Server
	server := tracertestutil.NewTCPServer(func(c net.Conn) {
		r := bufio.NewReader(c)
		for {
			if _, err := r.ReadBytes(byte('\n')); err != nil { // indicates that EOF has been reached,
				break
			}
		}
		c.Close()
	})
	t.Cleanup(server.Shutdown)
	require.NoError(t, server.Run())

	c, err := server.Dial()
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	file, err := c.(*net.TCPConn).File()
	require.NoError(t, err)

	fd := int(file.Fd())

	// Set a really low sendtimeout of 1us to trigger EAGAIN errors in `tcp_sendmsg`
	err = syscall.SetsockoptTimeval(fd, syscall.SOL_SOCKET, syscall.SO_SNDTIMEO, &syscall.Timeval{
		Sec:  0,
		Usec: 1,
	})
	require.NoError(t, err)

	// 100 MB payload
	x := make([]byte, 100*1024*1024)

	n, err := c.Write(x)
	assert.NoError(t, err)
	assert.EqualValues(t, len(x), n)

	server.Shutdown()

	allConnections, cleanup := getConnections(t, tr)
	defer cleanup()
	conn, ok := findConnection(c.LocalAddr(), c.RemoteAddr(), allConnections)
	if assert.True(t, ok) {
		// TODO this should not happen but is expected for now
		// we don't have the correct count since retries happened
		assert.False(t, uint64(len(x)) == conn.Monotonic.SentBytes)
	}

	assert.NotZero(t, collectCounter(t, tr.ebpfTracer, "network_tracer__ebpf__tcp_sent_miscounts"))
}

// TestTelemetryCountersAreRunningTotals checks that reading the eBPF tracer's
// telemetry doesn't change it. Every Gather of the telemetry registry calls
// Collect, not only scrapes of /telemetry, so a collector that reports the change
// since its previous call hands most of the counts to whichever reader ran last.
func (s *TracerSuite) TestTelemetryCountersAreRunningTotals() {
	t := s.T()
	tr := setupTracer(t, testConfig())
	switch tr.ebpfTracer.Type() {
	case connection.TracerTypeKProbePrebuilt, connection.TracerTypeKProbeRuntimeCompiled, connection.TracerTypeKProbeCORE, connection.TracerTypeFentry:
	default:
		t.Skipf("tracer type %v has no eBPF telemetry counters", tr.ebpfTracer.Type())
	}

	server := tracertestutil.NewTCPServer(func(c net.Conn) {
		_, _ = io.Copy(io.Discard, c)
		c.Close()
	})
	t.Cleanup(server.Shutdown)
	require.NoError(t, server.Run())

	// Every tcp_close of a tracked connection increments tcp_close_connection_flush.
	for range 5 {
		c, err := server.Dial()
		require.NoError(t, err)
		_, err = c.Write([]byte("ping"))
		require.NoError(t, err)
		require.NoError(t, c.Close())
	}

	const name = "network_tracer__ebpf__tcp_close_connection_flush"
	var first float64
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		first = collectCounter(ct, tr.ebpfTracer, name)
		// Each client close above is counted synchronously in tcp_close.
		assert.GreaterOrEqual(ct, first, 5.0)
	}, 3*time.Second, 100*time.Millisecond)

	// With no new closes in between, a second read must see at least the same
	// total, not just what changed since the first read.
	assert.GreaterOrEqual(t, collectCounter(t, tr.ebpfTracer, name), first)
}

// collectCounter returns the value of the named counter reported by c, summed
// over its label values. It gathers c through a pedantic registry, which also
// checks that c only collects metrics it describes.
func collectCounter(t require.TestingT, c prometheus.Collector, name string) float64 {
	reg := prometheus.NewPedanticRegistry()
	require.NoError(t, reg.Register(c))
	families, err := reg.Gather()
	require.NoError(t, err)
	for _, mf := range families {
		if mf.GetName() != name {
			continue
		}
		require.Equal(t, dto.MetricType_COUNTER, mf.GetType(), "%s is not a counter", name)
		var value float64
		for _, m := range mf.GetMetric() {
			value += m.GetCounter().GetValue()
		}
		return value
	}
	require.Fail(t, name+" not reported")
	return 0
}

func (s *TracerSuite) TestConnectionExpirationRegression() {
	t := s.T()
	t.SkipNow()
	tr := setupTracer(t, testConfig())
	// Create TCP Server that simply "drains" connection until receiving an EOF
	connClosed := make(chan struct{})
	server := tracertestutil.NewTCPServer(func(c net.Conn) {
		io.Copy(io.Discard, c)
		c.Close()
		connClosed <- struct{}{}
	})
	t.Cleanup(server.Shutdown)
	require.NoError(t, server.Run())

	c, err := server.Dial()
	require.NoError(t, err)

	// Write 5 bytes to TCP socket
	payload := []byte("12345")
	_, err = c.Write(payload)
	require.NoError(t, err)

	// Fetch connection matching source and target address
	// This will make sure to populate the state for this particular client
	allConnections, cleanup := getConnections(t, tr)
	defer cleanup()
	connectionStats, ok := findConnection(c.LocalAddr(), c.RemoteAddr(), allConnections)
	require.True(t, ok)
	assert.Equal(t, uint64(len(payload)), connectionStats.Last.SentBytes)

	// This emulates the race condition, a `tcp_close` followed by a call to `Tracer.removeConnections()`
	// It's unfortunate we're relying here on private methods, but there isn't much we can do to avoid that.
	c.Close()
	<-connClosed
	time.Sleep(100 * time.Millisecond)
	tr.ebpfTracer.Remove(connectionStats)

	// Since no bytes were send or received after we obtained the connectionStats, we should have 0 LastBytesSent
	allConnections, cleanup2 := getConnections(t, tr)
	defer cleanup2()
	connectionStats, ok = findConnection(c.LocalAddr(), c.RemoteAddr(), allConnections)
	require.True(t, ok)
	assert.Equal(t, uint64(0), connectionStats.Last.SentBytes)

	// Finally, this connection should have been expired from the state
	allConnections, cleanup3 := getConnections(t, tr)
	defer cleanup3()
	_, ok = findConnection(c.LocalAddr(), c.RemoteAddr(), allConnections)
	require.False(t, ok)
}

func (s *TracerSuite) TestConntrackExpiration() {
	t := s.T()
	ebpftest.LogLevel(t, "trace")

	cfg := testConfig()
	skipOnEbpflessNotSupported(t, cfg)
	netlinktestutil.SetupDNAT(t)

	tr := setupTracer(t, testConfig())

	server := tracertestutil.NewTCPServerOnAddress("1.1.1.1:0", func(c net.Conn) {
		defer c.Close()

		r := bufio.NewReader(c)
		for {
			b, err := r.ReadBytes(byte('\n'))
			if err != nil {
				if err == io.EOF {
					return
				}
				require.NoError(t, err)
			}
			if len(b) == 0 {
				return
			}
		}
	})
	require.NoError(t, server.Run())
	t.Cleanup(server.Shutdown)

	_, port, err := net.SplitHostPort(server.Address())
	require.NoError(t, err, "could not split server address %s", server.Address())

	c, err := tracertestutil.DialTCP("tcp", "2.2.2.2:"+port)
	require.NoError(t, err)
	t.Cleanup(func() {
		c.Close()
	})

	var conn *network.ConnectionStats
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		_, err = c.Write([]byte("ping\n"))
		require.NoError(collect, err, "error sending data to server")

		connections, cleanup := getConnections(collect, tr)
		defer cleanup()
		t.Log(connections) // for debugging failures
		var ok bool
		conn, ok = findConnection(c.LocalAddr(), c.RemoteAddr(), connections)
		require.True(collect, ok, "connection not found")
		assert.NotNil(collect, tr.conntracker.GetTranslationForConn(&conn.ConnectionTuple), "connection does not have NAT translation")
	}, 3*time.Second, 100*time.Millisecond, "failed to find connection translation")

	// This will force the connection to be expired next time we call getConnections, but
	// conntrack should still have the connection information since the connection is still
	// alive
	tr.config.TCPConnTimeout = time.Duration(-1)
	_, cleanup1 := getConnections(t, tr)
	defer cleanup1()

	assert.NotNil(t, tr.conntracker.GetTranslationForConn(&conn.ConnectionTuple), "translation should not have been deleted")

	// delete the connection from system conntrack
	cmd := exec.Command("conntrack", "-D", "-s", c.LocalAddr().(*net.TCPAddr).IP.String(), "-d", c.RemoteAddr().(*net.TCPAddr).IP.String(), "-p", "tcp")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "conntrack delete failed, output: %s", out)
	_, cleanup2 := getConnections(t, tr)
	defer cleanup2()

	assert.Nil(t, tr.conntracker.GetTranslationForConn(&conn.ConnectionTuple), "translation should have been deleted")

	// write newline so server connections will exit
	_, err = c.Write([]byte("\n"))
	require.NoError(t, err)
}

// This test ensures that the tracer retries the conntrack lookup of an active
// connection on a later fetch when the first lookup fails
func (s *TracerSuite) TestConntrackDelays() {
	t := s.T()
	cfg := testConfig()
	// fargate does not have CAP_NET_ADMIN
	skipOnEbpflessNotSupported(t, cfg)

	netlinktestutil.SetupDNAT(t)

	tr := setupTracer(t, cfg)
	// This will ensure that the first lookup for every connection fails, while the following ones succeed
	tr.conntracker = tracertestutil.NewDelayedConntracker(tr.conntracker, 1)

	// Letting the OS pick an open port is necessary to avoid flakiness in the test. Running the the test multiple
	// times can fail if binding to the same port since Conntrack might not emit NEW events for the same tuple
	server := tracertestutil.NewTCPServerOnAddress(fmt.Sprintf("1.1.1.1:%d", 0), func(c net.Conn) {
		defer tracertestutil.GracefulCloseTCP(c)

		r := bufio.NewReader(c)
		r.ReadBytes(byte('\n'))
	})
	t.Cleanup(server.Shutdown)
	require.NoError(t, server.Run())

	_, port, err := net.SplitHostPort(server.Address())
	require.NoError(t, err)
	c, err := tracertestutil.DialTCP("tcp", "2.2.2.2:"+port)
	require.NoError(t, err)
	defer tracertestutil.GracefulCloseTCP(c)

	// SetupDNAT rewrites 2.2.2.2 to 1.1.1.1 without changing the port, so the
	// reply tuple runs from the server (1.1.1.1:port) back to the client.
	laddr := c.LocalAddr().(*net.TCPAddr)
	serverPort, err := strconv.ParseUint(port, 10, 16)
	require.NoError(t, err)
	expectedTranslation := &network.IPTranslation{
		ReplSrcIP:   util.AddressFromString("1.1.1.1"),
		ReplDstIP:   util.AddressFromNetIP(laddr.IP),
		ReplSrcPort: uint16(serverPort),
		ReplDstPort: uint16(laddr.Port),
	}

	// The tracer looks up the NAT translation of every active connection on each
	// fetch, and the delayedConntracker makes its first lookup miss, so the test
	// passes only if a later fetch retries the lookup. With the netlink conntracker
	// (the fallback when the eBPF conntracker is unavailable, e.g. on kernels before
	// 4.14 other than RHEL 7) the entry is also registered asynchronously and can land
	// after several fetches. An idle connection is reported in only one fetch per
	// client, so write on every tick to keep it in each delta.
	var seen, sawMiss bool
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		_, err := c.Write([]byte("ping"))
		require.NoError(collect, err)
		connections, cleanup := getConnections(collect, tr)
		defer cleanup()
		conn, ok := findConnection(c.LocalAddr(), c.RemoteAddr(), connections)
		require.True(collect, ok, "connection not found")
		if !seen {
			seen = true
			sawMiss = conn.IPTranslation == nil
		}
		require.NotNil(collect, conn.IPTranslation, "connection reported without NAT translation")
		require.Equal(collect, expectedTranslation, conn.IPTranslation, "unexpected NAT translation")
	}, 3*time.Second, 100*time.Millisecond, "failed to find connection with translation")
	require.True(t, sawMiss, "the tracer's first translation lookup should have been delayed")

	// write newline so server connections will exit
	_, err = c.Write([]byte("\n"))
	require.NoError(t, err)
}

func (s *TracerSuite) TestTranslationBindingRegression() {
	t := s.T()
	cfg := testConfig()
	// fargate does not have CAP_NET_ADMIN
	skipOnEbpflessNotSupported(t, cfg)

	netlinktestutil.SetupDNAT(t)

	tr := setupTracer(t, cfg)

	// Setup TCP server
	server := tracertestutil.NewTCPServerOnAddress(fmt.Sprintf("1.1.1.1:%d", 0), func(c net.Conn) {
		defer tracertestutil.GracefulCloseTCP(c)

		r := bufio.NewReader(c)
		r.ReadBytes(byte('\n'))
	})
	t.Cleanup(server.Shutdown)
	require.NoError(t, server.Run())

	// Send data to 2.2.2.2 (which should be translated to 1.1.1.1)
	_, port, err := net.SplitHostPort(server.Address())
	require.NoError(t, err)
	c, err := tracertestutil.DialTCP("tcp", "2.2.2.2:"+port)
	require.NoError(t, err)
	defer tracertestutil.GracefulCloseTCP(c)
	_, err = c.Write([]byte("ping"))
	require.NoError(t, err)

	// wait for conntrack update
	laddr := c.LocalAddr().(*net.TCPAddr)
	raddr := c.RemoteAddr().(*net.TCPAddr)
	cs := network.ConnectionStats{ConnectionTuple: network.ConnectionTuple{
		DPort:  uint16(raddr.Port),
		Dest:   util.AddressFromNetIP(raddr.IP),
		Family: network.AFINET,
		SPort:  uint16(laddr.Port),
		Source: util.AddressFromNetIP(laddr.IP),
		Type:   network.TCP,
	}}
	require.Eventually(t, func() bool {
		return tr.conntracker.GetTranslationForConn(&cs.ConnectionTuple) != nil
	}, 3*time.Second, 100*time.Millisecond, "timed out waiting for conntrack update")

	// Assert that the connection to 2.2.2.2 has an IPTranslation object bound to it
	connections, cleanup := getConnections(t, tr)
	defer cleanup()
	conn, ok := findConnection(c.LocalAddr(), c.RemoteAddr(), connections)
	require.True(t, ok)
	require.NotNil(t, conn.IPTranslation, "missing translation for connection")

	// write newline so server connections will exit
	_, err = c.Write([]byte("\n"))
	require.NoError(t, err)
}

func (s *TracerSuite) TestUnconnectedUDPSendIPv6() {
	t := s.T()
	cfg := testConfig()
	if !cfg.CollectUDPv6Conns {
		t.Skip("UDPv6 disabled")
	}

	tr := setupTracer(t, cfg)
	linkLocal, err := offsetguess.GetIPv6LinkLocalAddress()
	require.NoError(t, err)
	remoteAddr := linkLocal[0]
	remoteAddr.Port = rand.Int()%5000 + 15000

	conn, err := net.ListenUDP("udp6", remoteAddr)
	require.NoError(t, err)
	defer conn.Close()
	message := []byte("payload")
	bytesSent, err := conn.WriteTo(message, remoteAddr)
	require.NoError(t, err)

	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		connections, cleanup := getConnections(ct, tr)
		defer cleanup()
		outgoing := network.FilterConnections(connections, func(cs network.ConnectionStats) bool {
			if cs.Type != network.UDP {
				return false
			}
			return cs.DPort == uint16(remoteAddr.Port)
		})
		require.Len(ct, outgoing, 1)
		assert.Equal(ct, remoteAddr.IP.String(), outgoing[0].Dest.String())
		assert.Equal(ct, bytesSent, int(outgoing[0].Monotonic.SentBytes))
	}, 3*time.Second, 100*time.Millisecond)

}

func (s *TracerSuite) TestGatewayLookupNotEnabled() {
	t := s.T()
	t.Run("gateway lookup enabled, not on aws", func(t *testing.T) {
		cfg := testConfig()
		cfg.EnableGatewayLookup = true
		oldCloud := network.Cloud
		defer func() {
			network.Cloud = oldCloud
		}()
		ctrl := gomock.NewController(t)
		m := NewMockcloudProvider(ctrl)
		m.EXPECT().IsAWS().Return(false)
		network.Cloud = m
		tr := setupTracer(t, cfg)
		require.Nil(t, tr.gwLookup)
	})

	t.Run("gateway lookup enabled, aws metadata endpoint not enabled", func(t *testing.T) {
		cfg := testConfig()
		cfg.EnableGatewayLookup = true
		oldCloud := network.Cloud
		defer func() {
			network.Cloud = oldCloud
		}()
		ctrl := gomock.NewController(t)
		m := NewMockcloudProvider(ctrl)
		m.EXPECT().IsAWS().Return(true)
		network.Cloud = m

		mockConfig := configmock.New(t)
		clouds := mockConfig.Get("cloud_provider_metadata")
		mockConfig.SetInTest("cloud_provider_metadata", []string{})
		defer mockConfig.SetInTest("cloud_provider_metadata", clouds)

		tr := setupTracer(t, cfg)
		require.Nil(t, tr.gwLookup)
	})
}

func (s *TracerSuite) TestGatewayLookupEnabled() {
	t := s.T()
	dnsAddr := net.ParseIP("8.8.8.8")

	getConn := func(t *testing.T) *network.ConnectionStats {
		t.Helper()

		cfg := testConfig()
		cfg.EnableGatewayLookup = true
		tr, err := newTracer(cfg, telemetryimpl.NewMock(t), nil)
		require.NoError(t, err)
		require.NotNil(t, tr)
		t.Cleanup(tr.Stop)
		require.NotNil(t, tr.gwLookup)

		require.NoError(t, tr.start(), "could not start tracer")

		initTracerState(t, tr)

		var clientIP string
		var clientPort int
		require.EventuallyWithT(t, func(c *assert.CollectT) {
			clientIP, clientPort, err = sendUDPToExternalDNS(dnsAddr)
			assert.NoError(c, err)
		}, 6*time.Second, 100*time.Millisecond, "failed to send dns query")

		dnsClientAddr := &net.UDPAddr{IP: net.ParseIP(clientIP), Port: clientPort}
		dnsServerAddr := &net.UDPAddr{IP: dnsAddr, Port: 53}

		var conn *network.ConnectionStats
		require.EventuallyWithT(t, func(ct *assert.CollectT) {
			var ok bool
			connections, cleanup := getConnections(ct, tr)
			defer cleanup()
			conn, ok = findConnection(dnsClientAddr, dnsServerAddr, connections)
			require.True(ct, ok, "connection not found")
		}, 3*time.Second, 100*time.Millisecond)

		return conn
	}

	t.Run("aws ec2", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		m := NewMockcloudProvider(ctrl)
		oldCloud := network.Cloud
		defer func() {
			network.Cloud = oldCloud
		}()

		m.EXPECT().IsAWS().Return(true)
		network.Cloud = m

		ifs, err := net.Interfaces()
		require.NoError(t, err)
		f := network.SubnetForHwAddrFunc
		t.Cleanup(func() {
			network.SubnetForHwAddrFunc = f
		})

		network.SubnetForHwAddrFunc = func(hwAddr net.HardwareAddr) (network.Subnet, error) {
			t.Logf("subnet lookup: %s", hwAddr)
			for _, i := range ifs {
				if hwAddr.String() == i.HardwareAddr.String() {
					return network.Subnet{Alias: fmt.Sprintf("subnet-%d", i.Index)}, nil
				}
			}

			return network.Subnet{Alias: "subnet"}, nil
		}

		ifi := ipRouteGet(t, "", dnsAddr.String(), nil)
		conn := getConn(t)

		require.NotNil(t, conn.Via, "connection is missing via: %s", conn)
		require.Equal(t, conn.Via.Subnet.Alias, fmt.Sprintf("subnet-%d", ifi.Index))
	})

	t.Run("aws fargate", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		m := NewMockcloudProvider(ctrl)
		oldCloud := network.Cloud
		defer func() {
			network.Cloud = oldCloud
		}()

		env.SetFeatures(t, env.ECSFargate)

		m.EXPECT().IsAWS().Return(true)
		network.Cloud = m

		ifi := ipRouteGet(t, "", dnsAddr.String(), nil)

		conn := getConn(t)
		require.NotNil(t, conn.Via, "connection is missing via: %s", conn)
		assert.Equal(t, ifi.HardwareAddr.String(), conn.Via.Interface.HardwareAddr)
	})

}

func (s *TracerSuite) TestGatewayLookupSubnetLookupError() {
	t := s.T()
	ctrl := gomock.NewController(t)
	m := NewMockcloudProvider(ctrl)
	oldCloud := network.Cloud
	defer func() {
		network.Cloud = oldCloud
	}()

	m.EXPECT().IsAWS().Return(true)
	network.Cloud = m

	destAddr := net.ParseIP("8.8.8.8")
	// Register the restore before the tracer is created, so that it runs after
	// tr.Stop (cleanups run LIFO) and never races the running gateway lookup.
	oldSubnetFunc := network.SubnetForHwAddrFunc
	t.Cleanup(func() { network.SubnetForHwAddrFunc = oldSubnetFunc })
	cfg := testConfig()
	cfg.EnableGatewayLookup = true
	// create the tracer without starting it
	tr, err := newTracer(cfg, telemetryimpl.NewMock(t), nil)
	require.NoError(t, err)
	require.NotNil(t, tr)
	t.Cleanup(tr.Stop)
	require.NotNil(t, tr.gwLookup)

	ifi := ipRouteGet(t, "", destAddr.String(), nil)
	calls := 0
	network.SubnetForHwAddrFunc = func(hwAddr net.HardwareAddr) (network.Subnet, error) {
		if hwAddr.String() == ifi.HardwareAddr.String() {
			calls++
		}
		return network.Subnet{}, assert.AnError
	}

	require.NoError(t, tr.start(), "failed to start tracer")

	initTracerState(t, tr)

	var clientIP string
	var clientPort int
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		clientIP, clientPort, err = sendUDPToExternalDNS(destAddr)
		assert.NoError(c, err)
	}, 6*time.Second, 100*time.Millisecond, "failed to send dns query")

	dnsClientAddr := &net.UDPAddr{IP: net.ParseIP(clientIP), Port: clientPort}
	dnsServerAddr := &net.UDPAddr{IP: destAddr, Port: 53}
	var c *network.ConnectionStats
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		var ok bool
		connections, cleanup := getConnections(ct, tr)
		defer cleanup()
		c, ok = findConnection(dnsClientAddr, dnsServerAddr, connections)
		require.True(ct, ok, "connection not found")
	}, 3*time.Second, 100*time.Millisecond, "connection not found")
	require.Nil(t, c.Via)

	require.EventuallyWithT(t, func(c *assert.CollectT) {
		clientIP, clientPort, err = sendUDPToExternalDNS(destAddr)
		assert.NoError(c, err)
	}, 6*time.Second, 100*time.Millisecond, "failed to send dns query")

	dnsClientAddr = &net.UDPAddr{IP: net.ParseIP(clientIP), Port: clientPort}
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		var ok bool
		connections, cleanup := getConnections(ct, tr)
		defer cleanup()
		c, ok = findConnection(dnsClientAddr, dnsServerAddr, connections)
		require.True(ct, ok, "connection not found")
	}, 3*time.Second, 100*time.Millisecond, "connection not found")
	require.Nil(t, c.Via)

	require.Equal(t, 1, calls, "calls to subnetForHwAddrFunc are != 1 for hw addr %s", ifi.HardwareAddr)
}

func (s *TracerSuite) TestGatewayLookupCrossNamespace() {
	t := s.T()
	ctrl := gomock.NewController(t)
	m := NewMockcloudProvider(ctrl)
	oldCloud := network.Cloud
	defer func() {
		network.Cloud = oldCloud
	}()

	m.EXPECT().IsAWS().Return(true)
	network.Cloud = m

	// Register the restore before the tracer is created, so that it runs after
	// tr.Stop (cleanups run LIFO) and never races the running gateway lookup.
	oldSubnetFunc := network.SubnetForHwAddrFunc
	t.Cleanup(func() { network.SubnetForHwAddrFunc = oldSubnetFunc })
	cfg := testConfig()
	cfg.EnableGatewayLookup = true
	tr, err := newTracer(cfg, telemetryimpl.NewMock(t), nil)
	require.NoError(t, err)
	require.NotNil(t, tr)
	t.Cleanup(tr.Stop)
	require.NotNil(t, tr.gwLookup)

	ns1 := netlinktestutil.AddNS(t)
	ns2 := netlinktestutil.AddNS(t)

	// setup two network namespaces
	t.Cleanup(func() {
		testutil.RunCommands(t, []string{
			"ip link del veth1",
			"ip link del veth3",
			"ip link del br0",
		}, true)
	})
	testutil.IptablesSave(t)
	cmds := []string{
		"ip link add br0 type bridge",
		"ip addr add 2.2.2.1/24 broadcast 2.2.2.255 dev br0",
		"ip link add veth1 type veth peer name veth2",
		"ip link set veth1 master br0",
		"ip link set veth2 netns " + ns1,
		"ip -n " + ns1 + " addr add 2.2.2.2/24 broadcast 2.2.2.255 dev veth2",
		"ip link add veth3 type veth peer name veth4",
		"ip link set veth3 master br0",
		"ip link set veth4 netns " + ns2,
		"ip -n " + ns2 + " addr add 2.2.2.3/24 broadcast 2.2.2.255 dev veth4",
		"ip link set br0 up",
		"ip link set veth1 up",
		"ip -n " + ns1 + " link set veth2 up",
		"ip link set veth3 up",
		"ip -n " + ns2 + " link set veth4 up",
		"ip -n " + ns1 + " r add default via 2.2.2.1",
		"ip -n " + ns2 + " r add default via 2.2.2.1",
		"iptables -I POSTROUTING 1 -t nat -s 2.2.2.0/24 ! -d 2.2.2.0/24 -j MASQUERADE",
		"iptables -I FORWARD -i br0 -j ACCEPT",
		"iptables -I FORWARD -o br0 -j ACCEPT",
		"sysctl -w net.ipv4.ip_forward=1",
	}
	testutil.RunCommands(t, cmds, false)

	ifs, err := net.Interfaces()
	require.NoError(t, err)
	network.SubnetForHwAddrFunc = func(hwAddr net.HardwareAddr) (network.Subnet, error) {
		for _, i := range ifs {
			if hwAddr.String() == i.HardwareAddr.String() {
				return network.Subnet{Alias: "subnet-" + i.Name}, nil
			}
		}

		return network.Subnet{Alias: "subnet"}, nil
	}

	require.NoError(t, tr.start(), "could not start tracer")

	test1Ns, err := vnetns.GetFromName(ns1)
	require.NoError(t, err)
	defer test1Ns.Close()

	// run tcp server in test1 net namespace
	var server *tracertestutil.TCPServer
	err = netns.WithNS(test1Ns, func() error {
		server = tracertestutil.NewTCPServerOnAddress("2.2.2.2:0", func(_ net.Conn) {})
		return server.Run()
	})
	require.NoError(t, err)
	t.Cleanup(server.Shutdown)

	var conn *network.ConnectionStats
	t.Run("client in root namespace", func(t *testing.T) {
		c, err := server.Dial()
		require.NoError(t, err)

		// write some data
		_, err = c.Write([]byte("foo"))
		require.NoError(t, err)

		require.EventuallyWithT(t, func(collect *assert.CollectT) {
			var ok bool
			conns, cleanup := getConnections(collect, tr)
			defer cleanup()
			t.Log(conns)
			conn, ok = findConnection(c.LocalAddr(), c.RemoteAddr(), conns)
			require.True(collect, ok)
			require.Equal(collect, network.OUTGOING, conn.Direction)
		}, 3*time.Second, 100*time.Millisecond)

		// conn.Via should be nil, since traffic is local
		require.Nil(t, conn.Via)
	})

	t.Run("client in other namespace", func(t *testing.T) {
		skipOnEbpflessNotSupported(t, cfg)
		// try connecting to server in test1 namespace
		test2Ns, err := vnetns.GetFromName(ns2)
		require.NoError(t, err)
		defer test2Ns.Close()

		var c net.Conn
		err = netns.WithNS(test2Ns, func() error {
			var err error
			c, err = server.Dial()
			return err
		})
		require.NoError(t, err)
		defer c.Close()

		// write some data
		_, err = c.Write([]byte("foo"))
		require.NoError(t, err)

		var conn *network.ConnectionStats
		require.EventuallyWithT(t, func(collect *assert.CollectT) {
			var ok bool
			conns, cleanup := getConnections(collect, tr)
			defer cleanup()
			t.Log(conns)
			conn, ok = findConnection(c.LocalAddr(), c.RemoteAddr(), conns)
			require.True(collect, ok)
			require.Equal(collect, network.OUTGOING, conn.Direction)
		}, 3*time.Second, 100*time.Millisecond)

		// traffic is local, so Via field should not be set
		require.Nil(t, conn.Via)

		// try connecting to something outside
		dnsAddr := net.ParseIP("8.8.8.8")
		var dnsClientAddr, dnsServerAddr *net.UDPAddr
		var clientIP string
		var clientPort int
		require.EventuallyWithT(t, func(c *assert.CollectT) {
			netns.WithNS(test2Ns, func() error {
				clientIP, clientPort, err = sendUDPToExternalDNS(dnsAddr)
				return nil
			})
			assert.NoError(c, err)
		}, 6*time.Second, 100*time.Millisecond, "failed to send dns query")

		dnsClientAddr = &net.UDPAddr{IP: net.ParseIP(clientIP), Port: clientPort}
		dnsServerAddr = &net.UDPAddr{IP: dnsAddr, Port: 53}

		iif := ipRouteGet(t, "", dnsClientAddr.IP.String(), nil)
		ifi := ipRouteGet(t, dnsClientAddr.IP.String(), dnsAddr.String(), iif)

		require.EventuallyWithT(t, func(collect *assert.CollectT) {
			var ok bool
			conns, cleanup := getConnections(collect, tr)
			defer cleanup()
			conn, ok = findConnection(dnsClientAddr, dnsServerAddr, conns)
			require.True(collect, ok)
			require.Equal(collect, network.OUTGOING, conn.Direction)
		}, 3*time.Second, 100*time.Millisecond)

		require.NotNil(t, conn.Via)
		require.Equal(t, "subnet-"+ifi.Name, conn.Via.Subnet.Alias)

	})
}

func (s *TracerSuite) TestConnectionAssured() {
	t := s.T()
	cfg := testConfig()
	skipOnEbpflessNotSupported(t, cfg)

	tr := setupTracer(t, cfg)
	server := &UDPServer{
		network: "udp4",
		onMessage: func([]byte, int) []byte {
			return genPayload(serverMessageSize)
		},
	}

	err := server.Run(t.Context(), clientMessageSize)
	require.NoError(t, err)
	t.Cleanup(server.Shutdown)

	c, err := net.DialTimeout("udp", server.address, time.Second)
	require.NoError(t, err)
	defer c.Close()

	// do two exchanges to make the connection "assured"
	for i := 0; i < 2; i++ {
		_, err = c.Write(genPayload(clientMessageSize))
		require.NoError(t, err)

		buf := make([]byte, serverMessageSize)
		_, err = c.Read(buf)
		require.NoError(t, err)
	}

	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		conns, cleanup := getConnections(collect, tr)
		defer cleanup()
		conn, ok := findConnection(c.LocalAddr(), c.RemoteAddr(), conns)
		require.True(collect, ok)
		require.Positive(collect, conn.Monotonic.SentBytes)
		require.Positive(collect, conn.Monotonic.RecvBytes)
		// verify the connection is marked as assured
		require.True(collect, conn.IsAssured)
	}, 3*time.Second, 100*time.Millisecond, "could not find udp connection")
}

func (s *TracerSuite) TestConnectionNotAssured() {
	t := s.T()
	cfg := testConfig()
	tr := setupTracer(t, cfg)

	server := &UDPServer{
		network: "udp4",
		onMessage: func([]byte, int) []byte {
			return nil
		},
	}

	err := server.Run(t.Context(), clientMessageSize)
	require.NoError(t, err)
	t.Cleanup(server.Shutdown)

	c, err := net.DialTimeout("udp", server.address, time.Second)
	require.NoError(t, err)
	defer c.Close()

	_, err = c.Write(genPayload(clientMessageSize))
	require.NoError(t, err)

	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		conns, cleanup := getConnections(collect, tr)
		defer cleanup()
		conn, ok := findConnection(c.LocalAddr(), c.RemoteAddr(), conns)
		require.True(collect, ok)
		require.Positive(collect, conn.Monotonic.SentBytes)
		require.Zero(collect, conn.Monotonic.RecvBytes)
		// verify the connection is marked as not assured
		require.False(collect, conn.IsAssured)
	}, 3*time.Second, 100*time.Millisecond, "could not find udp connection")
}

func (s *TracerSuite) TestUDPConnExpiryTimeout() {
	t := s.T()
	streamTimeout, err := sysctl.NewInt("/proc", "net/netfilter/nf_conntrack_udp_timeout_stream", 0).Get()
	require.NoError(t, err)
	timeout, err := sysctl.NewInt("/proc", "net/netfilter/nf_conntrack_udp_timeout", 0).Get()
	require.NoError(t, err)

	tr := setupTracer(t, testConfig())
	require.Equal(t, uint64(time.Duration(timeout)*time.Second), tr.udpConnTimeout(false))
	require.Equal(t, uint64(time.Duration(streamTimeout)*time.Second), tr.udpConnTimeout(true))
}

func (s *TracerSuite) TestDNATIntraHostIntegration() {
	t := s.T()
	cfg := testConfig()
	skipEbpflessTodo(t, cfg)
	netlinktestutil.SetupDNAT(t)

	tr := setupTracer(t, cfg)

	var serverAddr struct {
		local, remote net.Addr
	}
	server := tracertestutil.NewTCPServerOnAddress("1.1.1.1:0", func(c net.Conn) {
		serverAddr.local = c.LocalAddr()
		serverAddr.remote = c.RemoteAddr()
		for {
			bs := make([]byte, 4)
			_, err := c.Read(bs)
			if err == io.EOF {
				return
			}
			require.NoError(t, err, "error reading in server")

			_, err = c.Write([]byte("pong"))
			require.NoError(t, err, "error writing back in server")
		}
	})
	t.Cleanup(server.Shutdown)
	require.NoError(t, server.Run())

	_, port, err := net.SplitHostPort(server.Address())
	require.NoError(t, err)

	var conn net.Conn
	conn, err = tracertestutil.DialTCP("tcp", "2.2.2.2:"+port)
	require.NoError(t, err, "error connecting to client")
	t.Cleanup(func() {
		conn.Close()
	})

	var incoming, outgoing *network.ConnectionStats
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		_, err = conn.Write([]byte("ping"))
		require.NoError(collect, err)

		bs := make([]byte, 4)
		_, err = conn.Read(bs)
		require.NoError(collect, err)

		conns, cleanup := getConnections(collect, tr)
		defer cleanup()
		t.Log(conns)

		outgoing, _ = findConnection(conn.LocalAddr(), conn.RemoteAddr(), conns)
		incoming, _ = findConnection(serverAddr.local, serverAddr.remote, conns)

		t.Logf("incoming: %+v, outgoing: %+v", incoming, outgoing)

		require.NotNil(collect, outgoing)
		require.NotNil(collect, incoming)
		require.NotNil(collect, outgoing.IPTranslation)
	}, 3*time.Second, 100*time.Millisecond, "failed to get both incoming and outgoing connection")

	assert.True(t, outgoing.IntraHost, "did not find outgoing connection classified as local: %v", outgoing)
	assert.True(t, incoming.IntraHost, "did not find incoming connection classified as local: %v", incoming)
}

func (s *TracerSuite) TestSelfConnect() {
	t := s.T()
	// Enable BPF-based system probe
	cfg := testConfig()
	cfg.TCPConnTimeout = 3 * time.Second
	// TODO filter out connections in ebpfless where the incoming IP:port == outgoing IP:port because
	// packet capture can't trace it properly
	skipEbpflessTodo(t, cfg)

	tr := setupTracer(t, cfg)

	ctx, cancel := context.WithTimeout(t.Context(), 1*time.Minute)
	t.Cleanup(cancel)

	cmd := exec.CommandContext(ctx, "testdata/fork.py")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	cmd.WaitDelay = 10 * time.Second
	stdOutReader, err := cmd.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		cancel()
		if err := cmd.Wait(); err != nil {
			status := cmd.ProcessState.Sys().(syscall.WaitStatus)
			assert.Equal(t, syscall.SIGKILL, status.Signal(), "fork.py output: %s", stderr.String())
		}
	})

	// fork.py prints "<port> <child PID>".
	line, err := bufio.NewReader(stdOutReader).ReadString('\n')
	require.NoError(t, err, "error reading port and child PID from fork.py")
	fields := strings.Fields(line)
	require.Len(t, fields, 2, "unexpected fork.py output %q", line)

	port, err := strconv.ParseUint(fields[0], 10, 16)
	require.NoError(t, err, "could not convert %s to integer port", fields[0])
	childPID64, err := strconv.ParseUint(fields[1], 10, 32)
	require.NoError(t, err, "could not convert %s to integer PID", fields[1])

	parentPID := uint32(cmd.Process.Pid)
	childPID := uint32(childPID64)
	t.Logf("port is %d, parent PID %d, child PID %d", port, parentPID, childPID)

	buildmode := ebpftest.GetBuildMode()
	// The two sides of the self-connection share the 4-tuple and differ only by PID. Once they have
	// exchanged their 3 bytes they are idle, so the client sees each of them in one fetch only: the
	// state skips an active connection whose stats haven't changed since the client's last fetch. The
	// two sides update their stats at slightly different times (the sender's tcp_sendmsg returns after
	// the data has already reached the receiver), so a fetch can land between them and report only
	// one side, after which neither comes back. So keep the latest connection seen for the parent and
	// for the child across fetches, keyed by PID only: other tuple fields such as Direction can differ
	// between fetches, and keying on them would let one side show up twice.
	seen := make(map[uint32]network.ConnectionStats)
	var duplicate string
	// SK reports a single connection carrying both sides' bytes; keep the latest non-empty fetch, since
	// an idle connection is reported in only one fetch.
	var skLatest []network.ConnectionStats
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		allConnections, cleanup := getConnections(collect, tr)
		defer cleanup()
		polled := network.FilterConnections(allConnections, func(cs network.ConnectionStats) bool {
			return cs.SPort == uint16(port) && cs.DPort == uint16(port) && cs.Source.IsLoopback() && cs.Dest.IsLoopback()
		})
		t.Logf("connections in this fetch: %v", polled)

		if buildmode == ebpftest.SK {
			if len(polled) > 0 {
				skLatest = polled
			}
			require.Len(collect, skLatest, 1)
			assert.Equal(collect, 3, int(skLatest[0].Monotonic.SentBytes))
			assert.Equal(collect, 3, int(skLatest[0].Monotonic.RecvBytes))
			return
		}

		// Each side must appear at most once per fetch; a duplicate would otherwise overwrite the
		// first record in seen and hide it. Later fetches may still refresh a side's counters. The
		// failure is sticky: a later fetch must not let the test pass on the stale seen map.
		if duplicate == "" {
			perFetch := make(map[uint32]int)
			for _, c := range polled {
				if c.Pid == parentPID || c.Pid == childPID {
					perFetch[c.Pid]++
				}
			}
			for pid, n := range perFetch {
				if n > 1 {
					duplicate = fmt.Sprintf("PID %d appears %d times in one fetch: %v", pid, n, polled)
				}
			}
		}
		if duplicate != "" {
			assert.Fail(collect, "duplicate connection in one fetch", duplicate)
			return
		}
		for _, c := range polled {
			if c.Pid == parentPID || c.Pid == childPID {
				seen[c.Pid] = c
			}
		}
		// The parent received the 3 bytes and sent none; the child sent them and received none.
		if parent, ok := seen[parentPID]; assert.True(collect, ok, "no connection for the parent (PID %d); seen: %v", parentPID, seen) {
			assert.Equal(collect, 3, int(parent.Monotonic.RecvBytes), "parent recv bytes")
			assert.Equal(collect, 0, int(parent.Monotonic.SentBytes), "parent sent bytes")
		}
		if child, ok := seen[childPID]; assert.True(collect, ok, "no connection for the child (PID %d); seen: %v", childPID, seen) {
			assert.Equal(collect, 3, int(child.Monotonic.SentBytes), "child sent bytes")
			assert.Equal(collect, 0, int(child.Monotonic.RecvBytes), "child recv bytes")
		}
	}, 5*time.Second, 100*time.Millisecond, "could not find connection(s)")
}

// sets up two udp sockets talking to each other locally.
// returns (listener, dialer)
func setupUDPSockets(t *testing.T, udpnet, ip string) (*net.UDPConn, *net.UDPConn) {
	serverAddr := fmt.Sprintf("%s:%d", ip, 0)

	laddr, err := net.ResolveUDPAddr(udpnet, serverAddr)
	require.NoError(t, err)

	var ln, c *net.UDPConn = nil, nil
	t.Cleanup(func() {
		if ln != nil {
			ln.Close()
		}
		if c != nil {
			c.Close()
		}
	})

	ln, err = net.ListenUDP(udpnet, laddr)
	require.NoError(t, err)

	saddr := ln.LocalAddr().String()

	raddr, err := net.ResolveUDPAddr(udpnet, saddr)
	require.NoError(t, err)

	c, err = net.DialUDP(udpnet, laddr, raddr)
	require.NoError(t, err)

	err = tracertestutil.SetTestDeadline(c)
	require.NoError(t, err)

	return ln, c
}

// recvRaw does one recvfrom with flags on rc, letting the runtime poller wait
// for data so that the connection's read deadline applies.
func recvRaw(rc syscall.RawConn, buf []byte, flags int) (int, error) {
	var n int
	var rerr error
	err := rc.Read(func(fd uintptr) bool {
		for {
			n, _, rerr = syscall.Recvfrom(int(fd), buf, flags)
			if rerr != syscall.EINTR {
				return rerr != syscall.EAGAIN
			}
		}
	})
	if err != nil {
		return 0, err
	}
	return n, rerr
}

func (s *TracerSuite) TestUDPPeekCount() {
	t := s.T()
	t.Run("v4", func(t *testing.T) {
		testUDPPeekCount(t, "udp4", "127.0.0.1")
	})
	t.Run("v6", func(t *testing.T) {
		if !testConfig().CollectUDPv6Conns {
			t.Skip("UDPv6 disabled")
		}
		testUDPPeekCount(t, "udp6", "[::1]")
	})
}
func testUDPPeekCount(t *testing.T, udpnet, ip string) {
	config := testConfig()
	tr := setupTracer(t, config)

	ln, c := setupUDPSockets(t, udpnet, ip)

	msg := []byte("asdf")
	_, err := c.Write(msg)
	require.NoError(t, err)

	require.NoError(t, tracertestutil.SetTestDeadline(ln))
	rawConn, err := ln.SyscallConn()
	require.NoError(t, err)
	buf := make([]byte, 1024)
	n, err := recvRaw(rawConn, buf, syscall.MSG_PEEK)
	require.NoError(t, err)
	require.Equal(t, len(msg), n, "peek")
	n, err = recvRaw(rawConn, buf, 0)
	require.NoError(t, err)
	require.Equal(t, len(msg), n, "receive")

	requireUDPCounters(t, tr, c, len(msg), 1)
}

// TestTCPPeekCount checks that a MSG_PEEK receive on a TCP socket isn't
// counted: peeking at the data and then reading it must count the bytes once.
func (s *TracerSuite) TestTCPPeekCount() {
	t := s.T()
	cfg := testConfig()
	tr := setupTracer(t, cfg)

	msg := []byte("asdf")
	server := tracertestutil.NewTCPServer(func(c net.Conn) {
		c.Write(msg)
		// keep the connection open until the client closes it
		io.Copy(io.Discard, c)
		c.Close()
	})
	t.Cleanup(server.Shutdown)
	require.NoError(t, server.Run())

	c, err := server.Dial()
	require.NoError(t, err)
	defer c.Close()
	require.NoError(t, tracertestutil.SetTestDeadline(c))

	rawConn, err := c.(*net.TCPConn).SyscallConn()
	require.NoError(t, err)
	// TCP may return fewer bytes than were sent, so the peek only needs to see
	// part of the message; the read below then consumes all of it
	n, err := recvRaw(rawConn, make([]byte, len(msg)), syscall.MSG_PEEK)
	require.NoError(t, err)
	require.NotZero(t, n, "peek")
	_, err = io.ReadFull(c, make([]byte, len(msg)))
	require.NoError(t, err)

	// keep the last stats seen across polls, since a poll doesn't necessarily
	// return a connection again once it has stopped changing
	var outgoing *network.ConnectionStats
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		conns, cleanup := getConnections(collect, tr)
		defer cleanup()
		if conn, _ := findConnection(c.LocalAddr(), c.RemoteAddr(), conns); conn != nil {
			outgoing = conn
		}
		if assert.NotNil(collect, outgoing, "connection not found") {
			assert.Equal(collect, len(msg), int(outgoing.Monotonic.RecvBytes), "recv bytes")
		}
	}, 4*time.Second, 100*time.Millisecond, "failed to find connection with expected recv bytes")
}

func (s *TracerSuite) TestUDPPacketSumming() {
	t := s.T()
	t.Run("v4", func(t *testing.T) {
		testUDPPacketSumming(t, "udp4", "127.0.0.1")
	})
	t.Run("v6", func(t *testing.T) {
		if !testConfig().CollectUDPv6Conns {
			t.Skip("UDPv6 disabled")
		}
		testUDPPacketSumming(t, "udp6", "[::1]")
	})
}
func testUDPPacketSumming(t *testing.T, udpnet, ip string) {
	config := testConfig()
	tr := setupTracer(t, config)

	ln, c := setupUDPSockets(t, udpnet, ip)

	msg := []byte("asdf")
	// send UDP packets of increasing length
	for i := range msg {
		_, err := c.Write(msg[:i+1])
		require.NoError(t, err)
	}
	expectedBytes := 1 + 2 + 3 + 4

	buf := make([]byte, 256)
	recvBytes := 0
	for range msg {
		n, _, err := ln.ReadFrom(buf)
		require.NoError(t, err)
		recvBytes += n
	}
	// sanity check: did userspace get all four expected packets?
	require.Equal(t, expectedBytes, recvBytes)

	requireUDPCounters(t, tr, c, expectedBytes, len(msg))
}

// requireUDPCounters waits until the tracer reports the expected counters for
// both directions of the UDP flow on c: the outgoing side sent bytes/packets,
// and the incoming side received the same amounts.
//
// The counters are checked inside the retry loop: eBPFless mode counts
// packets asynchronously from an AF_PACKET ring, so a poll can return the
// connections before all the packets have been processed. The last stats
// seen for each direction are kept across polls, because a poll doesn't
// necessarily return a connection again once it has stopped changing.
func requireUDPCounters(t *testing.T, tr *Tracer, c net.Conn, expectedBytes, expectedPackets int) {
	var outgoing, incoming *network.ConnectionStats
	require.EventuallyWithTf(t, func(collect *assert.CollectT) {
		conns, cleanup := getConnections(collect, tr)
		defer cleanup()

		if conn, _ := findConnection(c.LocalAddr(), c.RemoteAddr(), conns); conn != nil {
			outgoing = conn
		}
		if conn, _ := findConnection(c.RemoteAddr(), c.LocalAddr(), conns); conn != nil {
			incoming = conn
		}

		if assert.NotNil(collect, outgoing, "outgoing connection not found") {
			m := outgoing.Monotonic
			assert.Equal(collect, expectedBytes, int(m.SentBytes), "outgoing sent bytes")
			assert.Equal(collect, 0, int(m.RecvBytes), "outgoing recv bytes")
			assert.Equal(collect, expectedPackets, int(m.SentPackets), "outgoing sent packets")
			assert.Equal(collect, 0, int(m.RecvPackets), "outgoing recv packets")
			assert.True(collect, outgoing.IntraHost, "outgoing intrahost")
		}

		// make sure the inverse values are seen for the other direction
		if assert.NotNil(collect, incoming, "incoming connection not found") {
			m := incoming.Monotonic
			assert.Equal(collect, 0, int(m.SentBytes), "incoming sent bytes")
			assert.Equal(collect, expectedBytes, int(m.RecvBytes), "incoming recv bytes")
			assert.Equal(collect, 0, int(m.SentPackets), "incoming sent packets")
			assert.Equal(collect, expectedPackets, int(m.RecvPackets), "incoming recv packets")
			assert.True(collect, incoming.IntraHost, "incoming intrahost")
		}
	}, 3*time.Second, 100*time.Millisecond, "couldn't find incoming and outgoing connections with the expected counters")
}

func (s *TracerSuite) TestUDPPythonReusePort() {
	t := s.T()
	cfg := testConfig()
	if isPrebuilt(cfg) && kv < kv470 {
		t.Skip("reuseport not supported on prebuilt")
	}

	tr := setupTracer(t, cfg)

	var out string
	var err error
	for i := 0; i < 5; i++ {
		err = func() error {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			out, err = testutil.RunCommandWithContext(ctx, "testdata/reuseport.py")
			if err != nil {
				t.Logf("error running reuseport.py: %s", err)
			}

			return err
		}()

		if err == nil {
			break
		}
	}

	require.NoError(t, err, "error running reuseport.py")

	port, err := strconv.ParseUint(strings.TrimSpace(strings.Split(out, "\n")[0]), 10, 16)
	require.NoError(t, err, "could not convert %s to integer port", out)

	t.Logf("port is %d", port)

	// The byte counters are checked inside the retry loop, not after it. In
	// eBPFless mode the tracer counts packets asynchronously: they reach
	// userspace one TPACKET_V3 block at a time (the afpacket default block
	// timeout) and a goroutine processes them, so all four connections can be
	// visible before the replies have been counted. The 4s window, matching
	// testUDPReusePort, covers both finding the connections and that counting.
	//
	// conns keeps the last-seen copy of each connection across polls, because a
	// connection that has stopped changing isn't necessarily returned again.
	// The stats are stored by value, since cleanup() releases the buffer.
	serverBytes, clientBytes := 3, 6
	conns := map[network.ConnectionTuple]network.ConnectionStats{}
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		allConnections, cleanup := getConnections(collect, tr)
		defer cleanup()
		_conns := network.FilterConnections(allConnections, func(cs network.ConnectionStats) bool {
			return cs.Type == network.UDP &&
				cs.Source.IsLoopback() &&
				cs.Dest.IsLoopback() &&
				(cs.DPort == uint16(port) || cs.SPort == uint16(port))
		})

		for _, c := range _conns {
			conns[c.ConnectionTuple] = c
		}

		t.Log(conns)

		require.Len(collect, conns, 4)

		var incoming, outgoing []network.ConnectionStats
		for _, c := range conns {
			if c.SPort == uint16(port) {
				incoming = append(incoming, c)
			} else if c.DPort == uint16(port) {
				outgoing = append(outgoing, c)
			}
		}

		if assert.Len(collect, incoming, 2, "unable to find incoming connections") {
			for _, c := range incoming {
				assert.Equal(collect, network.INCOMING, c.Direction, "incoming direction")

				// make sure the inverse values are seen for the other message
				assert.Equal(collect, serverBytes, int(c.Monotonic.SentBytes), "incoming sent")
				assert.Equal(collect, clientBytes, int(c.Monotonic.RecvBytes), "incoming recv")
				assert.True(collect, c.IntraHost, "incoming intrahost")
			}
		}

		if assert.Len(collect, outgoing, 2, "unable to find outgoing connections") {
			for _, c := range outgoing {
				assert.Equal(collect, network.OUTGOING, c.Direction, "outgoing direction")

				assert.Equal(collect, clientBytes, int(c.Monotonic.SentBytes), "outgoing sent")
				assert.Equal(collect, serverBytes, int(c.Monotonic.RecvBytes), "outgoing recv")
				assert.True(collect, c.IntraHost, "outgoing intrahost")
			}
		}
	}, 4*time.Second, 100*time.Millisecond, "could not find the 4 expected udp connections with the expected byte counts")
}

func (s *TracerSuite) TestUDPReusePort() {
	t := s.T()
	t.Run("v4", func(t *testing.T) {
		testUDPReusePort(t, "udp4", "127.0.0.1")
	})
	t.Run("v6", func(t *testing.T) {
		if !testConfig().CollectUDPv6Conns {
			t.Skip("UDPv6 disabled")
		}
		testUDPReusePort(t, "udp6", "[::1]")
	})
}

func testUDPReusePort(t *testing.T, udpnet string, ip string) {
	cfg := testConfig()
	if isPrebuilt(cfg) && kv < kv470 {
		t.Skip("reuseport not supported on prebuilt")
	}

	tr := setupTracer(t, cfg)

	createReuseServer := func(port int) *UDPServer {
		return &UDPServer{
			network: udpnet,
			lc: &net.ListenConfig{
				Control: func(_, _ string, c syscall.RawConn) error {
					var opErr error
					err := c.Control(func(fd uintptr) {
						opErr = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_REUSEPORT, 1)
					})
					if err != nil {
						return err
					}
					return opErr
				},
			},
			address: fmt.Sprintf("%s:%d", ip, port),
			onMessage: func(_ []byte, _ int) []byte {
				return genPayload(serverMessageSize)
			},
		}
	}

	s1 := createReuseServer(0)
	err := s1.Run(t.Context(), clientMessageSize)
	assignedPort := s1.ln.LocalAddr().(*net.UDPAddr).Port
	require.NoError(t, err)
	t.Cleanup(s1.Shutdown)

	s2 := createReuseServer(assignedPort)
	err = s2.Run(t.Context(), clientMessageSize)
	require.NoError(t, err)
	t.Cleanup(s2.Shutdown)

	// Connect to server
	c, err := net.DialTimeout(udpnet, s1.address, 50*time.Millisecond)
	require.NoError(t, err)
	defer c.Close()

	// Write clientMessageSize to server, and read response
	_, err = c.Write(genPayload(clientMessageSize))
	require.NoError(t, err)

	_, err = c.Read(make([]byte, serverMessageSize))
	require.NoError(t, err)

	// Iterate through active connections until we find connection created above, and confirm send + recv counts
	t.Logf("port: %d", assignedPort)

	var incoming, outgoing *network.ConnectionStats
	assert.EventuallyWithT(t, func(ct *assert.CollectT) {
		connections, cleanup := getConnections(ct, tr)
		defer cleanup()

		curIncoming, ok := findConnection(c.RemoteAddr(), c.LocalAddr(), connections)
		if ok {
			incoming = curIncoming
		}
		if assert.NotNil(ct, incoming, "unable to find incoming connection") {
			assert.Equal(ct, network.INCOMING, incoming.Direction)

			// make sure the inverse values are seen for the other message
			assert.Equal(ct, serverMessageSize, int(incoming.Monotonic.SentBytes), "incoming sent")
			assert.Equal(ct, clientMessageSize, int(incoming.Monotonic.RecvBytes), "incoming recv")
			assert.True(ct, incoming.IntraHost, "incoming intrahost")
		}

		curOutgoing, ok := findConnection(c.LocalAddr(), c.RemoteAddr(), connections)
		if ok {
			outgoing = curOutgoing
		}
		if assert.NotNil(ct, outgoing, "unable to find outgoing connection") {
			assert.Equal(ct, network.OUTGOING, outgoing.Direction)

			assert.Equal(ct, clientMessageSize, int(outgoing.Monotonic.SentBytes), "outgoing sent")
			assert.Equal(ct, serverMessageSize, int(outgoing.Monotonic.RecvBytes), "outgoing recv")
			assert.True(ct, outgoing.IntraHost, "outgoing intrahost")
		}
	}, 4*time.Second, 100*time.Millisecond)

	// log the connections at the end in case the test failed
	connections, cleanup := getConnections(t, tr)
	defer cleanup()
	for _, c := range connections.Conns {
		t.Log(c)
	}
}

func (s *TracerSuite) TestDNSStatsWithNAT() {
	t := s.T()
	cfg := testConfig()
	skipEbpflessTodo(t, cfg)
	testutil.IptablesSave(t)
	// Setup a NAT rule to translate 2.2.2.2 to 2.2.2.4 and issue a DNS request to 2.2.2.2
	cmds := []string{"iptables -t nat -A OUTPUT -d 2.2.2.2 -j DNAT --to-destination 2.2.2.4"}
	testutil.RunCommands(t, cmds, false)

	dnsNs, err := vnetns.GetFromName(netlinktestutil.SetupVethPair(t))
	require.NoError(t, err)
	t.Cleanup(func() { _ = dnsNs.Close() })
	var conn net.PacketConn
	require.NoError(t, netns.WithNS(dnsNs, func() (err error) {
		conn, err = net.ListenPacket("udp", "2.2.2.4:53")
		return err
	}))
	t.Cleanup(func() { _ = conn.Close() })
	go func() {
		srv := &dns.Server{
			PacketConn: conn,
			Handler: dns.HandlerFunc(func(w dns.ResponseWriter, m *dns.Msg) {
				_ = w.WriteMsg(new(dns.Msg).SetReply(m))
			}),
		}
		if err := srv.ActivateAndServe(); err != nil && !errors.Is(err, net.ErrClosed) {
			t.Errorf("DNS server: %v", err)
		}
	}()

	cfg.CollectDNSStats = true
	cfg.DNSTimeout = 1 * time.Second
	tr := setupTracer(t, cfg)

	t.Logf("requesting golang.com@2.2.2.2 with conntrack type: %T", tr.conntracker)
	testDNSStats(t, tr, "golang.org", 1, 0, 0, "2.2.2.2")
}

func iptablesWrapper(t *testing.T, f func()) {
	iptables, err := exec.LookPath("iptables")
	require.NoError(t, err)

	// Init iptables rule to simulate packet loss
	rule := "INPUT --source 127.0.0.1 -j DROP"
	create := strings.Fields("-I " + rule)

	state := testutil.IptablesSave(t)
	defer testutil.IptablesRestore(t, state)
	createCmd := exec.Command(iptables, create...)
	err = createCmd.Run()
	require.NoError(t, err)

	f()
}

// sendUDPToExternalDNS sends a single DNS query datagram to dest:53 and returns the
// local address used, without waiting for a reply. The gateway lookup tests only need the
// tracer to observe an outgoing flow that is routed through a gateway; they never use the
// response. Waiting for an answer from a real public resolver made them depend on external
// internet connectivity, which is flaky on CI VMs (i/o timeout).
func sendUDPToExternalDNS(dest net.IP) (string, int, error) {
	conn, err := net.DialUDP("udp", nil, &net.UDPAddr{IP: dest, Port: 53})
	if err != nil {
		return "", 0, err
	}
	defer conn.Close()

	msg := new(dns.Msg)
	msg.SetQuestion(dns.Fqdn("google.com"), dns.TypeA)
	msg.RecursionDesired = true
	payload, err := msg.Pack()
	if err != nil {
		return "", 0, err
	}
	if _, err := conn.Write(payload); err != nil {
		return "", 0, err
	}

	local := conn.LocalAddr().(*net.UDPAddr)
	return local.IP.String(), local.Port, nil
}

func ipRouteGet(t *testing.T, from, dest string, iif *net.Interface) *net.Interface {
	ipRouteGetOut := regexp.MustCompile(`dev\s+([^\s/]+)`)

	args := []string{"route", "get"}
	if len(from) > 0 {
		args = append(args, "from", from)
	}
	args = append(args, dest)
	if iif != nil {
		args = append(args, "iif", iif.Name)
	}
	cmd := exec.Command("ip", args...)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "ip command returned error, output: %s", out)
	t.Log(strings.Join(cmd.Args, " "))
	t.Log(string(out))

	matches := ipRouteGetOut.FindSubmatch(out)
	require.Len(t, matches, 2, string(out))
	dev := string(matches[1])
	ifi, err := net.InterfaceByName(dev)
	require.NoError(t, err)
	return ifi
}

type SyscallConn interface {
	net.Conn
	SyscallConn() (syscall.RawConn, error)
}

func (s *TracerSuite) TestSendfileRegression() {
	t := s.T()
	// Start tracer
	cfg := testConfig()
	tr := setupTracer(t, cfg)

	// Create temporary file
	tmpdir := t.TempDir()
	tmpfilePath := filepath.Join(tmpdir, "sendfile_source")
	tmpfile, err := os.Create(tmpfilePath)
	require.NoError(t, err)

	n, err := tmpfile.Write(genPayload(clientMessageSize))
	require.NoError(t, err)
	require.Equal(t, clientMessageSize, n)

	// Grab file size
	stat, err := tmpfile.Stat()
	require.NoError(t, err)
	fsize := int(stat.Size())

	testSendfileServer := func(t *testing.T, c SyscallConn, connType network.ConnectionType, family network.ConnectionFamily, rcvdFunc func() int64) {
		_, err = tmpfile.Seek(0, 0)
		require.NoError(t, err)

		// Send file contents via SENDFILE(2)
		n, err = sendFile(t, c, tmpfile, nil, fsize)
		require.NoError(t, err)
		require.Equal(t, fsize, n)

		// Verify that our server received the contents of the file
		c.Close()
		require.Eventually(t, func() bool {
			return int64(clientMessageSize) == rcvdFunc()
		}, 3*time.Second, 100*time.Millisecond, "TCP server didn't receive data")

		t.Logf("looking for connections %+v <-> %+v", c.LocalAddr(), c.RemoteAddr())
		var outConn, inConn *network.ConnectionStats
		// Keep polling until the bytes are accounted for, not just until both
		// connections exist. In eBPFless mode the tracer builds connections from
		// captured packets, which reach userspace one TPACKET_V3 block at a time
		// (64ms block retire timeout). The handshake can arrive in one block and the
		// payload in a later one, so for a short time both connections exist with
		// zero bytes.
		assert.EventuallyWithT(t, func(ct *assert.CollectT) {
			conns, cleanup := getConnections(ct, tr)
			defer cleanup()
			if newOutConn := network.FirstConnection(conns, network.ByType(connType), network.ByFamily(family), network.ByTuple(c.LocalAddr(), c.RemoteAddr())); newOutConn != nil {
				outConn = newOutConn
			}
			if newInConn := network.FirstConnection(conns, network.ByType(connType), network.ByFamily(family), network.ByTuple(c.RemoteAddr(), c.LocalAddr())); newInConn != nil {
				inConn = newInConn
			}
			require.NotNil(ct, outConn, "couldn't find outgoing connection used by sendfile(2)")
			require.NotNil(ct, inConn, "couldn't find incoming connection used by sendfile(2)")
			assert.Equal(ct, int64(clientMessageSize), int64(outConn.Monotonic.SentBytes), "sendfile sent bytes wasn't properly traced")
			assert.InDelta(ct, int64(clientMessageSize), int64(inConn.Monotonic.RecvBytes), 1, "sendfile recv bytes wasn't properly traced")
		}, 3*time.Second, 100*time.Millisecond, "couldn't find connections used by sendfile(2) with all bytes traced")

		if connType == network.UDP && outConn != nil && inConn != nil {
			assert.Equalf(t, int64(1), int64(outConn.Monotonic.SentPackets), "sendfile UDP should send exactly 1 packet")
			assert.Equalf(t, int64(0), int64(outConn.Monotonic.RecvPackets), "sendfile outConn shouldn't have any RecvPackets")
			assert.Equalf(t, int64(1), int64(inConn.Monotonic.RecvPackets), "sendfile UDP should recv exactly 1 packet")
			assert.Equalf(t, int64(0), int64(inConn.Monotonic.SentPackets), "sendfile inConn shouldn't have any SentPackets")
		}
	}

	for _, family := range []network.ConnectionFamily{network.AFINET, network.AFINET6} {
		t.Run(family.String(), func(t *testing.T) {
			t.Run("TCP", func(t *testing.T) {
				// Start TCP server
				var rcvd atomic.Int64
				server := tracertestutil.NewTCPServerOnAddress("", func(c net.Conn) {
					n, _ := io.Copy(io.Discard, c)
					rcvd.Add(int64(n))
					c.Close()
				})
				server.Network = "tcp" + strings.TrimPrefix(family.String(), "v")
				t.Cleanup(server.Shutdown)
				require.NoError(t, server.Run())

				// Connect to TCP server
				c, err := tracertestutil.DialTCP("tcp", server.Address())
				require.NoError(t, err)

				testSendfileServer(t, c.(*net.TCPConn), network.TCP, family, func() int64 { return rcvd.Load() })
			})
			t.Run("UDP", func(t *testing.T) {
				if family == network.AFINET6 && !cfg.CollectUDPv6Conns {
					t.Skip("UDPv6 disabled")
				}
				if isPrebuilt(cfg) && kv < kv470 {
					t.Skip("UDP will fail with prebuilt tracer")
				}

				// Start UDP server
				var rcvd atomic.Int64
				server := &UDPServer{
					network: "udp" + strings.TrimPrefix(family.String(), "v"),
					onMessage: func(_ []byte, n int) []byte {
						rcvd.Add(int64(n))
						return nil
					},
				}
				t.Cleanup(server.Shutdown)
				require.NoError(t, server.Run(t.Context(), 1024))

				// Connect to UDP server
				c, err := net.DialTimeout(server.network, server.address, time.Second)
				require.NoError(t, err)

				testSendfileServer(t, c.(*net.UDPConn), network.UDP, family, func() int64 { return rcvd.Load() })
			})
		})
	}

}

func httpSupported() bool {
	return kv >= usmconfig.MinimumKernelVersion
}

func isPrebuilt(cfg *config.Config) bool {
	if cfg.EnableRuntimeCompiler || cfg.EnableCORE || cfg.EnableEbpfless {
		return false
	}
	return true
}

// skipCOREIfBTFFieldMissing skips the test when running under CO-RE if the
// given tcp_sock field is not present in the kernel's BTF. On kernels where
// BTF is incomplete (e.g. Debian 10 with btfhub-provided BTF), the
// LOAD_CONSTANT offset stays at 0 and the BPF code skips the read, so the
// field will always be zero — testing it would be a false failure.
func skipCOREIfBTFFieldMissing(t *testing.T, fields ...string) {
	t.Helper()
	if ebpftest.GetBuildMode() != ebpftest.CORE {
		return
	}
	spec, err := ddbtf.GetKernelSpec()
	if err != nil {
		t.Skipf("BTF not available: %v", err)
	}
	var tcpSock *btf.Struct
	if err := spec.TypeByName("tcp_sock", &tcpSock); err != nil {
		t.Skipf("tcp_sock not found in BTF: %v", err)
	}
	for _, f := range fields {
		if !btfStructHasField(tcpSock.Members, f) {
			t.Skipf("tcp_sock.%s not found in kernel BTF — CO-RE offset unavailable", f)
		}
	}
}

// btfStructHasField searches for a field by name in BTF members, recursing
// into anonymous structs/unions (matches production findFieldOffset logic).
func btfStructHasField(members []btf.Member, name string) bool {
	for _, m := range members {
		if m.Name == name {
			return true
		}
		if m.Name == "" {
			var inner []btf.Member
			switch t := m.Type.(type) {
			case *btf.Struct:
				inner = t.Members
			case *btf.Union:
				inner = t.Members
			}
			if btfStructHasField(inner, name) {
				return true
			}
		}
	}
	return false
}

func (s *TracerSuite) TestSendfileError() {
	t := s.T()
	tr := setupTracer(t, testConfig())

	tmpfile, err := os.CreateTemp("", "sendfile_source")
	require.NoError(t, err)
	t.Cleanup(func() { os.Remove(tmpfile.Name()) })

	n, err := tmpfile.Write(genPayload(clientMessageSize))
	require.NoError(t, err)
	require.Equal(t, clientMessageSize, n)
	_, err = tmpfile.Seek(0, 0)
	require.NoError(t, err)

	server := tracertestutil.NewTCPServer(func(c net.Conn) {
		_, _ = io.Copy(io.Discard, c)
		c.Close()
	})
	require.NoError(t, server.Run())
	t.Cleanup(server.Shutdown)

	c, err := server.Dial()
	require.NoError(t, err)

	// Send file contents via SENDFILE(2)
	offset := int64(math.MaxInt64 - 1)
	_, err = sendFile(t, c.(*net.TCPConn), tmpfile, &offset, 10)
	require.Error(t, err)

	c.Close()

	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		conns, cleanup := getConnections(collect, tr)
		defer cleanup()
		conn, ok := findConnection(c.LocalAddr(), c.RemoteAddr(), conns)
		require.True(collect, ok)
		require.Equalf(collect, int64(0), int64(conn.Monotonic.SentBytes), "sendfile data wasn't properly traced")
	}, 3*time.Second, 100*time.Millisecond, "couldn't find connection used by sendfile(2)")
}

func sendFile(t *testing.T, c SyscallConn, f *os.File, offset *int64, count int) (int, error) {
	// Send payload using SENDFILE(2) syscall
	rawConn, err := c.SyscallConn()
	require.NoError(t, err)
	var n int
	var serr error
	err = rawConn.Control(func(fd uintptr) {
		n, serr = syscall.Sendfile(int(fd), int(f.Fd()), offset, count)
	})
	if err != nil {
		return 0, err
	}
	return n, serr
}

func (s *TracerSuite) TestShortWrite() {
	t := s.T()
	tr := setupTracer(t, testConfig())

	exit := make(chan struct{})
	read := make(chan struct{})

	server := tracertestutil.NewTCPServer(func(c net.Conn) {
		// set recv buffer to 0 and don't read
		// to fill up tcp window
		err := c.(*net.TCPConn).SetReadBuffer(0)
		require.NoError(t, err)
		select {
		case <-read:
		case <-exit:
		}

		_, err = io.Copy(io.Discard, c)
		require.NoError(t, err)

		c.Close()
	})
	require.NoError(t, server.Run())
	t.Cleanup(func() {
		close(exit)
		server.Shutdown()
	})

	sk, err := unix.Socket(syscall.AF_INET, syscall.SOCK_STREAM|syscall.SOCK_NONBLOCK, 0)
	require.NoError(t, err)
	f := os.NewFile(uintptr(sk), "")
	t.Cleanup(func() { f.Close() })

	err = unix.SetsockoptInt(sk, syscall.SOL_SOCKET, syscall.SO_SNDBUF, 5000)
	require.NoError(t, err)

	sndBufSize, err := unix.GetsockoptInt(sk, syscall.SOL_SOCKET, syscall.SO_SNDBUF)
	require.NoError(t, err)
	require.GreaterOrEqual(t, sndBufSize, 5000)

	var sa unix.SockaddrInet4
	host, portStr, err := net.SplitHostPort(server.Address())
	require.NoError(t, err)
	copy(sa.Addr[:], net.ParseIP(host).To4())
	port, err := strconv.ParseInt(portStr, 10, 32)
	require.NoError(t, err)
	sa.Port = int(port)

	err = unix.Connect(sk, &sa)
	if syscall.EINPROGRESS != err {
		require.NoError(t, err)
	}

	var wfd unix.FdSet
	wfd.Zero()
	wfd.Set(sk)
	tv := unix.NsecToTimeval(int64((5 * time.Second).Nanoseconds()))
	nfds, err := unix.Select(sk+1, nil, &wfd, nil, &tv)
	require.NoError(t, err)
	require.Equal(t, 1, nfds)

	var written int
	done := false
	var sent uint64
	toSend := sndBufSize / 2
	for i := 0; i < 100; i++ {
		written, err = unix.Write(sk, genPayload(toSend))
		if errors.Is(err, syscall.EAGAIN) || errors.Is(err, syscall.EWOULDBLOCK) {
			// Short write, send buffer is completely full
			done = true
			break
		}
		require.NoError(t, err)
		require.Greater(t, written, 0)
		sent += uint64(written)
		t.Logf("sent: %v", sent)
		if written < toSend {
			// Short write, partial write
			done = true
			break
		}
	}

	require.True(t, done)

	c, err := net.FileConn(f)
	require.NoError(t, err)
	t.Cleanup(func() { c.Close() })

	unix.Shutdown(sk, unix.SHUT_WR)
	close(read)

	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		conns, cleanup := getConnections(collect, tr)
		defer cleanup()
		conn, ok := findConnection(c.LocalAddr(), c.RemoteAddr(), conns)
		require.True(collect, ok)

		assert.GreaterOrEqual(collect, conn.Monotonic.SentBytes, sent)
	}, 10*time.Second, 100*time.Millisecond, "couldn't find connection used by short write")
}

func (s *TracerSuite) TestKprobeAttachWithKprobeEvents() {
	t := s.T()
	cfg := config.New()
	skipOnEbpflessNotSupported(t, cfg)
	cfg.AttachKprobesWithKprobeEventsABI = true

	tr := setupTracer(t, cfg)

	if tr.ebpfTracer.Type() == connection.TracerTypeFentry {
		t.Skip("skipped on fentry")
	}
	if tr.ebpfTracer.Type() == connection.TracerTypeSK {
		t.Skip("skipped on sk")
	}

	cmd := []string{"curl", "-k", "-o/dev/null", "example.com"}
	exec.Command(cmd[0], cmd[1:]...).Run()

	stats := ebpftelemetry.GetProbeStats()
	require.NotNil(t, stats)

	key := "p_tcp_sendmsg_hits"
	hitCount, ok := stats[key]
	require.True(t, ok)
	fmt.Printf("%s = %d\n", key, hitCount)

	assert.Greater(t, hitCount, uint64(0))
}

func (s *TracerSuite) TestBlockingReadCounts() {
	t := s.T()
	tr := setupTracer(t, testConfig())
	ch := make(chan struct{})
	server := tracertestutil.NewTCPServer(func(c net.Conn) {
		defer tracertestutil.GracefulCloseTCP(c)
		_, err := c.Write([]byte("foo"))
		require.NoError(t, err, "error writing to client")
		time.Sleep(time.Second)
		_, err = c.Write([]byte("foo"))
		require.NoError(t, err, "error writing to client")
	})

	require.NoError(t, server.Run())
	t.Cleanup(server.Shutdown)
	t.Cleanup(func() { close(ch) })

	c, err := server.Dial()
	require.NoError(t, err)
	defer tracertestutil.GracefulCloseTCP(c)

	rawConn, err := c.(syscall.Conn).SyscallConn()
	require.NoError(t, err, "error getting raw conn")

	// set the socket to blocking as the MSG_WAITALL
	// option used later on for reads only works for
	// blocking sockets
	// also set a timeout on the reads to not wait
	// forever
	rawConn.Control(func(fd uintptr) {
		err = syscall.SetNonblock(int(fd), false)
		require.NoError(t, err, "could not set socket to blocking")
		err = syscall.SetsockoptTimeval(int(fd), syscall.SOL_SOCKET, syscall.SO_RCVTIMEO, &syscall.Timeval{Sec: 5})
		require.NoError(t, err, "could not set read timeout on socket")
	})

	read := 0
	buf := make([]byte, 6)
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		var n int
		readErr := rawConn.Read(func(fd uintptr) bool {
			n, _, err = syscall.Recvfrom(int(fd), buf[read:], syscall.MSG_WAITALL)
			return true
		})

		require.NoError(collect, err, "error reading from connection")
		require.NoError(collect, readErr, "error from raw conn")

		read += n
		t.Logf("read %d", read)
		assert.Equal(collect, 6, read)
	}, 10*time.Second, 100*time.Millisecond, "failed to get required bytes")

	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		connections, cleanup := getConnections(collect, tr)
		defer cleanup()
		conn, found := findConnection(c.(*net.TCPConn).LocalAddr(), c.(*net.TCPConn).RemoteAddr(), connections)
		require.True(collect, found)
		require.InDelta(collect, uint64(read), conn.Monotonic.RecvBytes, 1)
	}, 3*time.Second, 100*time.Millisecond)
}

func (s *TracerSuite) TestPreexistingConnectionDirection() {
	t := s.T()
	// Start the client and server before we enable the system probe to test that the tracer picks
	// up the pre-existing connection
	server := tracertestutil.NewTCPServer(func(c net.Conn) {
		r := bufio.NewReader(c)
		for {
			if _, err := r.ReadBytes(byte('\n')); err != nil {
				assert.ErrorIs(t, err, io.EOF, "exited server loop with error that is not EOF")
				break
			}
			_, _ = c.Write(genPayload(serverMessageSize))
		}
		tracertestutil.GracefulCloseTCP(c)
	})
	t.Cleanup(server.Shutdown)
	require.NoError(t, server.Run())

	c, err := server.Dial()
	require.NoError(t, err)
	t.Cleanup(func() { c.Close() })

	_, err = c.Write(genPayload(clientMessageSize))
	require.NoError(t, err)
	r := bufio.NewReader(c)
	_, _ = r.ReadBytes(byte('\n'))

	// Enable BPF-based system probe
	tr := setupTracer(t, testConfig())

	// Byte counts are checked exactly, except:
	//   - in eBPF-less, which misses the first packets of a connection that existed before it
	//     started, while the connection is still in connStatAttempted, so they aren't checked;
	//   - where the fentry tracer may undercount bytes (see fentryMayUndercountBytes), so only
	//     upper bounds are checked: a skipped fexit run can only lose bytes, never add them.
	// The direction and ports don't depend on byte counting.
	maxBytes := !tr.config.EnableEbpfless && fentryMayUndercountBytes(tr)
	exactBytes := !tr.config.EnableEbpfless && !maxBytes
	if maxBytes {
		t.Logf("checking only upper bounds on byte counts for the %s tracer on this kernel", ebpftest.GetBuildMode())
	}

	// Write more data so that the tracer will notice the connection
	_, err = c.Write(genPayload(clientMessageSize))
	require.NoError(t, err)
	_, err = r.ReadBytes(byte('\n'))
	require.NoError(t, err)

	tracertestutil.GracefulCloseTCP(c)

	var incoming, outgoing *network.ConnectionStats
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		connections, cleanup := getConnections(collect, tr)
		defer cleanup()
		newOutgoing, _ := findConnection(c.LocalAddr(), c.RemoteAddr(), connections)
		if newOutgoing != nil {
			outgoing = newOutgoing
		}
		newIncoming, _ := findConnection(c.RemoteAddr(), c.LocalAddr(), connections)
		if newIncoming != nil {
			incoming = newIncoming
		}

		require.NotNil(collect, outgoing)
		require.NotNil(collect, incoming)
		require.True(collect, incoming != nil && outgoing != nil)

		m := outgoing.Monotonic
		switch {
		case exactBytes:
			assert.Equal(collect, clientMessageSize, int(m.SentBytes))
			assert.InDelta(collect, serverMessageSize, int(m.RecvBytes), 1)
		case maxBytes:
			// The +1 allows for the FIN, as the InDelta above does.
			assert.LessOrEqual(collect, int(m.SentBytes), clientMessageSize, "outgoing sent bytes over the client payload size")
			assert.LessOrEqual(collect, int(m.RecvBytes), serverMessageSize+1, "outgoing received bytes over the server payload size")
		}
		if !tr.config.EnableEbpfless {
			assert.Equal(collect, os.Getpid(), int(outgoing.Pid))
		}
		assert.Equal(collect, addrPort(server.Address()), int(outgoing.DPort))
		assert.Equal(collect, c.LocalAddr().(*net.TCPAddr).Port, int(outgoing.SPort))
		assert.Equal(collect, network.OUTGOING, outgoing.Direction)

		m = incoming.Monotonic
		switch {
		case exactBytes:
			assert.InDelta(collect, clientMessageSize, int(m.RecvBytes), 1)
			assert.Equal(collect, serverMessageSize, int(m.SentBytes))
		case maxBytes:
			assert.LessOrEqual(collect, int(m.RecvBytes), clientMessageSize+1, "incoming received bytes over the client payload size")
			assert.LessOrEqual(collect, int(m.SentBytes), serverMessageSize, "incoming sent bytes over the server payload size")
		}
		if !tr.config.EnableEbpfless {
			assert.Equal(collect, os.Getpid(), int(incoming.Pid))
		}
		assert.Equal(collect, addrPort(server.Address()), int(incoming.SPort))
		assert.Equal(collect, c.LocalAddr().(*net.TCPAddr).Port, int(incoming.DPort))
		assert.Equal(collect, network.INCOMING, incoming.Direction)
	}, 3*time.Second, 100*time.Millisecond, "could not find connection incoming and outgoing connections")

}

// fentryMayUndercountBytes reports whether the fentry tracer can report short byte counts for any
// connection: on 7.0+ kernels, the kernel skips a fentry/fexit program when an earlier run of it
// on the same CPU was preempted, and the bytes of the skipped call are lost. From 7.0, full and
// lazy are the only preemption models on x86-64 and arm64: PREEMPT_NONE and PREEMPT_VOLUNTARY
// can't be selected where the architecture supports lazy preemption.
func fentryMayUndercountBytes(tr *Tracer) bool {
	if tr.ebpfTracer.Type() != connection.TracerTypeFentry {
		return false
	}
	kv, err := kernel.HostVersion()
	return err == nil && kv >= kernel.VersionCode(7, 0, 0)
}

func (s *TracerSuite) TestPreexistingEmptyIncomingConnectionDirection() {
	t := s.T()

	// The ebpf tracer uses this to ensure it drops pre-existing connections
	// that close empty (with no data), because they are difficult to track.
	// However, in ebpfless they are easy to track, so disable this test.
	// For more context, see PR #31100
	skipOnEbpflessNotSupported(t, testConfig())
	if ebpftest.GetBuildMode() == ebpftest.SK {
		t.Skip("SK tracer easily finds existing connections")
	}

	t.Run("ringbuf_enabled", func(t *testing.T) {
		if features.HaveMapType(ebpf.RingBuf) != nil {
			t.Skip("skipping test as ringbuffers are not supported on this kernel")
		}
		c := testConfig()
		c.NPMRingbuffersEnabled = true
		testPreexistingEmptyIncomingConnectionDirection(t, c)
	})
	t.Run("ringbuf_disabled", func(t *testing.T) {
		c := testConfig()
		c.NPMRingbuffersEnabled = false
		testPreexistingEmptyIncomingConnectionDirection(t, c)
	})
}

func testPreexistingEmptyIncomingConnectionDirection(t *testing.T, config *config.Config) {
	// Start the client and server before we enable the system probe to test that the tracer picks
	// up the pre-existing connection

	ch := make(chan struct{})
	server := tracertestutil.NewTCPServer(func(c net.Conn) {
		<-ch
		c.Close()
		close(ch)
	})
	require.NoError(t, server.Run())
	t.Cleanup(server.Shutdown)

	c, err := server.Dial()
	require.NoError(t, err)

	// Enable BPF-based system probe
	tr := setupTracer(t, config)

	// close the server connection so the tracer picks it up
	ch <- struct{}{}
	<-ch

	time.Sleep(250 * time.Millisecond)

	conns, cleanup := getConnections(t, tr)
	defer cleanup()
	_, ok := findConnection(c.RemoteAddr(), c.LocalAddr(), conns)
	require.False(t, ok, "expected connection to not be found")
}

// acceptedTCPConnPair opens a loopback TCP connection and returns both ends, closed
// at the end of the test, along with the server and client ports.
func acceptedTCPConnPair(t *testing.T) (client, server net.Conn, serverPort, clientPort uint16) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	return tcpConnPairOn(t, ln)
}

// tcpConnPairOn is acceptedTCPConnPair on the given listener, which it closes at the end of the test
func tcpConnPairOn(t *testing.T, ln net.Listener) (client, server net.Conn, serverPort, clientPort uint16) {
	t.Cleanup(func() { ln.Close() })
	var err error
	accepted := make(chan net.Conn, 1)
	go func() {
		c, err := ln.Accept()
		if err == nil {
			accepted <- c
		}
	}()
	client, err = net.Dial("tcp4", ln.Addr().String())
	require.NoError(t, err)
	t.Cleanup(func() { client.Close() })
	select {
	case server = <-accepted:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "connection not accepted")
	}
	t.Cleanup(func() { server.Close() })
	return client, server, uint16(ln.Addr().(*net.TCPAddr).Port), uint16(client.LocalAddr().(*net.TCPAddr).Port)
}

// TestTCPDualStackIPv4WithIPv6CollectionDisabled checks that an IPv4 client
// accepted by a dual-stack listener is traced as an incoming IPv4 connection
// when IPv6 collection is off. The accepted socket is AF_INET6 with
// IPv4-mapped addresses.
func (s *TracerSuite) TestTCPDualStackIPv4WithIPv6CollectionDisabled() {
	t := s.T()
	if ebpftest.GetBuildMode() == ebpftest.SK {
		t.Skip("SK tracer drops AF_INET6 sockets when IPv6 collection is off")
	}
	if !kernel.IsIPv6Enabled() {
		t.Skip("IPv6 is not enabled on the host")
	}
	newConfig := func() *config.Config {
		cfg := testConfig()
		cfg.CollectTCPv6Conns = false
		cfg.CollectUDPv6Conns = false
		return cfg
	}
	// guess the prebuilt offsets with IPv6 collection off, as at startup with that config,
	// rather than reusing offsets guessed by earlier tests
	offsetguess.TracerOffsets.Reset()
	t.Cleanup(offsetguess.TracerOffsets.Reset)

	t.Run("listener after tracer start", func(t *testing.T) {
		tr := setupTracer(t, newConfig())
		client, server, serverPort, clientPort := dualStackTCPConnPair(t)
		exchangeDualStackTCP(t, client, server)
		requireIncomingIPv4ServerConn(t, tr, serverPort, clientPort)
	})

	t.Run("listener before tracer start", func(t *testing.T) {
		skipOnEbpflessNotSupported(t, newConfig())
		// the connection exists before the tracer starts, so its direction
		// comes from the port bindings read at startup
		client, server, serverPort, clientPort := dualStackTCPConnPair(t)
		tr := setupTracer(t, newConfig())
		exchangeDualStackTCP(t, client, server)
		requireIncomingIPv4ServerConn(t, tr, serverPort, clientPort)
	})
}

// TestTCPIPv4WithIPv6OffsetGuessFailing checks that the prebuilt tracer still
// loads and traces IPv4 when the IPv6 address offset can't be guessed and IPv6
// collection is off, and that the guess stays required when it is on.
func (s *TracerSuite) TestTCPIPv4WithIPv6OffsetGuessFailing() {
	t := s.T()
	if ebpftest.GetBuildMode() != ebpftest.Prebuilt {
		t.Skip("only the prebuilt tracer uses guessed offsets")
	}
	if !kernel.IsIPv6Enabled() {
		t.Skip("IPv6 is not enabled on the host")
	}

	for _, tc := range []struct {
		name string
		dial func(string, time.Duration) (net.Conn, error)
	}{
		{
			name: "IPv6 socket creation blocked",
			dial: func(string, time.Duration) (net.Conn, error) {
				return nil, &net.OpError{Op: "dial", Net: "tcp6", Err: os.NewSyscallError("socket", syscall.EAFNOSUPPORT)}
			},
		},
		{
			name: "no tcp_v6_connect event",
			dial: func(string, time.Duration) (net.Conn, error) {
				return nil, errors.New("not dialed")
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			origDial := offsetguess.DialTCPv6
			offsetguess.DialTCPv6 = tc.dial
			offsetguess.TracerOffsets.Reset()
			t.Cleanup(func() {
				offsetguess.DialTCPv6 = origDial
				offsetguess.TracerOffsets.Reset()
			})

			v6Cfg := testConfig()
			v6Cfg.CollectTCPv6Conns = true
			_, err := offsetguess.TracerOffsets.Offsets(v6Cfg)
			require.Error(t, err, "the IPv6 offset guess must stay required with IPv6 collection on")
			offsetguess.TracerOffsets.Reset()

			cfg := testConfig()
			cfg.CollectTCPv6Conns = false
			cfg.CollectUDPv6Conns = false
			consts, err := offsetguess.TracerOffsets.Offsets(cfg)
			require.NoError(t, err)
			found := false
			for _, c := range consts {
				switch c.Name {
				case "ipv6_addr_offset_known", "offset_daddr_ipv6":
					assert.Equal(t, uint64(0), c.Value, c.Name)
					found = found || c.Name == "ipv6_addr_offset_known"
				}
			}
			require.True(t, found, "ipv6_addr_offset_known constant not set")

			tr := setupTracer(t, cfg)
			client, server, serverPort, clientPort := acceptedTCPConnPair(t)
			exchangeDualStackTCP(t, client, server)
			requireIncomingIPv4ServerConn(t, tr, serverPort, clientPort)
		})
	}
}

// dualStackTCPConnPair connects from 127.0.0.1 to a listener on [::] and
// returns both ends along with the server and client ports.
func dualStackTCPConnPair(t *testing.T) (client, server net.Conn, serverPort, clientPort uint16) {
	ln, err := net.Listen("tcp", "[::]:0")
	require.NoError(t, err)
	t.Cleanup(func() { ln.Close() })
	accepted := make(chan net.Conn, 1)
	go func() {
		c, err := ln.Accept()
		if err == nil {
			accepted <- c
		}
	}()
	port := ln.Addr().(*net.TCPAddr).Port
	client, err = net.Dial("tcp4", fmt.Sprintf("127.0.0.1:%d", port))
	require.NoError(t, err)
	t.Cleanup(func() { client.Close() })
	select {
	case server = <-accepted:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "connection not accepted")
	}
	t.Cleanup(func() { server.Close() })
	require.True(t, server.LocalAddr().(*net.TCPAddr).IP.To4() != nil, "expected an IPv4-mapped local address, got %s", server.LocalAddr())
	return client, server, uint16(port), uint16(client.LocalAddr().(*net.TCPAddr).Port)
}

const (
	dualStackRequest = "request\n"
	dualStackReply   = "a longer reply\n"
)

func exchangeDualStackTCP(t *testing.T, client, server net.Conn) {
	_, err := client.Write([]byte(dualStackRequest))
	require.NoError(t, err)
	buf := make([]byte, 64)
	require.NoError(t, server.SetReadDeadline(time.Now().Add(5*time.Second)))
	_, err = io.ReadFull(server, buf[:len(dualStackRequest)])
	require.NoError(t, err)
	_, err = server.Write([]byte(dualStackReply))
	require.NoError(t, err)
	require.NoError(t, client.SetReadDeadline(time.Now().Add(5*time.Second)))
	_, err = io.ReadFull(client, buf[:len(dualStackReply)])
	require.NoError(t, err)
}

func requireIncomingIPv4ServerConn(t *testing.T, tr *Tracer, serverPort, clientPort uint16) {
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		connections, cleanup := getConnections(ct, tr)
		defer cleanup()
		conns := network.FilterConnections(connections, func(cs network.ConnectionStats) bool {
			return cs.Type == network.TCP && cs.SPort == serverPort && cs.DPort == clientPort
		})
		require.Len(ct, conns, 1)
		c := conns[0]
		assert.Equal(ct, network.AFINET, c.Family, "family: %s", c)
		assert.Equal(ct, network.INCOMING, c.Direction, "direction: %s", c)
		assert.Equal(ct, "127.0.0.1", c.Source.String())
		assert.Equal(ct, "127.0.0.1", c.Dest.String())
		assert.Equal(ct, uint64(len(dualStackReply)), c.Monotonic.SentBytes, "sent bytes")
		assert.Equal(ct, uint64(len(dualStackRequest)), c.Monotonic.RecvBytes, "received bytes")
	}, 3*time.Second, 100*time.Millisecond)
}

// TestTCPAcceptedConnectionOngoingConnectPid checks the tcp_ongoing_connect_pid
// entry made for an accepted connection: it must be keyed with a zero pid, like
// tcp_close and tcp_done look it up, hold the accepting process's pid, and be
// removed when the connection closes. Otherwise tcp_done can't attribute a
// server-side failure to the accepting process, and the entry lingers until the
// userspace cleaner's TTL.
func (s *TracerSuite) TestTCPAcceptedConnectionOngoingConnectPid() {
	t := s.T()
	cfg := testConfig()
	skipEbpflessTodo(t, cfg)
	if ebpftest.GetBuildMode() == ebpftest.SK {
		t.Skip("SK tracer doesn't use tcp_ongoing_connect_pid")
	}
	tr := setupTracer(t, cfg)
	ongoing, err := tr.GetMap(probes.TCPOngoingConnectPid)
	require.NoError(t, err)

	client, server, serverPort, clientPort := acceptedTCPConnPair(t)

	type entry struct {
		key netebpf.SkpConn
		val netebpf.PidTs
	}
	// entries for the accepted socket: local port = server port
	acceptedEntries := func() ([]entry, error) {
		var entries []entry
		var key netebpf.SkpConn
		var val netebpf.PidTs
		it := ongoing.Iterate()
		for it.Next(&key, &val) {
			if key.Tup.Sport == serverPort && key.Tup.Dport == clientPort {
				entries = append(entries, entry{key, val})
			}
		}
		return entries, it.Err()
	}

	entries, err := acceptedEntries()
	require.NoError(t, err)
	require.Len(t, entries, 1, "expected one tcp_ongoing_connect_pid entry for the accepted socket")
	assert.Zero(t, entries[0].key.Tup.Pid, "accepted socket's entry must be keyed with a zero pid")
	assert.Equal(t, os.Getpid(), int(entries[0].val.Tgid>>32), "accepted socket's entry must hold the accepting process's pid")

	require.NoError(t, client.Close())
	require.NoError(t, server.Close())
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		entries, err := acceptedEntries()
		require.NoError(ct, err)
		assert.Empty(ct, entries)
	}, 3*time.Second, 100*time.Millisecond, "tcp_ongoing_connect_pid entry for the accepted socket wasn't removed on close")
}

// TestTCPFailureServerSideReset covers an accepted connection that the client
// resets: the server's socket gets ECONNRESET in tcp_done, which takes the pid
// from the accept-time tcp_ongoing_connect_pid entry, then the server closes it.
// The server side must be reported once, as an established connection with one
// reset, attributed to the accepting process. (On loopback the RST is processed
// in the test process's context, so the pid check alone can't tell the map's pid
// from the current one; TestTCPAcceptedConnectionOngoingConnectPid checks the
// map entry.)
func (s *TracerSuite) TestTCPFailureServerSideReset() {
	t := s.T()
	checkSkipFailureConnectionsTests(t)
	cfg := testConfig()
	cfg.TCPFailedConnectionsEnabled = true
	tr := setupTracer(t, cfg)

	client, server, serverPort, clientPort := acceptedTCPConnPair(t)

	_, err := client.Write([]byte("ping"))
	require.NoError(t, err)
	buf := make([]byte, 4)
	_, err = io.ReadFull(server, buf)
	require.NoError(t, err)

	// closing with SO_LINGER 0 sends an RST
	require.NoError(t, client.(*net.TCPConn).SetLinger(0))
	require.NoError(t, client.Close())
	// Reading the reset clears sk_err, so tcp_close no longer sees the failure:
	// it can only be reported from tcp_done, which is what this test checks.
	// Without this read the test would pass even if tcp_done missed the reset.
	require.NoError(t, server.SetReadDeadline(time.Now().Add(5*time.Second)))
	_, err = server.Read(buf)
	require.ErrorIs(t, err, syscall.ECONNRESET)
	require.NoError(t, server.Close())

	isServerSide := func(cs network.ConnectionStats) bool {
		return cs.Type == network.TCP && cs.SPort == serverPort && cs.DPort == clientPort
	}
	var records []network.ConnectionStats
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		connections, cleanup := getConnections(ct, tr)
		defer cleanup()
		found := network.FilterConnections(connections, isServerSide)
		require.NotEmpty(ct, found)
		records = found
	}, 3*time.Second, 100*time.Millisecond, "server side of the connection not reported")

	for _, r := range records {
		t.Logf("server-side record: %s established=%d closed=%d failures=%v", r, r.Monotonic.TCPEstablished, r.Monotonic.TCPClosed, r.TCPFailures)
	}
	require.Len(t, records, 1, "expected the server side to be reported once")
	r := records[0]
	assert.Equal(t, uint16(1), r.Monotonic.TCPEstablished, "established")
	assert.Equal(t, uint32(1), r.TCPFailures[uint16(syscall.ECONNRESET)], "expected 1 connection reset")
	assert.Equal(t, uint64(4), r.Monotonic.RecvBytes, "received bytes")
	assert.Equal(t, os.Getpid(), int(r.Pid), "pid")

	// a later poll must not report the server side again
	connections, cleanup := getConnections(t, tr)
	defer cleanup()
	assert.Empty(t, network.FilterConnections(connections, isServerSide), "server side reported again")
}

// TestTCPFailureServerSideResetUnread covers an accepted connection whose reset
// the server never reads: tcp_done reports the connection with the reset, and
// sk_err still holds ECONNRESET when the server closes the socket. tcp_close
// must not report that failure again, or it flushes a second, empty record for
// the server side with no direction, which userspace reports as outgoing.
func (s *TracerSuite) TestTCPFailureServerSideResetUnread() {
	t := s.T()
	checkSkipFailureConnectionsTests(t)
	cfg := testConfig()
	cfg.TCPFailedConnectionsEnabled = true
	tr := setupTracer(t, cfg)

	t.Run("ephemeral listening port", func(t *testing.T) {
		testTCPFailureServerSideResetUnread(t, tr, acceptedTCPConnPair)
	})
	// A listener bound to a nonzero port keeps the accepted socket's port when
	// tcp_done closes it, so tcp_close reads the same tuple with every build mode.
	t.Run("bound listening port", func(t *testing.T) {
		testTCPFailureServerSideResetUnread(t, tr, boundPortTCPConnPair)
	})
}

// boundPortTCPConnPair is acceptedTCPConnPair with a listener bound to a port
// chosen beforehand rather than to port 0.
func boundPortTCPConnPair(t *testing.T) (client, server net.Conn, serverPort, clientPort uint16) {
	var ln net.Listener
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		probe, err := net.Listen("tcp4", "127.0.0.1:0")
		require.NoError(ct, err)
		port := probe.Addr().(*net.TCPAddr).Port
		require.NoError(ct, probe.Close())
		ln, err = net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", port))
		require.NoError(ct, err) // another process may take the port in between
	}, 5*time.Second, 10*time.Millisecond, "couldn't bind a free port")
	return tcpConnPairOn(t, ln)
}

func testTCPFailureServerSideResetUnread(t *testing.T, tr *Tracer, connPair func(*testing.T) (net.Conn, net.Conn, uint16, uint16)) {
	client, server, serverPort, clientPort := connPair(t)

	_, err := client.Write([]byte("ping"))
	require.NoError(t, err)
	buf := make([]byte, 4)
	_, err = io.ReadFull(server, buf)
	require.NoError(t, err)

	// closing with SO_LINGER 0 sends an RST, which tcp_done processes on the
	// server socket while it is still open
	require.NoError(t, client.(*net.TCPConn).SetLinger(0))
	require.NoError(t, client.Close())

	isServerSide := func(cs network.ConnectionStats) bool {
		return cs.Type == network.TCP && cs.SPort == serverPort && cs.DPort == clientPort
	}
	var records []network.ConnectionStats
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		connections, cleanup := getConnections(ct, tr)
		defer cleanup()
		found := network.FilterConnections(connections, isServerSide)
		// wait for tcp_done's report, not the connection's active record
		require.True(ct, slices.ContainsFunc(found, func(cs network.ConnectionStats) bool {
			return cs.TCPFailures[uint16(syscall.ECONNRESET)] > 0
		}))
		records = append(records, found...)
	}, 3*time.Second, 100*time.Millisecond, "tcp_done didn't report the server side")

	// Close without reading: a read (or SO_ERROR) would clear sk_err, and then
	// tcp_close wouldn't see the failure at all.
	require.NoError(t, server.Close())

	// tcp_close flushed synchronously in Close, and getConnections flushes the
	// pending closed connections, so one poll collects anything it reported
	connections, cleanup := getConnections(t, tr)
	records = append(records, network.FilterConnections(connections, isServerSide)...)
	cleanup()

	// The SK tracer keeps reporting the reset socket, under the same cookie, until
	// the server closes it, so count connections by cookie. A duplicate flush has
	// a cookie of its own.
	byCookie := make(map[network.StatCookie]network.ConnectionStats)
	for _, r := range records {
		t.Logf("server-side record: %s established=%d closed=%d failures=%v", r, r.Monotonic.TCPEstablished, r.Monotonic.TCPClosed, r.TCPFailures)
		byCookie[r.Cookie] = r
	}
	require.Len(t, byCookie, 1, "expected the server side to be reported once")
	r := records[len(records)-1]
	assert.Equal(t, network.INCOMING, r.Direction, "direction")
	assert.Equal(t, uint16(1), r.Monotonic.TCPEstablished, "established")
	assert.Equal(t, uint32(1), r.TCPFailures[uint16(syscall.ECONNRESET)], "expected 1 connection reset")
	assert.Equal(t, uint64(4), r.Monotonic.RecvBytes, "received bytes")
}

func (s *TracerSuite) TestUDPIncomingDirectionFix() {
	t := s.T()

	server := &UDPServer{
		network: "udp",
		address: "localhost:8125",
		onMessage: func(b []byte, _ int) []byte {
			return b
		},
	}

	cfg := testConfig()
	cfg.ProtocolClassificationEnabled = false
	tr := setupTracer(t, cfg)

	err := server.Run(t.Context(), 64)
	require.NoError(t, err)
	t.Cleanup(server.Shutdown)

	sfd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_DGRAM, syscall.IPPROTO_UDP)
	require.NoError(t, err)
	t.Cleanup(func() { syscall.Close(sfd) })

	err = syscall.Bind(sfd, &syscall.SockaddrInet4{Addr: netip.MustParseAddr("127.0.0.1").As4()})
	require.NoError(t, err)

	err = syscall.Sendto(sfd, []byte("foo"), 0, &syscall.SockaddrInet4{Port: 8125, Addr: netip.MustParseAddr("127.0.0.1").As4()})
	require.NoError(t, err)

	_sa, err := syscall.Getsockname(sfd)
	require.NoError(t, err)
	sa := _sa.(*syscall.SockaddrInet4)
	ap := netip.AddrPortFrom(netip.AddrFrom4(sa.Addr), uint16(sa.Port))
	raddr, err := net.ResolveUDPAddr("udp", server.address)
	require.NoError(t, err)

	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		conns, cleanup := getConnections(collect, tr)
		defer cleanup()
		conn, _ := findConnection(net.UDPAddrFromAddrPort(ap), raddr, conns)
		require.NotNil(collect, conn)
		require.Equal(collect, network.OUTGOING, conn.Direction)
	}, 3*time.Second, 100*time.Millisecond)
}

// TestUnconnectedDualStackUDPReplyIPv4 covers an unconnected AF_INET6 UDP server
// bound to [::] (IPV6_V6ONLY off) that replies to an IPv4 client with sendto, as
// a dual-stack DNS server does. Both directions must land on a single IPv4
// connection: the sent bytes must not be split into a separate IPv6-family record.
func (s *TracerSuite) TestUnconnectedDualStackUDPReplyIPv4() {
	t := s.T()
	if ebpftest.GetBuildMode() == ebpftest.SK {
		// SK keeps one record per socket, labelled with the socket's family, and
		// counts a dual-stack send in both fexit/udp_sendmsg and fexit/udpv6_sendmsg
		t.Skip("SK tracer doesn't track unconnected dual-stack UDP sockets per flow yet")
	}
	cfg := testConfig()
	// Before 4.7 the prebuilt tracer builds the receive tuple from the socket's
	// bound address rather than the packet, so it drops receives on a socket
	// bound to the wildcard address. Without UDPv6 collection (prebuilt on
	// 5.18+), the receive on the AF_INET6 socket isn't traced either. Only the
	// send side can be checked there.
	checkRecv := cfg.CollectUDPv6Conns && !(isPrebuilt(cfg) && kv < kv470)
	tr := setupTracer(t, cfg)

	sfd, err := syscall.Socket(syscall.AF_INET6, syscall.SOCK_DGRAM, syscall.IPPROTO_UDP)
	require.NoError(t, err)
	t.Cleanup(func() { syscall.Close(sfd) })
	require.NoError(t, syscall.SetsockoptInt(sfd, syscall.IPPROTO_IPV6, syscall.IPV6_V6ONLY, 0))
	require.NoError(t, syscall.Bind(sfd, &syscall.SockaddrInet6{}))
	require.NoError(t, syscall.SetsockoptTimeval(sfd, syscall.SOL_SOCKET, syscall.SO_RCVTIMEO, &syscall.Timeval{Sec: 5}))
	sa, err := syscall.Getsockname(sfd)
	require.NoError(t, err)
	serverPort := sa.(*syscall.SockaddrInet6).Port

	client, err := net.DialUDP("udp4", nil, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: serverPort})
	require.NoError(t, err)
	t.Cleanup(func() { client.Close() })
	require.NoError(t, tracertestutil.SetTestDeadline(client))
	clientPort := client.LocalAddr().(*net.UDPAddr).Port

	request := []byte("request")
	_, err = client.Write(request)
	require.NoError(t, err)

	buf := make([]byte, 64)
	n, from, err := syscall.Recvfrom(sfd, buf, 0)
	require.NoError(t, err)
	require.Equal(t, len(request), n)
	// the peer is reported as an IPv4-mapped IPv6 address
	from6, ok := from.(*syscall.SockaddrInet6)
	require.True(t, ok, "expected an AF_INET6 peer address, got %T", from)
	require.True(t, netip.AddrFrom16(from6.Addr).Is4In6(), "expected an IPv4-mapped peer address")

	reply := []byte("a longer reply")
	require.NoError(t, syscall.Sendto(sfd, reply, 0, from6))
	n, err = client.Read(buf)
	require.NoError(t, err)
	require.Equal(t, len(reply), n)

	// A connection is only reported when it has new activity, so accumulate the
	// server-side records across polls, keeping the latest copy of each.
	server := map[network.StatCookie]network.ConnectionStats{}
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		connections, cleanup := getConnections(ct, tr)
		defer cleanup()
		for _, c := range network.FilterConnections(connections, func(cs network.ConnectionStats) bool {
			return cs.Type == network.UDP && cs.SPort == uint16(serverPort) && cs.DPort == uint16(clientPort)
		}) {
			server[c.Cookie] = c
		}
		var v4 []network.ConnectionStats
		for _, c := range server {
			if !assert.Equal(ct, network.AFINET, c.Family, "server connection has the wrong family: %s", c) {
				continue
			}
			v4 = append(v4, c)
		}
		require.Len(ct, v4, 1)
		assert.Equal(ct, "127.0.0.1", v4[0].Source.String())
		assert.Equal(ct, "127.0.0.1", v4[0].Dest.String())
		assert.Equal(ct, uint64(len(reply)), v4[0].Monotonic.SentBytes, "sent bytes")
		if checkRecv {
			assert.Equal(ct, uint64(len(request)), v4[0].Monotonic.RecvBytes, "received bytes")
		}
	}, 3*time.Second, 100*time.Millisecond)
}

// TestUnconnectedDualStackUDPSendSourceOverride covers an unconnected AF_INET6
// UDP socket (IPV6_V6ONLY off) bound to an IPv4-mapped address that sends to an
// IPv4-mapped peer with an IPV6_PKTINFO source override. The kernel sends it as
// IPv4 from the override address, not the bound one, so the send must land on a
// single IPv4 connection with the override as its source.
func (s *TracerSuite) TestUnconnectedDualStackUDPSendSourceOverride() {
	t := s.T()
	if ebpftest.GetBuildMode() == ebpftest.SK {
		t.Skip("SK tracer doesn't track unconnected dual-stack UDP sockets per flow yet")
	}
	cfg := testConfig()
	tr := setupTracer(t, cfg)

	server, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	t.Cleanup(func() { server.Close() })
	require.NoError(t, tracertestutil.SetTestDeadline(server))
	serverPort := server.LocalAddr().(*net.UDPAddr).Port

	mapped := func(a [4]byte) [16]byte { return netip.AddrFrom4(a).As16() }
	bound := [4]byte{127, 0, 0, 1}
	override := [4]byte{127, 0, 0, 2}

	fd, err := unix.Socket(unix.AF_INET6, unix.SOCK_DGRAM, unix.IPPROTO_UDP)
	require.NoError(t, err)
	t.Cleanup(func() { unix.Close(fd) })
	require.NoError(t, unix.SetsockoptInt(fd, unix.IPPROTO_IPV6, unix.IPV6_V6ONLY, 0))
	require.NoError(t, unix.Bind(fd, &unix.SockaddrInet6{Addr: mapped(bound)}))
	sa, err := unix.Getsockname(fd)
	require.NoError(t, err)
	clientPort := sa.(*unix.SockaddrInet6).Port

	payload := []byte("dual-stack send")
	oob := unix.PktInfo6(&unix.Inet6Pktinfo{Addr: mapped(override)})
	to := &unix.SockaddrInet6{Port: serverPort, Addr: mapped(bound)}
	require.NoError(t, unix.Sendmsg(fd, payload, oob, to, 0))

	buf := make([]byte, 64)
	n, from, err := server.ReadFromUDP(buf)
	require.NoError(t, err)
	require.Equal(t, len(payload), n)
	require.Equal(t, "127.0.0.2", from.IP.String(), "the kernel didn't apply the source override")
	require.Equal(t, clientPort, from.Port)

	// A connection is only reported when it has new activity, so accumulate the
	// client-side records across polls, keeping the latest copy of each.
	client := map[network.StatCookie]network.ConnectionStats{}
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		connections, cleanup := getConnections(ct, tr)
		defer cleanup()
		for _, c := range network.FilterConnections(connections, func(cs network.ConnectionStats) bool {
			return cs.Type == network.UDP && cs.SPort == uint16(clientPort) && cs.DPort == uint16(serverPort)
		}) {
			client[c.Cookie] = c
		}
		var v4 []network.ConnectionStats
		for _, c := range client {
			if !assert.Equal(ct, network.AFINET, c.Family, "client connection has the wrong family: %s", c) {
				continue
			}
			v4 = append(v4, c)
		}
		require.Len(ct, v4, 1, "client connections: %v", client)
		assert.Equal(ct, "127.0.0.2", v4[0].Source.String())
		assert.Equal(ct, "127.0.0.1", v4[0].Dest.String())
		assert.Equal(ct, uint64(len(payload)), v4[0].Monotonic.SentBytes, "sent bytes")
	}, 3*time.Second, 100*time.Millisecond)
}

// TestUnconnectedUDPv6SendSourceOverride covers an unconnected AF_INET6 UDP
// socket bound to a full IPv6 address that sends with an IPV6_PKTINFO source
// override. The kernel sends from the override address, not the bound one, so
// the send must land on a single IPv6 connection with the override as its source.
func (s *TracerSuite) TestUnconnectedUDPv6SendSourceOverride() {
	t := s.T()
	if ebpftest.GetBuildMode() == ebpftest.SK {
		t.Skip("SK tracer doesn't track unconnected UDP sockets per flow yet")
	}
	cfg := testConfig()
	if !cfg.CollectUDPv6Conns {
		t.Skip("UDPv6 disabled")
	}

	bound := netip.MustParseAddr("fd00:dd::1")
	override := netip.MustParseAddr("fd00:dd::2")
	// Adding an address that is already present fails, so the test never
	// deletes an address it didn't add.
	for _, addr := range []netip.Addr{bound, override} {
		testutil.RunCommands(t, []string{fmt.Sprintf("ip -6 addr add %s/128 dev lo nodad", addr)}, false)
		t.Cleanup(func() {
			testutil.RunCommands(t, []string{fmt.Sprintf("ip -6 addr del %s/128 dev lo", addr)}, true)
		})
	}

	tr := setupTracer(t, cfg)

	server, err := net.ListenUDP("udp6", &net.UDPAddr{IP: bound.AsSlice()})
	require.NoError(t, err)
	t.Cleanup(func() { server.Close() })
	require.NoError(t, tracertestutil.SetTestDeadline(server))
	serverPort := server.LocalAddr().(*net.UDPAddr).Port

	fd, err := unix.Socket(unix.AF_INET6, unix.SOCK_DGRAM, unix.IPPROTO_UDP)
	require.NoError(t, err)
	t.Cleanup(func() { unix.Close(fd) })
	require.NoError(t, unix.SetsockoptInt(fd, unix.IPPROTO_IPV6, unix.IPV6_V6ONLY, 1))
	require.NoError(t, unix.Bind(fd, &unix.SockaddrInet6{Addr: bound.As16()}))
	sa, err := unix.Getsockname(fd)
	require.NoError(t, err)
	clientPort := sa.(*unix.SockaddrInet6).Port

	payload := []byte("udpv6 send")
	oob := unix.PktInfo6(&unix.Inet6Pktinfo{Addr: override.As16()})
	to := &unix.SockaddrInet6{Port: serverPort, Addr: bound.As16()}
	require.NoError(t, unix.Sendmsg(fd, payload, oob, to, 0))

	buf := make([]byte, 64)
	n, from, err := server.ReadFromUDP(buf)
	require.NoError(t, err)
	require.Equal(t, len(payload), n)
	require.Equal(t, override.String(), from.IP.String(), "the kernel didn't apply the source override")
	require.Equal(t, clientPort, from.Port)

	// A connection is only reported when it has new activity, so accumulate the
	// client-side records across polls, keeping the latest copy of each.
	client := map[network.StatCookie]network.ConnectionStats{}
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		connections, cleanup := getConnections(ct, tr)
		defer cleanup()
		for _, c := range network.FilterConnections(connections, func(cs network.ConnectionStats) bool {
			return cs.Type == network.UDP && cs.SPort == uint16(clientPort) && cs.DPort == uint16(serverPort)
		}) {
			client[c.Cookie] = c
		}
		var v6 []network.ConnectionStats
		for _, c := range client {
			if !assert.Equal(ct, network.AFINET6, c.Family, "client connection has the wrong family: %s", c) {
				continue
			}
			v6 = append(v6, c)
		}
		require.Len(ct, v6, 1, "client connections: %v", client)
		assert.Equal(ct, override.String(), v6[0].Source.String())
		assert.Equal(ct, bound.String(), v6[0].Dest.String())
		assert.Equal(ct, uint64(len(payload)), v6[0].Monotonic.SentBytes, "sent bytes")
	}, 3*time.Second, 100*time.Millisecond)
}

// TestUnconnectedDualStackDNSClient covers a DNS client that, like the musl
// resolver when both IPv4 and IPv6 nameservers are configured, sends its
// queries from one unconnected AF_INET6 UDP socket to the IPv4-mapped address
// of an IPv4 server. Each query's DNS stats must be attached
// to an IPv4 connection, including a query that times out and so has no
// response packet to create the connection from.
func (s *TracerSuite) TestUnconnectedDualStackDNSClient() {
	t := s.T()
	if ebpftest.GetBuildMode() == ebpftest.SK {
		t.Skip("SK tracer doesn't track unconnected dual-stack UDP sockets per flow yet")
	}
	cfg := testConfig()
	skipEbpflessTodo(t, cfg)
	cfg.CollectDNSStats = true
	cfg.DNSTimeout = 1 * time.Second
	cfg.CollectLocalDNS = true
	tr := setupTracer(t, cfg)

	answering := testdns.GetServerIP(t).To4()
	// nothing listens on this address, so the query times out
	silent := net.IPv4(127, 0, 0, 154).To4()

	fd, err := syscall.Socket(syscall.AF_INET6, syscall.SOCK_DGRAM, syscall.IPPROTO_UDP)
	require.NoError(t, err)
	t.Cleanup(func() { syscall.Close(fd) })
	require.NoError(t, syscall.SetsockoptInt(fd, syscall.IPPROTO_IPV6, syscall.IPV6_V6ONLY, 0))
	require.NoError(t, syscall.Bind(fd, &syscall.SockaddrInet6{}))
	require.NoError(t, syscall.SetsockoptTimeval(fd, syscall.SOL_SOCKET, syscall.SO_RCVTIMEO, &syscall.Timeval{Sec: 2}))
	sa, err := syscall.Getsockname(fd)
	require.NoError(t, err)
	clientPort := uint16(sa.(*syscall.SockaddrInet6).Port)

	mapped := func(ip net.IP) *syscall.SockaddrInet6 {
		to := &syscall.SockaddrInet6{Port: 53}
		copy(to.Addr[:], ip.To16())
		return to
	}
	query := func(domain string) []byte {
		msg := new(dns.Msg)
		msg.SetQuestion(dns.Fqdn(domain), dns.TypeA)
		b, err := msg.Pack()
		require.NoError(t, err)
		return b
	}

	require.NoError(t, syscall.Sendto(fd, query("good.com"), 0, mapped(answering)))
	buf := make([]byte, 512)
	_, _, err = syscall.Recvfrom(fd, buf, 0)
	require.NoError(t, err, "no answer from the test DNS server")
	require.NoError(t, syscall.Sendto(fd, query("golang.org"), 0, mapped(silent)))
	require.NoError(t, tr.reverseDNS.WaitForDomain("good.com"))

	// DNS stats that don't match a connection in the same poll are discarded,
	// and an idle UDP connection isn't reported, so re-send on both flows before
	// each poll to keep both connections in it. Stats are attached once, so sum
	// them across polls; the unanswered query's timeout shows up on the stats
	// keeper's next expiry tick after cfg.DNSTimeout.
	type counts struct{ successes, timeouts uint32 }
	got := map[string]*counts{}
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		for _, ip := range []net.IP{answering, silent} {
			assert.NoError(ct, syscall.Sendto(fd, []byte{0}, 0, mapped(ip)))
		}
		connections, cleanup := getConnections(ct, tr)
		defer cleanup()
		for _, c := range network.FilterConnections(connections, func(cs network.ConnectionStats) bool {
			return cs.Type == network.UDP && cs.SPort == clientPort && cs.DPort == 53
		}) {
			if !assert.Equal(ct, network.AFINET, c.Family, "client connection has the wrong family: %s", c) {
				continue
			}
			dst := c.Dest.String()
			if got[dst] == nil {
				got[dst] = &counts{}
			}
			for _, byDomain := range c.DNSStats {
				for _, stats := range byDomain {
					got[dst].successes += stats.CountByRcode[0]
					got[dst].timeouts += stats.Timeouts
				}
			}
		}
		if assert.Contains(ct, got, answering.String()) {
			assert.Equal(ct, uint32(1), got[answering.String()].successes, "successful responses")
		}
		if assert.Contains(ct, got, silent.String()) {
			assert.Equal(ct, uint32(1), got[silent.String()].timeouts, "timeouts")
		}
		// The DNS stats keeper records a timeout on its next expiry tick, up to
		// about twice cfg.DNSTimeout after the query, so allow for slow VMs.
	}, 10*time.Second, 200*time.Millisecond)
}

func TestEbpfConntrackerFallback(t *testing.T) {
	require.NoError(t, rlimit.RemoveMemlock())

	prebuiltErrorValues := []bool{true}
	if ebpfPrebuiltConntrackerSupportedOnKernelT(t) {
		prebuiltErrorValues = []bool{false, true}
	}
	coreErrorValues := []bool{true}
	if ebpfCOREConntrackerSupportedOnKernelT(t) {
		coreErrorValues = []bool{false, true}
	}

	type testCase struct {
		enableCORE            bool
		allowRuntimeFallback  bool
		enableRuntimeCompiler bool
		allowPrebuiltFallback bool
		coreError             bool
		rcError               bool
		prebuiltError         bool

		err        error
		isPrebuilt bool
	}

	var dtests []testCase
	for _, enableCORE := range []bool{false, true} {
		for _, allowRuntimeFallback := range []bool{false, true} {
			for _, enableRuntimeCompiler := range []bool{false, true} {
				for _, allowPrebuiltFallback := range []bool{false, true} {
					for _, coreError := range coreErrorValues {
						for _, rcError := range []bool{false, true} {
							for _, prebuiltError := range prebuiltErrorValues {
								tc := testCase{
									enableCORE:            enableCORE,
									allowRuntimeFallback:  allowRuntimeFallback,
									enableRuntimeCompiler: enableRuntimeCompiler,
									allowPrebuiltFallback: allowPrebuiltFallback,
									coreError:             coreError,
									rcError:               rcError,
									prebuiltError:         prebuiltError,

									isPrebuilt: !prebuiltError,
								}

								cerr := coreError
								if !enableCORE {
									cerr = true // not enabled, so assume always failed
								}

								rcEnabled := enableRuntimeCompiler
								rcerr := rcError
								if !enableRuntimeCompiler {
									rcerr = true // not enabled, so assume always failed
								}
								if enableCORE && !allowRuntimeFallback {
									rcEnabled = false
									rcerr = true // not enabled, so assume always failed
								}

								pberr := prebuiltError
								if (enableCORE || rcEnabled) && !allowPrebuiltFallback {
									pberr = true // not enabled, so assume always failed
									tc.isPrebuilt = false
								}

								if cerr && rcerr && pberr {
									tc.err = assert.AnError
									tc.isPrebuilt = false
								}

								if (enableCORE && !coreError) || (rcEnabled && !rcError) {
									tc.isPrebuilt = false
								}
								dtests = append(dtests, tc)
							}
						}
					}
				}
			}
		}
	}

	cfg := config.New()
	if kv >= kernel.VersionCode(5, 18, 0) {
		cfg.CollectUDPv6Conns = false
	}
	t.Cleanup(func() {
		ebpfConntrackerPrebuiltCreator = getPrebuiltConntracker
		ebpfConntrackerRCCreator = getRCConntracker
		ebpfConntrackerCORECreator = getCOREConntracker
	})

	for _, te := range dtests {
		t.Run("", func(t *testing.T) {
			t.Logf("%+v", te)

			cfg.EnableCORE = te.enableCORE
			cfg.AllowRuntimeCompiledFallback = te.allowRuntimeFallback
			cfg.EnableRuntimeCompiler = te.enableRuntimeCompiler
			cfg.AllowPrebuiltFallback = te.allowPrebuiltFallback

			ebpfConntrackerPrebuiltCreator = getPrebuiltConntracker
			ebpfConntrackerRCCreator = getRCConntracker
			ebpfConntrackerCORECreator = getCOREConntracker
			if te.prebuiltError {
				ebpfConntrackerPrebuiltCreator = func(_ *config.Config) (*manager.Manager, error) {
					return nil, assert.AnError
				}
			}
			if te.rcError {
				ebpfConntrackerRCCreator = func(_ *config.Config) (*manager.Manager, error) {
					return nil, assert.AnError
				}
			}
			if te.coreError {
				ebpfConntrackerCORECreator = func(_ *config.Config) (*manager.Manager, error) {
					return nil, assert.AnError
				}
			}

			conntracker, err := NewEBPFConntracker(cfg, nil)
			// ensure we always clean up the conntracker, regardless of behavior
			if conntracker != nil {
				t.Cleanup(conntracker.Close)
			}
			if te.err != nil {
				assert.Error(t, err)
				assert.Nil(t, conntracker)
				return
			}

			assert.NoError(t, err)
			require.NotNil(t, conntracker)
			assert.Equal(t, te.isPrebuilt, conntracker.(*ebpfConntracker).isPrebuilt, "is prebuilt")
		})
	}
}

func TestConntrackerFallback(t *testing.T) {
	cfg := testConfig()
	cfg.EnableEbpfConntracker = false
	conntracker, err := newConntracker(cfg, nil)
	// ensure we always clean up the conntracker, regardless of behavior
	if conntracker != nil {
		t.Cleanup(conntracker.Close)
	}
	assert.NoError(t, err)
	require.NotNil(t, conntracker)
	require.Equal(t, "netlink", conntracker.GetType())
}

func testConfig() *config.Config {
	cfg := config.New()
	if ebpftest.GetBuildMode() == ebpftest.Ebpfless {
		// eBPF-less mode classifies only TLS, so the classification tests can't run in it
		cfg.ProtocolClassificationEnabled = false
	}
	if ebpftest.GetBuildMode() == ebpftest.SK {
		cfg.ProtocolClassificationEnabled = false
	}

	// prebuilt on 5.18+ does not support UDPv6
	if isPrebuilt(cfg) && kv >= kernel.VersionCode(5, 18, 0) {
		cfg.CollectUDPv6Conns = false
	}

	cfg.EnableGatewayLookup = false
	return cfg
}

func (s *TracerSuite) TestOffsetGuessIPv6DisabledCentOS() {
	t := s.T()
	cfg := testConfig()
	// disable IPv6 via config to trigger logic in GuessSocketSK
	cfg.CollectTCPv6Conns = false
	cfg.CollectUDPv6Conns = false
	kv, err := kernel.HostVersion()
	kv470 := kernel.VersionCode(4, 7, 0)
	require.NoError(t, err)
	if kv >= kv470 {
		// will only be run on kernels < 4.7.0 matching the GuessSocketSK check
		t.Skip("This test should only be run on kernels < 4.7.0")
	}
	// fail if tracer cannot start
	_ = setupTracer(t, cfg)
}

func BenchmarkAddProcessInfo(b *testing.B) {
	cfg := testConfig()
	cfg.EnableProcessEventMonitoring = true

	tr := setupTracer(b, cfg)
	var c network.ConnectionStats
	c.Pid = 1
	ts, err := ddebpf.NowNanoseconds()
	require.NoError(b, err)
	c.LastUpdateEpoch = uint64(ts)
	tr.processCache.add(&events.Process{
		Pid: 1,
		Tags: []*intern.Value{
			intern.GetByString("env:env"),
			intern.GetByString("version:version"),
			intern.GetByString("service:service"),
		},
		ContainerID: intern.GetByString("container"),
		StartTime:   time.Now().Unix(),
		Expiry:      time.Now().Add(5 * time.Minute).Unix(),
	})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		c.Tags = nil
		tr.addProcessInfo(&c)
	}
}

func (s *TracerSuite) TestClosedConnProcessInfoRetriedAtCheck() {
	t := s.T()
	cfg := testConfig()
	cfg.EnableProcessEventMonitoring = true
	tr := setupTracer(t, cfg)
	require.NotNil(t, tr.processCache)
	initTracerState(t, tr)

	ts, err := ddebpf.NowNanoseconds()
	require.NoError(t, err)
	start := tr.timeResolver.ResolveMonotonicTimestamp(uint64(ts)).Add(-time.Millisecond)
	addProcess := func(pid uint32, startTime time.Time, containerID string, tags ...string) {
		p := &events.Process{Pid: pid, StartTime: startTime.UnixNano()}
		if containerID != "" {
			p.ContainerID = intern.GetByString(containerID)
		}
		for _, tag := range tags {
			p.Tags = append(p.Tags, intern.GetByString(tag))
		}
		tr.processCache.add(p)
	}
	closeConn := func(pid uint32, sport uint16) {
		tr.storeClosedConnection(&network.ConnectionStats{
			ConnectionTuple: network.ConnectionTuple{
				Source:    util.AddressFromString("10.250.0.1"),
				Dest:      util.AddressFromString("10.250.0.2"),
				Pid:       pid,
				SPort:     sport,
				DPort:     53,
				Type:      network.UDP,
				Family:    network.AFINET,
				Direction: network.OUTGOING,
			},
			Monotonic:       network.StatCounters{SentBytes: 60, RecvBytes: 100, SentPackets: 1, RecvPackets: 1},
			Cookie:          network.StatCookie(sport),
			LastUpdateEpoch: uint64(ts),
		})
	}

	// pids no real process uses, so only the entries added below can match them
	const (
		containerPid     = 0x7ffffff0 // exec event reaches the cache after the socket closes
		hostPid          = 0x7ffffff1 // same, for a process with no container
		hostMatchedPid   = 0x7ffffff2 // in the cache when the socket closes
		containerTag     = "service:late"
		hostTag          = "service:host-late"
		hostMatchedTag   = "service:host-matched"
		hostMatchedTagV2 = "service:host-matched-v2"
	)
	addProcess(hostMatchedPid, start, "", hostMatchedTag)
	closeConn(containerPid, 40000)
	closeConn(hostPid, 40001)
	closeConn(hostMatchedPid, 40002)
	addProcess(containerPid, start, "late-container", containerTag)
	addProcess(hostPid, start, "", hostTag)
	// a later entry for the matched pid that the retry would find; it must keep the tags set at close
	addProcess(hostMatchedPid, start.Add(time.Microsecond), "", hostMatchedTagV2)

	conns, cleanup := getConnections(t, tr)
	defer cleanup()
	byPid := map[uint32]network.ConnectionStats{}
	for _, c := range conns.Conns {
		byPid[c.Pid] = c
	}
	tagsOf := func(c network.ConnectionStats) []string {
		var tags []string
		for _, tag := range c.Tags {
			tags = append(tags, tag.Get().(string))
		}
		return tags
	}

	c, ok := byPid[containerPid]
	require.True(t, ok, "closed container connection missing from the payload")
	require.NotNil(t, c.ContainerID.Source)
	assert.Equal(t, "late-container", c.ContainerID.Source.Get().(string))
	assert.Equal(t, []string{containerTag}, tagsOf(c))

	c, ok = byPid[hostPid]
	require.True(t, ok, "closed host connection missing from the payload")
	assert.Nil(t, c.ContainerID.Source)
	assert.Equal(t, []string{hostTag}, tagsOf(c))

	c, ok = byPid[hostMatchedPid]
	require.True(t, ok, "closed matched host connection missing from the payload")
	assert.Nil(t, c.ContainerID.Source)
	assert.Equal(t, []string{hostMatchedTag}, tagsOf(c))
}

func (s *TracerSuite) TestConnectionDuration() {
	t := s.T()
	cfg := testConfig()
	tr := setupTracer(t, cfg)

	srv := tracertestutil.NewTCPServer(func(c net.Conn) {
		var b [4]byte
		for {
			_, err := c.Read(b[:])
			if err != nil && (errors.Is(err, net.ErrClosed) || err == io.EOF) {
				t.Logf("closing connection: %s", err)
				break
			}
			require.NoError(t, err)
			_, err = c.Write([]byte("pong"))
			if err != nil && (errors.Is(err, net.ErrClosed) || err == io.EOF) {
				t.Logf("closing connection: %s", err)
				break
			}
			require.NoError(t, err)
		}
		err := c.Close()
		require.NoError(t, err)
	})

	require.NoError(t, srv.Run(), "error running server")
	t.Cleanup(srv.Shutdown)

	c, err := srv.Dial()
	require.NoError(t, err)

	ticker := time.NewTicker(100 * time.Millisecond)
	t.Cleanup(ticker.Stop)

	timer := time.NewTimer(time.Second)
	t.Cleanup(func() { timer.Stop() })

LOOP:
	for {
		select {
		case <-timer.C:
			break LOOP
		case <-ticker.C:
			_, err = c.Write([]byte("ping"))
			require.NoError(t, err, "error writing ping to server")
			var b [4]byte
			_, err = c.Read(b[:])
			require.NoError(t, err, "error reading from server")
		}
	}

	// get connections, the client connection will still
	// not be in the closed state, so duration will the
	// timestamp of when it was created
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		conns, cleanup := getConnections(collect, tr)
		defer cleanup()
		conn, found := findConnection(c.LocalAddr(), srv.Addr(), conns)
		require.True(collect, found, "could not find connection")
		// all we can do is verify it is > 0
		require.Greater(collect, conn.Duration, time.Duration(0))
	}, 3*time.Second, 100*time.Millisecond, "could not find connection")

	require.NoError(t, c.Close(), "error closing client connection")
	t.Logf("client connection closed")
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		conns, cleanup := getConnections(collect, tr)
		defer cleanup()
		conn, found := findConnection(c.LocalAddr(), srv.Addr(), conns)
		require.True(collect, found, "could not find connection")
		require.True(collect, conn.IsClosed, "connection should be closed")
		require.Empty(collect, conn.TCPFailures, "connection should have no failures")

		// after closing the client connection, the duration should be
		// updated to a value between 500ms and 2s.
		require.Greater(collect, conn.Duration, 500*time.Millisecond, "connection duration should be between 500ms and 2 seconds")
		require.Less(collect, conn.Duration, 2*time.Second, "connection duration should be between 500ms and 2 seconds")
	}, 4*time.Second, 100*time.Millisecond, "could not find closed connection")
}

var failedConnectionsBuildModes = map[ebpftest.BuildMode]struct{}{
	ebpftest.CORE:            {},
	ebpftest.Fentry:          {},
	ebpftest.RuntimeCompiled: {},
	ebpftest.SK:              {},
}

func checkSkipFailureConnectionsTests(t *testing.T) {
	if _, ok := failedConnectionsBuildModes[ebpftest.GetBuildMode()]; !ok {
		t.Skip("Skipping test on unsupported build mode: ", ebpftest.GetBuildMode())
	}
}

func (s *TracerSuite) TestTCPFailureConnectionTimeout() {
	remoteAddr := &net.TCPAddr{
		IP:   net.ParseIP("127.0.0.1"),
		Port: 10000,
	}
	makeConn := func(t *testing.T, nonblocking, waitForTimeout bool) net.Conn {
		addr := syscall.SockaddrInet4{
			Port: remoteAddr.Port,
		}
		copy(addr.Addr[:], remoteAddr.IP)

		flags := syscall.SOCK_STREAM
		expectedErr := syscall.ETIMEDOUT
		if nonblocking {
			flags |= syscall.SOCK_NONBLOCK
			expectedErr = syscall.EINPROGRESS
		}
		sfd, err := syscall.Socket(syscall.AF_INET, flags, syscall.IPPROTO_TCP)
		require.NoError(t, err)
		f := os.NewFile(uintptr(sfd), "")
		defer f.Close()

		err = syscall.SetsockoptInt(sfd, syscall.IPPROTO_TCP, unix.TCP_USER_TIMEOUT, 500)
		require.NoError(t, err)

		err = syscall.Connect(sfd, &addr)
		if err != nil {
			if errors.Is(err, expectedErr) {
				t.Logf("Connection had an error as expected: %s", expectedErr)
			} else {
				require.NoError(t, err, "could not connect to server: ", err)
			}
		}
		if nonblocking && waitForTimeout {
			// Wait for the kernel to time out the connect before the test polls the tracer. Polling makes
			// bpf() map syscalls, and a kprobe that fires on a CPU in such a syscall is skipped. This
			// removes only the test's own polling: the tracer's background goroutines still make bpf()
			// syscalls during the window. poll() doesn't read SO_ERROR, so sk_err is left set as it
			// would be for an app that never checks it.
			fds := []unix.PollFd{{Fd: int32(sfd), Events: unix.POLLOUT}}
			for {
				_, err = unix.Poll(fds, 5000)
				if !errors.Is(err, unix.EINTR) {
					break
				}
			}
			require.NoError(t, err)
			require.NotZero(t, fds[0].Revents&(unix.POLLERR|unix.POLLHUP), "connect did not time out")
		}

		c, err := net.FileConn(f)
		require.NoError(t, err)
		t.Cleanup(func() { c.Close() })
		return c
	}

	testcases := []struct {
		name      string
		makeConn  func(t *testing.T) net.Conn
		checkConn func(t assert.TestingT, stats *network.ConnectionStats)
	}{
		{
			name: "blocking kernel timeout",
			makeConn: func(t *testing.T) net.Conn {
				return makeConn(t, false, false)
			},
			checkConn: func(t assert.TestingT, conn *network.ConnectionStats) {
				assert.Equal(t, uint32(1), conn.TCPFailures[110], "expected 1 connection timeout")
				assert.Equal(t, uint32(0), conn.TCPFailures[125], "expected 0 connection cancelled")
			},
		},
		{
			name: "nonblocking kernel timeout",
			makeConn: func(t *testing.T) net.Conn {
				// returns once the connection has timed out, after ~1s: TCP_USER_TIMEOUT (500ms) is only
				// checked when the SYN retransmit timer fires, so the connect fails at the first SYN RTO
				return makeConn(t, true, true)
			},
			checkConn: func(t assert.TestingT, conn *network.ConnectionStats) {
				assert.Equal(t, uint32(1), conn.TCPFailures[110], "expected 1 connection timeout")
				assert.Equal(t, uint32(0), conn.TCPFailures[125], "expected 0 connection cancelled")
			},
		},
		{
			name: "userspace cancel",
			makeConn: func(t *testing.T) net.Conn {
				c := makeConn(t, true, false)
				// immediately close c to cause a cancellation
				require.NoError(t, c.Close())
				return c
			},
			checkConn: func(t assert.TestingT, conn *network.ConnectionStats) {
				assert.Equal(t, uint32(0), conn.TCPFailures[110], "expected 0 connection timeout")
				assert.Equal(t, uint32(1), conn.TCPFailures[125], "expected 1 connection cancelled")
			},
		},
	}

	t := s.T()

	checkSkipFailureConnectionsTests(t)
	// TODO: remove this check when we fix this test on kernels < 4.19
	if kv < kernel.VersionCode(4, 19, 0) {
		t.Skip("Skipping test on kernels < 4.19")
	}

	setupDropTrafficRule(t)
	cfg := testConfig()
	cfg.TCPFailedConnectionsEnabled = true
	tr := setupTracer(t, cfg)

	// findClosedConn polls for the failed connection from localAddr and returns it, or nil if it isn't
	// reported within waitFor. The failure may be reported in a single fetch only. A failed fetch is
	// logged and retried on the next tick, as EventuallyWithT would.
	findClosedConn := func(t *testing.T, localAddr net.Addr, waitFor time.Duration) *network.ConnectionStats {
		for deadline := time.Now().Add(waitFor); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
			conns, cleanup, err := tr.GetActiveConnections(clientID)
			if err != nil {
				t.Logf("error getting active connections: %s", err)
				continue
			}
			// Accept a matching entry that is closed or carries failure counters. The failure can arrive
			// on an entry with IsClosed=false: the eBPF code writes the failure reason to tcp_stats before
			// it removes the connection, so a fetch in between reports the still-open entry with
			// TCPFailures set. And when GetDelta aggregates an open and a closed entry with the same
			// tuple and different cookies, the open entry survives with its own IsClosed and TCPFailures.
			// An entry with neither means the failure wasn't reported, which the retry below covers.
			closed := network.FirstConnection(conns, network.ByTuple(localAddr, remoteAddr), func(c network.ConnectionStats) bool {
				return c.IsClosed || len(c.TCPFailures) > 0
			})
			cleanup()
			if closed != nil {
				return closed
			}
		}
		return nil
	}

	for _, tc := range testcases {
		t.Run(tc.name, func(t *testing.T) {
			// A kprobe-based tracer can miss a connection failure: the kernel skips a kprobe program
			// (and counts it in the program's recursion_misses) when it fires while this CPU is
			// already running a BPF program or a bpf() map syscall. A connect timeout is detected in
			// the TCP retransmit timer softirq, which can interrupt such a window, so tcp_done never
			// reports the failed connection. Retry with a new connection when the connection isn't
			// reported at all. A connection that is reported must carry the right failure.
			// fentry programs (Fentry and SK modes) have a per-program recursion guard instead, so
			// they are much less likely to lose events this way and get a single attempt: a miss
			// there is most likely a real bug.
			attempts := 1
			if mode := ebpftest.GetBuildMode(); mode == ebpftest.CORE || mode == ebpftest.RuntimeCompiled {
				attempts = 3
			}
			var conn *network.ConnectionStats
			for attempt := 1; attempt <= attempts && conn == nil; attempt++ {
				// use the testcase's connection
				c := tc.makeConn(t)

				// the addr here is 0.0.0.0, but the tracer sees it as 127.0.0.1
				localAddr := &net.TCPAddr{
					IP:   net.ParseIP("127.0.0.1"),
					Port: c.LocalAddr().(*net.TCPAddr).Port,
				}

				conn = findClosedConn(t, localAddr, 3*time.Second)
				if conn == nil {
					t.Logf("attempt %d/%d: failed connection %s -> %s was not reported", attempt, attempts, localAddr, remoteAddr)
					// Close it now rather than at test cleanup. Closing can still make the tracer report it
					// during a later attempt's fetch, but that attempt normally gets a new local port, so
					// findClosedConn won't match it.
					c.Close()
				}
			}
			require.NotNil(t, conn, "Failed connection not recorded properly")

			// Check if the connection was recorded as failed due to timeout or cancel
			assert.Equal(t, uint32(0), conn.TCPFailures[104], "expected 0 connection reset")
			assert.Equal(t, uint32(0), conn.TCPFailures[111], "expected 0 connection refused")
			assert.Equal(t, uint64(0), conn.Monotonic.SentBytes, "expected 0 bytes sent")
			assert.Equal(t, uint64(0), conn.Monotonic.RecvBytes, "expected 0 bytes received")
			tc.checkConn(t, conn)
		})
	}
}

// shutdown() on a SYN_SENT socket cancels the connect through tcp_disconnect,
// after which tcp_close can no longer read the tuple.
func (s *TracerSuite) TestTCPFailureConnectionCanceledByShutdown() {
	t := s.T()
	checkSkipFailureConnectionsTests(t)
	if ebpftest.GetBuildMode() == ebpftest.SK {
		t.Skip("SK tracer doesn't hook tcp_disconnect")
	}
	if kv < kernel.VersionCode(4, 19, 0) {
		t.Skip("Skipping test on kernels < 4.19")
	}

	setupDropTrafficRule(t)
	cfg := testConfig()
	cfg.TCPFailedConnectionsEnabled = true
	tr := setupTracer(t, cfg)

	remoteAddr := &net.TCPAddr{
		IP:   net.ParseIP("127.0.0.1"),
		Port: 10000,
	}
	addr := syscall.SockaddrInet4{Port: remoteAddr.Port}
	copy(addr.Addr[:], remoteAddr.IP.To4())

	sfd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM|syscall.SOCK_NONBLOCK, syscall.IPPROTO_TCP)
	require.NoError(t, err)
	f := os.NewFile(uintptr(sfd), "")
	t.Cleanup(func() { f.Close() })

	err = syscall.Connect(sfd, &addr)
	require.ErrorIs(t, err, syscall.EINPROGRESS)

	sa, err := syscall.Getsockname(sfd)
	require.NoError(t, err)
	localAddr := &net.TCPAddr{
		IP:   net.ParseIP("127.0.0.1"),
		Port: sa.(*syscall.SockaddrInet4).Port,
	}

	require.NoError(t, syscall.Shutdown(sfd, syscall.SHUT_RDWR))

	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		conns, cleanup := getConnections(collect, tr)
		defer cleanup()

		conn, _ := findConnection(localAddr, remoteAddr, conns)
		require.NotNil(collect, conn)
		assert.Equal(collect, uint32(1), conn.TCPFailures[125], "expected 1 connection cancelled")
		assert.Equal(collect, uint32(0), conn.TCPFailures[110], "expected 0 connection timeout")
		assert.Equal(collect, uint32(0), conn.TCPFailures[104], "expected 0 connection reset")
		assert.Equal(collect, uint32(0), conn.TCPFailures[111], "expected 0 connection refused")
	}, 3*time.Second, 100*time.Millisecond, "canceled connection not recorded properly")
}

func (s *TracerSuite) TestTCPOngoingConnectPidCleanedOnClose() {
	t := s.T()
	if mode := ebpftest.GetBuildMode(); mode == ebpftest.Ebpfless || mode == ebpftest.SK {
		t.Skip("tcp_ongoing_connect_pid is only used by the kprobe and fentry tracers")
	}

	cfg := testConfig()
	cfg.TCPFailedConnectionsEnabled = true
	tr := setupTracer(t, cfg)

	ongoing, err := tr.ebpfTracer.GetMap(probes.TCPOngoingConnectPid)
	require.NoError(t, err)

	srv := tracertestutil.NewTCPServer(func(c net.Conn) {
		_, _ = io.Copy(c, c)
		c.Close()
	})
	require.NoError(t, srv.Run())
	t.Cleanup(srv.Shutdown)
	srvPort := uint16(srv.Addr().(*net.TCPAddr).Port)

	// Both the connecting and the accepted socket get an entry; both must be
	// gone once the sockets are closed.
	for range 10 {
		c, err := tracertestutil.DialTCP("tcp", srv.Address())
		require.NoError(t, err)
		_, err = c.Write([]byte("ping"))
		require.NoError(t, err)
		_, err = io.ReadFull(c, make([]byte, 4))
		require.NoError(t, err)
		require.NoError(t, c.Close())
	}

	// connect(AF_UNSPEC) disconnects the socket, clearing the tuple before tcp_close
	srvAddr := srv.Addr().(*net.TCPAddr)
	for range 10 {
		fd := connectRawTCP(t, srvAddr)
		// The echo ensures the server has accepted before the disconnect resets it
		echoRawTCP(t, fd, []byte("x"))
		disconnectTCP(t, fd)
		require.NoError(t, unix.Close(fd))
	}

	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		var key netebpf.SkpConn
		var val netebpf.PidTs
		var left []string
		it := ongoing.Iterate()
		for it.Next(&key, &val) {
			if key.Tup.Sport == srvPort || key.Tup.Dport == srvPort {
				left = append(left, fmt.Sprintf("sport=%d dport=%d pid=%d", key.Tup.Sport, key.Tup.Dport, key.Tup.Pid))
			}
		}
		require.NoError(collect, it.Err())
		assert.Empty(collect, left, "tcp_ongoing_connect_pid entries left after close")
	}, 3*time.Second, 100*time.Millisecond)
}

// connectRawTCP returns a socket fd connected to addr
func connectRawTCP(t *testing.T, addr *net.TCPAddr) int {
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_STREAM, unix.IPPROTO_TCP)
	require.NoError(t, err)
	sa := &unix.SockaddrInet4{Port: addr.Port}
	copy(sa.Addr[:], addr.IP.To4())
	require.NoError(t, unix.Connect(fd, sa))
	return fd
}

// echoRawTCP writes payload and waits for the server to echo it back
func echoRawTCP(t *testing.T, fd int, payload []byte) {
	require.NoError(t, unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &unix.Timeval{Sec: 5}))
	n, err := unix.Write(fd, payload)
	require.NoError(t, err)
	require.Equal(t, len(payload), n)
	buf := make([]byte, len(payload))
	for read := 0; read < len(buf); {
		n, err := unix.Read(fd, buf[read:])
		require.NoError(t, err)
		require.NotZero(t, n, "server closed before echoing")
		read += n
	}
}

// disconnectTCP calls connect(AF_UNSPEC), which runs tcp_disconnect on the socket
func disconnectTCP(t *testing.T, fd int) {
	unspec := unix.RawSockaddrAny{}
	unspec.Addr.Family = unix.AF_UNSPEC
	_, _, errno := unix.Syscall(unix.SYS_CONNECT, uintptr(fd), uintptr(unsafe.Pointer(&unspec)), unix.SizeofSockaddrAny)
	require.Zero(t, errno)
}

func rawTCPLocalAddr(t *testing.T, fd int) *net.TCPAddr {
	sa, err := unix.Getsockname(fd)
	require.NoError(t, err)
	sa4 := sa.(*unix.SockaddrInet4)
	return &net.TCPAddr{IP: net.IP(sa4.Addr[:]), Port: sa4.Port}
}

// closedConnsFor returns the closed connections matching the tuple in conns
func closedConnsFor(conns *network.Connections, laddr, raddr net.Addr) []network.ConnectionStats {
	var closed []network.ConnectionStats
	for _, c := range network.FilterConnections(conns, network.ByTuple(laddr, raddr)) {
		if c.IsClosed {
			closed = append(closed, c)
		}
	}
	return closed
}

func (s *TracerSuite) TestTCPDisconnectFlushesConnection() {
	t := s.T()
	if mode := ebpftest.GetBuildMode(); mode == ebpftest.Ebpfless || mode == ebpftest.SK {
		t.Skip("tcp_disconnect is only hooked by the kprobe and fentry tracers")
	}

	tr := setupTracer(t, testConfig())

	srv := tracertestutil.NewTCPServer(func(c net.Conn) {
		_, _ = io.Copy(c, c)
		c.Close()
	})
	require.NoError(t, srv.Run())
	t.Cleanup(srv.Shutdown)
	srvAddr := srv.Addr().(*net.TCPAddr)

	fd := connectRawTCP(t, srvAddr)
	closeFd := sync.OnceFunc(func() { _ = unix.Close(fd) })
	t.Cleanup(closeFd)

	// first connection: disconnect must emit a close event while the fd is still open
	echoRawTCP(t, fd, []byte("hello"))
	first := rawTCPLocalAddr(t, fd)
	disconnectTCP(t, fd)

	var firstClosed []network.ConnectionStats
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		conns, cleanup := getConnections(ct, tr)
		defer cleanup()
		firstClosed = append(firstClosed, closedConnsFor(conns, first, srvAddr)...)
		assert.NotEmpty(ct, firstClosed, "no close event after tcp_disconnect")
	}, 3*time.Second, 100*time.Millisecond)
	require.Len(t, firstClosed, 1)
	assert.Equal(t, 5, int(firstClosed[0].Monotonic.SentBytes))
	assert.Equal(t, 5, int(firstClosed[0].Monotonic.RecvBytes))

	// second connection on the same socket must start from fresh stats
	sa := &unix.SockaddrInet4{Port: srvAddr.Port}
	copy(sa.Addr[:], srvAddr.IP.To4())
	require.NoError(t, unix.Connect(fd, sa))
	echoRawTCP(t, fd, []byte("abc"))
	second := rawTCPLocalAddr(t, fd)
	// SO_LINGER 0 makes tcp_close call tcp_disconnect after it has flushed
	require.NoError(t, unix.SetsockoptLinger(fd, unix.SOL_SOCKET, unix.SO_LINGER, &unix.Linger{Onoff: 1, Linger: 0}))
	closeFd()

	// the kernel may reuse the first ephemeral port, so tell the two apart by cookie
	var firstAgain, secondClosed []network.ConnectionStats
	collect := func(ct require.TestingT) {
		conns, cleanup := getConnections(ct, tr)
		defer cleanup()
		closed := closedConnsFor(conns, first, srvAddr)
		if second.Port != first.Port {
			closed = append(closed, closedConnsFor(conns, second, srvAddr)...)
		}
		for _, c := range closed {
			if c.Cookie == firstClosed[0].Cookie {
				firstAgain = append(firstAgain, c)
			} else if c.SPort == uint16(second.Port) {
				secondClosed = append(secondClosed, c)
			}
		}
	}
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		collect(ct)
		assert.NotEmpty(ct, secondClosed, "no close event after close")
	}, 3*time.Second, 100*time.Millisecond)
	// close() runs every hook that could emit for these sockets before it returns, and
	// GetActiveConnections flushes pending close events, so this collection sees any duplicate.
	collect(t)

	assert.Empty(t, firstAgain, "close() emitted another close event for the disconnected connection")
	require.Len(t, secondClosed, 1, "duplicate close events for the SO_LINGER 0 close")
	assert.Equal(t, 3, int(secondClosed[0].Monotonic.SentBytes))
	assert.Equal(t, 3, int(secondClosed[0].Monotonic.RecvBytes))
}

func (s *TracerSuite) TestTCPFailureConnectionResetWithDNAT() {
	t := s.T()

	checkSkipFailureConnectionsTests(t)

	cfg := testConfig()
	cfg.TCPFailedConnectionsEnabled = true
	tr := setupTracer(t, cfg)

	// Setup DNAT to redirect traffic from 2.2.2.2 to 1.1.1.1
	netlinktestutil.SetupDNAT(t)

	// Set up a TCP server on the translated address (1.1.1.1)
	srv := tracertestutil.NewTCPServerOnAddress("1.1.1.1:80", func(c net.Conn) {
		if tcpConn, ok := c.(*net.TCPConn); ok {
			tcpConn.SetLinger(0)
			buf := make([]byte, 10)
			_, _ = c.Read(buf)
			time.Sleep(10 * time.Millisecond)
		}
		c.Close()
	})

	require.NoError(t, srv.Run(), "error running server")
	t.Cleanup(srv.Shutdown)

	// Attempt to connect to the DNAT address (2.2.2.2), which should be redirected to the server at 1.1.1.1
	serverAddr := "2.2.2.2:80"
	c, err := tracertestutil.DialTCP("tcp", serverAddr)
	require.NoError(t, err, "could not connect to server: ", err)

	// Write to the server and expect a reset
	_, writeErr := c.Write([]byte("ping"))
	if writeErr != nil {
		t.Log("Write error:", writeErr)
	}

	// Read from server to ensure that the server has a chance to reset the connection
	_, readErr := c.Read(make([]byte, 4))
	require.Error(t, readErr, "expected connection reset error but got none")

	// Check if the connection was recorded as reset
	var conn *network.ConnectionStats
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		conns, cleanup := getConnections(collect, tr)
		defer cleanup()
		// 104 is the errno for ECONNRESET
		// findFailedConnection gets `t` as it needs to log, it does not assert so no conversion is needed.
		conn = findFailedConnection(t, c.LocalAddr().String(), serverAddr, conns, 104)
		require.NotNil(collect, conn)
	}, 3*time.Second, 100*time.Millisecond, "Failed connection not recorded properly")

	require.NoError(t, c.Close(), "error closing client connection")
	assert.Equal(t, uint32(1), conn.TCPFailures[104], "expected 1 connection reset")
	assert.Equal(t, uint32(0), conn.TCPFailures[111], "expected 0 connection refused")
	assert.Equal(t, uint32(0), conn.TCPFailures[110], "expected 0 connection timeout")
	assert.Equal(t, uint64(4), conn.Monotonic.SentBytes, "expected 4 bytes sent")
	assert.Equal(t, uint64(0), conn.Monotonic.RecvBytes, "expected 0 bytes received")
}

func (s *TracerSuite) TestNATFromEbpfConntracker() {
	t := s.T()
	if !kprobe.ClassificationSupported(testConfig()) {
		t.Skip("protocol classification not supported")
	}

	t.Run("ebpf conntracker", func(t *testing.T) {
		cfg := testConfig()
		cfg.EnableEbpfConntracker = true
		tr := setupTracer(t, cfg)
		if tr.ebpfTracer.Type() == connection.TracerTypeSK {
			t.Skip("the sk tracer doesn't classify with the conntrack map")
		}
		natMap := requireConntrackNATMapShared(t, cfg, tr)
		// the shared map is still reported as the conntracker's
		if info, err := natMap.Info(); err == nil {
			if id, ok := info.ID(); ok {
				module, err := ddebpf.GetModuleFromMapID(uint32(id))
				require.NoError(t, err)
				assert.Equal(t, ebpfConntrackerModule, module)
			}
		}
		// net_dev_queue isn't attached, so its map is left at one entry
		m, err := tr.ebpfTracer.GetMap(probes.ConnectionTupleToSocketSKBConnMap)
		require.NoError(t, err)
		assert.Equal(t, uint32(1), m.MaxEntries())
		netlinktestutil.SetupSNAT(t)
		testSNATOneSidedClassification(t, tr)
	})

	t.Run("netlink conntracker", func(t *testing.T) {
		cfg := testConfig()
		cfg.EnableEbpfConntracker = false
		tr := setupTracer(t, cfg)
		if tr.ebpfTracer.Type() == connection.TracerTypeSK {
			t.Skip("the sk tracer doesn't classify with the net_dev_queue map")
		}
		require.Nil(t, sharedConntrackNATMap(cfg, tr.conntracker, kprobe.ClassificationSupported(cfg), hostBPFNATDataplane))
		m, err := tr.ebpfTracer.GetMap(probes.ConnectionTupleToSocketSKBConnMap)
		require.NoError(t, err)
		assert.Equal(t, cfg.MaxTrackedConnections, m.MaxEntries())
		// net_dev_queue supplies the NAT'd tuples here
		netlinktestutil.SetupSNAT(t)
		testSNATOneSidedClassification(t, tr)
		t.Run("equal ports cleanup", func(t *testing.T) { testNATSidesCleanup(t, tr, dialEqualPorts) })
		t.Run("port-rewriting SNAT cleanup", func(t *testing.T) {
			first, last := portRewriteRange(t)
			netlinktestutil.SetupSNATPortRewrite(t, first, last)
			testNATSidesCleanup(t, tr, dialRewrittenPort)
		})
	})
}

// testSNATOneSidedClassification checks that both ends of a SNAT'd connection are classified when only one of them
// sends, so the other end's socket only sees classified traffic under the NAT'd tuple. The caller sets up the SNAT
// (netlinktestutil.SetupSNAT).
func testSNATOneSidedClassification(t *testing.T, tr *Tracer) {
	request := []byte("GET / HTTP/1.1\r\nHost: localhost\r\n\r\n")
	response := []byte("HTTP/1.1 200 OK\r\nContent-Length: 0\r\n\r\n")
	for _, tc := range []struct{ serverSends, equalPorts bool }{{false, false}, {true, false}, {false, true}, {true, true}} {
		serverSends := tc.serverSends
		name := fmt.Sprintf("server sends %v", serverSends)
		if tc.equalPorts {
			// the client's port is the server's: normalize_tuple must still give both directions one key
			name += " equal ports"
		}
		t.Run(name, func(t *testing.T) {
			// releases the handlers of every attempt's server, including those of rejected attempts if the
			// subtest fails in the retry loop
			done := make(chan struct{})
			t.Cleanup(func() { close(done) })
			var srv *tracertestutil.TCPServer
			var c net.Conn
			var err error
			// With equal ports the client binds 6.6.6.6 to the server's port. The kernel only checked that
			// port was free on 127.0.0.1, so it can already be in use on 6.6.6.6, and SNAT can still rewrite
			// it, e.g. when a leftover conntrack entry holds 7.7.7.7 with that port. Either way, start over
			// with a new server, and so a new port.
			const maxAttempts = 10
			for attempt := 1; ; attempt++ {
				peers := make(chan net.Addr, 1)
				srv = tracertestutil.NewTCPServerOnAddress("127.0.0.1:0", func(conn net.Conn) {
					defer conn.Close()
					peers <- conn.RemoteAddr()
					if serverSends {
						_, _ = conn.Write(response)
					} else {
						_, _ = io.ReadFull(conn, make([]byte, len(request)))
					}
					<-done
				})
				require.NoError(t, srv.Run())
				t.Cleanup(srv.Shutdown)

				local := &net.TCPAddr{IP: net.ParseIP("6.6.6.6")}
				if tc.equalPorts {
					_, port, perr := net.SplitHostPort(srv.Address())
					require.NoError(t, perr)
					local.Port, perr = strconv.Atoi(port)
					require.NoError(t, perr)
				}
				d := net.Dialer{LocalAddr: local, Timeout: 5 * time.Second}
				c, err = d.Dial("tcp", srv.Address())
				if err == nil {
					if !tc.equalPorts {
						break
					}
					var peer net.Addr
					select {
					case peer = <-peers:
					case <-time.After(5 * time.Second):
						require.Fail(t, "server didn't accept the connection")
					}
					if peer.(*net.TCPAddr).Port == local.Port {
						break
					}
					err = fmt.Errorf("SNAT rewrote the client's port %d to %v", local.Port, peer)
					_ = c.Close()
				} else {
					require.True(t, tc.equalPorts && errors.Is(err, syscall.EADDRINUSE),
						"dial failed after %d attempt(s): %v", attempt, err)
				}
				require.Less(t, attempt, maxAttempts, "no equal-port connection after %d attempts: %v", attempt, err)
				t.Logf("attempt %d: %v, retrying with a new server", attempt, err)
				srv.Shutdown()
			}
			defer c.Close()
			require.NoError(t, tracertestutil.SetTestDeadline(c))
			if serverSends {
				_, err = io.ReadFull(c, make([]byte, len(response)))
			} else {
				_, err = c.Write(request)
			}
			require.NoError(t, err)

			// After its one message the connection is idle, so each end is reported in one fetch only: the
			// state skips an active connection whose stats haven't changed since the last fetch. The two ends
			// can land in different fetches (the client's send can be reported before the server's goroutine
			// reads it), and neither comes back afterwards. So keep the latest copy of each end seen across
			// fetches.
			var client, server *network.ConnectionStats
			require.EventuallyWithT(t, func(collect *assert.CollectT) {
				conns, cleanup := getConnections(collect, tr)
				defer cleanup()
				if conn, ok := findConnection(c.LocalAddr(), c.RemoteAddr(), conns); ok {
					cp := *conn
					client = &cp
				}
				// the server's socket sees the SNAT'd source
				if conn := network.FirstConnection(conns, func(cs network.ConnectionStats) bool {
					return cs.Direction == network.INCOMING && fmt.Sprintf("%s:%d", cs.Source, cs.SPort) == srv.Address() && cs.Dest.String() == "7.7.7.7"
				}); conn != nil {
					cp := *conn
					server = &cp
				}
				if assert.NotNil(collect, client, "client connection not found in any fetch") {
					assert.True(collect, client.ProtocolStack.Contains(protocols.HTTP), "client not classified: %v", client)
				}
				if assert.NotNil(collect, server, "server connection not found in any fetch") {
					assert.True(collect, server.ProtocolStack.Contains(protocols.HTTP), "server not classified: %v", server)
				}
			}, 5*time.Second, 100*time.Millisecond)
		})
	}
}

// requireConntrackNATMapShared skips the test unless the eBPF conntracker loaded, then requires that the connection
// tracer shares its map.
func requireConntrackNATMapShared(t *testing.T, cfg *config.Config, tr *Tracer) *ebpf.Map {
	ctks := []netlink.Conntracker{tr.conntracker}
	if chain, ok := tr.conntracker.(*chainConntracker); ok {
		ctks = chain.ctks
	}
	if !slices.ContainsFunc(ctks, func(c netlink.Conntracker) bool { _, ok := c.(*ebpfConntracker); return ok }) {
		t.Skip("ebpf conntracker not loaded")
	}
	if !kprobe.ClassificationSupported(cfg) {
		t.Skip("protocol classification not supported, so the map isn't shared")
	}
	natMap := sharedConntrackNATMap(cfg, tr.conntracker, true, hostBPFNATDataplane)
	require.NotNil(t, natMap, "ebpf conntracker map not shared")
	m, err := tr.ebpfTracer.GetMap(probes.ConnectionTupleToSocketSKBConnMap)
	require.NoError(t, err)
	require.Equal(t, uint32(1), m.MaxEntries(), "tracer loaded without the conntracker's map")
	return natMap
}

// TestNATClassificationCleanup checks that closing both ends of a SNAT'd connection on this host deletes the
// classification under both of its tuples. Each tuple is one end's own and the other end's packet tuple, and is
// marked as seen from both sides, so it is only deleted by the second of its two cleanups.
func (s *TracerSuite) TestNATClassificationCleanup() {
	t := s.T()
	if !kprobe.ClassificationSupported(testConfig()) {
		t.Skip("protocol classification not supported")
	}
	cfg := testConfig()
	cfg.EnableEbpfConntracker = true
	tr := setupTracer(t, cfg)
	if tr.ebpfTracer.Type() == connection.TracerTypeSK {
		t.Skip("the sk tracer doesn't classify with the conntrack map")
	}
	requireConntrackNATMapShared(t, cfg, tr)
	netlinktestutil.SetupSNAT(t)

	protoMap, err := tr.GetMap(probes.ConnectionProtocolMap)
	require.NoError(t, err)
	tlsMap, err := tr.GetMap(probes.EnhancedTLSTagsMap)
	require.NoError(t, err)

	// waitClosed waits for userspace to store c's close, which is when it deletes the conntrack entry
	waitClosed := func(t *testing.T, c net.Conn) {
		require.EventuallyWithT(t, func(collect *assert.CollectT) {
			conns, cleanup := getConnections(collect, tr)
			defer cleanup()
			conn, _ := findConnection(c.LocalAddr(), c.RemoteAddr(), conns)
			if assert.NotNil(collect, conn, "closed connection not found") {
				assert.True(collect, conn.IsClosed)
			}
		}, 5*time.Second, 100*time.Millisecond)
	}

	tests := []struct {
		name string
		// deferred is whether userspace defers deleting the conntrack entry of the first end to close
		deferred bool
		close    func(t *testing.T, client, server net.Conn)
	}{
		{
			name:     "client closes first",
			deferred: true,
			close: func(t *testing.T, client, server net.Conn) {
				require.NoError(t, client.Close())
				waitClosed(t, client)
				require.NoError(t, server.Close())
			},
		},
		{
			name:     "server closes first",
			deferred: true,
			close: func(t *testing.T, client, server net.Conn) {
				require.NoError(t, server.Close())
				waitClosed(t, server)
				require.NoError(t, client.Close())
			},
		},
		{
			// the server's tcp_done flushes it before close(), and its conntrack entry is gone by then, so only
			// tcp_done's cleanup can find the client's tuple
			name:     "client resets",
			deferred: false,
			close: func(t *testing.T, client, server net.Conn) {
				require.NoError(t, client.(*net.TCPConn).SetLinger(0))
				require.NoError(t, client.Close())
				waitClosed(t, client)
				require.NoError(t, server.Close())
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if !tt.deferred {
				// tcp_done only flushes, and cleans up, a connection it reports as failed
				checkSkipFailureConnectionsTests(t)
				tr.closedNATTranslations.setMax(0)
				t.Cleanup(func() { tr.closedNATTranslations.setMax(int(cfg.MaxTrackedConnections)) })
			}
			ln, err := net.Listen("tcp4", "127.0.0.1:0")
			require.NoError(t, err)
			t.Cleanup(func() { _ = ln.Close() })
			accepted := make(chan net.Conn, 1)
			go func() {
				c, err := ln.Accept()
				if err == nil {
					accepted <- c
				}
				close(accepted)
			}()
			d := net.Dialer{LocalAddr: &net.TCPAddr{IP: net.ParseIP("6.6.6.6")}, Timeout: 5 * time.Second}
			client, err := d.Dial("tcp", ln.Addr().String())
			require.NoError(t, err)
			t.Cleanup(func() { _ = client.Close() })
			server := <-accepted
			require.NotNil(t, server)
			t.Cleanup(func() { _ = server.Close() })
			require.Equal(t, "7.7.7.7", server.RemoteAddr().(*net.TCPAddr).IP.String(), "connection wasn't SNAT'd")

			now, err := ddebpf.NowNanoseconds()
			require.NoError(t, err)
			stack := netebpf.ProtocolStackWrapper{Updated: uint64(now), Stack: netebpf.ProtocolStack{Flags: flagServerSide | flagClientSide}}
			tags := netebpf.TLSTagsWrapper{Updated: uint64(now), Info: netebpf.TLSTags{Chosen_version: tls.VersionTLS12}}
			keys := map[string]netebpf.ConnTuple{
				"client's tuple": normalizedClassificationKey(client.LocalAddr(), client.RemoteAddr()),
				"server's tuple": normalizedClassificationKey(server.LocalAddr(), server.RemoteAddr()),
			}
			for _, k := range keys {
				require.NoError(t, protoMap.Put(unsafe.Pointer(&k), unsafe.Pointer(&stack)))
				require.NoError(t, tlsMap.Put(unsafe.Pointer(&k), unsafe.Pointer(&tags)))
			}

			tt.close(t, client, server)

			require.EventuallyWithT(t, func(collect *assert.CollectT) {
				for name, k := range keys {
					var gotStack netebpf.ProtocolStackWrapper
					assert.ErrorIs(collect, protoMap.Lookup(unsafe.Pointer(&k), unsafe.Pointer(&gotStack)), ebpf.ErrKeyNotExist, "connection_protocol under the %s", name)
					var gotTags netebpf.TLSTagsWrapper
					assert.ErrorIs(collect, tlsMap.Lookup(unsafe.Pointer(&k), unsafe.Pointer(&gotTags)), ebpf.ErrKeyNotExist, "tls_enhanced_tags under the %s", name)
				}
			}, 3*time.Second, 100*time.Millisecond)
		})
	}

	// the conntrack map supplies the NAT'd tuples here
	t.Run("equal ports", func(t *testing.T) { testNATSidesCleanup(t, tr, dialEqualPorts) })
	t.Run("port-rewriting SNAT", func(t *testing.T) {
		first, last := portRewriteRange(t)
		netlinktestutil.SetupSNATPortRewrite(t, first, last)
		testNATSidesCleanup(t, tr, dialRewrittenPort)
	})
}

// testNATSidesCleanup checks the sides that the two ends of a SNAT'd connection mark on the classification entries
// they share, and that the entries outlive the first end's close. Each end looks up the entry under its own tuple and
// under the NAT'd tuple, so each entry is shared by both ends. dial connects them in a way that makes comparing the
// ends' source ports useless for telling them apart, so only the tuples' orientation does. The caller sets up the
// SNAT (netlinktestutil.SetupSNAT).
func testNATSidesCleanup(t *testing.T, tr *Tracer, dial func(t *testing.T) (client, server net.Conn)) {
	protoMap, err := tr.GetMap(probes.ConnectionProtocolMap)
	require.NoError(t, err)

	client, server := dial(t)
	require.Equal(t, "7.7.7.7", server.RemoteAddr().(*net.TCPAddr).IP.String(), "connection wasn't SNAT'd")

	// unclassified entries for the ends to mark
	now, err := ddebpf.NowNanoseconds()
	require.NoError(t, err)
	stack := netebpf.ProtocolStackWrapper{Updated: uint64(now)}
	keys := map[string]netebpf.ConnTuple{
		"client's tuple": normalizedClassificationKey(client.LocalAddr(), client.RemoteAddr()),
		"server's tuple": normalizedClassificationKey(server.LocalAddr(), server.RemoteAddr()),
	}
	for _, k := range keys {
		require.NoError(t, protoMap.Put(unsafe.Pointer(&k), unsafe.Pointer(&stack)))
	}

	// each end updates its stats, and so marks its side, when it sends and receives
	require.NoError(t, tracertestutil.SetTestDeadline(client))
	require.NoError(t, tracertestutil.SetTestDeadline(server))
	buf := make([]byte, 1)
	for _, c := range [][2]net.Conn{{client, server}, {server, client}} {
		_, err = c[0].Write([]byte{'x'})
		require.NoError(t, err)
		_, err = io.ReadFull(c[1], buf)
		require.NoError(t, err)
	}
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		for name, k := range keys {
			var got netebpf.ProtocolStackWrapper
			if assert.NoError(collect, protoMap.Lookup(unsafe.Pointer(&k), unsafe.Pointer(&got)), "connection_protocol under the %s", name) {
				assert.Equal(collect, uint8(flagServerSide|flagClientSide), got.Stack.Flags&(flagServerSide|flagClientSide), "sides marked under the %s", name)
			}
		}
	}, 3*time.Second, 100*time.Millisecond)

	// The first end's close only clears the sides. The close event is sent before the tcp_close return hook cleans
	// up, so wait for the cleared sides themselves: they show that the cleanup ran and deferred the deletion, where
	// an entry that is merely still there could just be one the cleanup hasn't reached yet. Only the tracer marks
	// the sides here, and neither end sends or receives again before the second close, so nothing marks them again.
	require.NoError(t, client.Close())
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		for name, k := range keys {
			var got netebpf.ProtocolStackWrapper
			if assert.NoError(collect, protoMap.Lookup(unsafe.Pointer(&k), unsafe.Pointer(&got)), "connection_protocol under the %s deleted by the first close", name) {
				assert.Zero(collect, got.Stack.Flags&(flagServerSide|flagClientSide), "sides not cleared under the %s", name)
			}
		}
	}, 3*time.Second, 100*time.Millisecond)

	// the second end's close deletes them
	require.NoError(t, server.Close())
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		for name, k := range keys {
			var got netebpf.ProtocolStackWrapper
			assert.ErrorIs(collect, protoMap.Lookup(unsafe.Pointer(&k), unsafe.Pointer(&got)), ebpf.ErrKeyNotExist, "connection_protocol under the %s", name)
		}
	}, 3*time.Second, 100*time.Millisecond)
}

// dialSNAT connects a client bound to 6.6.6.6 to a new listener on 127.0.0.1. With equalPorts, the client binds the
// listener's port, otherwise the kernel picks one. accept reports whether the connection is the one the test needs; if not, or if the port is
// in use on 6.6.6.6, it starts over with a new listener, and so a new port, a bounded number of times.
func dialSNAT(t *testing.T, equalPorts bool, accept func(client, server net.Conn) error) (client, server net.Conn) {
	const maxAttempts = 10
	for attempt := 1; ; attempt++ {
		ln, err := net.Listen("tcp4", "127.0.0.1:0")
		require.NoError(t, err)
		t.Cleanup(func() { _ = ln.Close() })
		port := 0
		if equalPorts {
			port = ln.Addr().(*net.TCPAddr).Port
		}
		d := net.Dialer{LocalAddr: &net.TCPAddr{IP: net.ParseIP("6.6.6.6"), Port: port}, Timeout: 5 * time.Second}
		// each cleanup closes its own attempt's conn, not a variable that a later attempt's failed dial leaves nil
		c, err := d.Dial("tcp", ln.Addr().String())
		if err == nil {
			t.Cleanup(func() { _ = c.Close() })
			s, aerr := ln.Accept()
			require.NoError(t, aerr)
			t.Cleanup(func() { _ = s.Close() })
			if err = accept(c, s); err == nil {
				_ = ln.Close()
				return c, s
			}
			_ = c.Close()
			_ = s.Close()
		} else {
			require.ErrorIs(t, err, syscall.EADDRINUSE, "dial failed after %d attempt(s)", attempt)
		}
		require.Less(t, attempt, maxAttempts, "no suitable connection after %d attempts: %v", attempt, err)
		t.Logf("attempt %d: %v, retrying with a new listener", attempt, err)
		_ = ln.Close()
	}
}

// dialEqualPorts connects 6.6.6.6:P to 127.0.0.1:P, which SNAT makes 7.7.7.7:P to 127.0.0.1:P: both ends' source
// port is P.
func dialEqualPorts(t *testing.T) (client, server net.Conn) {
	return dialSNAT(t, true, func(client, server net.Conn) error {
		// SNAT can still rewrite the port, e.g. when a leftover conntrack entry holds 7.7.7.7 with it
		if lport, rport := client.LocalAddr().(*net.TCPAddr).Port, server.RemoteAddr().(*net.TCPAddr).Port; lport != rport {
			return fmt.Errorf("SNAT rewrote the client's port %d to %d", lport, rport)
		}
		return nil
	})
}

// portRewriteRange returns the ports for SetupSNATPortRewrite: the top of the ephemeral range, above any port the
// listeners are likely to get.
func portRewriteRange(t *testing.T) (uint16, uint16) {
	_, end := network.EphemeralRange()
	require.Greater(t, end, uint16(1000), "ephemeral range unknown")
	return end - 99, end
}

// dialRewrittenPort connects 6.6.6.6:A to 127.0.0.1:Q, which SNAT, set up with SetupSNATPortRewrite, makes
// 7.7.7.7:B to 127.0.0.1:Q, with B > Q. normalize_tuple then keeps the client's NAT'd tuple as is, while the
// client's own port A matches neither B nor Q.
func dialRewrittenPort(t *testing.T) (client, server net.Conn) {
	first, last := portRewriteRange(t)
	return dialSNAT(t, false, func(client, server net.Conn) error {
		a := client.LocalAddr().(*net.TCPAddr).Port
		b := server.RemoteAddr().(*net.TCPAddr).Port
		q := server.LocalAddr().(*net.TCPAddr).Port
		if b == a || b < int(first) || b > int(last) || b <= q {
			return fmt.Errorf("SNAT made the client's port %d %d, for listener port %d", a, b, q)
		}
		return nil
	})
}

const (
	flagServerSide = 1 << 5
	flagClientSide = 1 << 6
)

// normalizedClassificationKey returns the classification maps' key for an IPv4 TCP connection, normalized the way
// normalize_tuple does.
func normalizedClassificationKey(local, remote net.Addr) netebpf.ConnTuple {
	l, r := local.(*net.TCPAddr), remote.(*net.TCPAddr)
	lLow, lHigh := util.ToLowHigh(util.AddressFromNetIP(l.IP))
	rLow, rHigh := util.ToLowHigh(util.AddressFromNetIP(r.IP))
	k := netebpf.ConnTuple{
		Saddr_h: lHigh, Saddr_l: lLow, Sport: uint16(l.Port),
		Daddr_h: rHigh, Daddr_l: rLow, Dport: uint16(r.Port),
		Metadata: uint32(netebpf.TCP) | uint32(netebpf.IPv4),
	}
	begin, end := network.EphemeralRange()
	ephemeral := func(p uint16) bool { return p >= begin && p <= end }
	if ephemeral(k.Sport) && !ephemeral(k.Dport) {
		return k
	}
	flip := (!ephemeral(k.Sport) && ephemeral(k.Dport)) || k.Dport > k.Sport
	if !flip && k.Sport == k.Dport {
		// equal ports: normalize_tuple breaks the tie on the address
		flip = k.Daddr_h > k.Saddr_h || (k.Daddr_h == k.Saddr_h && k.Daddr_l > k.Saddr_l)
	}
	if flip {
		k.Saddr_h, k.Saddr_l, k.Daddr_h, k.Daddr_l = k.Daddr_h, k.Daddr_l, k.Saddr_h, k.Saddr_l
		k.Sport, k.Dport = k.Dport, k.Sport
	}
	return k
}

func setupDropTrafficRule(tb testing.TB) (ns string) {
	state := testutil.IptablesSave(tb)
	tb.Cleanup(func() {
		testutil.IptablesRestore(tb, state)
	})
	cmds := []string{
		"iptables -A OUTPUT -p tcp -d 127.0.0.1 --dport 10000 -j DROP",
	}
	testutil.RunCommands(tb, cmds, false)
	return
}

// classifierEntryMaxSize bounds the size of the protocol classification entry program after verification and JIT
// constant blinding. It's the only classification program attached to a socket, and attaching charges that size
// against net.core.optmem_max: 20 KiB on kernels before 6.8 and on GKE COS, which also sets
// net.core.bpf_jit_harden=2. 7.85.0 failed to attach there. The budget is 1 KiB below 20 KiB because the same program
// can come out larger on other kernels (about 100 bytes larger on GKE COS than on Ubuntu 24.04), and the kernel also
// charges a small header. To stay under it, avoid inlining the same helper more than once, or move code into the
// tail-called programs (see classification_progs).
const classifierEntryMaxSize = 19 * 1024

func (s *TracerSuite) TestProtocolClassifierEntrySize() {
	t := s.T()
	cfg := testConfig()
	// the QUIC branch is dead code the verifier drops unless the flag is on
	cfg.EnableQUICTLSTags = true

	if !kprobe.ClassificationSupported(cfg) {
		t.Skip("protocol classification not supported")
	}

	// Constant blinding is done by the JIT, so without it the program would be measured unblinded.
	jitEnable, err := os.ReadFile("/proc/sys/net/core/bpf_jit_enable")
	if err != nil || strings.TrimSpace(string(jitEnable)) == "0" {
		t.Skip("BPF JIT is disabled, so constants can't be blinded")
	}

	// Blind constants like GKE COS does, since that's what makes the program biggest.
	const jitHarden = "/proc/sys/net/core/bpf_jit_harden"
	orig, err := os.ReadFile(jitHarden)
	require.NoError(t, err)
	if err := os.WriteFile(jitHarden, []byte("2"), 0644); err != nil {
		t.Skipf("can't enable constant blinding: %s", err)
	}
	t.Cleanup(func() { _ = os.WriteFile(jitHarden, orig, 0644) })

	// Make sure the tracer can attach the program however big it is, so the test measures it against the budget
	// rather than failing to attach: before 6.8, net.core.optmem_max defaults to 20 KiB.
	const optmemMax = "/proc/sys/net/core/optmem_max"
	origOptmem, err := os.ReadFile(optmemMax)
	require.NoError(t, err)
	if limit, err := strconv.Atoi(strings.TrimSpace(string(origOptmem))); err != nil || limit < 1<<18 {
		if err := os.WriteFile(optmemMax, []byte(strconv.Itoa(1<<18)), 0644); err != nil {
			t.Skipf("can't raise net.core.optmem_max: %s", err)
		}
		t.Cleanup(func() { _ = os.WriteFile(optmemMax, origOptmem, 0644) })
	}

	setupTracer(t, cfg)

	// Find this tracer's entry program through the program IDs it registered with pkg/ebpf, which records each
	// program's full name from the eBPF manager. The kernel truncates program names (and before 4.15 doesn't keep
	// them), and other processes may load programs with the same name.
	entryName := string(probes.ProtocolClassifierEntrySocketFilter)
	size := 0
	var id ebpf.ProgramID
	for {
		id, err = ebpf.ProgramGetNextID(id)
		if errors.Is(err, os.ErrNotExist) {
			break
		}
		require.NoError(t, err)

		if name, err := ddebpf.GetProgNameFromProgID(uint32(id)); err != nil || name != entryName {
			continue
		}
		if module, err := ddebpf.GetModuleFromProgID(uint32(id)); err != nil || module != "npm_tracer" {
			continue
		}
		prog, err := ebpf.NewProgramFromID(id)
		if err != nil {
			continue // registered by a tracer from an earlier test, unloaded since
		}
		info, err := prog.Info()
		prog.Close()
		require.NoError(t, err)
		// Program IDs only increase, so the last match is the one this test's tracer loaded.
		size, err = info.TranslatedSize()
		require.NoError(t, err)
	}

	require.NotZero(t, size, "%s not loaded", entryName)
	if ebpftest.GetBuildMode() == ebpftest.CORE && kv < kernel.VersionCode(5, 0, 0) {
		// The CO-RE program comes out larger on older kernels (19,920 bytes on Ubuntu 18.04's 4.18 and 20,408 on Amazon
		// Linux 2's 4.14), too close to the limit for a budget meant to leave room for newer kernels like GKE COS's.
		// Constant blinding is off by default on those kernels, and enabling it there isn't a configuration this test
		// covers.
		t.Skipf("%s is %d bytes after constant blinding in CO-RE mode; the budget doesn't apply before kernel 5.0", entryName, size)
	}
	assert.LessOrEqual(t, size, classifierEntryMaxSize,
		"%s is %d bytes after constant blinding; keep it under %d so it can be attached on hosts with net.core.optmem_max=20480 (e.g. GKE COS nodes, which also blind constants)",
		entryName, size, classifierEntryMaxSize)
}

func (s *TracerSuite) TestTLSClassification() {
	t := s.T()
	cfg := testConfig()

	if !kprobe.ClassificationSupported(cfg) {
		t.Skip("protocol classification not supported")
	}

	tr := setupTracer(t, cfg)

	type tlsTest struct {
		name            string
		postTracerSetup func(t *testing.T) (port uint16, scenario uint16)
		validation      func(t *testing.T, tr *Tracer, port uint16, scenario uint16)
	}

	tests := make([]tlsTest, 0)
	for _, scenario := range []uint16{tls.VersionTLS10, tls.VersionTLS11, tls.VersionTLS12, tls.VersionTLS13} {
		scenario := scenario
		tests = append(tests, tlsTest{
			name: strings.Replace(tls.VersionName(scenario), " ", "-", 1),
			postTracerSetup: func(t *testing.T) (uint16, uint16) {
				srv := usmtestutil.NewTLSServerWithSpecificVersion("localhost:0", func(conn net.Conn) {
					defer conn.Close()
					tracertestutil.SetTestDeadline(conn)
					_, err := io.Copy(conn, conn)
					if err != nil {
						t.Logf("Failed to echo data: %v\n", err)
						return
					}
				}, scenario)
				done := make(chan struct{})
				require.NoError(t, srv.Run(done))
				t.Cleanup(func() { close(done) })

				// Retrieve the actual port assigned to the server
				addr := srv.Address()
				_, portStr, err := net.SplitHostPort(addr)
				require.NoError(t, err)
				portInt, err := strconv.Atoi(portStr)
				require.NoError(t, err)
				port := uint16(portInt)

				tlsConfig := &tls.Config{
					MinVersion:             scenario,
					MaxVersion:             scenario,
					InsecureSkipVerify:     true,
					SessionTicketsDisabled: true,
					ClientSessionCache:     nil,
				}
				conn, err := tracertestutil.DialTCP("tcp", addr)
				require.NoError(t, err)
				defer conn.Close()

				tlsConn := tls.Client(conn, tlsConfig)
				require.NoError(t, tlsConn.Handshake())

				return port, scenario
			},
			validation: func(t *testing.T, tr *Tracer, port uint16, scenario uint16) {
				require.EventuallyWithT(t, func(ct *assert.CollectT) {
					require.True(ct, validateTLSTags(ct, tr, port, scenario), "TLS tags not set")
				}, 3*time.Second, 100*time.Millisecond, "couldn't find TLS connection matching: dst port %v", port)
			},
		})
	}
	// A connection_protocol entry can outlive its connection, so a new connection reusing the same tuple can start
	// with the encryption layer already known. Its handshake must still be parsed so the new connection gets TLS tags.
	tests = append(tests, tlsTest{
		name: "Stale-TLS-Entry",
		postTracerSetup: func(t *testing.T) (uint16, uint16) {
			scenario := uint16(tls.VersionTLS12)
			// IPv4 explicitly: localhost can resolve to ::1, and setConnectionProtocol seeds an IPv4 tuple.
			srv := usmtestutil.NewTLSServerWithSpecificVersion("127.0.0.1:0", func(conn net.Conn) {
				defer conn.Close()
				tracertestutil.SetTestDeadline(conn)
				_, _ = io.Copy(conn, conn)
			}, scenario)
			done := make(chan struct{})
			require.NoError(t, srv.Run(done))
			t.Cleanup(func() { close(done) })

			addr := srv.Address()
			_, portStr, err := net.SplitHostPort(addr)
			require.NoError(t, err)
			portInt, err := strconv.Atoi(portStr)
			require.NoError(t, err)

			conn, err := tracertestutil.DialTCP("tcp", addr)
			require.NoError(t, err)
			defer conn.Close()

			// Simulate the leaked entry: mark the tuple as TLS before any payload is sent.
			setConnectionProtocol(t, tr, conn, netebpf.ProtocolStack{
				Encryption: protocols.FromProtocolType(protocols.TLS),
			})

			tlsConn := tls.Client(conn, &tls.Config{
				MinVersion:             scenario,
				MaxVersion:             scenario,
				InsecureSkipVerify:     true,
				SessionTicketsDisabled: true,
			})
			require.NoError(t, tlsConn.Handshake())

			return uint16(portInt), scenario
		},
		validation: func(t *testing.T, tr *Tracer, port uint16, scenario uint16) {
			require.EventuallyWithT(t, func(ct *assert.CollectT) {
				require.True(ct, validateTLSTags(ct, tr, port, scenario), "TLS tags not set")
			}, 3*time.Second, 100*time.Millisecond, "couldn't find TLS connection matching: dst port %v", port)
		},
	})
	tests = append(tests, tlsTest{
		name: "Invalid-TLS-Handshake",
		postTracerSetup: func(t *testing.T) (uint16, uint16) {
			// server that accepts connections but does not perform TLS handshake
			listener, err := net.Listen("tcp", "localhost:0")
			require.NoError(t, err)
			t.Cleanup(func() { listener.Close() })

			go func() {
				for {
					conn, err := listener.Accept()
					if err != nil {
						return
					}
					go func(c net.Conn) {
						tracertestutil.SetTestDeadline(c)
						defer tracertestutil.GracefulCloseTCP(c)
						buf := make([]byte, 1024)
						_, _ = c.Read(buf)
						// Do nothing with the data
					}(conn)
				}
			}()

			// Retrieve the actual port from the listener address
			addr := listener.Addr().String()
			_, portStr, err := net.SplitHostPort(addr)
			require.NoError(t, err)
			portInt, err := strconv.Atoi(portStr)
			require.NoError(t, err)
			port := uint16(portInt)

			// Client connects to the server
			conn, err := tracertestutil.DialTCP("tcp", addr)
			require.NoError(t, err)
			defer tracertestutil.GracefulCloseTCP(conn)
			tracertestutil.SetTestDeadline(conn)

			// Send invalid TLS handshake data
			_, err = conn.Write([]byte("invalid TLS data"))
			require.NoError(t, err)

			// Since this is invalid TLS, scenario can be set to something irrelevant, e.g., TLS.VersionTLS12
			// or just 0 since the validation doesn't rely on the scenario for this test.
			return port, tls.VersionTLS12
		},
		validation: func(t *testing.T, tr *Tracer, port uint16, _ uint16) {
			// Verify that no TLS tags are set for this connection
			require.EventuallyWithT(t, func(ct *assert.CollectT) {
				payload, cleanup := getConnections(ct, tr)
				defer cleanup()
				for _, c := range payload.Conns {
					if c.DPort == port && c.ProtocolStack.Contains(protocols.TLS) {
						t.Log("Unexpected TLS protocol detected for invalid handshake")
						require.Fail(ct, "unexpected TLS tags")
					}
				}
			}, 3*time.Second, 100*time.Millisecond)
		},
	})

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Cleanup(func() {
				tr.RemoveClient(clientID)
				_ = tr.Pause()
			})
			tr.RemoveClient(clientID)
			require.NoError(t, tr.RegisterClient(clientID))
			require.NoError(t, tr.Resume(), "enable probes - before post tracer")
			port, scenario := tt.postTracerSetup(t)
			require.NoError(t, tr.Pause(), "disable probes - after post tracer")
			tt.validation(t, tr, port, scenario)
		})
	}
}

// setConnectionProtocol writes stack into the connection_protocol map for both directions of an IPv4 TCP conn, keyed
// the way the socket filter looks it up (no PID or netns).
func setConnectionProtocol(t *testing.T, tr *Tracer, conn net.Conn, stack netebpf.ProtocolStack) {
	t.Helper()
	setConnectionProtocolForAddrs(t, tr, conn.LocalAddr().(*net.TCPAddr), conn.RemoteAddr().(*net.TCPAddr), stack)
}

// setConnectionProtocolForAddrs is setConnectionProtocol for the connection between local and remote.
func setConnectionProtocolForAddrs(t *testing.T, tr *Tracer, local, remote *net.TCPAddr, stack netebpf.ProtocolStack) {
	t.Helper()
	connProtocolMap, err := tr.GetMap(probes.ConnectionProtocolMap)
	require.NoError(t, err)

	// An IPv4 key on an IPv6 conn would never be looked up, silently turning the caller's test into a no-op.
	require.NotNil(t, local.IP.To4(), "setConnectionProtocol only supports IPv4 connections, got %v", local)
	require.NotNil(t, remote.IP.To4(), "setConnectionProtocol only supports IPv4 connections, got %v", remote)
	localLow, localHigh := util.ToLowHigh(util.AddressFromNetIP(local.IP))
	remoteLow, remoteHigh := util.ToLowHigh(util.AddressFromNetIP(remote.IP))
	value := netebpf.ProtocolStackWrapper{Updated: 1, Stack: stack}

	key := netebpf.ConnTuple{
		Saddr_h:  localHigh,
		Saddr_l:  localLow,
		Daddr_h:  remoteHigh,
		Daddr_l:  remoteLow,
		Sport:    uint16(local.Port),
		Dport:    uint16(remote.Port),
		Metadata: uint32(netebpf.TCP) | uint32(netebpf.IPv4),
	}
	require.NoError(t, connProtocolMap.Put(unsafe.Pointer(&key), unsafe.Pointer(&value)))

	key.Saddr_h, key.Saddr_l, key.Daddr_h, key.Daddr_l = remoteHigh, remoteLow, localHigh, localLow
	key.Sport, key.Dport = uint16(remote.Port), uint16(local.Port)
	require.NoError(t, connProtocolMap.Put(unsafe.Pointer(&key), unsafe.Pointer(&value)))
}

func validateTLSTags(t *assert.CollectT, tr *Tracer, port uint16, scenario uint16) bool {
	payload, cleanup := getConnections(t, tr)
	defer cleanup()
	for _, c := range payload.Conns {
		if c.DPort == port && c.ProtocolStack.Contains(protocols.TLS) && !c.TLSTags.IsEmpty() {
			tlsTags := c.TLSTags.GetDynamicTags()

			// Check that the cipher suite ID tag is present
			cipherSuiteTagFound := false
			for key := range tlsTags {
				if strings.HasPrefix(key, ddtls.TagTLSCipherSuiteID) {
					cipherSuiteTagFound = true
					break
				}
			}
			if !cipherSuiteTagFound {
				return false
			}

			// Check that the negotiated version tag is present
			negotiatedVersionTag := ddtls.VersionTags[scenario]
			if _, ok := tlsTags[negotiatedVersionTag]; !ok {
				return false
			}

			// Check that the client offered version tag is present
			clientVersionTag := ddtls.ClientVersionTags[scenario]
			if _, ok := tlsTags[clientVersionTag]; !ok {
				return false
			}

			// The TLS 1.3 clients here offer TLS 1.3 only. Their TLS 1.2 legacy version must not count as an offer
			// when supported_versions is present (RFC 8446 Section 4.2.1).
			if scenario == tls.VersionTLS13 {
				if _, ok := tlsTags[ddtls.ClientVersionTags[tls.VersionTLS12]]; ok {
					return false
				}
			}

			return true
		}
	}
	return false
}

func skipOnEbpflessNotSupported(t *testing.T, cfg *config.Config) {
	if cfg.EnableEbpfless {
		t.Skip("not supported on ebpf-less")
	}
}

func skipEbpflessTodo(t *testing.T, cfg *config.Config) {
	if cfg.EnableEbpfless {
		t.Skip("TODO: ebpf-less")
	}
}

func getHandshakeBuffer(t *testing.T, srvAddr string) []byte {
	rawConn, err := tracertestutil.DialTCP("tcp", srvAddr)
	require.NoError(t, err)
	defer rawConn.Close()

	client := tls.Client(rawConn, &tls.Config{InsecureSkipVerify: true})
	_ = client.Handshake() // Perform the handshake

	response := make([]byte, 1024)
	n, err := rawConn.Read(response)
	require.NoError(t, err)
	return response[:n]
}

func waitForTracer(t *testing.T, tr *Tracer, srvAddr string) {
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		client, err := tracertestutil.DialTCP("tcp", srvAddr)
		require.NoError(collect, err)
		defer client.Close()

		conns, cleanup := getConnections(collect, tr)
		defer cleanup()
		_, found := findConnection(client.LocalAddr(), client.RemoteAddr(), conns)
		require.True(collect, found)
	}, time.Second*15, time.Second)
}

func sendMessage(t *testing.T, conn net.Conn, message []byte) []byte {
	_, err := conn.Write(message)
	require.NoError(t, err)

	response := make([]byte, len(message))
	_, err = conn.Read(response)
	require.NoError(t, err)

	return response
}

func (s *TracerSuite) TestTLSRawClient() {
	t := s.T()
	cfg := testConfig()

	if !kprobe.ClassificationSupported(cfg) {
		t.Skip("protocol classification not supported")
	}

	tr := setupTracer(t, cfg)

	srv := usmtestutil.NewTCPServer("localhost:9999", func(conn net.Conn) {
		defer conn.Close()
		_, _ = io.Copy(conn, conn)
	}, false)
	done := make(chan struct{})
	t.Cleanup(func() { close(done) })
	require.NoError(t, srv.Run(done))

	waitForTracer(t, tr, srv.Address())
	handshake := getHandshakeBuffer(t, srv.Address())

	tr.RemoveClient(clientID)
	require.NoError(t, tr.RegisterClient(clientID))

	t.Run("TLS then HTTP", func(t *testing.T) {
		conn, err := tracertestutil.DialTCP("tcp", srv.Address())
		require.NoError(t, err)
		defer conn.Close()

		// First send the TLS handshake, which should be classified as TLS
		sendMessage(t, conn, handshake)

		require.EventuallyWithT(t, func(collect *assert.CollectT) {
			conns, cleanup := getConnections(collect, tr)
			defer cleanup()
			c, found := findConnection(conn.LocalAddr(), conn.RemoteAddr(), conns)
			require.True(collect, found)
			assert.True(collect, c.ProtocolStack.Contains(protocols.TLS), "expected TLS protocol")
		}, time.Second*5, time.Millisecond*200)

		// Now send HTTP traffic, which should not be classified as TLS was already detected
		sendMessage(t, conn, []byte("GET / HTTP/1.1\r\nHost: localhost\r\n\r\n"))

		require.EventuallyWithT(t, func(collect *assert.CollectT) {
			conns, cleanup := getConnections(collect, tr)
			defer cleanup()
			c, found := findConnection(conn.LocalAddr(), conn.RemoteAddr(), conns)
			require.True(collect, found)
			assert.True(collect, c.ProtocolStack.Contains(protocols.TLS), "expected TLS protocol")
			assert.False(collect, c.ProtocolStack.Contains(protocols.HTTP), "not expected HTTP protocol")
		}, time.Second*5, time.Millisecond*200)
	})

	tr.RemoveClient(clientID)
	require.NoError(t, tr.RegisterClient(clientID))

	t.Run("HTTP then TLS", func(t *testing.T) {
		conn, err := tracertestutil.DialTCP("tcp", srv.Address())
		require.NoError(t, err)
		defer conn.Close()

		// First send HTTP traffic, which should be classified as HTTP
		sendMessage(t, conn, []byte("GET / HTTP/1.1\r\nHost: localhost\r\n\r\n"))

		require.EventuallyWithT(t, func(collect *assert.CollectT) {
			conns, cleanup := getConnections(collect, tr)
			defer cleanup()
			c, found := findConnection(conn.LocalAddr(), conn.RemoteAddr(), conns)
			require.True(collect, found)
			assert.False(collect, c.ProtocolStack.Contains(protocols.TLS), "not expected TLS protocol")
			assert.True(collect, c.ProtocolStack.Contains(protocols.HTTP), "expected HTTP protocol")
		}, time.Second*5, time.Millisecond*200)

		// Now send the TLS handshake, which should not be classified as HTTP was already detected
		sendMessage(t, conn, handshake)

		require.EventuallyWithT(t, func(collect *assert.CollectT) {
			conns, cleanup := getConnections(collect, tr)
			defer cleanup()
			c, found := findConnection(conn.LocalAddr(), conn.RemoteAddr(), conns)
			require.True(collect, found)
			assert.False(collect, c.ProtocolStack.Contains(protocols.TLS), "not expected TLS protocol")
			assert.True(collect, c.ProtocolStack.Contains(protocols.HTTP), "expected HTTP protocol")
		}, time.Second*5, time.Millisecond*200)
	})
}

func (s *TracerSuite) TestTCPSynRst() {
	// test for dialing a server that is closed - so we first send a SYN packet, and immediately get a RST back
	t := s.T()
	cfg := testConfig()

	if isPrebuilt(cfg) {
		t.Skip("failed connections not supported on prebuilt")
	}

	tr := setupTracer(t, cfg)

	// create a linux socket which will reserve a port for us
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_STREAM, 0)
	require.NoError(t, err)
	defer unix.Close(fd)

	// bind it to a port
	unixLaddr := &unix.SockaddrInet4{
		Port: 0,
	}
	copy(unixLaddr.Addr[:], net.ParseIP("127.0.0.1").To4())
	err = unix.Bind(fd, unixLaddr)
	require.NoError(t, err)

	// get the port it bound to
	addr, err := unix.Getsockname(fd)
	require.NoError(t, err)
	localAddr := &net.TCPAddr{
		IP:   addr.(*unix.SockaddrInet4).Addr[:],
		Port: addr.(*unix.SockaddrInet4).Port,
	}

	unixRemoteAddr := &unix.SockaddrInet4{
		Port: 47,
	}
	copy(unixRemoteAddr.Addr[:], net.ParseIP("127.0.0.1").To4())
	err = unix.Connect(fd, unixRemoteAddr)
	require.Error(t, err)
	require.Equal(t, unix.ECONNREFUSED, err)
	remoteAddr := &net.TCPAddr{
		IP:   unixRemoteAddr.Addr[:],
		Port: unixRemoteAddr.Port,
	}

	var conn *network.ConnectionStats
	var ok bool

	// for ebpfless, wait for the packet capture to appear
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		connections, cleanup := getConnections(collect, tr)
		defer cleanup()
		conn, ok = findConnection(localAddr, remoteAddr, connections)
		require.True(collect, ok)
	}, 3*time.Second, 100*time.Millisecond, "couldn't find connection")

	// there is both an incoming and outgoing connection on loopback, just make sure it's not UNKNOWN
	assert.NotEqual(t, network.UNKNOWN, conn.Direction)

	assert.Equal(t, uint32(1), conn.TCPFailures[uint16(unix.ECONNREFUSED)])
	assert.Equal(t, uint16(1), conn.Monotonic.TCPClosed)
}

// tlsCertTestCase is a server certificate chain and the CertInfo the tracer should report for it
type tlsCertTestCase struct {
	serverAddr string
	certFile   string
	keyFile    string
	// clientCAFile makes the server require a client certificate, which the client sends
	clientCAFile string
	// lateCertFiles are DER certificates the server serializes, in order, later in the same handshake
	lateCertFiles []string
	// lateCertSerial, when set, is the serial of the first of lateCertFiles, which must be stored as
	// a flight of its own, with lateCertDepth certificates after it
	lateCertSerial string
	lateCertDepth  uint8
	// idleCertFiles are DER certificates the server serializes after each request, outside any SSL
	// call, on the thread that runs the next handshake
	idleCertFiles []string
	// sideConnectAddr makes the server open a TCP connection to this address as it writes its
	// Certificate message, inside the handshake call before the flight is sent; that connection
	// must not take the cert
	sideConnectAddr string
	// sideConnectSend makes the server also send a byte on that connection. The report goes to the
	// first TCP send or receive on the thread inside the SSL call, whatever the socket, so that
	// connection takes the cert, which must be tc.expected, and the TLS connection gets none.
	sideConnectSend bool
	// expectNoCert means the connection must have no certificate
	expectNoCert bool
	expected     network.CertInfo
	tags         []string
}

func tlsCertTestCases(t *testing.T) map[string]tlsCertTestCase {
	cases := map[string]tlsCertTestCase{
		// self-signed RSA-2048 leaf, no CA sent
		"rsa": {
			serverAddr: "127.0.0.1:8002",
			certFile:   "example.com.crt",
			keyFile:    "example.com.key",
			expected: network.CertInfo{
				SerialNumber: "4dcfeb0a16bcfddba47a1fae9d28b4bd0b9212e7",
				Domain:       "example.com",
				Validity: network.CertValidity{
					NotBefore: time.Date(2025, time.October, 2, 18, 5, 2, 0, time.UTC),
					NotAfter:  time.Date(2026, time.November, 6, 18, 5, 2, 0, time.UTC),
				},
				Algorithms:  network.CertAlgorithms{KeyAlgorithm: "rsa", KeySize: 2048, SignatureAlgorithm: "sha256-rsa"},
				IssuerAKI:   "e40fc638a8bdda66661fe7d5e28493c0e90d2064",
				ChainTopAKI: "e40fc638a8bdda66661fe7d5e28493c0e90d2064",
			},
			tags: []string{
				"tls_cert_key_algorithm:rsa",
				"tls_cert_key_size:2048",
				"tls_cert_signature_algorithm:sha256-rsa",
			},
		},
		// ECDSA P-256 leaf issued by an ECDSA P-384 CA, sent as a chain
		"ecdsa chain": {
			serverAddr: "127.0.0.1:8003",
			certFile:   "ecdsa-chain.crt",
			keyFile:    "ecdsa-chain.key",
			expected: network.CertInfo{
				SerialNumber: "5eed",
				Domain:       "ecdsa.example.com",
				Validity:     leafValidity(t, "ecdsa-chain.crt"),
				Algorithms:   network.CertAlgorithms{KeyAlgorithm: "ecdsa", Curve: "p256", SignatureAlgorithm: "ecdsa-sha384"},
				IssuerAKI:    "4bc89d8a03fac68002c455b2e04e0454c861a23d",
				ChainTopAKI:  "4bc89d8a03fac68002c455b2e04e0454c861a23d",
				ChainDepth:   1,
				Chain: [network.MaxChainCAs]network.CertAlgorithms{
					{KeyAlgorithm: "ecdsa", Curve: "p384", SignatureAlgorithm: "ecdsa-sha384"},
				},
			},
			tags: []string{
				"tls_cert_key_algorithm:ecdsa",
				"tls_cert_curve:p256",
				"tls_cert_signature_algorithm:ecdsa-sha384",
				"tls_ca_key_algorithm:ecdsa",
				"tls_ca_curve:p384",
				"tls_ca_signature_algorithm:ecdsa-sha384",
			},
		},
		// ECDSA P-256 leaf, ECDSA P-384 intermediate signed with RSA-PSS, RSA-3072 root, all sent
		"three certificate chain": {
			serverAddr: "127.0.0.1:8004",
			certFile:   "deep-chain.crt",
			keyFile:    "deep-chain.key",
			expected: network.CertInfo{
				SerialNumber: "0a03",
				Domain:       "chain.example.com",
				Validity:     leafValidity(t, "deep-chain.crt"),
				Algorithms:   network.CertAlgorithms{KeyAlgorithm: "ecdsa", Curve: "p256", SignatureAlgorithm: "ecdsa-sha384"},
				IssuerAKI:    "f3ef08af3ebd0b21b279686831b2edb83dac02df",
				ChainTopAKI:  "0d06223037d3e1380687c36b4afd2f25241f8f67",
				ChainDepth:   2,
				Chain: [network.MaxChainCAs]network.CertAlgorithms{
					{KeyAlgorithm: "ecdsa", Curve: "p384", SignatureAlgorithm: "sha256-rsa-pss"},
					{KeyAlgorithm: "rsa", KeySize: 3072, SignatureAlgorithm: "sha384-rsa"},
				},
			},
			tags: []string{
				"tls_cert_key_algorithm:ecdsa",
				"tls_cert_curve:p256",
				"tls_cert_signature_algorithm:ecdsa-sha384",
				"tls_ca_key_algorithm:ecdsa",
				"tls_ca_curve:p384",
				"tls_ca_signature_algorithm:sha256-rsa-pss",
			},
		},
		// self-signed CA certificate used as the server certificate: the leaf is the first
		// certificate sent, whatever its keyUsage
		"ca as leaf": {
			serverAddr: "127.0.0.1:8005",
			certFile:   "ca-leaf.crt",
			keyFile:    "ca-leaf.key",
			expected: network.CertInfo{
				SerialNumber: "0b01",
				Domain:       "ca-leaf.example.com",
				Validity:     leafValidity(t, "ca-leaf.crt"),
				Algorithms:   network.CertAlgorithms{KeyAlgorithm: "ecdsa", Curve: "p256", SignatureAlgorithm: "ecdsa-sha256"},
				IssuerAKI:    "5417bd1a06738c80a555f8a41f7999e127558f1e",
				ChainTopAKI:  "5417bd1a06738c80a555f8a41f7999e127558f1e",
			},
			tags: []string{
				"tls_cert_key_algorithm:ecdsa",
				"tls_cert_curve:p256",
				"tls_cert_signature_algorithm:ecdsa-sha256",
			},
		},
		// leaf, int2 and int1 sent without the root: the leaf's AKI is int2's key and the top AKI
		// is the root's
		"chain without root": {
			serverAddr: "127.0.0.1:8006",
			certFile:   "noroot-chain.crt",
			keyFile:    "noroot-chain.key",
			expected: network.CertInfo{
				SerialNumber: "0c04",
				Domain:       "noroot.example.com",
				Validity:     leafValidity(t, "noroot-chain.crt"),
				Algorithms:   network.CertAlgorithms{KeyAlgorithm: "ecdsa", Curve: "p256", SignatureAlgorithm: "ecdsa-sha256"},
				IssuerAKI:    "6c2a183805eb302f36de413d46a0d60820d4a696",
				ChainTopAKI:  "7e921778b63c3c4575556ebf37524ebc40d27d14",
				ChainDepth:   2,
				Chain: [network.MaxChainCAs]network.CertAlgorithms{
					{KeyAlgorithm: "ecdsa", Curve: "p256", SignatureAlgorithm: "ecdsa-sha384"},
					{KeyAlgorithm: "ecdsa", Curve: "p384", SignatureAlgorithm: "sha256-rsa"},
				},
			},
			tags: []string{
				"tls_cert_key_algorithm:ecdsa",
				"tls_cert_curve:p256",
				"tls_cert_signature_algorithm:ecdsa-sha256",
				"tls_ca_key_algorithm:ecdsa",
				"tls_ca_curve:p256",
				"tls_ca_signature_algorithm:ecdsa-sha384",
			},
		},
		// leaf and four intermediates: the depth counts all of them, the chain keeps the first
		// three, and the top AKI comes from the last one sent
		"chain longer than the array": {
			serverAddr: "127.0.0.1:8007",
			certFile:   "long-chain.crt",
			keyFile:    "long-chain.key",
			expected: network.CertInfo{
				SerialNumber: "0d06",
				Domain:       "long.example.com",
				Validity:     leafValidity(t, "long-chain.crt"),
				Algorithms:   network.CertAlgorithms{KeyAlgorithm: "ecdsa", Curve: "p256", SignatureAlgorithm: "ecdsa-sha256"},
				IssuerAKI:    "d2f5d0a15da20ee5ff16571213eda85ae98ae56a",
				ChainTopAKI:  "f00912b9b4fb9ecd1cf0baf8795f2eefbbea47bb",
				ChainDepth:   4,
				Chain: [network.MaxChainCAs]network.CertAlgorithms{
					{KeyAlgorithm: "ecdsa", Curve: "p256", SignatureAlgorithm: "ecdsa-sha256"},
					{KeyAlgorithm: "ecdsa", Curve: "p256", SignatureAlgorithm: "ecdsa-sha384"},
					{KeyAlgorithm: "ecdsa", Curve: "p384", SignatureAlgorithm: "sha256-rsa"},
				},
			},
			tags: []string{
				"tls_cert_key_algorithm:ecdsa",
				"tls_cert_curve:p256",
				"tls_cert_signature_algorithm:ecdsa-sha256",
				"tls_ca_key_algorithm:ecdsa",
				"tls_ca_curve:p256",
				"tls_ca_signature_algorithm:ecdsa-sha256",
			},
		},
		// the intermediate can't be parsed: it keeps its position as an unknown entry and clears
		// the top AKI, since its AKI is unknown, and the root, which has none, doesn't set it
		"unparseable intermediate": {
			serverAddr: "127.0.0.1:8012",
			certFile:   "longserial-int-chain.crt",
			keyFile:    "longserial-int-chain.key",
			expected: network.CertInfo{
				SerialNumber: "1103",
				Domain:       "lsint.example.com",
				Validity:     leafValidity(t, "longserial-int-chain.crt"),
				Algorithms:   network.CertAlgorithms{KeyAlgorithm: "ecdsa", Curve: "p256", SignatureAlgorithm: "ecdsa-sha256"},
				IssuerAKI:    "39c6d62fbba7402feaecd376e20b5263d550e730",
				ChainDepth:   2,
				Chain: [network.MaxChainCAs]network.CertAlgorithms{
					{},
					{KeyAlgorithm: "ecdsa", Curve: "p384", SignatureAlgorithm: "ecdsa-sha384"},
				},
			},
			tags: []string{
				"tls_cert_key_algorithm:ecdsa",
				"tls_cert_curve:p256",
				"tls_cert_signature_algorithm:ecdsa-sha256",
			},
		},
		// leaf, intermediate, and root valid past 2049: their notAfter is a GeneralizedTime, which
		// RFC 5280 requires from 2050, so every entry parses and the intermediate sets the top AKI
		"valid past 2049": {
			serverAddr: "127.0.0.1:8029",
			certFile:   "gentime-chain.crt",
			keyFile:    "gentime-chain.key",
			expected: network.CertInfo{
				SerialNumber: "1503",
				Domain:       "gentime.example.com",
				Validity:     leafValidity(t, "gentime-chain.crt"),
				Algorithms:   network.CertAlgorithms{KeyAlgorithm: "ecdsa", Curve: "p256", SignatureAlgorithm: "ecdsa-sha256"},
				IssuerAKI:    "79abac349897b3bcfcf7a7ab5f4d6f5f4b039115",
				ChainTopAKI:  "cdb4ecbf48aeac4f9186ca4a08c63db337b8c65e",
				ChainDepth:   2,
				Chain: [network.MaxChainCAs]network.CertAlgorithms{
					{KeyAlgorithm: "ecdsa", Curve: "p256", SignatureAlgorithm: "ecdsa-sha384"},
					{KeyAlgorithm: "ecdsa", Curve: "p384", SignatureAlgorithm: "ecdsa-sha384"},
				},
			},
			tags: []string{
				"tls_cert_key_algorithm:ecdsa",
				"tls_cert_curve:p256",
				"tls_cert_signature_algorithm:ecdsa-sha256",
				"tls_ca_key_algorithm:ecdsa",
				"tls_ca_curve:p256",
				"tls_ca_signature_algorithm:ecdsa-sha384",
			},
		},
		// the leaf can't be parsed: its chain must not be taken for the server's certificate
		"unparseable leaf": {
			serverAddr:   "127.0.0.1:8013",
			certFile:     "longserial-leaf-chain.crt",
			keyFile:      "longserial-leaf-chain.key",
			expectNoCert: true,
		},
		// the leaf can't be parsed, then the server serializes a parseable certificate in the same
		// handshake call: the handshake decided the connection has no certificate, which that later
		// flight must not change
		"unparseable leaf, then another flight": {
			serverAddr:     "127.0.0.1:8020",
			certFile:       "longserial-leaf-chain.crt",
			keyFile:        "longserial-leaf-chain.key",
			lateCertFiles:  []string{"late-p256.der"},
			lateCertSerial: "1003",
			expectNoCert:   true,
		},
		// after each request the server serializes an unparseable certificate outside any SSL call:
		// that call must leave nothing behind for the next handshake's length-only i2d_X509 call on the
		// same thread, which runs in the long-lived subtest
		"certificate serialized between requests": {
			serverAddr:    "127.0.0.1:8022",
			certFile:      "example.com.crt",
			keyFile:       "example.com.key",
			idleCertFiles: []string{"late-longserial.der"},
			expected: network.CertInfo{
				SerialNumber: "4dcfeb0a16bcfddba47a1fae9d28b4bd0b9212e7",
				Domain:       "example.com",
				Validity: network.CertValidity{
					NotBefore: time.Date(2025, time.October, 2, 18, 5, 2, 0, time.UTC),
					NotAfter:  time.Date(2026, time.November, 6, 18, 5, 2, 0, time.UTC),
				},
				Algorithms:  network.CertAlgorithms{KeyAlgorithm: "rsa", KeySize: 2048, SignatureAlgorithm: "sha256-rsa"},
				IssuerAKI:   "e40fc638a8bdda66661fe7d5e28493c0e90d2064",
				ChainTopAKI: "e40fc638a8bdda66661fe7d5e28493c0e90d2064",
			},
			tags: []string{
				"tls_cert_key_algorithm:rsa",
				"tls_cert_key_size:2048",
				"tls_cert_signature_algorithm:sha256-rsa",
			},
		},
		// leaf, intermediate, and a root without an AKI: the top AKI stays the intermediate's
		"root without aki": {
			serverAddr: "127.0.0.1:8009",
			certFile:   "noaki-chain.crt",
			keyFile:    "noaki-chain.key",
			expected: network.CertInfo{
				SerialNumber: "0f03",
				Domain:       "noaki.example.com",
				Validity:     leafValidity(t, "noaki-chain.crt"),
				Algorithms:   network.CertAlgorithms{KeyAlgorithm: "ecdsa", Curve: "p256", SignatureAlgorithm: "ecdsa-sha256"},
				IssuerAKI:    "d4df40772b28ed3c31ff8b8b2735fde88fca56e5",
				ChainTopAKI:  "6ecebb62652cd2ddc127ac739ea5b3ce609e328a",
				ChainDepth:   2,
				Chain: [network.MaxChainCAs]network.CertAlgorithms{
					{KeyAlgorithm: "ecdsa", Curve: "p256", SignatureAlgorithm: "ecdsa-sha384"},
					{KeyAlgorithm: "ecdsa", Curve: "p384", SignatureAlgorithm: "ecdsa-sha384"},
				},
			},
			tags: []string{
				"tls_cert_key_algorithm:ecdsa",
				"tls_cert_curve:p256",
				"tls_cert_signature_algorithm:ecdsa-sha256",
				"tls_ca_key_algorithm:ecdsa",
				"tls_ca_curve:p256",
				"tls_ca_signature_algorithm:ecdsa-sha384",
			},
		},
		// mTLS server issuing session tickets (TLS 1.3 where the server's OpenSSL has it): the
		// connection keeps the server's own leaf, whatever the server does after its flight. The
		// server's OpenSSL may not serialize the client's certificate here (OpenSSL 3 doesn't), so
		// the late-certificate cases below cover that path.
		"mtls server with tickets": {
			serverAddr:   "127.0.0.1:8008",
			certFile:     "example.com.crt",
			keyFile:      "example.com.key",
			clientCAFile: "mtls-client-ca.crt",
			expected: network.CertInfo{
				SerialNumber: "4dcfeb0a16bcfddba47a1fae9d28b4bd0b9212e7",
				Domain:       "example.com",
				Validity: network.CertValidity{
					NotBefore: time.Date(2025, time.October, 2, 18, 5, 2, 0, time.UTC),
					NotAfter:  time.Date(2026, time.November, 6, 18, 5, 2, 0, time.UTC),
				},
				Algorithms:  network.CertAlgorithms{KeyAlgorithm: "rsa", KeySize: 2048, SignatureAlgorithm: "sha256-rsa"},
				IssuerAKI:   "e40fc638a8bdda66661fe7d5e28493c0e90d2064",
				ChainTopAKI: "e40fc638a8bdda66661fe7d5e28493c0e90d2064",
			},
			tags: []string{
				"tls_cert_key_algorithm:rsa",
				"tls_cert_key_size:2048",
				"tls_cert_signature_algorithm:sha256-rsa",
			},
		},
		// after sending its certificate, the server serializes a v1 certificate, which doesn't say
		// whether it is a CA, in the same handshake call: it must not join the reported flight
		"v1 certificate after the flight": {
			serverAddr:     "127.0.0.1:8010",
			certFile:       "example.com.crt",
			keyFile:        "example.com.key",
			lateCertFiles:  []string{"late-v1.der"},
			lateCertSerial: "1007",
			expected: network.CertInfo{
				SerialNumber: "4dcfeb0a16bcfddba47a1fae9d28b4bd0b9212e7",
				Domain:       "example.com",
				Validity: network.CertValidity{
					NotBefore: time.Date(2025, time.October, 2, 18, 5, 2, 0, time.UTC),
					NotAfter:  time.Date(2026, time.November, 6, 18, 5, 2, 0, time.UTC),
				},
				Algorithms:  network.CertAlgorithms{KeyAlgorithm: "rsa", KeySize: 2048, SignatureAlgorithm: "sha256-rsa"},
				IssuerAKI:   "e40fc638a8bdda66661fe7d5e28493c0e90d2064",
				ChainTopAKI: "e40fc638a8bdda66661fe7d5e28493c0e90d2064",
			},
			tags: []string{
				"tls_cert_key_algorithm:rsa",
				"tls_cert_key_size:2048",
				"tls_cert_signature_algorithm:sha256-rsa",
			},
		},
		// after sending its certificate, the server serializes one the parser rejects (its serial is
		// 21 octets) in the same handshake call: it must not join the reported flight
		"unparseable certificate after the flight": {
			serverAddr:    "127.0.0.1:8011",
			certFile:      "example.com.crt",
			keyFile:       "example.com.key",
			lateCertFiles: []string{"late-longserial.der"},
			expected: network.CertInfo{
				SerialNumber: "4dcfeb0a16bcfddba47a1fae9d28b4bd0b9212e7",
				Domain:       "example.com",
				Validity: network.CertValidity{
					NotBefore: time.Date(2025, time.October, 2, 18, 5, 2, 0, time.UTC),
					NotAfter:  time.Date(2026, time.November, 6, 18, 5, 2, 0, time.UTC),
				},
				Algorithms:  network.CertAlgorithms{KeyAlgorithm: "rsa", KeySize: 2048, SignatureAlgorithm: "sha256-rsa"},
				IssuerAKI:   "e40fc638a8bdda66661fe7d5e28493c0e90d2064",
				ChainTopAKI: "e40fc638a8bdda66661fe7d5e28493c0e90d2064",
			},
			tags: []string{
				"tls_cert_key_algorithm:rsa",
				"tls_cert_key_size:2048",
				"tls_cert_signature_algorithm:sha256-rsa",
			},
		},
		// after sending its certificate, the server serializes another leaf and its intermediate in
		// the same handshake call: that flight is stored with its chain, under its own ID
		"leaf and intermediate after the flight": {
			serverAddr:     "127.0.0.1:8018",
			certFile:       "example.com.crt",
			keyFile:        "example.com.key",
			lateCertFiles:  []string{"late-chain-leaf.der", "late-chain-int.der"},
			lateCertSerial: "1304",
			lateCertDepth:  1,
			expected: network.CertInfo{
				SerialNumber: "4dcfeb0a16bcfddba47a1fae9d28b4bd0b9212e7",
				Domain:       "example.com",
				Validity: network.CertValidity{
					NotBefore: time.Date(2025, time.October, 2, 18, 5, 2, 0, time.UTC),
					NotAfter:  time.Date(2026, time.November, 6, 18, 5, 2, 0, time.UTC),
				},
				Algorithms:  network.CertAlgorithms{KeyAlgorithm: "rsa", KeySize: 2048, SignatureAlgorithm: "sha256-rsa"},
				IssuerAKI:   "e40fc638a8bdda66661fe7d5e28493c0e90d2064",
				ChainTopAKI: "e40fc638a8bdda66661fe7d5e28493c0e90d2064",
			},
			tags: []string{
				"tls_cert_key_algorithm:rsa",
				"tls_cert_key_size:2048",
				"tls_cert_signature_algorithm:sha256-rsa",
			},
		},
		// after sending its chain, the server serializes its own leaf again in the same handshake
		// call: that flight has the same ID and no chain, and must not replace the stored chain. No other
		// case uses this leaf, so the stored chain can only come from this case's handshake
		"leaf serialized again after the flight": {
			serverAddr:    "127.0.0.1:8015",
			certFile:      "again-chain.crt",
			keyFile:       "again-chain.key",
			lateCertFiles: []string{"late-again-leaf.der"},
			expected: network.CertInfo{
				SerialNumber: "1403",
				Domain:       "again.example.com",
				Validity:     leafValidity(t, "again-chain.crt"),
				Algorithms:   network.CertAlgorithms{KeyAlgorithm: "rsa", KeySize: 2048, SignatureAlgorithm: "ecdsa-sha256"},
				IssuerAKI:    "9cf64efad071adc82033cf5de2687e491d2b6e8c",
				ChainTopAKI:  "e601ae67b644683228e19f7f3ed18d0277ac772d",
				ChainDepth:   2,
				Chain: [network.MaxChainCAs]network.CertAlgorithms{
					{KeyAlgorithm: "ecdsa", Curve: "p256", SignatureAlgorithm: "ecdsa-sha384"},
					{KeyAlgorithm: "ecdsa", Curve: "p384", SignatureAlgorithm: "ecdsa-sha384"},
				},
			},
			tags: []string{
				"tls_cert_key_algorithm:rsa",
				"tls_cert_key_size:2048",
				"tls_cert_signature_algorithm:ecdsa-sha256",
				"tls_ca_key_algorithm:ecdsa",
				"tls_ca_curve:p256",
				"tls_ca_signature_algorithm:ecdsa-sha384",
			},
		},
		// two leaves, both CA:FALSE, then their intermediate: the chain is taken in wire order, so
		// the first leaf is the server's certificate and the second is the first chain entry
		"second leaf in the chain": {
			serverAddr: "127.0.0.1:8016",
			certFile:   "two-leaf-chain.crt",
			keyFile:    "two-leaf-chain.key",
			expected: network.CertInfo{
				SerialNumber: "1303",
				Domain:       "twoleaf-a.example.com",
				Validity:     leafValidity(t, "two-leaf-chain.crt"),
				Algorithms:   network.CertAlgorithms{KeyAlgorithm: "ecdsa", Curve: "p256", SignatureAlgorithm: "ecdsa-sha256"},
				IssuerAKI:    "d870cf45dc453800338cdfb97ae9b89b5e07f175",
				ChainTopAKI:  "0bfbe63852facc52d2a805661595bfadcd15f4a8",
				ChainDepth:   2,
				Chain: [network.MaxChainCAs]network.CertAlgorithms{
					{KeyAlgorithm: "rsa", KeySize: 2048, SignatureAlgorithm: "ecdsa-sha256"},
					{KeyAlgorithm: "ecdsa", Curve: "p256", SignatureAlgorithm: "ecdsa-sha384"},
				},
			},
			tags: []string{
				"tls_cert_key_algorithm:ecdsa",
				"tls_cert_curve:p256",
				"tls_cert_signature_algorithm:ecdsa-sha256",
				"tls_ca_key_algorithm:rsa",
				"tls_ca_key_size:2048",
				"tls_ca_signature_algorithm:ecdsa-sha256",
			},
		},
	}
	// a connection set up inside the handshake call, before its flight is sent, carries no handshake
	// data, so its setup (tcp_finish_connect, in softirq on the server's thread over loopback) must
	// not take the report from the TLS connection
	sideConnect := cases["rsa"]
	sideConnect.serverAddr = "127.0.0.1:8023"
	sideConnect.sideConnectAddr = "127.0.0.1:8024"
	cases["connection opened during the handshake"] = sideConnect
	// a known limit: the report isn't bound to the SSL's own socket, so a callback that writes to
	// another socket inside the handshake call, before the flight is sent, gives that socket the cert
	sideSend := cases["rsa"]
	sideSend.serverAddr = "127.0.0.1:8025"
	sideSend.sideConnectAddr = "127.0.0.1:8026"
	sideSend.sideConnectSend = true
	sideSend.expectNoCert = true
	cases["connection written to during the handshake"] = sideSend
	return cases
}

func certTestdataPath(t *testing.T, name string) string {
	curDir, err := usmtestutil.CurDir()
	require.NoError(t, err)
	return filepath.Join(curDir, "testdata", name)
}

// leafValidity reads the validity of the first certificate in a PEM file
func leafValidity(t *testing.T, certFile string) network.CertValidity {
	pemData, err := os.ReadFile(certTestdataPath(t, certFile))
	require.NoError(t, err)
	block, _ := pem.Decode(pemData)
	require.NotNil(t, block)
	leaf, err := x509.ParseCertificate(block.Bytes)
	require.NoError(t, err)
	return network.CertValidity{NotBefore: leaf.NotBefore.UTC(), NotAfter: leaf.NotAfter.UTC()}
}

// startTLSCertServer starts the case's Python TLS server and waits until the cert uprobes trace it
func startTLSCertServer(t *testing.T, tc tlsCertTestCase) {
	opts := usmtestutil.Options{
		EnableTLS: true,
		CertPath:  certTestdataPath(t, tc.certFile),
		KeyPath:   certTestdataPath(t, tc.keyFile),
	}
	if tc.clientCAFile != "" {
		opts.ClientCAPath = certTestdataPath(t, tc.clientCAFile)
	}
	if tc.sideConnectAddr != "" {
		ln, err := net.Listen("tcp", tc.sideConnectAddr)
		require.NoError(t, err)
		var conns []net.Conn
		var mu sync.Mutex
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				mu.Lock()
				conns = append(conns, c)
				mu.Unlock()
			}
		}()
		t.Cleanup(func() {
			ln.Close()
			mu.Lock()
			defer mu.Unlock()
			for _, c := range conns {
				c.Close()
			}
		})
		opts.SideConnectAddr = tc.sideConnectAddr
		opts.SideConnectSend = tc.sideConnectSend
	}
	if len(tc.lateCertFiles) > 0 || tc.sideConnectAddr != "" {
		// the server serializes the certificate from SSLContext._msg_callback, new in Python 3.8
		if err := exec.Command("python3", "-c", "import ssl, sys; sys.exit(not hasattr(ssl.SSLContext, '_msg_callback'))").Run(); err != nil {
			t.Skipf("python3 has no SSLContext._msg_callback: %s", err)
		}
	}
	if len(tc.lateCertFiles) > 0 {
		var paths []string
		for _, f := range tc.lateCertFiles {
			paths = append(paths, certTestdataPath(t, f))
		}
		opts.LateCertPath = strings.Join(paths, ",")
	}
	if len(tc.idleCertFiles) > 0 {
		var paths []string
		for _, f := range tc.idleCertFiles {
			paths = append(paths, certTestdataPath(t, f))
		}
		opts.IdleCertPath = strings.Join(paths, ",")
	}
	cmd := usmtestutil.HTTPPythonServer(t, tc.serverAddr, opts)

	// The cert is captured only if both the libssl uprobes (SSL_do_handshake etc.) and the
	// libcrypto uprobes (i2d_X509) are in place before the handshake. The attacher registers
	// each library separately, so wait until both are registered for this pid.
	usmutils.WaitForLibrariesToBeTraced(t, ssluprobes.CNMModuleName, ssluprobes.CNMTLSAttacherName, cmd.Process.Pid,
		[]string{"libssl.so", "libcrypto.so"}, usmutils.ManualTracingFallbackEnabled)
}

func testTLSCertParsing(t *testing.T, tr *Tracer, tc tlsCertTestCase, client *http.Client, matcher func(c *network.ConnectionStats) bool) {
	code, _, err := tracertestutil.HTTPGet(client, "https://"+tc.serverAddr+"/status/200/foobar")
	require.NoError(t, err)
	require.Equal(t, 200, code)

	server := netip.MustParseAddrPort(tc.serverAddr)
	side := newSideConnections(tc)
	if tc.expectNoCert {
		// the handshake, and any report, is over by the time the request returns
		require.EventuallyWithT(t, func(collect *assert.CollectT) {
			conns, cleanup := getConnections(collect, tr)
			defer cleanup()
			side.observe(conns)
			c := network.FirstConnection(conns, func(c network.ConnectionStats) bool {
				return server.Addr() == c.Source.Addr && server.Port() == c.SPort && matcher(&c)
			})
			require.NotNil(collect, c)
			if c.HasCertInfo() {
				collect.Errorf("unexpected cert %+v", c.CertInfo.Value())
			}
		}, time.Second*5, time.Millisecond*200)
		assertLateFlight(t, tr, tc)
		side.assertCerts(t, tr)
		return
	}

	var cert network.CertInfo
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		conns, cleanup := getConnections(collect, tr)
		defer cleanup()
		side.observe(conns)
		c := network.FirstConnection(conns, func(c network.ConnectionStats) bool {
			addrMatches := server.Addr() == c.Source.Addr && server.Port() == c.SPort
			return addrMatches && c.HasCertInfo() && matcher(&c)
		})
		require.NotNil(collect, c)
		cert = c.CertInfo.Value()
		// the client is Go's crypto/tls, which the uprobes don't see, and sends no certificate
		assert.False(collect, c.HasPeerCertInfo())
	}, time.Second*5, time.Millisecond*200)

	assert.Equal(t, tc.expected, cert)
	assertLateFlight(t, tr, tc)
	side.assertCerts(t, tr)

	tags := cert.GetDynamicTags()
	for _, tag := range tc.tags {
		assert.Contains(t, tags, tag)
	}
	for tag := range tags {
		if strings.HasPrefix(tag, "tls_ca_") {
			assert.Contains(t, tc.tags, tag, "unexpected CA tag")
		}
	}
}

// sideConnections records the connections the server opened during its handshakes, across every
// fetch a case makes: such a connection carries at most one byte, sent as it opens, so it is
// reported only once
type sideConnections struct {
	port     uint16
	takeCert bool
	expected network.CertInfo
	seen     int
	withCert []network.CertInfo
}

func newSideConnections(tc tlsCertTestCase) *sideConnections {
	if tc.sideConnectAddr == "" {
		return nil
	}
	return &sideConnections{
		port:     netip.MustParseAddrPort(tc.sideConnectAddr).Port(),
		takeCert: tc.sideConnectSend,
		expected: tc.expected,
	}
}

func (s *sideConnections) observe(conns *network.Connections) {
	if s == nil {
		return
	}
	for _, c := range conns.Conns {
		if c.Type != network.TCP || (c.DPort != s.port && c.SPort != s.port) {
			continue
		}
		s.seen++
		if c.HasCertInfo() {
			s.withCert = append(s.withCert, c.CertInfo.Value())
		}
	}
}

// assertCerts checks that side connections were seen, and that none carries a cert or, when the
// server wrote to them, that one took the TLS connection's cert
func (s *sideConnections) assertCerts(t *testing.T, tr *Tracer) {
	if s == nil {
		return
	}
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		if s.seen == 0 || (s.takeCert && len(s.withCert) == 0) {
			conns, cleanup := getConnections(collect, tr)
			defer cleanup()
			s.observe(conns)
		}
		assert.NotZero(collect, s.seen, "no side connection seen")
		if s.takeCert {
			assert.NotEmpty(collect, s.withCert, "no side connection took the cert")
		}
	}, time.Second*5, time.Millisecond*200)
	if !s.takeCert {
		assert.Empty(t, s.withCert, "a side connection took the cert")
		return
	}
	for _, cert := range s.withCert {
		assert.Equal(t, s.expected, cert)
	}
}

// assertLateFlight checks that the case's late certificate, if it has one, was seen as a flight of
// its own, which shows the late path ran
func assertLateFlight(t *testing.T, tr *Tracer, tc tlsCertTestCase) {
	if tc.lateCertSerial == "" {
		return
	}
	certInfoMap, err := tr.ebpfTracer.GetMap(probes.SSLCertInfoMap)
	require.NoError(t, err)
	depths := map[string]uint8{}
	var id uint64
	var item netebpf.CertItem
	it := certInfoMap.Iterate()
	for it.Next(&id, &item) {
		var ci network.CertInfo
		ci.FromCertItem(&item)
		depths[ci.SerialNumber] = ci.ChainDepth
	}
	require.NoError(t, it.Err())
	require.Contains(t, depths, tc.lateCertSerial)
	assert.Equal(t, tc.lateCertDepth, depths[tc.lateCertSerial], "the late flight's chain")
}

// tlsCertClientConfig skips server verification and, for mTLS cases, sends the client certificate
func tlsCertClientConfig(t *testing.T, tc tlsCertTestCase) *tls.Config {
	cfg := &tls.Config{InsecureSkipVerify: true}
	if tc.clientCAFile != "" {
		cert, err := tls.LoadX509KeyPair(certTestdataPath(t, "mtls-client.crt"), certTestdataPath(t, "mtls-client.key"))
		require.NoError(t, err)
		cfg.Certificates = []tls.Certificate{cert}
	}
	return cfg
}

func (s *TracerSuite) TestTLSCertParsing() {
	t := s.T()
	cfg := testConfig()
	cfg.EnableCertCollection = true
	if isPrebuilt(cfg) {
		t.Skip("tls certs not supported on prebuilt")
	}
	if err := ssluprobes.ValidateSupported(); err != nil {
		t.Skipf("skipping because tls certs kernel features are not supported on this kernel: %s", err)
	}
	skipOnEbpflessNotSupported(t, cfg)
	if ebpftest.GetBuildMode() == ebpftest.SK {
		// TODO support certs
		t.Skip("certs not supported on SK tracer yet")
	}

	// One tracer for all cases, and one server per case for both connection kinds: starting them
	// is most of each case's time. Cases share ssl_cert_info, so each case uses its own port, and
	// any certificate a case checks by ID there, a leaf serialized again or a late flight, belongs to
	// no other case.
	tr := setupTracer(t, cfg)
	for name, tc := range tlsCertTestCases(t) {
		t.Run(name, func(t *testing.T) {
			startTLSCertServer(t, tc)

			t.Run("closed connection", func(t *testing.T) {
				transport := &http.Transport{
					TLSClientConfig:   tlsCertClientConfig(t, tc),
					DisableKeepAlives: true,
				}
				client := &http.Client{Transport: transport}

				testTLSCertParsing(t, tr, tc, client, func(c *network.ConnectionStats) bool {
					return c.IsClosed
				})
			})

			t.Run("long-lived connection", func(t *testing.T) {
				transport := &http.Transport{
					TLSClientConfig: tlsCertClientConfig(t, tc),
				}
				client := &http.Client{Transport: transport}

				testTLSCertParsing(t, tr, tc, client, func(c *network.ConnectionStats) bool {
					return !c.IsClosed
				})
			})
		})
	}
}

// TestTLSCertReusedTuple checks that a new handshake replaces the certificate of a conn_stats entry
// that outlived its connection, which a new connection on the same tuple then reuses
func (s *TracerSuite) TestTLSCertReusedTuple() {
	t := s.T()
	cases := tlsCertTestCases(t)
	t.Run("parsed leaf", func(t *testing.T) {
		testTLSCertReusedTuple(t, "127.0.0.1:8014", cases["rsa"])
	})
	// the new handshake's leaf can't be parsed, so the connection must end up without a cert
	t.Run("unparseable leaf", func(t *testing.T) {
		testTLSCertReusedTuple(t, "127.0.0.1:8019", cases["unparseable leaf"])
	})
}

func testTLSCertReusedTuple(t *testing.T, serverAddr string, tc tlsCertTestCase) {
	cfg := testConfig()
	cfg.EnableCertCollection = true
	if isPrebuilt(cfg) {
		t.Skip("tls certs not supported on prebuilt")
	}
	if err := ssluprobes.ValidateSupported(); err != nil {
		t.Skipf("skipping because tls certs kernel features are not supported on this kernel: %s", err)
	}
	skipOnEbpflessNotSupported(t, cfg)
	if ebpftest.GetBuildMode() == ebpftest.SK {
		t.Skip("certs not supported on SK tracer yet")
	}

	tr := setupTracer(t, cfg)
	server := netip.MustParseAddrPort(serverAddr)
	cmd := usmtestutil.HTTPPythonServer(t, serverAddr, usmtestutil.Options{
		EnableTLS: true,
		CertPath:  certTestdataPath(t, tc.certFile),
		KeyPath:   certTestdataPath(t, tc.keyFile),
	})
	usmutils.WaitForLibrariesToBeTraced(t, ssluprobes.CNMModuleName, ssluprobes.CNMTLSAttacherName, cmd.Process.Pid,
		[]string{"libssl.so", "libcrypto.so"}, usmutils.ManualTracingFallbackEnabled)

	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	clientPort := l.Addr().(*net.TCPAddr).Port
	require.NoError(t, l.Close())

	// request sends one request from clientPort and leaves the connection open
	request := func() *net.TCPConn {
		dialer := net.Dialer{LocalAddr: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: clientPort}}
		raw, err := dialer.Dial("tcp", serverAddr)
		require.NoError(t, err)
		conn := tls.Client(raw, &tls.Config{InsecureSkipVerify: true})
		_, err = conn.Write([]byte("GET /status/200/foobar HTTP/1.1\r\nHost: example.com\r\n\r\n"))
		require.NoError(t, err)
		resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		require.Equal(t, 200, resp.StatusCode)
		return raw.(*net.TCPConn)
	}
	// closing with a reset leaves no TIME_WAIT, so the tuple can be reused at once
	reset := func(c *net.TCPConn) {
		require.NoError(t, c.SetLinger(0))
		require.NoError(t, c.Close())
	}

	// serverSockets counts the server's socket descriptors, so the test can tell when it has
	// closed a connection: its tcp_close removes the conn_stats entry, which must happen before
	// the entry is restored
	serverSockets := func() int {
		dir := fmt.Sprintf("/proc/%d/fd", cmd.Process.Pid)
		fds, err := os.ReadDir(dir)
		require.NoError(t, err)
		n := 0
		for _, fd := range fds {
			if target, err := os.Readlink(dir + "/" + fd.Name()); err == nil && strings.HasPrefix(target, "socket:") {
				n++
			}
		}
		return n
	}
	idleSockets := serverSockets()

	connMap, err := tr.ebpfTracer.GetMap(probes.ConnMap)
	require.NoError(t, err)
	var key netebpf.ConnTuple
	var stats netebpf.ConnStats
	first := request()
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		var k netebpf.ConnTuple
		var v netebpf.ConnStats
		found := false
		it := connMap.Iterate()
		for it.Next(&k, &v) {
			if k.Sport == server.Port() && int(k.Dport) == clientPort {
				key, stats, found = k, v, true
			}
		}
		assert.True(collect, found, "no server-side conn_stats entry")
	}, 5*time.Second, 100*time.Millisecond)
	reset(first)

	// wait for the server to close its socket, which removes the entry, then put it back as if its
	// removal had been missed, pointing at a cert that is in ssl_cert_info, so a kept slot shows.
	// Its peer slot points at another cert there, which nothing replaces (no hook fills peer
	// slots yet), so it shows the connection reads the peer slot into PeerCertInfo.
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		assert.Equal(collect, idleSockets, serverSockets(), "the server hasn't closed the first connection")
		var v netebpf.ConnStats
		assert.Error(collect, connMap.Lookup(&key, &v))
	}, 5*time.Second, 100*time.Millisecond)
	_, cleanup := getConnections(t, tr)
	cleanup()
	certInfoMap, err := tr.ebpfTracer.GetMap(probes.SSLCertInfoMap)
	require.NoError(t, err)
	now, err := ddebpf.NowNanoseconds()
	require.NoError(t, err)
	staleID := uint64(0xdead)
	stale := netebpf.CertItem{Timestamp: uint64(now)}
	stale.Serial.Len = 2
	stale.Serial.Data[0], stale.Serial.Data[1] = 0xde, 0xad
	require.NoError(t, certInfoMap.Put(&staleID, &stale))
	peerID := uint64(0xbeef)
	peer := netebpf.CertItem{Timestamp: uint64(now)}
	peer.Serial.Len = 2
	peer.Serial.Data[0], peer.Serial.Data[1] = 0xbe, 0xef
	require.NoError(t, certInfoMap.Put(&peerID, &peer))
	stats.Cert_id = staleID
	stats.Peer_cert_id = peerID
	require.NoError(t, connMap.Put(&key, &stats))

	second := request()
	t.Cleanup(func() { reset(second) })

	// the second connection must have used the restored entry: an existing entry keeps its cookie,
	// while a new one gets the new socket's
	var reused netebpf.ConnStats
	require.NoError(t, connMap.Lookup(&key, &reused), "the restored conn_stats entry is gone")
	require.Equal(t, stats.Cookie, reused.Cookie, "the second connection didn't use the restored conn_stats entry")

	// an idle connection is reported once, so keep the first sighting and check it afterwards
	var c network.ConnectionStats
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		conns, cleanup := getConnections(collect, tr)
		defer cleanup()
		found := network.FirstConnection(conns, func(c network.ConnectionStats) bool {
			return server.Addr() == c.Source.Addr && server.Port() == c.SPort && int(c.DPort) == clientPort && !c.IsClosed
		})
		require.NotNil(collect, found)
		c = *found
	}, 5*time.Second, 200*time.Millisecond)

	if assert.True(t, c.HasPeerCertInfo(), "the peer slot wasn't read") {
		assert.Equal(t, "beef", c.PeerCertInfo.Value().SerialNumber)
	}
	if tc.expectNoCert {
		assert.False(t, c.HasCertInfo(), "the connection kept the stale cert ID")
		return
	}
	require.True(t, c.HasCertInfo(), "the connection has no cert")
	assert.Equal(t, tc.expected, c.CertInfo.Value(), "the connection kept the stale cert ID")
}

// TestTLSCertHandshakeInRead checks that the certificate of a handshake that completes inside an
// SSL_read is readable while that call still blocks, waiting for the request
func (s *TracerSuite) TestTLSCertHandshakeInRead() {
	t := s.T()
	cfg := testConfig()
	cfg.EnableCertCollection = true
	if isPrebuilt(cfg) {
		t.Skip("tls certs not supported on prebuilt")
	}
	if err := ssluprobes.ValidateSupported(); err != nil {
		t.Skipf("skipping because tls certs kernel features are not supported on this kernel: %s", err)
	}
	skipOnEbpflessNotSupported(t, cfg)
	if ebpftest.GetBuildMode() == ebpftest.SK {
		t.Skip("certs not supported on SK tracer yet")
	}

	tr := setupTracer(t, cfg)
	cases := tlsCertTestCases(t)
	// a self-signed leaf is the whole flight, stored as it arrives
	t.Run("self-signed leaf", func(t *testing.T) {
		testTLSCertHandshakeInRead(t, tr, "127.0.0.1:8017", cases["rsa"])
	})
	// only the leaf is stored as it arrives: the chain is published when SSL_read returns or, while
	// it blocks, by the handshake state cleaner once the reported state passes its TTL
	t.Run("chained leaf", func(t *testing.T) {
		testTLSCertHandshakeInRead(t, tr, "127.0.0.1:8021", cases["three certificate chain"])
	})
}

// TestTLSCertSessionLifecycle covers handshake state across an SSL's life: a state that is never
// reported goes when its SSL is freed, and a resumed session, which sends no certificate, gets none
func (s *TracerSuite) TestTLSCertSessionLifecycle() {
	t := s.T()
	cfg := testConfig()
	cfg.EnableCertCollection = true
	if isPrebuilt(cfg) {
		t.Skip("tls certs not supported on prebuilt")
	}
	if err := ssluprobes.ValidateSupported(); err != nil {
		t.Skipf("skipping because tls certs kernel features are not supported on this kernel: %s", err)
	}
	skipOnEbpflessNotSupported(t, cfg)
	if ebpftest.GetBuildMode() == ebpftest.SK {
		t.Skip("certs not supported on SK tracer yet")
	}

	tr := setupTracer(t, cfg)
	tc := tlsCertTestCases(t)["rsa"]
	t.Run("state of a freed SSL", func(t *testing.T) {
		testTLSCertFreedSSLState(t, tr, "127.0.0.1:8027", tc)
	})
	t.Run("resumed session", func(t *testing.T) {
		testTLSCertResumedSession(t, tr, "127.0.0.1:8028", tc)
	})
}

// tlsCertGet sends a keep-alive GET on conn and reads the response
func tlsCertGet(t *testing.T, conn *tls.Conn) {
	_, err := conn.Write([]byte("GET /status/200 HTTP/1.1\r\nHost: localhost\r\n\r\n"))
	require.NoError(t, err)
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	require.NoError(t, err)
	resp.Body.Close()
	require.Equal(t, 200, resp.StatusCode)
}

// testTLSCertFreedSSLState has the server serialize a certificate when it reads the client's
// close_notify, inside an SSL_read that sends and receives nothing after it, so the flight is
// published on return but never reported. The server then frees that SSL, which must remove the
// state; otherwise it would last until the cleaner's TTL, and a new SSL at the same address that
// sends no certificate could take it.
func testTLSCertFreedSSLState(t *testing.T, tr *Tracer, serverAddr string, tc tlsCertTestCase) {
	if err := exec.Command("python3", "-c", "import ssl, sys; sys.exit(not hasattr(ssl.SSLContext, '_msg_callback'))").Run(); err != nil {
		t.Skipf("python3 has no SSLContext._msg_callback: %s", err)
	}
	cmd := usmtestutil.HTTPPythonServer(t, serverAddr, usmtestutil.Options{
		EnableTLS:     true,
		CertPath:      certTestdataPath(t, tc.certFile),
		KeyPath:       certTestdataPath(t, tc.keyFile),
		CloseCertPath: certTestdataPath(t, "late-p256.der"),
	})
	usmutils.WaitForLibrariesToBeTraced(t, ssluprobes.CNMModuleName, ssluprobes.CNMTLSAttacherName, cmd.Process.Pid,
		[]string{"libssl.so", "libcrypto.so"}, usmutils.ManualTracingFallbackEnabled)

	conn, err := tls.Dial("tcp", serverAddr, &tls.Config{InsecureSkipVerify: true})
	require.NoError(t, err)
	tlsCertGet(t, conn)
	// sends close_notify, which the server reads in the SSL_read waiting for the next request
	require.NoError(t, conn.Close())

	// the certificate serialized on close_notify was published, so the state existed
	certInfoMap, err := tr.ebpfTracer.GetMap(probes.SSLCertInfoMap)
	require.NoError(t, err)
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		var id uint64
		var item netebpf.CertItem
		found := false
		it := certInfoMap.Iterate()
		for it.Next(&id, &item) {
			var ci network.CertInfo
			ci.FromCertItem(&item)
			found = found || ci.SerialNumber == "1003"
		}
		require.NoError(collect, it.Err())
		assert.True(collect, found, "the certificate serialized on close_notify wasn't published")
	}, 5*time.Second, 100*time.Millisecond)

	// well within the state's TTL (10 s), so only SSL_free can have removed it
	statesMap, err := tr.ebpfTracer.GetMap(probes.SSLHandshakeStateMap)
	require.NoError(t, err)
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		var key netebpf.SSLHandshakeKey
		var state netebpf.SSLHandshakeState
		var left []string
		it := statesMap.Iterate()
		for it.Next(&key, &state) {
			if int(key.Tgid) == cmd.Process.Pid {
				left = append(left, fmt.Sprintf("{ssl:%#x side:%d id:%#x published:%d reported:%d successor:%d stored:%d}",
					key.Ctx, key.Side, state.Id, state.Published, state.Reported, state.Successor, state.Stored))
			}
		}
		require.NoError(collect, it.Err())
		assert.Empty(collect, left, "the freed SSL's handshake state is still there")
	}, 3*time.Second, 100*time.Millisecond)
}

// tlsResumeClient connects twice to the server at argv[1]:argv[2], the second time with the first
// connection's session, and prints both local ports and whether the second resumed. It is Python
// because the server, OpenSSL through Python, doesn't resume Go's crypto/tls sessions.
const tlsResumeClient = `import json, socket, ssl, sys
addr = (sys.argv[1], int(sys.argv[2]))
ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_CLIENT)
ctx.check_hostname = False
ctx.verify_mode = ssl.CERT_NONE
def get(s):
    s.sendall(b"GET /status/200 HTTP/1.1\r\nHost: localhost\r\n\r\n")
    assert s.recv(1000).startswith(b"HTTP/1.1 200")
first = ctx.wrap_socket(socket.create_connection(addr))
# reading the response also reads the session tickets the server sends after the handshake
get(first)
session = first.session
first_port = first.getsockname()[1]
first.close()
second = ctx.wrap_socket(socket.create_connection(addr), session=session)
get(second)
print(json.dumps({"first": first_port, "second": second.getsockname()[1], "resumed": second.session_reused}))
second.close()
`

// testTLSCertResumedSession resumes the first connection's session on a second connection. The
// resumed handshake sends no certificate, so that connection gets no cert.
func testTLSCertResumedSession(t *testing.T, tr *Tracer, serverAddr string, tc tlsCertTestCase) {
	cmd := usmtestutil.HTTPPythonServer(t, serverAddr, usmtestutil.Options{
		EnableTLS: true,
		CertPath:  certTestdataPath(t, tc.certFile),
		KeyPath:   certTestdataPath(t, tc.keyFile),
	})
	usmutils.WaitForLibrariesToBeTraced(t, ssluprobes.CNMModuleName, ssluprobes.CNMTLSAttacherName, cmd.Process.Pid,
		[]string{"libssl.so", "libcrypto.so"}, usmutils.ManualTracingFallbackEnabled)

	server := netip.MustParseAddrPort(serverAddr)
	out, err := exec.Command("python3", "-c", tlsResumeClient, server.Addr().String(), strconv.Itoa(int(server.Port()))).Output()
	require.NoError(t, err)
	var ports struct {
		First, Second int
		Resumed       bool
	}
	require.NoError(t, json.Unmarshal(out, &ports), "client output %q", out)
	require.True(t, ports.Resumed, "the second connection didn't resume the session")

	var firstCert *network.CertInfo
	secondSeen := false
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		conns, cleanup := getConnections(collect, tr)
		defer cleanup()
		for _, c := range conns.Conns {
			if server.Addr() != c.Source.Addr || server.Port() != c.SPort {
				continue
			}
			switch int(c.DPort) {
			case ports.First:
				if c.HasCertInfo() {
					cert := c.CertInfo.Value()
					firstCert = &cert
				}
			case ports.Second:
				secondSeen = true
				assert.False(t, c.HasCertInfo(), "the resumed connection has a cert")
			}
		}
		assert.NotNil(collect, firstCert, "the first connection has no cert")
		assert.True(collect, secondSeen, "the resumed connection wasn't seen")
	}, 5*time.Second, 200*time.Millisecond)
	assert.Equal(t, tc.expected, *firstCert)
}

// testTLSCertHandshakeInRead runs the handshake inside the server's SSL_read, which then blocks
// waiting for the request, and checks the cert while it blocks
func testTLSCertHandshakeInRead(t *testing.T, tr *Tracer, serverAddr string, tc tlsCertTestCase) {
	cmd := usmtestutil.HTTPPythonServer(t, serverAddr, usmtestutil.Options{
		EnableTLS:       true,
		CertPath:        certTestdataPath(t, tc.certFile),
		KeyPath:         certTestdataPath(t, tc.keyFile),
		HandshakeInRead: true,
	})
	usmutils.WaitForLibrariesToBeTraced(t, ssluprobes.CNMModuleName, ssluprobes.CNMTLSAttacherName, cmd.Process.Pid,
		[]string{"libssl.so", "libcrypto.so"}, usmutils.ManualTracingFallbackEnabled)

	raw, err := net.Dial("tcp", serverAddr)
	require.NoError(t, err)
	conn := tls.Client(raw, &tls.Config{InsecureSkipVerify: true})
	t.Cleanup(func() { conn.Close() })
	require.NoError(t, conn.Handshake())
	clientPort := raw.LocalAddr().(*net.TCPAddr).Port

	server := netip.MustParseAddrPort(serverAddr)
	serverCert := func(collect *assert.CollectT) network.CertInfo {
		conns, cleanup := getConnections(collect, tr)
		defer cleanup()
		c := network.FirstConnection(conns, func(c network.ConnectionStats) bool {
			return server.Addr() == c.Source.Addr && server.Port() == c.SPort && int(c.DPort) == clientPort && !c.IsClosed
		})
		require.NotNil(collect, c)
		require.True(collect, c.HasCertInfo(), "no cert while the server's SSL_read blocks")
		return c.CertInfo.Value()
	}

	// the server's SSL_read waits for the request, which isn't sent yet
	leafOnly := tc.expected
	leafOnly.ChainDepth = 0
	leafOnly.Chain = [network.MaxChainCAs]network.CertAlgorithms{}
	leafOnly.ChainTopAKI = tc.expected.IssuerAKI
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		cert := serverCert(collect)
		if tc.expected.ChainDepth == 0 {
			assert.Equal(collect, tc.expected, cert)
		} else {
			// before the cleaner's TTL, only the leaf
			assert.Equal(collect, leafOnly, cert)
		}
	}, 5*time.Second, 200*time.Millisecond)

	// the blocked call holds the handshake state, keyed by the server's process
	statesMap, err := tr.ebpfTracer.GetMap(probes.SSLHandshakeStateMap)
	require.NoError(t, err)
	var key netebpf.SSLHandshakeKey
	var state netebpf.SSLHandshakeState
	var tgids []uint32
	it := statesMap.Iterate()
	for it.Next(&key, &state) {
		tgids = append(tgids, key.Tgid)
	}
	require.NoError(t, it.Err())
	assert.Contains(t, tgids, uint32(cmd.Process.Pid), "handshake state keys carry the TGID")

	if tc.expected.ChainDepth > 0 {
		// The cleaner publishes the chain within its TTL plus its interval. This reads the cert map
		// rather than the connection: an idle connection isn't reported again once a client has
		// fetched it, and sending the request would end the blocked call, which publishes on return.
		certInfoMap, err := tr.ebpfTracer.GetMap(probes.SSLCertInfoMap)
		require.NoError(t, err)
		var cert network.CertInfo
		require.EventuallyWithT(t, func(collect *assert.CollectT) {
			cert = network.CertInfo{}
			var id uint64
			var item netebpf.CertItem
			it := certInfoMap.Iterate()
			for it.Next(&id, &item) {
				var ci network.CertInfo
				ci.FromCertItem(&item)
				if ci.SerialNumber == tc.expected.SerialNumber {
					cert = ci
				}
			}
			require.NoError(collect, it.Err())
			assert.Equal(collect, tc.expected, cert)
		}, 25*time.Second, 500*time.Millisecond)
		tags := cert.GetDynamicTags()
		for _, tag := range tc.tags {
			assert.Contains(t, tags, tag)
		}
	}

	_, err = conn.Write([]byte("GET /status/200/foobar HTTP/1.1\r\nHost: example.com\r\n\r\n"))
	require.NoError(t, err)
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, 200, resp.StatusCode)
}

func (s *TracerSuite) TestTCPRetransmitSyncOnClose() {
	t := s.T()
	cfg := testConfig()
	if isPrebuilt(cfg) {
		t.Skip("skipping retransmit sync test on prebuilt")
	}
	// We need eBPF to test this kernel-side fix
	skipOnEbpflessNotSupported(t, cfg)

	tr := setupTracer(t, cfg)
	// Create a server that reads one byte and closes, or just listens.
	server := tracertestutil.NewTCPServer(func(c net.Conn) {
		io.Copy(io.Discard, c)
		c.Close()
	})
	t.Cleanup(server.Shutdown)
	require.NoError(t, server.Run())

	// Connect
	c, err := server.Dial()
	require.NoError(t, err)

	// Establish connection first
	// We don't send "ping" here to keep the baseline segs_out low (SYN + ACK = 2 segments).
	// Then we write "data" (3rd segment).
	// Stale SentPackets = 3.
	// We need retransmits > 3 to fail the test without the fix.

	// Drop packets now to induce retransmits
	iptablesWrapper(t, func() {
		// Write data.
		_, err = c.Write([]byte("data"))
		require.NoError(t, err)

		// Wait for retransmits. Linux TCP RTO min is often 200ms.
		// Backoff: 200ms, 400ms, 800ms, 1600ms, 3200ms...
		// In 4 seconds we expect ~4 retransmits.
		// 4 (retransmits) > 3 (stale sent packets) -> Test should fail without fix.
		time.Sleep(4 * time.Second)
	})

	// Close connection. This should trigger the sync in the BPF program.
	c.Close()

	// Check stats.
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		conns, cleanup := getConnections(ct, tr)
		defer cleanup()

		conn, ok := findConnection(c.LocalAddr(), c.RemoteAddr(), conns)
		require.True(ct, ok, "connection not found")

		// We expect retransmits > 0
		assert.Greater(ct, int(conn.Monotonic.Retransmits), 0, "should have retransmits")

		// With the fix, SentPackets should be updated on close to match the kernel's segs_out,
		// which includes retransmits. So SentPackets should be >= Retransmits.
		// Without the fix, SentPackets would only count the initial sends (e.g. 2: "ping" + "data"),
		// while Retransmits could be much higher (e.g. 5+), failing this check.
		assert.GreaterOrEqual(ct, int(conn.Monotonic.SentPackets), int(conn.Monotonic.Retransmits),
			"SentPackets (%d) should be >= Retransmits (%d) due to sync on close", conn.Monotonic.SentPackets, conn.Monotonic.Retransmits)

	}, 5*time.Second, 100*time.Millisecond)
}

// TestTCPCongestionSyncOnClose validates that congestion stats are finalized
// at close time and carried in the close event. Uses reord_seen as the
// representative signal — all tcp_sock-sourced congestion fields (reord_seen,
// rcv_ooopack, delivered_ce, ecn_negotiated) share the same finalization path.
func (s *TracerSuite) TestTCPCongestionSyncOnClose() {
	t := s.T()
	cfg := testConfig()
	switch ebpftest.GetBuildMode() {
	case ebpftest.Prebuilt:
		t.Skip("TCP congestion signals not available on prebuilt")
	case ebpftest.Ebpfless:
		t.Skip("TCP congestion signals not available on ebpfless")
	}
	if kv < kernel.VersionCode(4, 19, 0) {
		t.Skip("reord_seen requires kernel 4.19+")
	}
	skipCOREIfBTFFieldMissing(t, "reord_seen")

	tr := setupTracer(t, cfg)

	c := setupNetemCongestionTest(t, []string{"delay", "50ms", "reorder", "75%"}, nil)
	defer c.Close()

	// Verify reord_seen in active connection
	var reordSeen uint32
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		data := make([]byte, 64*1024)
		c.SetWriteDeadline(time.Now().Add(2 * time.Second))
		c.Write(data) //nolint:errcheck

		conns, cleanup := getConnections(ct, tr)
		defer cleanup()
		conn, ok := findConnection(c.LocalAddr(), c.RemoteAddr(), conns)
		if !assert.True(ct, ok, "active connection not found") {
			return
		}
		reordSeen = conn.Monotonic.TCPReordSeen
		assert.Greater(ct, reordSeen, uint32(0), "reord_seen should be > 0 while active")
	}, 30*time.Second, 200*time.Millisecond)

	// Close and verify reord_seen after the close event
	localAddr := c.LocalAddr()
	remoteAddr := c.RemoteAddr()
	c.Close()

	var closedConn *network.ConnectionStats
	require.Eventually(t, func() bool {
		conns, cleanup := getConnections(t, tr)
		defer cleanup()
		conn, ok := findConnection(localAddr, remoteAddr, conns)
		if ok {
			closedConn = conn
		}
		return ok
	}, 5*time.Second, 100*time.Millisecond, "closed connection not found")

	require.GreaterOrEqual(t, closedConn.Monotonic.TCPReordSeen, reordSeen,
		"close event should preserve reord_seen")
}

// TestTCPEventStatsSyncOnClose validates that kprobe-sourced event counters
// from the tcp_event_stats BPF map are correctly copied into the embedded
// tcp_stats_t at close time.
func (s *TracerSuite) TestTCPEventStatsSyncOnClose() {
	t := s.T()
	cfg := testConfig()
	switch ebpftest.GetBuildMode() {
	case ebpftest.Prebuilt:
		t.Skip("TCP congestion signals not available on prebuilt")
	case ebpftest.Ebpfless:
		t.Skip("TCP congestion signals not available on ebpfless")
	}

	tr := setupTracer(t, cfg)

	// Drop every packet so that the data, the tail loss probe and every
	// retransmit are lost, and the retransmission timer has to fire. Random
	// loss isn't enough: with one segment in flight per write, the kernel
	// repairs most losses with a tail loss probe, which counts neither as an
	// RTO nor as a recovery, and a run can go 30s without either.
	var env *netemTestEnv
	c := setupNetemCongestionTest(t, []string{"loss", "100%"}, func(_ *testing.T, e *netemTestEnv) { env = e })
	defer c.Close()
	// The write only has to queue data for the kernel to (re)transmit, so a
	// short write or a deadline timeout under 100% loss is fine; log it.
	c.SetWriteDeadline(time.Now().Add(2 * time.Second))
	n, err := c.Write(make([]byte, 64*1024))
	t.Logf("wrote %d of %d bytes under 100%% loss (err: %v)", n, 64*1024, err)
	require.Greater(t, n, 0, "no data queued for transmission")
	c.SetWriteDeadline(time.Time{})

	// rto_count is the signal under test. With every packet dropped no ACK
	// arrives, so there is no fast recovery and recovery_count stays 0. That
	// still covers recovery_count's close path: the close event copies the
	// whole tcp_event_stats struct (tracer: events.h, SK: sk_conn.h), and
	// active and closed connections share FromTCPEventStats, so a working
	// rto_count copy implies a working recovery_count copy.
	// TestTCPRTOCount and TestTCPRecoveryCount cover each signal while active.
	//
	// A fetch only reports an active connection whose stats changed since
	// the previous fetch, so keep the highest count seen across fetches
	// instead of requiring the connection in the latest one.
	var rtoCount uint32
	var seen bool
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		conns, cleanup := getConnections(ct, tr)
		defer cleanup()
		if conn, ok := findConnection(c.LocalAddr(), c.RemoteAddr(), conns); ok {
			seen = true
			rtoCount = max(rtoCount, conn.Monotonic.TCPRTOCount)
		}
		if !assert.True(ct, seen, "connection not found") {
			return
		}
		assert.Greater(ct, rtoCount, uint32(0), "rto_count should be > 0 while active")
	}, 30*time.Second, 200*time.Millisecond)

	// Stop dropping packets so the connection delivers its data and closes.
	// Remove the qdisc rather than changing it to "loss 0%": the iproute2 in
	// older distros (e.g. 4.15 on Ubuntu 18.04) rejects a zero percentage
	// with 'Illegal "loss percent"'.
	env.delNetem(t)

	// Close and verify that the close event preserves rto_count
	localAddr := c.LocalAddr()
	remoteAddr := c.RemoteAddr()
	c.Close()

	var closedConn *network.ConnectionStats
	require.Eventually(t, func() bool {
		conns, cleanup := getConnections(t, tr)
		defer cleanup()
		// Require the closed entry: after delNetem the queued data is
		// retransmitted, so the active entry may also be reported and
		// carries the same monotonic rto_count. Filter on IsClosed rather
		// than checking the first tuple match, so an active entry ahead of
		// the closed one can't hide it. If an active entry with the same
		// cookie lands in the same fetch, the state merge
		// (mergeConnectionStats in state.go) still sets the closed entry's
		// counters to the max of the two, so this check can't fully rule
		// out a broken close-event copy.
		closedConn = network.FirstConnection(conns, network.ByTuple(localAddr, remoteAddr), func(c network.ConnectionStats) bool {
			return c.IsClosed
		})
		return closedConn != nil
	}, 5*time.Second, 100*time.Millisecond, "closed connection not found")

	require.GreaterOrEqual(t, closedConn.Monotonic.TCPRTOCount, rtoCount,
		"close event should preserve rto_count")
}

// netemTestEnv holds the resources for an isolated network namespace where
// tc netem can be applied to loopback without affecting other tests.
type netemTestEnv struct {
	// Netns is the network namespace name.
	Netns string
	// NsHandle is the netns file descriptor for use with netns.WithNS.
	NsHandle vnetns.NsHandle
	// ServerAddr is the IP:port the server is listening on (inside the netns).
	ServerAddr string
}

// addNetem applies a tc netem qdisc to the loopback device inside the namespace.
func (env *netemTestEnv) addNetem(t *testing.T, args ...string) {
	t.Helper()
	cmd := append([]string{"ip", "netns", "exec", env.Netns, "tc", "qdisc", "add", "dev", "lo", "root", "netem"}, args...)
	addCmd := exec.Command(cmd[0], cmd[1:]...)
	out, err := addCmd.CombinedOutput()
	if err != nil {
		t.Skipf("tc qdisc add netem in netns failed: %s %v", out, err)
	}
	t.Cleanup(func() {
		exec.Command("ip", "netns", "exec", env.Netns, "tc", "qdisc", "del", "dev", "lo", "root").Run() //nolint:errcheck
	})
}

// setLoopbackMTU sets the MTU of the loopback device inside the namespace.
// A fresh netns loopback has a 64KiB MTU, so each segment can be as large as
// a whole receive window. Tests that need several segments in flight for
// netem reordering or loss to have an effect should lower it before dialing.
func (env *netemTestEnv) setLoopbackMTU(t *testing.T, mtu int) {
	t.Helper()
	testutil.RunCommands(t, []string{
		fmt.Sprintf("ip -n %s link set lo mtu %d", env.Netns, mtu),
	}, false)
}

// changeNetem modifies an existing netem qdisc on the loopback device inside
// the namespace. The qdisc must have been added with addNetem first.
func (env *netemTestEnv) changeNetem(t *testing.T, args ...string) {
	t.Helper()
	cmd := append([]string{"ip", "netns", "exec", env.Netns, "tc", "qdisc", "change", "dev", "lo", "root", "netem"}, args...)
	changeCmd := exec.Command(cmd[0], cmd[1:]...)
	out, err := changeCmd.CombinedOutput()
	require.NoError(t, err, "tc qdisc change netem failed: %s", out)
}

// delNetem removes the netem qdisc from the loopback device inside the
// namespace, restoring an unimpaired link.
func (env *netemTestEnv) delNetem(t *testing.T) {
	t.Helper()
	out, err := exec.Command("ip", "netns", "exec", env.Netns, "tc", "qdisc", "del", "dev", "lo", "root").CombinedOutput()
	require.NoError(t, err, "tc qdisc del failed: %s", out)
}

// setupNetemTestEnv creates an isolated network namespace with loopback up.
// Both client and server run inside the namespace, so tc netem on the
// namespace's loopback affects all traffic without impacting other tests.
// The eBPF tracer probes are system-wide and see connections in all namespaces.
func setupNetemTestEnv(t *testing.T, serverHandler func(net.Conn)) *netemTestEnv {
	t.Helper()

	ns := netlinktestutil.AddNS(t)

	// Bring up loopback in the new namespace.
	testutil.RunCommands(t, []string{
		fmt.Sprintf("ip -n %s link set lo up", ns),
	}, false)

	nsHandle, err := vnetns.GetFromName(ns)
	require.NoError(t, err)
	t.Cleanup(func() { nsHandle.Close() })

	// Start the server inside the namespace on loopback.
	var server *tracertestutil.TCPServer
	err = netns.WithNS(nsHandle, func() error {
		server = tracertestutil.NewTCPServerOnAddress("127.0.0.1:0", serverHandler)
		return server.Run()
	})
	require.NoError(t, err)
	t.Cleanup(server.Shutdown)

	return &netemTestEnv{
		Netns:      ns,
		NsHandle:   nsHandle,
		ServerAddr: server.Address(),
	}
}

// dialInNs creates a TCP connection to addr from inside the network namespace.
func (env *netemTestEnv) dialInNs(t *testing.T) net.Conn {
	t.Helper()
	var c net.Conn
	err := netns.WithNS(env.NsHandle, func() error {
		var err error
		c, err = net.DialTimeout("tcp", env.ServerAddr, 5*time.Second)
		return err
	})
	require.NoError(t, err)
	return c
}

func (s *TracerSuite) TestTCPRTOCount() {
	t := s.T()
	cfg := testConfig()
	switch ebpftest.GetBuildMode() {
	case ebpftest.Prebuilt:
		t.Skip("TCP congestion signals not available on prebuilt")
	case ebpftest.Ebpfless:
		t.Skip("TCP congestion signals not available on ebpfless")
	}

	tr := setupTracer(t, cfg)

	// Strategy: establish the connection with low delay so the kernel
	// calibrates a small SRTT/RTO, send a few packets to lock that in,
	// then spike the delay so packets take far longer than the RTO
	// estimate — guaranteeing timeout-based retransmits.
	doneCh := make(chan struct{})
	env := setupNetemTestEnv(t, func(c net.Conn) {
		io.Copy(io.Discard, c) //nolint:errcheck
		<-doneCh
	})
	t.Cleanup(func() { close(doneCh) })

	// Dial on a clean link, then apply low-delay netem with loss so
	// the kernel calibrates a small RTO during the first few exchanges.
	c := env.dialInNs(t)
	defer c.Close()
	env.addNetem(t, "delay", "5ms", "loss", "30%", "50%")

	// Send enough packets to let the kernel calibrate RTO based on ~5ms
	// RTT. With 30% loss some ACKs won't arrive, so send 10 to ensure
	// several round-trips update the SRTT estimator.
	for i := 0; i < 10; i++ {
		c.SetWriteDeadline(time.Now().Add(2 * time.Second))
		c.Write(make([]byte, 64*1024)) //nolint:errcheck
	}

	// Spike delay well above the calibrated RTO so retransmits hit the
	// RTO timer instead of being recovered by SACK.
	env.changeNetem(t, "delay", "500ms", "loss", "30%", "50%")

	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		c.SetWriteDeadline(time.Now().Add(2 * time.Second))
		c.Write(make([]byte, 64*1024)) //nolint:errcheck

		conns, cleanup := getConnections(ct, tr)
		defer cleanup()
		conn, ok := findConnection(c.LocalAddr(), c.RemoteAddr(), conns)
		if !assert.True(ct, ok, "connection not found") {
			return
		}
		assert.Greater(ct, conn.Last.TCPRTOCount, uint32(0), "rto_count should be > 0")
	}, 30*time.Second, 200*time.Millisecond)
}

// setupNetemCongestionTest creates an isolated netns with a discard server,
// dials a connection on a clean link, then applies netem. The caller is
// responsible for closing the returned connection.
func setupNetemCongestionTest(t *testing.T, netemArgs []string, nsSetup func(*testing.T, *netemTestEnv)) net.Conn {
	t.Helper()

	doneCh := make(chan struct{})
	env := setupNetemTestEnv(t, func(c net.Conn) {
		io.Copy(io.Discard, c) //nolint:errcheck
		<-doneCh
	})
	t.Cleanup(func() { close(doneCh) })

	if nsSetup != nil {
		nsSetup(t, env)
	}

	// Dial before netem so handshake completes cleanly.
	c := env.dialInNs(t)
	env.addNetem(t, netemArgs...)
	return c
}

// runNetemCongestionTest is a helper for TCP congestion signal tests that use
// tc netem inside an isolated network namespace. It sets up the environment,
// then runs the standard write-poll-assert loop until the signal is detected.
func runNetemCongestionTest(
	t *testing.T,
	tr *Tracer,
	netemArgs []string,
	nsSetup func(t *testing.T, env *netemTestEnv),
	assertFn func(ct *assert.CollectT, conn *network.ConnectionStats),
) {
	t.Helper()

	c := setupNetemCongestionTest(t, netemArgs, nsSetup)
	defer c.Close()

	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		data := make([]byte, 64*1024)
		c.SetWriteDeadline(time.Now().Add(2 * time.Second))
		c.Write(data) //nolint:errcheck

		conns, cleanup := getConnections(ct, tr)
		defer cleanup()
		conn, ok := findConnection(c.LocalAddr(), c.RemoteAddr(), conns)
		if !assert.True(ct, ok, "connection not found") {
			return
		}
		assertFn(ct, conn)
	}, 30*time.Second, 200*time.Millisecond)
}

// TestTCPRecoveryCount validates the recovery_count signal. To stay reliable
// across the CI kernel matrix, the test tries a sequence of netem configs
// until one triggers fast recovery. Each attempt runs in a fresh network
// namespace with a fresh TCP connection, so kernel per-connection and
// per-peer adaptive state (notably tp->reordering, which the kernel raises
// when it sees reordering without loss) starts from defaults every time.
func (s *TracerSuite) TestTCPRecoveryCount() {
	t := s.T()
	cfg := testConfig()
	switch ebpftest.GetBuildMode() {
	case ebpftest.Prebuilt:
		t.Skip("TCP congestion signals not available on prebuilt")
	case ebpftest.Ebpfless:
		t.Skip("TCP congestion signals not available on ebpfless")
	}

	tr := setupTracer(t, cfg)

	netemConfigs := [][]string{
		{"delay", "20ms", "2ms"},
		{"delay", "20ms", "10ms"},
		{"delay", "20ms", "reorder", "3%", "25%"},
		{"delay", "50ms", "reorder", "75%"},
		{"delay", "50ms", "loss", "15%", "50%"},
		{"delay", "50ms", "loss", "20%", "50%"},
	}

	// A fresh netns loopback has a 64KiB MTU, so each 64KiB write is only
	// one or two segments. Fast recovery needs duplicate ACKs (or SACKs)
	// from segments sent after the reordered or lost one. Kernels with
	// the full RACK-TLP loss detection (4.18+) get there anyway; the
	// older ones in CI (3.10, 4.4 and 4.9) have at most partial
	// RACK/TLP, mostly don't, and fall through most of the configs below
	// before one triggers. An Ethernet-sized MTU splits each write into
	// ~45 MSS-sized segments, so dupack-based fast recovery fires on the
	// first configs on every kernel. lo keeps TSO/GSO on, but behind
	// netem's delay the sender's skbs stay close to one MSS (about 1.4KB
	// per netem packet on 6.8), and even a multi-segment skb that netem
	// reorders or drops as a unit is counted by TCP in MSS units
	// (tcp_skb_pcount), so the dupack threshold is still reached.
	lowerLoopbackMTU := func(t *testing.T, env *netemTestEnv) {
		env.setLoopbackMTU(t, 1500)
	}

	for i, netemArgs := range netemConfigs {
		t.Logf("TestTCPRecoveryCount attempt %d/%d: netem %v", i+1, len(netemConfigs), netemArgs)
		c := setupNetemCongestionTest(t, netemArgs, lowerLoopbackMTU)
		triggered := false
		deadline := time.Now().Add(20 * time.Second)
		for time.Now().Before(deadline) {
			c.SetWriteDeadline(time.Now().Add(2 * time.Second))
			c.Write(make([]byte, 64*1024)) //nolint:errcheck

			conns, cleanup := getConnections(t, tr)
			conn, ok := findConnection(c.LocalAddr(), c.RemoteAddr(), conns)
			if ok {
				if conn.Last.TCPRecoveryCount > 0 {
					triggered = true
					cleanup()
					break
				}
				// Once RTO fires cwnd collapses and fast recovery is
				// very unlikely to fire in the remaining budget — bail
				// out and try the next config.
				if conn.Monotonic.TCPRTOCount > 0 {
					t.Logf("  RTO fired, cwnd collapsed; abandoning config early")
					cleanup()
					break
				}
			}
			cleanup()

			time.Sleep(200 * time.Millisecond)
		}
		c.Close()
		if triggered {
			t.Logf("recovery_count > 0 reached with config %v", netemArgs)
			return
		}
	}
	t.Fatalf("no netem config triggered recovery_count > 0 after %d attempts", len(netemConfigs))
}

// TestTCPReordSeen validates the reord_seen signal by introducing packet
// reordering using tc netem inside an isolated network namespace. The client
// sends data through the reordered loopback; the sender's TCP stack detects
// reordering via SACK/DSACK processing and sets reord_seen.
func (s *TracerSuite) TestTCPReordSeen() {
	t := s.T()
	cfg := testConfig()
	switch ebpftest.GetBuildMode() {
	case ebpftest.Prebuilt:
		t.Skip("TCP congestion signals not available on prebuilt")
	case ebpftest.Ebpfless:
		t.Skip("TCP congestion signals not available on ebpfless")
	}

	if kv < kernel.VersionCode(4, 19, 0) {
		t.Skip("reord_seen requires kernel 4.19+")
	}
	skipCOREIfBTFFieldMissing(t, "reord_seen")

	tr := setupTracer(t, cfg)

	runNetemCongestionTest(t, tr, []string{"delay", "50ms", "reorder", "75%"}, nil,
		func(ct *assert.CollectT, conn *network.ConnectionStats) {
			assert.Greater(ct, conn.Last.TCPReordSeen, uint32(0), "reord_seen should be > 0 with tc netem reordering")
		})
}

// TestTCPRcvOOOPack validates the rcv_ooopack signal by creating a connection
// where the receiver sees out-of-order TCP segments.
func (s *TracerSuite) TestTCPRcvOOOPack() {
	t := s.T()
	cfg := testConfig()
	switch ebpftest.GetBuildMode() {
	case ebpftest.Prebuilt:
		t.Skip("TCP congestion signals not available on prebuilt")
	case ebpftest.Ebpfless:
		t.Skip("TCP congestion signals not available on ebpfless")
	}

	if kv < kernel.VersionCode(5, 4, 0) {
		t.Skip("rcv_ooopack requires kernel 5.4+")
	}
	skipCOREIfBTFFieldMissing(t, "rcv_ooopack")

	tr := setupTracer(t, cfg)

	// Server sends data continuously so the client always has segments to
	// receive. netem reordering is probabilistic, so we need ongoing traffic
	// to ensure enough OOO packets are observed.
	doneCh := make(chan struct{})
	env := setupNetemTestEnv(t, func(c net.Conn) {
		data := make([]byte, 64*1024)
		for {
			select {
			case <-doneCh:
				return
			default:
			}
			c.SetWriteDeadline(time.Now().Add(2 * time.Second))
			if _, err := c.Write(data); err != nil {
				return
			}
		}
	})
	t.Cleanup(func() { close(doneCh) })

	// A fresh netns loopback has a 64KiB MTU, so a segment is about as large
	// as the initial 64KiB receive window. On 6.17 and 7.0 the receiver
	// sometimes doesn't grow its window for many seconds. Only one segment
	// is in flight then, and reordering can't produce out-of-order arrivals.
	// An Ethernet-sized MTU puts ~45 segments in that window.
	env.setLoopbackMTU(t, 1500)

	c := env.dialInNs(t)
	defer c.Close()

	// Apply reordering on loopback inside the namespace.
	// "delay 50ms reorder 75%" sends 75% of packets immediately and delays
	// the rest by 50ms, causing out-of-order delivery.
	env.addNetem(t, "delay", "50ms", "reorder", "75%")

	// Assert on Last, the per-fetch delta that is shipped in the payload.
	// The connection is dropped from fetches where its stats didn't change,
	// so keep the highest delta seen across fetches instead of requiring a
	// non-zero delta in the latest one. rcv_ooopack is 0 before netem is
	// applied, so the fetch where it first grows has a non-zero delta.
	var rcvOOOPack uint32
	var connSeen bool
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		// Drain available data to trigger tcp_recvmsg snapshots.
		c.SetReadDeadline(time.Now().Add(2 * time.Second))
		io.Copy(io.Discard, c) //nolint:errcheck

		conns, cleanup := getConnections(ct, tr)
		defer cleanup()
		if conn, ok := findConnection(c.LocalAddr(), c.RemoteAddr(), conns); ok {
			connSeen = true
			rcvOOOPack = max(rcvOOOPack, conn.Last.TCPRcvOOOPack)
		}
		if !assert.True(ct, connSeen, "connection not found") {
			return
		}
		assert.Greater(ct, rcvOOOPack, uint32(0), "rcv_ooopack should be > 0 with tc netem reordering")
	}, 30*time.Second, 200*time.Millisecond)
}

// TestTCPDeliveredCE validates the delivered_ce signal by enabling ECN and
// using tc netem to mark packets with the ECN CE (Congestion Experienced) bit.
// Also validates tcpEcnNegotiated (proto field 63).
func (s *TracerSuite) TestTCPDeliveredCE() {
	t := s.T()
	cfg := testConfig()
	switch ebpftest.GetBuildMode() {
	case ebpftest.Prebuilt:
		t.Skip("TCP congestion signals not available on prebuilt")
	case ebpftest.Ebpfless:
		t.Skip("TCP congestion signals not available on ebpfless")
	}

	if kv < kernel.VersionCode(4, 19, 0) {
		t.Skip("delivered_ce requires kernel 4.19+")
	}
	skipCOREIfBTFFieldMissing(t, "delivered_ce")

	tr := setupTracer(t, cfg)

	runNetemCongestionTest(t, tr, []string{"loss", "10%", "ecn"},
		func(t *testing.T, env *netemTestEnv) {
			// Enable ECN inside the namespace so both endpoints negotiate ECN.
			testutil.RunCommands(t, []string{
				fmt.Sprintf("ip netns exec %s sysctl -w net.ipv4.tcp_ecn=1", env.Netns),
			}, false)
		},
		func(ct *assert.CollectT, conn *network.ConnectionStats) {
			assert.True(ct, conn.TCPECNNegotiated, "ECN should be negotiated when tcp_ecn=1")
			assert.Greater(ct, conn.Last.TCPDeliveredCE, uint32(0), "delivered_ce should be > 0 with tc netem ecn marking")
		})
}

// TestTCPZeroWindowProbe validates the probe0_count signal by creating a
// connection where the receiver stops reading, causing the receive buffer to
// fill and the receiver to advertise window=0. The sender then sends
// zero-window probes.
func (s *TracerSuite) TestTCPZeroWindowProbe() {
	t := s.T()
	cfg := testConfig()
	switch ebpftest.GetBuildMode() {
	case ebpftest.Prebuilt:
		t.Skip("TCP congestion signals not available on prebuilt")
	case ebpftest.Ebpfless:
		t.Skip("TCP congestion signals not available on ebpfless")
	}

	tr := setupTracer(t, cfg)

	// Server accepts but never reads — receive buffer will fill up.
	acceptCh := make(chan net.Conn, 1)
	doneCh := make(chan struct{})
	server := tracertestutil.NewTCPServer(func(c net.Conn) {
		acceptCh <- c
		// Block until test cleanup signals us.
		<-doneCh
	})
	t.Cleanup(server.Shutdown)
	t.Cleanup(func() { close(doneCh) })
	require.NoError(t, server.Run())

	c, err := server.Dial()
	require.NoError(t, err)
	defer c.Close()

	// Wait for the server to accept so we can clamp the receive window.
	serverConn := <-acceptCh
	defer serverConn.Close()
	tcpServerConn, ok := serverConn.(*net.TCPConn)
	require.True(t, ok)

	// TCP_WINDOW_CLAMP limits the advertised receive window directly,
	// regardless of buffer size or auto-tuning. Setting it to 1 forces
	// the receiver to quickly advertise window=0.
	rawConn, err := tcpServerConn.SyscallConn()
	require.NoError(t, err)
	err = rawConn.Control(func(fd uintptr) {
		// TCP_WINDOW_CLAMP = 10
		if e := syscall.SetsockoptInt(int(fd), syscall.IPPROTO_TCP, 10, 1); e != nil {
			t.Logf("TCP_WINDOW_CLAMP setsockopt failed: %v", e)
		}
	})
	require.NoError(t, err)

	// Write data until the send blocks (receiver window clamped → window=0).
	// Use a short write deadline so we don't hang forever.
	chunk := make([]byte, 1024)
	c.SetWriteDeadline(time.Now().Add(5 * time.Second))
	for {
		_, err = c.Write(chunk)
		if err != nil {
			break // write blocked or deadline exceeded — receiver window is 0
		}
	}

	// Poll for probe0_count > 0. Each iteration reads a small amount on
	// the server to drain some data, then the client writes more to trigger
	// tcp_sendmsg (keeping the connection visible across delta-consuming
	// getConnections calls). Opening the window via server read alone is
	// insufficient because the kernel transmits pending send-buffer data
	// internally without a sendmsg syscall — the fentry/kprobe hook won't
	// fire. An explicit client write ensures the hook fires.
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		buf := make([]byte, 64)
		serverConn.SetReadDeadline(time.Now().Add(2 * time.Second))
		serverConn.Read(buf) //nolint:errcheck

		// Explicit write to trigger tcp_sendmsg hook.
		c.SetWriteDeadline(time.Now().Add(2 * time.Second))
		c.Write([]byte("keepalive")) //nolint:errcheck

		conns, cleanup := getConnections(ct, tr)
		defer cleanup()
		conn, found := findConnection(c.LocalAddr(), c.RemoteAddr(), conns)
		if !assert.True(ct, found, "connection not found") {
			return
		}
		assert.Greater(ct, conn.Last.TCPProbe0Count, uint32(0), "probe0_count should be > 0 after zero-window")
	}, 30*time.Second, 200*time.Millisecond)
}

func expectDNSWorkload(ct *assert.CollectT, connections *network.Connections) *network.ConnectionStats {
	// find a connection from Python client to CoreDNS
	conn := network.FirstConnection(connections, func(c network.ConnectionStats) bool {
		return c.Type == network.UDP &&
			c.Dest.String() == "172.25.0.2" &&
			c.DPort == 53 &&
			c.Source.String() == "172.25.0.3"
	})

	require.NotNil(ct, conn, "could not find DNS connection from Python client to CoreDNS")

	var foundDNSQuery bool
	var successfulResponses uint32
	for domain, byQueryType := range conn.DNSStats {
		if domain.Get() == "my-server.local" {
			foundDNSQuery = true
			for _, stats := range byQueryType {
				// rcode 0 means successful response
				successfulResponses += stats.CountByRcode[0]
			}
		}
	}

	require.True(ct, foundDNSQuery, "expected to find my-server.local in DNSStats")

	require.NotZero(ct, successfulResponses, "expected at least one successful DNS response for my-server.local")
	return conn
}

// TestDNSWorkload creates a fake DNS workload with docker-compose, that has a known
// resolv.conf inserted. It tests that we see the resolv.conf in the connections
func (s *TracerSuite) TestDNSWorkload() {
	t := s.T()
	cfg := testConfig()
	cfg.CollectDNSStats = true
	cfg.DNSTimeout = 1 * time.Second
	cfg.CollectLocalDNS = true

	// Container ID resolution (not resolv.conf resolution) fails in this test before 5.11.
	// I think it's related to this patch:
	// https://github.com/torvalds/linux/commit/3ae700ecfae913316e3b4fe5f60c72b6131aaa1f#diff-360c5854af72f475f4ebbf588f1c163c9b9694f618088f5ff1e399b36e339901
	// It changes the way that timestamps are offered in /proc/<pid>/stat to respect time namespaces.
	// This means the processCache doesn't always work properly in pre-5.11
	if kv < kernel.VersionCode(5, 11, 0) {
		t.Skip("Not supported before 5.11")
	}

	skipOnEbpflessNotSupported(t, cfg)

	tr := setupTracer(t, cfg)

	trueResolvConf := `nameserver 172.25.0.2
search local
options ndots:1`

	err := RunDNSWorkload(t)
	require.NoError(t, err, "failed to start DNS workload")

	require.NoError(t, tr.reverseDNS.WaitForDomain("my-server.local"), "failed to wait for my-server.local domain")

	// first, find the DNS connection just to grab the PID
	var conn *network.ConnectionStats
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		connections, cleanup := getConnections(ct, tr)
		defer cleanup()

		conn = expectDNSWorkload(ct, connections)
	}, 5*time.Second, 200*time.Millisecond, "failed to find DNS connection with proper stats")

	proc, err := process.NewProcessWithContext(t.Context(), int32(conn.Pid))
	require.NoError(t, err)

	createTime, err := proc.CreateTime()
	require.NoError(t, err)

	// StartTime is recorded as nanoseconds by security's EBPFResolver
	createTime *= int64(time.Millisecond)

	containerID := intern.GetByString("test-python-container")

	// CWS is not running, so we need to inject a fake process event
	procEvent := &events.Process{
		Pid:         conn.Pid,
		ContainerID: containerID,
		StartTime:   createTime,
	}
	events.Consumer().HandleEvent(procEvent)

	// next, do the real test, now that we marked the process with HandleEvent
	require.EventuallyWithT(t, func(ct *assert.CollectT) {
		connections, cleanup := getConnections(ct, tr)
		defer cleanup()

		conn = expectDNSWorkload(ct, connections)

		require.Equal(ct, procEvent.Pid, conn.Pid, "unexpected connection PID")
		require.Equal(ct, containerID, conn.ContainerID.Source, "unexpected container ID")

		resolvConf, ok := connections.ResolvConfs[conn.ContainerID.Source]
		require.True(ct, ok, "container didn't have a resolv.conf")
		require.Equal(ct, trueResolvConf, resolvConf.Get(), "resolv.conf was found, but didn't match expected value")
	}, 5*time.Second, 200*time.Millisecond, "failed to find DNS connection with proper resolv.conf")
}

// TestNetNSContainerAttribution mimics Istio ambient's ztunnel: a process in one container enters
// another pod's network namespace (setns) and opens sockets there. Those sockets must be attributed
// to the pod that owns the namespace, while the process's sockets in its own namespace keep its
// container.
func (s *TracerSuite) TestNetNSContainerAttribution() {
	t := s.T()
	cfg := testConfig()
	// eBPF-less mode captures packets in the root namespace, so it doesn't see traffic inside another one
	skipOnEbpflessNotSupported(t, cfg)
	cfg.EnableProcessEventMonitoring = true
	tr := setupTracer(t, cfg)
	require.NotNil(t, tr.processCache)

	newPodNS := func() (vnetns.NsHandle, uint32) {
		name := netlinktestutil.AddNS(t)
		testutil.RunCommands(t, []string{"ip -n " + name + " link set lo up"}, false)
		handle, err := vnetns.GetFromName(name)
		require.NoError(t, err)
		t.Cleanup(func() { handle.Close() })
		ino, err := netns.GetInoForNs(handle)
		require.NoError(t, err)
		return handle, ino
	}
	podNSHandle, podNSIno := newPodNS()
	// a pod with two application containers: which one owns the traffic is ambiguous
	multiNSHandle, multiNSIno := newPodNS()

	// the proxy runs in its own pod namespace, as ztunnel does, so its own sockets aren't in the root namespace
	proxyNSHandle, proxyNSIno := newPodNS()

	const (
		tunnelPort = 15008
		proxyPID   = 1001 // stand-in PIDs, mapped to namespaces below rather than read from procfs
		appPID     = 1002
		helperPID  = 1003
		webPID     = 1004
		workerPID  = 1005
	)
	r, err := newNetNSContainerResolver([]string{"ztunnel"}, []string{"vault-agent"}, []int{tunnelPort})
	require.NoError(t, err)
	r.readNetNS = func(pid int) (uint32, error) {
		switch pid {
		case proxyPID:
			return proxyNSIno, nil
		case appPID, helperPID:
			return podNSIno, nil
		case webPID, workerPID:
			return multiNSIno, nil
		}
		return 0, errors.New("unknown pid")
	}
	r.process([]workloadmeta.Event{
		testContainerEvent(workloadmeta.EventTypeSet, "proxy-container", "ztunnel", proxyPID),
		testContainerEvent(workloadmeta.EventTypeSet, "app-container", "router", appPID),
		// a helper sharing the pod's namespace doesn't make the pod ambiguous
		testContainerEvent(workloadmeta.EventTypeSet, "vault-agent", "vault", helperPID),
		testContainerEvent(workloadmeta.EventTypeSet, "web-container", "web", webPID),
		testContainerEvent(workloadmeta.EventTypeSet, "worker-container", "worker", workerPID),
	})
	tr.netnsResolver.Store(r)

	// the test process plays the proxy: its own container, with process tags
	proxyCID := intern.GetByString("proxy-container")
	appCID := intern.GetByString("app-container")
	tr.processCache.add(&events.Process{
		Pid:         uint32(os.Getpid()),
		Tags:        []*intern.Value{intern.GetByString("service:ztunnel")},
		ContainerID: proxyCID,
		StartTime:   time.Now().Add(-time.Hour).UnixNano(),
		Expiry:      time.Now().Add(5 * time.Minute).Unix(),
	})

	// connection inside the pod's namespace, opened after setns
	var podServer *tracertestutil.TCPServer
	var podConn net.Conn
	err = netns.WithNS(podNSHandle, func() error {
		podServer = tracertestutil.NewTCPServerOnAddress(fmt.Sprintf("127.0.0.1:%d", tunnelPort), func(_ net.Conn) {})
		if err := podServer.Run(); err != nil {
			return err
		}
		var dialErr error
		podConn, dialErr = podServer.Dial()
		return dialErr
	})
	require.NoError(t, err)
	t.Cleanup(podServer.Shutdown)
	t.Cleanup(func() { podConn.Close() })

	// another leg in the pod's namespace, off the tunnel port, as the proxy's capture and delivery legs are
	var legServer *tracertestutil.TCPServer
	var legConn net.Conn
	err = netns.WithNS(podNSHandle, func() error {
		legServer = tracertestutil.NewTCPServerOnAddress("127.0.0.1:0", func(_ net.Conn) {})
		if err := legServer.Run(); err != nil {
			return err
		}
		var dialErr error
		legConn, dialErr = legServer.Dial()
		return dialErr
	})
	require.NoError(t, err)
	t.Cleanup(legServer.Shutdown)
	t.Cleanup(func() { legConn.Close() })

	// connection inside the multi-container pod's namespace
	var multiServer *tracertestutil.TCPServer
	var multiConn net.Conn
	err = netns.WithNS(multiNSHandle, func() error {
		multiServer = tracertestutil.NewTCPServerOnAddress(fmt.Sprintf("127.0.0.1:%d", tunnelPort), func(_ net.Conn) {})
		if err := multiServer.Run(); err != nil {
			return err
		}
		var dialErr error
		multiConn, dialErr = multiServer.Dial()
		return dialErr
	})
	require.NoError(t, err)
	t.Cleanup(multiServer.Shutdown)
	t.Cleanup(func() { multiConn.Close() })

	// control connection in the proxy's own namespace
	var ownServer *tracertestutil.TCPServer
	var ownConn net.Conn
	err = netns.WithNS(proxyNSHandle, func() error {
		ownServer = tracertestutil.NewTCPServerOnAddress(fmt.Sprintf("127.0.0.1:%d", tunnelPort), func(_ net.Conn) {})
		if err := ownServer.Run(); err != nil {
			return err
		}
		var dialErr error
		ownConn, dialErr = ownServer.Dial()
		return dialErr
	})
	require.NoError(t, err)
	t.Cleanup(ownServer.Shutdown)
	t.Cleanup(func() { ownConn.Close() })

	// These connections are idle, so the client sees each of them in one fetch only: the state skips an
	// active connection whose stats haven't changed since the client's last fetch. Checking each fetch
	// alone would need every connection, including the accepted side that the server's goroutine tracks
	// later, to be in the first fetch, and a miss there would hide the others for the rest of the wait.
	// So keep the latest copy of every connection seen.
	seen := make(map[network.ConnectionTuple]network.ConnectionStats)
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		payload, cleanup := getConnections(collect, tr)
		for _, c := range payload.Conns {
			seen[c.ConnectionTuple] = c
		}
		cleanup()
		conns := &network.Connections{BufferedData: network.BufferedData{Conns: slices.Collect(maps.Values(seen))}}

		pod, ok := findConnection(podConn.LocalAddr(), podConn.RemoteAddr(), conns)
		require.True(collect, ok, "connection in the pod namespace not found")
		assert.Equal(collect, podNSIno, pod.NetNS)
		assert.Equal(collect, appCID, pod.ContainerID.Source, "socket in the pod namespace must be attributed to the pod")
		assert.Empty(collect, pod.Tags, "the proxy's process tags must not move onto the pod")
		assert.Equal(collect, proxyCID, pod.NetNSOriginalContainerID)

		// the accepted side is how a proxy delivers into the pod
		accepted, ok := findConnection(podConn.RemoteAddr(), podConn.LocalAddr(), conns)
		require.True(collect, ok, "accepted connection in the pod namespace not found")
		assert.Equal(collect, appCID, accepted.ContainerID.Source, "accepted socket in the pod namespace must be attributed to the pod")

		leg, ok := findConnection(legConn.LocalAddr(), legConn.RemoteAddr(), conns)
		require.True(collect, ok, "off-tunnel connection in the pod namespace not found")
		assert.Equal(collect, proxyCID, leg.ContainerID.Source, "a leg off the tunnel port duplicates the app's own socket, so it stays on the proxy")
		assert.Nil(collect, leg.NetNSOriginalContainerID)

		multi, ok := findConnection(multiConn.LocalAddr(), multiConn.RemoteAddr(), conns)
		require.True(collect, ok, "connection in the multi-container namespace not found")
		assert.Equal(collect, proxyCID, multi.ContainerID.Source, "a multi-container pod is ambiguous, so the socket keeps the proxy's container")
		assert.Nil(collect, multi.NetNSOriginalContainerID)

		own, ok := findConnection(ownConn.LocalAddr(), ownConn.RemoteAddr(), conns)
		require.True(collect, ok, "connection in the proxy's own namespace not found")
		assert.Equal(collect, proxyNSIno, own.NetNS)
		assert.Equal(collect, proxyCID, own.ContainerID.Source, "socket in the proxy's own namespace keeps its container")
		assert.Nil(collect, own.NetNSOriginalContainerID)
		assert.NotEmpty(collect, own.Tags)
	}, 3*time.Second, 100*time.Millisecond)
}

// TestClassificationGRPCRouting checks that only HTTP2 flows reach the gRPC classifier: flows that leave the
// application-layer programs (queues, dbs) without a match must not tail-call it.
func (s *TracerSuite) TestClassificationGRPCRouting() {
	t := s.T()
	cfg := testConfig()
	if !kprobe.ClassificationSupported(cfg) {
		t.Skip("protocol classification not supported")
	}
	// The stubs need prog array lookups that return program IDs (4.14) and BPF_PROG_GET_FD_BY_ID (4.13).
	if kv, err := kernel.HostVersion(); err != nil || kv < kernel.VersionCode(4, 14, 0) {
		t.Skip("prog array lookup by ID not supported")
	}

	tr := setupTracer(t, cfg)
	progs, err := tr.GetMap(probes.ClassificationProgsMap)
	require.NoError(t, err)

	srv := tracertestutil.NewTCPServer(func(c net.Conn) {
		_, _ = io.Copy(io.Discard, c)
		_ = c.Close()
	})
	require.NoError(t, srv.Run())
	t.Cleanup(srv.Shutdown)

	t.Run("HTTP2 payload is classified as gRPC", func(t *testing.T) {
		c, err := srv.Dial()
		require.NoError(t, err)
		defer c.Close()

		var hdrs bytes.Buffer
		enc := hpack.NewEncoder(&hdrs)
		for _, f := range []hpack.HeaderField{
			{Name: ":method", Value: "POST"},
			{Name: ":path", Value: "/helloworld.Greeter/SayHello"},
			{Name: "content-type", Value: "application/grpc"},
		} {
			require.NoError(t, enc.WriteField(f))
		}
		var msg bytes.Buffer
		msg.WriteString(http2.ClientPreface)
		framer := http2.NewFramer(&msg, nil)
		require.NoError(t, framer.WriteSettings())
		require.NoError(t, framer.WriteHeaders(http2.HeadersFrameParam{StreamID: 1, BlockFragment: hdrs.Bytes(), EndHeaders: true}))
		_, err = c.Write(msg.Bytes())
		require.NoError(t, err)

		require.EventuallyWithT(t, func(collect *assert.CollectT) {
			payload, cleanup := getConnections(collect, tr)
			defer cleanup()
			conn, ok := findConnection(c.LocalAddr(), c.RemoteAddr(), payload)
			require.True(collect, ok, "connection not found")
			require.Equal(collect, protocols.Stack{Application: protocols.HTTP2, API: protocols.GRPC}, conn.ProtocolStack)
		}, 3*time.Second, 100*time.Millisecond)
	})

	t.Run("unclassified payload skips gRPC", func(t *testing.T) {
		// Tail-called programs are not accounted in bpf_stats, so count passes with stubs instead: one replaces
		// the gRPC slot, the other wraps the dbs slot (the last application-layer program) and tail-calls the
		// original, so every unclassified payload packet bumps the dbs counter.
		const grpcIdx, dbsIdx = 0, 1
		counters, err := ebpf.NewMap(&ebpf.MapSpec{Type: ebpf.Array, KeySize: 4, ValueSize: 8, MaxEntries: 2})
		require.NoError(t, err)
		t.Cleanup(func() { _ = counters.Close() })
		passes := func(idx uint32) uint64 {
			var n uint64
			require.NoError(t, counters.Lookup(idx, &n))
			return n
		}

		swap := func(slot netebpf.ClassificationProgram, stub *ebpf.Program) *ebpf.Program {
			key := uint32(slot)
			var origID uint32
			require.NoError(t, progs.Lookup(key, &origID))
			orig, err := ebpf.NewProgramFromID(ebpf.ProgramID(origID))
			require.NoError(t, err)
			t.Cleanup(func() { _ = orig.Close() })
			require.NoError(t, progs.Put(key, stub))
			t.Cleanup(func() { assert.NoError(t, progs.Put(key, orig)) })
			return orig
		}

		grpcStub := countingProgram(t, counters, grpcIdx, nil)
		swap(netebpf.ClassificationGRPC, grpcStub)

		dbsTail, err := ebpf.NewMap(&ebpf.MapSpec{Type: ebpf.ProgramArray, KeySize: 4, ValueSize: 4, MaxEntries: 1})
		require.NoError(t, err)
		t.Cleanup(func() { _ = dbsTail.Close() })
		dbsStub := countingProgram(t, counters, dbsIdx, dbsTail)
		origDBs := swap(netebpf.ClassificationDBs, dbsStub)
		require.NoError(t, dbsTail.Put(uint32(0), origDBs))

		// Prove the gRPC stub is reachable: an HTTP2 preface routes the entrypoint to it.
		h2, err := srv.Dial()
		require.NoError(t, err)
		defer h2.Close()
		_, err = h2.Write([]byte(http2.ClientPreface))
		require.NoError(t, err)
		require.Eventually(t, func() bool { return passes(grpcIdx) > 0 }, 3*time.Second, 50*time.Millisecond, "gRPC slot never reached")

		// The server acknowledges every message before the next is sent, so each message is its own segment, and
		// the classifier, which runs synchronously on the packet tap, has processed it before the ack arrives.
		const writes = 50
		const msgSize = 256
		ackSrv := tracertestutil.NewTCPServer(func(c net.Conn) {
			defer c.Close()
			buf := make([]byte, msgSize)
			for {
				if _, err := io.ReadFull(c, buf); err != nil {
					return
				}
				if _, err := c.Write([]byte{0xab}); err != nil {
					return
				}
			}
		})
		require.NoError(t, ackSrv.Run())
		t.Cleanup(ackSrv.Shutdown)

		c, err := ackSrv.Dial()
		require.NoError(t, err)
		defer c.Close()
		require.NoError(t, c.(*net.TCPConn).SetNoDelay(true))

		grpcBefore, dbsBefore := passes(grpcIdx), passes(dbsIdx)
		payload := bytes.Repeat([]byte{0xab}, msgSize)
		ack := make([]byte, 1)
		for i := 0; i < writes; i++ {
			_, err := c.Write(payload)
			require.NoError(t, err)
			_, err = io.ReadFull(c, ack)
			require.NoError(t, err)
		}
		dbsPasses := passes(dbsIdx) - dbsBefore
		grpcPasses := passes(grpcIdx) - grpcBefore
		require.GreaterOrEqual(t, dbsPasses, uint64(writes), "payload packets did not reach the dbs classifier")
		// Before this routing rule, every dbs pass tail-called gRPC. Other HTTP2 traffic on the host can still
		// reach the gRPC slot directly, so allow some slack.
		assert.Less(t, grpcPasses, dbsPasses/2, "dbs passes: %d", dbsPasses)
	})
}

// countingProgram returns a socket filter that increments counters[idx] and then tail-calls tail[0] if tail is set.
func countingProgram(t *testing.T, counters *ebpf.Map, idx int32, tail *ebpf.Map) *ebpf.Program {
	insns := asm.Instructions{
		asm.Mov.Reg(asm.R6, asm.R1),
		asm.StoreImm(asm.RFP, -4, int64(idx), asm.Word),
		asm.Mov.Reg(asm.R2, asm.RFP),
		asm.Add.Imm(asm.R2, -4),
		asm.LoadMapPtr(asm.R1, counters.FD()),
		asm.FnMapLookupElem.Call(),
		asm.JEq.Imm(asm.R0, 0, "out"),
		asm.Mov.Imm(asm.R1, 1),
		asm.StoreXAdd(asm.R0, asm.R1, asm.DWord),
	}
	if tail != nil {
		insns = append(insns,
			asm.Mov.Reg(asm.R1, asm.R6).WithSymbol("out"),
			asm.LoadMapPtr(asm.R2, tail.FD()),
			asm.Mov.Imm(asm.R3, 0),
			asm.FnTailCall.Call(),
			asm.Mov.Imm(asm.R0, 0),
		)
	} else {
		insns = append(insns, asm.Mov.Imm(asm.R0, 0).WithSymbol("out"))
	}
	insns = append(insns, asm.Return())
	prog, err := ebpf.NewProgram(&ebpf.ProgramSpec{Type: ebpf.SocketFilter, License: "GPL", Instructions: insns})
	require.NoError(t, err)
	t.Cleanup(func() { _ = prog.Close() })
	return prog
}

func init() {
	beforeTCPClose = requireTCPSocketVisible
	afterTCPClose = waitForTCPSocketTeardown
}

// requireTCPSocketVisible fails the test unless the TCP socket from laddr to raddr is listed in
// /proc/net/tcp or /proc/net/tcp6. Call it before closing the socket, so that a lookup that can
// never match (wrong address format, another network namespace) fails here instead of making
// waitForTCPSocketTeardown return at once.
func requireTCPSocketVisible(t *testing.T, laddr, raddr net.Addr) {
	t.Helper()
	_, found := procNetTCPState(t, laddr.(*net.TCPAddr), raddr.(*net.TCPAddr))
	require.True(t, found, "TCP socket %s -> %s not found in /proc/net/tcp or /proc/net/tcp6", laddr, raddr)
}

// waitForTCPSocketTeardown waits until the TCP socket from laddr to raddr is gone from
// /proc/net/tcp{,6}. tcp_done runs before the socket is unhashed, so once it's gone, the close
// event from tcp_done has been sent. Call requireTCPSocketVisible before closing the socket, so
// that "gone" can't come from a lookup that never matches.
//
// The local side must be the passive closer: read through the peer's EOF before closing, so the
// socket goes LAST_ACK, then CLOSE. If the local side closes first, the socket ends in TIME_WAIT,
// which can show up before tcp_done has run and stays listed for up to a minute, so this would
// time out.
func waitForTCPSocketTeardown(t *testing.T, laddr, raddr net.Addr) {
	t.Helper()
	l, r := laddr.(*net.TCPAddr), raddr.(*net.TCPAddr)
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		state, found := procNetTCPState(collect, l, r)
		assert.False(collect, found, "socket state %#02x", state)
	}, 5*time.Second, 10*time.Millisecond, "TCP socket %s -> %s was not torn down", laddr, raddr)
}

// procNetTCPState returns the state of the TCP socket from laddr to raddr. It looks in both
// /proc/net/tcp and /proc/net/tcp6, since an IPv4 connection on an IPv6 socket is listed in
// /proc/net/tcp6 with v4-mapped addresses.
func procNetTCPState(t require.TestingT, laddr, raddr *net.TCPAddr) (state int64, found bool) {
	for _, file := range []string{"/proc/net/tcp", "/proc/net/tcp6"} {
		v6 := file == "/proc/net/tcp6"
		local, lok := procNetTCPAddr(laddr, v6)
		remote, rok := procNetTCPAddr(raddr, v6)
		if !lok || !rok {
			continue
		}
		if state, found = procNetTCPFileState(t, file, local, remote); found {
			return state, true
		}
	}
	return 0, false
}

// procNetTCPFileState returns the state of the socket from local to remote in file, with both
// addresses already in the file's format.
func procNetTCPFileState(t require.TestingT, file, local, remote string) (state int64, found bool) {
	f, err := os.Open(file)
	require.NoError(t, err)
	defer f.Close()

	scanner := bufio.NewScanner(f)
	scanner.Scan() // header
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) < 4 || fields[1] != local || fields[2] != remote {
			continue
		}
		state, err := strconv.ParseInt(fields[3], 16, 64)
		require.NoError(t, err)
		return state, true
	}
	require.NoError(t, scanner.Err())
	return 0, false
}

// procNetTCPAddr formats addr the way /proc/net/tcp (v6 false) or /proc/net/tcp6 (v6 true) does:
// each 32-bit word of the address in host byte order, then the port, all in hex. In tcp6 an IPv4
// address is shown v4-mapped. It returns false if addr can't appear in that file.
func procNetTCPAddr(addr *net.TCPAddr, v6 bool) (string, bool) {
	ip := addr.IP.To4()
	if v6 {
		ip = addr.IP.To16()
	}
	if ip == nil {
		return "", false
	}
	var b strings.Builder
	for i := 0; i < len(ip); i += 4 {
		fmt.Fprintf(&b, "%08X", binary.NativeEndian.Uint32(ip[i:i+4]))
	}
	fmt.Fprintf(&b, ":%04X", addr.Port)
	return b.String(), true
}
