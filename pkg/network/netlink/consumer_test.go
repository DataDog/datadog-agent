// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && bpf

package netlink

import (
	"context"
	"errors"
	"net"
	"os"
	"testing"
	"time"

	"github.com/mdlayher/netlink"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vishvananda/netns"
	"golang.org/x/sys/unix"

	"github.com/DataDog/datadog-agent/pkg/ebpf"
	"github.com/DataDog/datadog-agent/pkg/network/config"
	"github.com/DataDog/datadog-agent/pkg/network/netlink/testutil"
	nettestutil "github.com/DataDog/datadog-agent/pkg/network/testutil"
)

func TestConsumerKeepsRunningAfterCircuitBreakerTrip(t *testing.T) {
	ns := testutil.SetupCrossNsDNAT(t)
	cfg := &config.Config{
		Config: ebpf.Config{
			ProcRoot: "/proc",
		},
		ConntrackRateLimit:           1,
		ConntrackRateLimitInterval:   500 * time.Millisecond,
		EnableRootNetNs:              true,
		EnableConntrackAllNamespaces: false,
	}
	c, err := NewConsumer(cfg, nil)
	require.NoError(t, err)
	require.NotNil(t, c)
	exited := make(chan struct{})
	defer func() {
		c.Stop()
		<-exited
	}()

	ev, err := c.Events()
	require.NoError(t, err)
	require.NotNil(t, ev)

	go func() {
		defer close(exited)
	}()

	isRecvLoopRunning := c.recvLoopRunning.Load
	require.Eventually(t, isRecvLoopRunning, cfg.ConntrackRateLimitInterval*2, 100*time.Millisecond)

	srv := nettestutil.StartServerTCPNs(t, net.ParseIP("2.2.2.4"), 0, ns)
	defer srv.Close()

	l := srv.(net.Listener)

	// this should trip the circuit breaker
	// we have to run this loop for more than
	// `tickInterval` seconds (3s currently) for
	// the circuit breaker to detect the over-limit
	// rate of updates
	sleepAmt := 50 * time.Millisecond
	loopTime := 2 * cfg.ConntrackRateLimitInterval
	loopCount := loopTime.Nanoseconds() / sleepAmt.Nanoseconds()

	for i := int64(0); i < loopCount; i++ {
		conn, err := net.Dial("tcp", l.Addr().String())
		require.NoError(t, err)
		defer conn.Close()
		time.Sleep(sleepAmt)
	}

	// on pre 3.15 kernels, the receive loop
	// will simply bail since bpf random sampling
	// is not available
	if pre315Kernel {
		require.EventuallyWithT(t, func(collect *assert.CollectT) {
			assert.False(collect, isRecvLoopRunning(), "receive loop should not be running")
			assert.True(collect, c.breaker.IsOpen(), "breaker should be open")
		}, 2*time.Second, 100*time.Millisecond)
	} else {
		require.EventuallyWithT(t, func(collect *assert.CollectT) {
			assert.Lessf(collect, c.samplingRate, 1.0, "sampling rate should be less than 1.0")
		}, 2*time.Second, 100*time.Millisecond)
		require.True(t, isRecvLoopRunning())
	}
}

// TestConsumerStopClosesDumpSocket checks that Stop interrupts an in-flight
// DumpAndDiscardTable: the socket the dump is receiving on is closed, so a
// receive blocked on it returns, and a dump registered after Stop is rejected
// with its socket closed.
func TestConsumerStopClosesDumpSocket(t *testing.T) {
	cfg := &config.Config{
		Config: ebpf.Config{
			ProcRoot: "/proc",
		},
		ConntrackRateLimit:           -1,
		ConntrackRateLimitInterval:   3 * time.Second,
		EnableRootNetNs:              true,
		EnableConntrackAllNamespaces: false,
	}
	c, err := NewConsumer(cfg, nil)
	require.NoError(t, err)
	require.NotNil(t, c)

	sock, err := NewSocket(c.rootNetNs)
	require.NoError(t, err)
	sock2, err := NewSocket(c.rootNetNs)
	require.NoError(t, err)

	// while a dump is registered, stopping the consumer closes its socket
	require.False(t, c.setDumpSocket(context.Background(), sock))
	require.False(t, c.isDumpStopped())
	c.Stop()
	_, statErr := sock.File().Stat()
	assert.ErrorIs(t, statErr, os.ErrClosed, "dump socket should be closed by Stop")
	assert.True(t, c.isDumpStopped())

	// a dump registered after Stop is rejected and its socket is closed
	assert.True(t, c.setDumpSocket(context.Background(), sock2))
	_, statErr = sock2.File().Stat()
	assert.ErrorIs(t, statErr, os.ErrClosed, "socket registered after Stop should be closed")

	// a dump registered after its context expired is rejected too, even on a
	// consumer that is still running: the context watcher closes at most one
	// socket, so a socket registered after it already ran would never be
	// interrupted
	c2, err := NewConsumer(cfg, nil)
	require.NoError(t, err)
	require.NotNil(t, c2)
	t.Cleanup(c2.Stop)
	sock3, err := NewSocket(c2.rootNetNs)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	assert.True(t, c2.setDumpSocket(ctx, sock3))
	_, statErr = sock3.File().Stat()
	assert.ErrorIs(t, statErr, os.ErrClosed, "socket registered with an expired context should be closed")
}

// TestConsumerStopInterruptsBlockedReceive checks that Stop interrupts a
// receive blocked on the dump's socket: with no dump request sent, the receive
// blocks waiting for data, and Stop must make it return.
func TestConsumerStopInterruptsBlockedReceive(t *testing.T) {
	cfg := &config.Config{
		Config: ebpf.Config{
			ProcRoot: "/proc",
		},
		ConntrackRateLimit:           -1,
		ConntrackRateLimitInterval:   3 * time.Second,
		EnableRootNetNs:              true,
		EnableConntrackAllNamespaces: false,
	}
	c, err := NewConsumer(cfg, nil)
	require.NoError(t, err)
	require.NotNil(t, c)

	sock, err := NewSocket(c.rootNetNs)
	require.NoError(t, err)
	require.False(t, c.setDumpSocket(context.Background(), sock))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	returned := make(chan struct{})
	go func() {
		// no dump request was sent on this socket, so the receive blocks
		// waiting for data
		c.receiveAndDiscard(ctx, sock)
		close(returned)
	}()

	// wait until the receive is running, so Stop interrupts a blocked read
	// rather than a receive that has not started yet
	require.Eventually(t, func() bool { return c.discardRecvRunning.Load() }, 5*time.Second, 5*time.Millisecond,
		"receive should be running before it is interrupted")

	c.Stop()

	select {
	case <-returned:
	case <-time.After(time.Second):
		t.Fatal("receive did not return within 1s of Stop")
	}
}

// TestConsumerDumpWatcherDoesNotCloseNextDumpSocket checks that the context
// watcher of a finished dump cannot close the socket of the dump that took the
// slot over: the watcher can outlive its dump, and the dump's outcome frees the
// slot before the caller starts the next dump, so a late cancellation of the
// previous context must leave the new dump's socket alone.
func TestConsumerDumpWatcherDoesNotCloseNextDumpSocket(t *testing.T) {
	cfg := &config.Config{
		Config: ebpf.Config{
			ProcRoot: "/proc",
		},
		ConntrackRateLimit:           -1,
		ConntrackRateLimitInterval:   3 * time.Second,
		EnableRootNetNs:              true,
		EnableConntrackAllNamespaces: false,
	}
	c, err := NewConsumer(cfg, nil)
	require.NoError(t, err)
	require.NotNil(t, c)
	t.Cleanup(c.Stop)

	previousExited := make(chan struct{})
	currentExited := make(chan struct{})

	sock, err := NewSocket(c.rootNetNs)
	require.NoError(t, err)

	// the current dump holds the slot and registered its socket; the previous
	// dump already finished
	c.dumpMu.Lock()
	c.dumpExited = currentExited
	c.dumpSocket = sock
	c.dumpMu.Unlock()

	// the previous dump's watcher fires once its context is cancelled, after
	// the previous dump exited and the current one took the slot over
	c.closeDumpSocketOf(previousExited)
	_, statErr := sock.File().Stat()
	assert.NoError(t, statErr, "the previous dump's cancellation must not close the current dump's socket")

	// the current dump's own cancellation does close its socket
	c.closeDumpSocketOf(currentExited)
	_, statErr = sock.File().Stat()
	assert.ErrorIs(t, statErr, os.ErrClosed, "the current dump's cancellation should close its socket")

	// drop the fake registration, so the deferred Stop does not wait for a
	// dump slot that no dump will ever close
	c.clearDumpSocket(sock)
	c.clearDumpSlot(currentExited)
}

// TestConsumerRunDumpCompletion checks which errors make a dump report an
// incomplete outcome: only an abort does. A namespace whose dump fails with an
// ordinary error is skipped and the entries already read stay usable, like on
// the streaming path, where a failed dump is logged and the consumer keeps
// running.
func TestConsumerRunDumpCompletion(t *testing.T) {
	cfg := &config.Config{
		Config: ebpf.Config{
			ProcRoot: "/proc",
		},
		ConntrackRateLimit:           -1,
		ConntrackRateLimitInterval:   3 * time.Second,
		EnableRootNetNs:              true,
		EnableConntrackAllNamespaces: false,
	}
	newConsumer := func(t *testing.T) *Consumer {
		c, err := NewConsumer(cfg, nil)
		require.NoError(t, err)
		require.NotNil(t, c)
		return c
	}

	// no namespaces are listed, so no peer lookups run and no connection is
	// needed: the injected dump function decides the outcome of the root dump
	rootDump := func(err error) func(context.Context, uint8, netns.NsHandle) error {
		return func(_ context.Context, _ uint8, _ netns.NsHandle) error {
			return err
		}
	}

	t.Run("root namespace error", func(t *testing.T) {
		c := newConsumer(t)
		t.Cleanup(c.Stop)
		completed := c.runDump(context.Background(), nil, unix.AF_INET, nil, rootDump(errors.New("could not open netlink socket")), nil)
		assert.True(t, completed, "an ordinary namespace error must not mark the dump incomplete")
	})

	t.Run("aborted root dump", func(t *testing.T) {
		c := newConsumer(t)
		t.Cleanup(c.Stop)
		completed := c.runDump(context.Background(), nil, unix.AF_INET, nil, rootDump(ErrDumpAborted), nil)
		assert.False(t, completed, "an aborted dump must be reported incomplete")
	})

	t.Run("cancelled context", func(t *testing.T) {
		c := newConsumer(t)
		t.Cleanup(c.Stop)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		completed := c.runDump(ctx, nil, unix.AF_INET, nil, rootDump(nil), nil)
		assert.False(t, completed, "a dump whose context is cancelled must be reported incomplete")
	})

	t.Run("stopped consumer", func(t *testing.T) {
		c := newConsumer(t)
		t.Cleanup(c.Stop)
		c.stopDump()
		completed := c.runDump(context.Background(), nil, unix.AF_INET, nil, rootDump(nil), nil)
		assert.False(t, completed, "a dump on a stopped consumer must be reported incomplete")
	})
}

// TestConsumerRunDumpAbortedDuringPeerLookup checks that a dump whose context
// is cancelled while the peer lookup of its last namespace waits for the
// kernel's reply still reports an incomplete outcome: the lookup fails its
// deadline and reports the namespace as a non-peer, the namespace is skipped,
// and the namespace loop ends without another abort check. The return value is
// the outcome the dump delivers on its done channel.
func TestConsumerRunDumpAbortedDuringPeerLookup(t *testing.T) {
	// the test never touches the kernel: every function that would is
	// injected, so the root netns is not needed either and the process's own
	// namespace is used, keeping the test runnable without privileges
	cfg := &config.Config{
		Config: ebpf.Config{
			ProcRoot: "/proc",
		},
		ConntrackRateLimit:           -1,
		ConntrackRateLimitInterval:   3 * time.Second,
		EnableRootNetNs:              false,
		EnableConntrackAllNamespaces: false,
	}
	c, err := NewConsumer(cfg, nil)
	require.NoError(t, err)
	require.NotNil(t, c)
	t.Cleanup(c.Stop)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	// a namespace distinct from the root one, so the loop reaches the peer
	// lookup of its last namespace; every function touching the namespace is
	// injected, so the handle itself is never used
	peer := netns.NsHandle(int(c.rootNetNs) + 1)

	dumpNS := func(context.Context, uint8, netns.NsHandle) error { return nil }
	isPeerNS := func(context.Context, *netlink.Conn, netns.NsHandle) bool {
		// the deadline expires while the kernel's reply is awaited: the lookup
		// fails and reports the namespace as a non-peer
		cancel()
		return false
	}

	completed := c.runDump(ctx, nil, unix.AF_INET, []netns.NsHandle{peer}, dumpNS, isPeerNS)
	assert.False(t, completed, "a dump aborted during the peer lookup of its last namespace must not report success")
}

// lateCancelContext reads as a live context the first time Err is checked and
// as a cancelled one on every later check. A dump run under it passes its
// initial abort check, sends its netlink request, and is then aborted before
// receiving the reply, so the abort lands mid-dump instead of up front.
type lateCancelContext struct {
	context.Context
	errChecks int
}

func (c *lateCancelContext) Err() error {
	c.errChecks++
	if c.errChecks > 1 {
		return context.Canceled
	}
	return nil
}

// TestConsumerDumpReportsAborted checks that a conntrack dump aborted by its
// context or by Stop reports an aborted outcome on its result channel, and that
// the dump goroutine has exited once the result is delivered.
func TestConsumerDumpReportsAborted(t *testing.T) {
	cfg := &config.Config{
		Config: ebpf.Config{
			ProcRoot: "/proc",
		},
		ConntrackRateLimit:           -1,
		ConntrackRateLimitInterval:   3 * time.Second,
		EnableRootNetNs:              true,
		EnableConntrackAllNamespaces: false,
	}
	newConsumer := func(t *testing.T) *Consumer {
		c, err := NewConsumer(cfg, nil)
		require.NoError(t, err)
		require.NotNil(t, c)
		return c
	}

	// dumpGone reports whether the dump goroutine has fully exited. A nil slot
	// means it has: the slot is only cleared after the exit signal is closed.
	dumpGone := func(c *Consumer) bool {
		c.dumpMu.Lock()
		defer c.dumpMu.Unlock()
		if c.dumpExited == nil {
			return true
		}
		select {
		case <-c.dumpExited:
			return true
		default:
			return false
		}
	}

	waitResult := func(t *testing.T, done <-chan bool) bool {
		t.Helper()
		select {
		case completed := <-done:
			return completed
		case <-time.After(5 * time.Second):
			t.Fatal("dump did not report a result")
			return false
		}
	}

	t.Run("cancelled context", func(t *testing.T) {
		c := newConsumer(t)
		t.Cleanup(c.Stop)

		ctx, cancel := context.WithCancel(context.Background())
		// cancel up front, so the dump aborts deterministically before it starts
		cancel()
		done, err := c.DumpAndDiscardTable(ctx, unix.AF_INET)
		require.NoError(t, err)
		assert.False(t, waitResult(t, done), "dump with a cancelled context should report aborted")
		require.Eventually(t, func() bool { return dumpGone(c) }, 5*time.Second, 10*time.Millisecond,
			"dump goroutine should exit once its result is delivered")
	})

	t.Run("stopped consumer", func(t *testing.T) {
		c := newConsumer(t)
		t.Cleanup(c.Stop)

		// stopDump is the part of Stop that aborts an in-flight dump; it
		// leaves the consumer's netns handle open so the dump can still start
		c.stopDump()
		done, err := c.DumpAndDiscardTable(context.Background(), unix.AF_INET)
		require.NoError(t, err)
		assert.False(t, waitResult(t, done), "dump on a stopped consumer should report aborted")
		require.Eventually(t, func() bool { return dumpGone(c) }, 5*time.Second, 10*time.Millisecond,
			"dump goroutine should exit once its result is delivered")
	})

	// a dump whose context expires after it started must report aborted too,
	// not just one that was cancelled before it began: the dump below sends its
	// netlink request and is aborted by setDumpSocket before receiving the reply
	t.Run("context cancelled mid-dump", func(t *testing.T) {
		c := newConsumer(t)
		t.Cleanup(c.Stop)

		done, err := c.DumpAndDiscardTable(&lateCancelContext{Context: context.Background()}, unix.AF_INET)
		require.NoError(t, err)
		assert.False(t, waitResult(t, done), "dump aborted after it started should report aborted")
		require.Eventually(t, func() bool { return dumpGone(c) }, 5*time.Second, 10*time.Millisecond,
			"dump goroutine should exit once its result is delivered")
	})
}

// TestConsumerDumpAbortsDuringSetup checks that a dump aborted after it sent
// its netlink request but before it starts receiving reports ErrDumpAborted
// instead of reading the reply: setDumpSocket refuses to register a socket once
// the consumer is stopped or the dump's context expired, and closes it. The
// test holds dumpMu to park the dump exactly at that point, so the abort lands
// deterministically mid-dump rather than racing the kernel's reply. The kernel
// was already asked for the table, so its reply holds at least the end-of-dump
// message: a message count of zero proves the dump received nothing, which
// only closing the socket before the receive guarantees.
func TestConsumerDumpAbortsDuringSetup(t *testing.T) {
	cfg := &config.Config{
		Config: ebpf.Config{
			ProcRoot: "/proc",
		},
		ConntrackRateLimit:           -1,
		ConntrackRateLimitInterval:   3 * time.Second,
		EnableRootNetNs:              true,
		EnableConntrackAllNamespaces: false,
	}

	// run performs one dump aborted mid-setup: the dump goroutine is parked on
	// dumpMu inside setDumpSocket, past the request send and before the
	// receive, while abort prepares the abort under the same lock
	run := func(t *testing.T, abort func(c *Consumer, cancel context.CancelFunc)) {
		c, err := NewConsumer(cfg, nil)
		require.NoError(t, err)
		require.NotNil(t, c)
		t.Cleanup(c.Stop)

		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)

		errCh := make(chan error, 1)
		c.dumpMu.Lock()
		go func() {
			errCh <- c.dumpAndDiscardTable(ctx, unix.AF_INET, c.rootNetNs)
		}()

		// abort while the dump is parked: set dumpStopped directly, under the
		// lock the dump is waiting for, so it cannot be observed half-applied
		abort(c, cancel)
		c.dumpMu.Unlock()

		select {
		case err := <-errCh:
			assert.ErrorIs(t, err, ErrDumpAborted, "dump aborted mid-setup should report ErrDumpAborted")
		case <-time.After(5 * time.Second):
			t.Fatal("dump did not return after being aborted mid-setup")
		}

		// the socket was closed before the dump could receive on it: the
		// kernel reply already held at least the end-of-dump message, so a
		// single message read would mean the dump received on a socket it
		// should not have. Nothing may stay registered either.
		entries, _ := c.InitialDumpStats()
		assert.Zero(t, entries, "dump aborted mid-setup should not receive any message")
		c.dumpMu.Lock()
		assert.Nil(t, c.dumpSocket, "dump aborted mid-setup should not leave a socket registered")
		c.dumpMu.Unlock()
	}

	t.Run("stopped consumer", func(t *testing.T) {
		run(t, func(c *Consumer, _ context.CancelFunc) { c.dumpStopped = true })
	})

	t.Run("cancelled context", func(t *testing.T) {
		run(t, func(_ *Consumer, cancel context.CancelFunc) { cancel() })
	})
}
