// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package netlink

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"syscall"

	"github.com/mdlayher/netlink"
	"github.com/vishvananda/netns"
	"go.uber.org/atomic"
	"golang.org/x/sys/unix"

	telemetryComp "github.com/DataDog/datadog-agent/comp/core/telemetry/def"
	telemetryimpl "github.com/DataDog/datadog-agent/comp/core/telemetry/impl"
	"github.com/DataDog/datadog-agent/pkg/network/config"
	"github.com/DataDog/datadog-agent/pkg/util/kernel"
	netnsutil "github.com/DataDog/datadog-agent/pkg/util/kernel/netns"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	ddsync "github.com/DataDog/datadog-agent/pkg/util/sync"
)

const (
	// netlinkCtNew represents the Netlink multicast group associated to the Conntrack family
	// representing new connection events. For more information see section "Address formats" in
	// http://man7.org/linux/man-pages/man7/netlink.7.html
	netlinkCtNew = uint32(1)

	// ipctnlMsgCtGet represents the Conntrack message type used during the initial load.
	// This value is defined in include/uapi/linux/netfilter/nfnetlink_conntrack.h
	ipctnlMsgCtGet = 1

	// outputBuffer is he size of the Consumer output channel.
	outputBuffer = 200

	// overShootFactor is used sampling rate calculation after the circuit breaker trips.
	overshootFactor = 0.95

	// netlinkBufferSize is size (in bytes) of the Netlink socket receive buffer
	// We set it to a large enough size to support bursts of Conntrack events.
	netlinkBufferSize = 1024 * 1024
)

var errShortErrorMessage = errors.New("not enough data for netlink error code")
var pre315Kernel bool

func init() {
	if vers, err := kernel.HostVersion(); err == nil {
		pre315Kernel = vers < kernel.VersionCode(3, 15, 0)
	}
}

// Consumer is responsible for encapsulating all the logic of hooking into Conntrack via a Netlink socket
// and streaming new connection events.
type Consumer struct {
	conn     *netlink.Conn
	socket   *Socket
	pool     *ddsync.TypedPool[[]byte]
	procRoot string

	// targetRateLimit represents the maximum number of netlink messages per second
	// that can be read off the netlink socket. Setting it to -1 disables the limit.
	targetRateLimit int

	// samplingRate must be a value between 0 and 1 (inclusive) which is adjusted dynamically.
	// this represents the amount of sampling we apply to the netlink socket via a BPF filter
	// to reach the targetRateLimit.
	samplingRate float64

	// breaker is meant to ensure we never process more netlink messages than the specified targetRateLimit.
	// when the circuit breaker trips, we close the socket and re-create a new one with the samplingRate
	// adjusted accordingly to meet the desired targetRateLimit.
	breaker *CircuitBreaker

	// streaming is set to true after we finish the initial Conntrack dump.
	streaming bool

	netlinkSeqNumber    uint32
	listenAllNamespaces bool

	// for testing purposes
	recvLoopRunning    *atomic.Bool
	discardRecvRunning *atomic.Bool

	rootNetNs netns.NsHandle

	// dumpStopped, once set, aborts an in-flight DumpAndDiscardTable: the dump
	// skips the remaining namespaces and stops reading its socket. dumpSocket is
	// the socket the dump is currently receiving on, so Stop can close it and
	// interrupt a receive blocked on it. dumpExited is closed once the dump
	// goroutine has released everything it used, and cleared right after, so
	// Stop can wait for it before closing rootNetNs and a dump can be refused
	// only while another one is really running. dumpMu guards all three fields.
	dumpMu      sync.Mutex
	dumpStopped bool
	dumpSocket  *Socket
	dumpExited  chan struct{}

	// dumpNamespaces counts the network namespaces fully dumped by the most
	// recent DumpAndDiscardTable call, and dumpEntries the netlink messages read
	// across all calls. They back the eBPF conntracker's init telemetry.
	dumpNamespaces atomic.Uint64
	dumpEntries    atomic.Uint64
}

// ErrDumpAborted is reported when a conntrack dump ends before completion
// because its context was cancelled or the consumer was stopped.
var ErrDumpAborted = errors.New("conntrack dump aborted")

// Event encapsulates the result of a single netlink.Con.Receive() call
type Event struct {
	msgs   []netlink.Message
	netns  uint32
	buffer *[]byte
	pool   *ddsync.TypedPool[[]byte]
}

// Messages returned from the socket read
func (e *Event) Messages() []netlink.Message {
	return e.msgs
}

// Done must be called after decoding events so the underlying buffers can be reclaimed.
func (e *Event) Done() {
	if e.buffer != nil {
		e.pool.Put(e.buffer)
	}
}

// Telemetry
var consumerTelemetry = struct {
	enobufs     telemetryComp.Counter
	throttles   telemetryComp.Counter
	samplingPct telemetryComp.Gauge
	readErrors  telemetryComp.Counter
	msgErrors   telemetryComp.Counter
}{
	telemetryimpl.GetCompatComponent().NewCounter(telemetryModuleName, "enobufs", []string{}, "Counter measuring the number of consumer enobufs"),
	telemetryimpl.GetCompatComponent().NewCounter(telemetryModuleName, "throttles", []string{}, "Counter measuring the number of consumer throttles"),
	telemetryimpl.GetCompatComponent().NewGauge(telemetryModuleName, "sampling_pct", []string{}, "Gauge measuring the percent of events sampled by the consumer"),
	telemetryimpl.GetCompatComponent().NewCounter(telemetryModuleName, "read_errors", []string{}, "Counter measuring the number of consumer read errors"),
	telemetryimpl.GetCompatComponent().NewCounter(telemetryModuleName, "msg_errors", []string{}, "Counter measuring the number of consumer message errors"),
}

// NewConsumer creates a new Conntrack event consumer.
// targetRateLimit represents the maximum number of netlink messages per second that can be read off the socket
func NewConsumer(cfg *config.Config, _ telemetryComp.Component) (*Consumer, error) {
	ns, err := cfg.GetRootNetNs()
	if err != nil {
		return nil, err
	}

	c := &Consumer{
		procRoot:            cfg.ProcRoot,
		pool:                newBufferPool(),
		targetRateLimit:     cfg.ConntrackRateLimit,
		breaker:             NewCircuitBreaker(int64(cfg.ConntrackRateLimit), cfg.ConntrackRateLimitInterval),
		netlinkSeqNumber:    1,
		listenAllNamespaces: cfg.EnableConntrackAllNamespaces,
		recvLoopRunning:     atomic.NewBool(false),
		discardRecvRunning:  atomic.NewBool(false),
		rootNetNs:           ns,
	}

	return c, nil
}

// Events returns a channel of Event objects (wrapping netlink messages) which receives
// all new connections added to the Conntrack table.
func (c *Consumer) Events() (<-chan Event, error) {
	if err := c.initNetlinkSocket(1.0); err != nil {
		return nil, fmt.Errorf("could not initialize conntrack netlink socket: %w", err)
	}

	output := make(chan Event, outputBuffer)

	go func() {
		defer func() {
			log.Info("exited conntrack netlink receive loop")
			close(output)
		}()

		c.streaming = true
		_ = c.conn.JoinGroup(netlinkCtNew)
		c.receive(output, 0)
	}()

	return output, nil
}

// isPeerNS determines whether the given network namespace is a peer
// of the given netlink socket. The wait for the kernel's reply is bounded by
// ctx's deadline, so a stalled lookup cannot hold the dump past its deadline.
func (c *Consumer) isPeerNS(ctx context.Context, conn *netlink.Conn, ns netns.NsHandle) bool {
	if deadline, ok := ctx.Deadline(); ok {
		if err := conn.SetDeadline(deadline); err != nil {
			log.Errorf("isPeerNS: err setting netlink deadline: %s", err)
		}
	}

	encoder := netlink.NewAttributeEncoder()
	encoder.Uint32(unix.NETNSA_FD, uint32(ns))
	data, err := encoder.Encode()
	if err != nil {
		log.Errorf("isPeerNS: err encoding attributes netlink attributes: %s", err)
		return false
	}

	msg := netlink.Message{
		Header: netlink.Header{
			Flags:    netlink.Request,
			Type:     unix.RTM_GETNSID,
			Sequence: c.netlinkSeqNumber,
		},
		Data: []byte{unix.AF_UNSPEC, 0, 0, 0},
	}

	msg.Data = append(msg.Data, data...)

	if msg, err = conn.Send(msg); err != nil {
		log.Errorf("isPeerNS: err sending netlink request: %s", err)
		return false
	}

	msgs, err := conn.Receive()
	if err != nil {
		log.Errorf("isPeerNS: error receiving netlink reply: %s", err)
		return false
	}

	if log.ShouldLog(log.TraceLvl) {
		log.Tracef("netlink reply: %v", msgs)
	}

	if msgs[0].Header.Type == netlink.Error {
		return false
	}

	c.netlinkSeqNumber++

	decoder, err := netlink.NewAttributeDecoder(msgs[0].Data)
	if err != nil {
		return false
	}

	for {
		if decoder.Type() == unix.NETNSA_NSID {
			return int32(decoder.Uint32()) >= 0
		}
		if !decoder.Next() {
			break
		}
	}

	return false
}

// DumpTable returns a channel of Event objects containing all entries
// present in the Conntrack table. The channel is closed once all entries are read.
// This method is meant to be used once during the process initialization of system-probe.
func (c *Consumer) DumpTable(family uint8) (<-chan Event, error) {
	var nss []netns.NsHandle
	var err error
	if c.listenAllNamespaces {
		nss, err = netnsutil.GetNetNamespaces(c.procRoot)
		if err != nil {
			return nil, fmt.Errorf("error dumping conntrack table, could not get network namespaces: %w", err)
		}
	}

	var conn *netlink.Conn
	err = netnsutil.WithNS(c.rootNetNs, func() error {
		conn, err = netlink.Dial(unix.AF_UNSPEC, &netlink.Config{})
		return err
	})

	if err != nil {
		return nil, fmt.Errorf("error dumping conntrack table, could not open netlink socket: %w", err)
	}

	output := make(chan Event, outputBuffer)

	go func() {
		defer func() {
			for _, ns := range nss {
				_ = ns.Close()
			}

			close(output)

			_ = conn.Close()
		}()

		// root ns first
		if err := c.dumpTable(family, output, c.rootNetNs); err != nil {
			log.Errorf("error dumping conntrack table for root namespace, some NAT info may be missing: %s", err)
		}

		for _, ns := range nss {
			if c.rootNetNs.Equal(ns) {
				// we've already dumped the table for the root ns above
				continue
			}

			if !c.isPeerNS(context.Background(), conn, ns) {
				log.Tracef("not dumping ns %s since it is not a peer of the root ns", ns)
				continue
			}

			if err := c.dumpTable(family, output, ns); err != nil {
				log.Errorf("error dumping conntrack table for namespace %d: %s", ns, err)
			}
		}
	}()

	return output, nil
}

func (c *Consumer) dumpTable(family uint8, output chan Event, ns netns.NsHandle) error {
	return netnsutil.WithNS(ns, func() error {

		log.Tracef("dumping table for ns %s family %d", ns, family)

		sock, err := NewSocket(ns)
		if err != nil {
			return fmt.Errorf("could not open netlink socket for net ns %d: %w", int(ns), err)
		}

		conn := netlink.NewConn(sock, sock.pid)

		defer func() {
			_ = conn.Close()
			c.socket = nil
		}()

		req := netlink.Message{
			Header: netlink.Header{
				Type:  netlink.HeaderType((unix.NFNL_SUBSYS_CTNETLINK << 8) | ipctnlMsgCtGet),
				Flags: netlink.Request | netlink.Dump,
			},
			Data: []byte{family, unix.NFNETLINK_V0, 0, 0},
		}

		verify, err := conn.Send(req)
		if err != nil {
			return fmt.Errorf("netlink dump error: %w", err)
		}

		if err := netlink.Validate(req, []netlink.Message{verify}); err != nil {
			return fmt.Errorf("netlink dump message validation error: %w", err)
		}

		nsIno, err := netnsutil.GetInoForNs(ns)
		if err != nil {
			return fmt.Errorf("netns ino: %w", err)
		}

		c.socket = sock
		c.receive(output, nsIno)
		return nil
	})
}

// LoadNfConntrackKernelModule requests a dummy connection tuple from netlink conntrack which is discarded but has
// the side effect of loading the nf_conntrack_netlink module
func LoadNfConntrackKernelModule(cfg *config.Config) error {
	ns, err := cfg.GetRootNetNs()
	if err != nil {
		return fmt.Errorf("error fetching root net namespace, will not attempt to load nf_conntrack_netlink module: %w", err)
	}

	defer ns.Close()

	sock, err := NewSocket(ns)
	if err != nil {
		ino, errIno := netnsutil.GetInoForNs(ns)
		if errIno != nil {
			return fmt.Errorf("failed to create new socket for net ns %d and failed to get inode: %v,  %w", int(ns), errIno, err)
		}
		return fmt.Errorf("could not open netlink socket for net ns %d and ino %d: %w", int(ns), ino, err)
	}
	defer sock.Close()

	conn := netlink.NewConn(sock, sock.pid)
	defer func() {
		_ = conn.Close()
	}()

	// Create a dummy request to netlink for a tuple with 0 values except for the first element which specifies IPv4.
	// The values are irrelevant, the objective is to trigger a netlink call that forces loading of the module.
	dummyTupleData := []byte{0x2, 0, 0, 0, 0, 0, 0}

	req := netlink.Message{
		Header: netlink.Header{
			Type:  netlink.HeaderType((unix.NFNL_SUBSYS_CTNETLINK << 8) | ipctnlMsgCtGet),
			Flags: netlink.Request,
		},
		Data: dummyTupleData,
	}

	if _, err = conn.Send(req); err != nil {
		return fmt.Errorf("error while sending netlink request: %w", err)
	}
	_, _, _ = sock.ReceiveAndDiscard()
	return nil
}

// DumpAndDiscardTable sends a message to netlink to dump all entries present in the Conntrack table.
// It returns a channel on which the dump's outcome is sent once, after every socket and network
// namespace handle the dump used is closed and the dump slot was freed: true when the whole table
// was dumped, false when the dump was aborted by cancelling ctx or by calling Stop. The slot is
// freed before the outcome is delivered, so the caller can start its next dump as soon as it
// receives the outcome of the previous one without being refused.
// Because the dumped conntrack entries are read & processed in kernelspace, the messages received
// from netlink here are immediately discarded.
// This method is meant to be used once during the process initialization of system-probe when the ebpf
// conntracker is used; a second call must not start before the previous one's outcome was received.
func (c *Consumer) DumpAndDiscardTable(ctx context.Context, family uint8) (<-chan bool, error) {
	// one dump at a time: refuse before acquiring any handle, so nothing is
	// leaked on this path
	c.dumpMu.Lock()
	if c.dumpExited != nil {
		select {
		case <-c.dumpExited:
		default:
			c.dumpMu.Unlock()
			return nil, errors.New("a conntrack dump is already in progress")
		}
	}
	exited := make(chan struct{})
	c.dumpExited = exited
	c.dumpMu.Unlock()

	var nss []netns.NsHandle
	var err error
	if c.listenAllNamespaces {
		nss, err = netnsutil.GetNetNamespaces(c.procRoot)
		if err != nil {
			// no dump goroutine was started, so the exit signal is closed here:
			// a Stop waiting for the dump to exit must not block on a signal
			// that would never be closed otherwise
			close(exited)
			c.clearDumpSlot(exited)
			return nil, fmt.Errorf("error dumping conntrack table, could not get network namespaces: %w", err)
		}
	}

	conn, err := netlink.Dial(unix.AF_UNSPEC, &netlink.Config{NetNS: int(c.rootNetNs)})
	if err != nil {
		for _, ns := range nss {
			_ = ns.Close()
		}
		// same as above: no dump goroutine was started to close the exit signal
		close(exited)
		c.clearDumpSlot(exited)
		return nil, fmt.Errorf("error dumping conntrack table, could not open netlink socket: %w", err)
	}

	// the namespace count describes the most recent dump, so that a dump per
	// address family doesn't count every namespace twice
	c.dumpNamespaces.Store(0)

	done := make(chan bool, 1)

	go func() {
		completed := true

		defer func() {
			for _, ns := range nss {
				_ = ns.Close()
			}

			_ = conn.Close()

			// once every handle the dump used is closed, signal that the dump
			// goroutine has exited and free the dump slot before reporting the
			// outcome: the caller may start its next dump as soon as it receives
			// the outcome, and it must not be refused by a slot the finished
			// dump still holds. The outcome channel is buffered, so the send
			// cannot block.
			close(exited)
			c.clearDumpSlot(exited)
			done <- completed
		}()

		completed = c.runDump(ctx, conn, family, nss, c.dumpAndDiscardTable, c.isPeerNS)
	}()

	// a cancelled context must also interrupt a receive blocked on the dump's
	// socket, which only closing the socket can do. The watcher can outlive
	// its dump: the outcome is delivered only after the dump slot was freed,
	// so the next dump may already hold the slot when this context is
	// cancelled; only close the socket while this dump still owns the slot.
	go func() {
		select {
		case <-ctx.Done():
			c.closeDumpSocketOf(exited)
		case <-exited:
		}
	}()

	return done, nil
}

// runDump dumps the root namespace and then every peer namespace, and reports
// whether the whole table was dumped: false only when the dump was aborted by
// cancelling ctx or by stopping the consumer. An abort can also land between
// the loop's checks, for example while the peer lookup of the last namespace
// waits for the kernel's reply and times out reporting the namespace as a
// non-peer, so the outcome is checked once more after the loop. A namespace
// whose dump fails with an ordinary error is skipped and the entries already
// read stay usable, like on the streaming path, where a failed dump is logged
// and the consumer keeps running. dumpNS dumps a single namespace and isPeerNS
// reports whether a namespace is a peer of the root one; both are injected so
// the completion rules are unit-testable.
func (c *Consumer) runDump(ctx context.Context, conn *netlink.Conn, family uint8, nss []netns.NsHandle, dumpNS func(context.Context, uint8, netns.NsHandle) error, isPeerNS func(context.Context, *netlink.Conn, netns.NsHandle) bool) (completed bool) {
	completed = true

	aborted := func() bool {
		return c.isDumpStopped() || ctx.Err() != nil
	}

	if aborted() {
		return false
	}

	// root ns first
	if err := dumpNS(ctx, family, c.rootNetNs); err != nil {
		if errors.Is(err, ErrDumpAborted) {
			completed = false
		} else {
			log.Errorf("error dumping conntrack table for root namespace, some NAT info may be missing: %s", err)
		}
	}

	for i, ns := range nss {
		if c.rootNetNs.Equal(ns) {
			// we've already dumped the table for the root ns above
			continue
		}

		if aborted() {
			// the dump was aborted; skip the remaining namespaces
			log.Tracef("skipping %d remaining namespaces, conntrack dump was aborted", len(nss)-i)
			return false
		}

		if !isPeerNS(ctx, conn, ns) {
			log.Tracef("not dumping ns %s since it is not a peer of the root ns", ns)
			continue
		}

		if err := dumpNS(ctx, family, ns); err != nil {
			if errors.Is(err, ErrDumpAborted) {
				completed = false
			} else {
				log.Errorf("error dumping conntrack table for namespace %d: %s", ns, err)
			}
		}
	}
	return completed && !aborted()
}

func (c *Consumer) dumpAndDiscardTable(ctx context.Context, family uint8, ns netns.NsHandle) error {
	return netnsutil.WithNS(ns, func() error {

		log.Tracef("dumping table for ns %s family %d", ns, family)

		sock, err := NewSocket(ns)
		if err != nil {
			return fmt.Errorf("could not open netlink socket for net ns %d: %w", int(ns), err)
		}

		conn := netlink.NewConn(sock, sock.pid)

		defer func() {
			_ = conn.Close()
			c.clearDumpSocket(sock)
		}()

		req := netlink.Message{
			Header: netlink.Header{
				Type:  netlink.HeaderType((unix.NFNL_SUBSYS_CTNETLINK << 8) | ipctnlMsgCtGet),
				Flags: netlink.Request | netlink.Dump,
			},
			Data: []byte{family, unix.NFNETLINK_V0, 0, 0},
		}

		verify, err := conn.Send(req)
		if err != nil {
			return fmt.Errorf("netlink dump error: %w", err)
		}

		if err := netlink.Validate(req, []netlink.Message{verify}); err != nil {
			return fmt.Errorf("netlink dump message validation error: %w", err)
		}

		if c.setDumpSocket(ctx, sock) {
			// the consumer was stopped or the context expired while the dump was
			// being set up, and setDumpSocket closed the socket; don't receive on it
			return ErrDumpAborted
		}

		c.receiveAndDiscard(ctx, sock)
		if c.isDumpStopped() || ctx.Err() != nil {
			return ErrDumpAborted
		}
		c.dumpNamespaces.Inc()
		return nil
	})
}

// Stop the consumer. An initial dump in progress is aborted: its socket is
// closed to interrupt a receive blocked on it, and the dump goroutine exits
// without reading the remaining namespaces. Stop waits for the dump goroutine
// to exit before returning, so nothing the dump uses is released underneath it.
func (c *Consumer) Stop() {
	c.stopDump()
	if c.conn != nil {
		c.conn.Close()
	}
	c.breaker.Stop()
	c.waitDumpExit()
	c.rootNetNs.Close()
}

// stopDump aborts an in-flight DumpAndDiscardTable: it marks the dump stopped so
// the remaining namespaces are skipped, and closes the socket the dump is
// receiving on, which makes a receive blocked on it return.
func (c *Consumer) stopDump() {
	c.dumpMu.Lock()
	defer c.dumpMu.Unlock()
	c.dumpStopped = true
	if c.dumpSocket != nil {
		_ = c.dumpSocket.Close()
	}
}

// closeDumpSocketOf closes the socket an in-flight dump is receiving on, to
// interrupt a receive blocked on it, but only while the dump that owns exited
// still holds the dump slot: the context watcher of a finished dump can
// outlive it and must not close the socket of the dump that took the slot
// over. Unlike stopDump it leaves the dump marked as running, so a dump
// cancelled only through its context reports an abort without stopping the
// consumer.
func (c *Consumer) closeDumpSocketOf(exited chan struct{}) {
	c.dumpMu.Lock()
	defer c.dumpMu.Unlock()
	if c.dumpExited == exited && c.dumpSocket != nil {
		_ = c.dumpSocket.Close()
	}
}

func (c *Consumer) isDumpStopped() bool {
	c.dumpMu.Lock()
	defer c.dumpMu.Unlock()
	return c.dumpStopped
}

// waitDumpExit waits for the dump goroutine, if one is running, to fully exit.
func (c *Consumer) waitDumpExit() {
	c.dumpMu.Lock()
	exited := c.dumpExited
	c.dumpMu.Unlock()
	if exited != nil {
		<-exited
	}
}

// setDumpSocket records the socket a dump is about to receive on, so a
// concurrent Stop can close it. If the dump is already stopped the socket is
// closed and the dump must not receive on it. An expired context is checked
// too: the context watcher closes at most one socket, so a socket registered
// after it already ran would otherwise never be interrupted.
func (c *Consumer) setDumpSocket(ctx context.Context, sock *Socket) (aborted bool) {
	c.dumpMu.Lock()
	defer c.dumpMu.Unlock()
	if c.dumpStopped || ctx.Err() != nil {
		_ = sock.Close()
		return true
	}
	c.dumpSocket = sock
	return false
}

// clearDumpSlot frees the dump slot of a dump that has fully exited, leaving a
// slot registered by a different dump alone.
func (c *Consumer) clearDumpSlot(exited chan struct{}) {
	c.dumpMu.Lock()
	defer c.dumpMu.Unlock()
	if c.dumpExited == exited {
		c.dumpExited = nil
	}
}

// clearDumpSocket forgets the socket of a dump that is no longer receiving,
// leaving a different socket registered by another dump alone.
func (c *Consumer) clearDumpSocket(sock *Socket) {
	c.dumpMu.Lock()
	defer c.dumpMu.Unlock()
	if c.dumpSocket == sock {
		c.dumpSocket = nil
	}
}

// InitialDumpStats returns the number of netlink messages read and network
// namespaces dumped by DumpAndDiscardTable calls on this consumer. entries is
// cumulative across calls; namespaces counts the most recent call, so that a
// dump per address family doesn't count every namespace twice. The values only
// cover the initial dump, before the consumer starts streaming events.
func (c *Consumer) InitialDumpStats() (entries, namespaces uint64) {
	return c.dumpEntries.Load(), c.dumpNamespaces.Load()
}

func (c *Consumer) initNetlinkSocket(samplingRate float64) error {
	var err error
	c.socket, err = NewSocket(c.rootNetNs)
	if err != nil {
		return err
	}

	c.conn = netlink.NewConn(c.socket, c.socket.pid)

	// We use this as opposed to netlink.Conn.SetReadBuffer because you can only
	// set a value higher than /proc/sys/net/core/rmem_default (which is around 200kb for most systems)
	// if you use SO_RCVBUFFORCE with CAP_NET_ADMIN (https://linux.die.net/man/7/socket).
	if err := c.socket.SetSockoptInt(syscall.SOL_SOCKET, syscall.SO_RCVBUFFORCE, netlinkBufferSize); err != nil {
		log.Errorf("error setting rcv buffer size for netlink socket: %s", err)
	}

	if size, err := c.socket.GetSockoptInt(syscall.SOL_SOCKET, syscall.SO_RCVBUF); err == nil {
		log.Debugf("rcv buffer size for netlink socket is %d bytes", size)
	}

	if c.listenAllNamespaces {
		if err := c.socket.SetSockoptInt(unix.SOL_NETLINK, unix.NETLINK_LISTEN_ALL_NSID, 1); err != nil {
			log.Errorf("error enabling listen for all namespaces on netlink socket: %s", err)
		}
	}

	// Attach BPF sampling filter if necessary
	c.samplingRate = samplingRate
	consumerTelemetry.samplingPct.Set(float64((samplingRate * 100.0)))
	if c.samplingRate >= 1.0 {
		return nil
	}

	log.Infof("attaching netlink BPF filter with sampling rate: %.2f", c.samplingRate)
	sampler, _ := GenerateBPFSampler(c.samplingRate)
	err = c.socket.SetBPF(sampler)
	if err != nil {
		consumerTelemetry.samplingPct.Set(0)
		return fmt.Errorf("failed to attach BPF filter: %w", err)
	}

	return nil
}

// receive netlink messages and flushes them to the Event channel.
// This method gets called in two different contexts:
//
// - During system-probe startup, when we're loading all entries from the Conntrack table.
// In this case c.streaming attribute is false, and once we detect the end of the multi-part
// message we stop calling socket.Receive() and close the output channel to signal upstream
// consumers we're done.
//
// - When we're streaming new connection events from the netlink socket. In this case, `c.streaming`
// attribute is true, and only when we detect an EOF we close the output channel.
// It's also worth noting that in the event of an ENOBUF error, we'll re-create a new netlink socket,
// and attach a BPF sampler to it, to lower the the read throughput and save CPU.
func (c *Consumer) receive(output chan Event, ns uint32) {
	c.recvLoopRunning.Store(true)
	defer func() {
		c.recvLoopRunning.Store(false)
	}()

ReadLoop:
	for {
		buffer := c.pool.Get()
		// ignore the netns value coming from netlink because it is a nsid NOT an inode number.
		// once we have a mapping between nsid->ino, then we can use these values again.
		msgs, _, err := c.socket.ReceiveInto(*buffer)

		if err != nil {
			log.Tracef("consumer netlink socket error: %s", err)
			switch socketError(err) {
			case errEOF:
				// EOFs are usually indicative of normal program termination, so we simply exit
				return
			case errENOBUF:
				consumerTelemetry.enobufs.Inc()
			default:
				consumerTelemetry.readErrors.Inc()
			}
		}

		if err := c.throttle(len(msgs)); err != nil {
			log.Errorf("exiting conntrack netlink consumer loop due to throttling error: %s", err)
			return
		}

		// Messages with error codes are simply skipped
		for _, m := range msgs {
			if err := checkMessage(m); err != nil {
				consumerTelemetry.msgErrors.Inc()
				continue ReadLoop
			}
		}

		// Skip multi-part "done" messages
		multiPartDone := len(msgs) > 0 && msgs[len(msgs)-1].Header.Type == netlink.Done
		if multiPartDone {
			msgs = msgs[:len(msgs)-1]
		}

		output <- c.eventFor(msgs, ns, buffer)

		// If we're doing a conntrack dump we terminate after reading the multi-part message
		if multiPartDone && !c.streaming {
			return
		}
	}
}

// receive netlink messages on sock and discard them immediately, until the
// multi-part dump is done or ctx is cancelled
func (c *Consumer) receiveAndDiscard(ctx context.Context, sock *Socket) {
	c.discardRecvRunning.Store(true)
	defer c.discardRecvRunning.Store(false)

	for {
		done, nmsgs, err := sock.ReceiveAndDiscard()
		c.dumpEntries.Add(uint64(nmsgs))
		if err != nil {
			log.Tracef("consumer netlink socket error: %s", err)
			switch socketError(err) {
			case errEOF:
				// EOFs are usually indicative of normal program termination, so we simply exit
				return
			case errENOBUF:
				consumerTelemetry.enobufs.Inc()
			default:
				consumerTelemetry.readErrors.Inc()
			}
		}
		if done {
			return
		}
		// a cancelled context stops the read between message batches. A receive
		// blocked waiting for the next batch is interrupted by closing the
		// socket, which the context watcher or Stop does.
		if ctx.Err() != nil {
			return
		}
	}
}

func (c *Consumer) eventFor(msgs []netlink.Message, netns uint32, buffer *[]byte) Event {
	return Event{
		msgs:   msgs,
		netns:  netns,
		buffer: buffer,
		pool:   c.pool,
	}
}

// throttle ensures that the read throughput from the socket stays below
// the configured maxMessagePerSecond
func (c *Consumer) throttle(numMessages int) error {
	// We don't throttle the socket during initialization
	// (when we dump the whole Conntrack table)
	if !c.streaming || c.targetRateLimit == -1 {
		return nil
	}

	c.breaker.Tick(numMessages)
	if !c.breaker.IsOpen() {
		return nil
	}
	consumerTelemetry.throttles.Inc()

	// Close current socket
	c.conn.Close()
	c.conn = nil
	c.socket = nil

	if pre315Kernel {
		// we cannot recreate the socket and set a bpf filter on
		// kernels before 3.15, so we bail here
		log.Errorf("conntrack sampling not supported on kernel versions < 3.15. Please adjust system_probe_config.conntrack_rate_limit (currently set to %d) to accommodate higher conntrack update rate detected", c.targetRateLimit)
		return errors.New("conntrack sampling rate not supported")
	}

	// Create new socket with the desired sampling rate
	// We calculate the required sampling rate to reach the target maxMessagesPersecond
	samplingRate := (float64(c.targetRateLimit) / float64(c.breaker.Rate())) * c.samplingRate * overshootFactor
	err := c.initNetlinkSocket(samplingRate)
	if err != nil {
		log.Errorf("failed to re-create netlink socket. exiting conntrack: %s", err)
		return err
	}

	// Reset circuit breaker
	c.breaker.Reset()
	// Re-subscribe netlinkCtNew messages
	return c.conn.JoinGroup(netlinkCtNew)
}

func newBufferPool() *ddsync.TypedPool[[]byte] {
	bufferSize := os.Getpagesize()
	return ddsync.NewSlicePool[byte](bufferSize, bufferSize)
}

var (
	errEOF    = errors.New("EOF")
	errENOBUF = errors.New("ENOBUF")
)

// TODO: There is probably a more idiomatic way to do this
func socketError(err error) error {
	// reading a closed socket surfaces internal/poll's ErrFileClosing ("use of
	// closed file"); that means the receive loop must exit
	if strings.Contains(err.Error(), "closed file") {
		return errEOF
	}

	if strings.Contains(err.Error(), "no buffer space") {
		return errENOBUF
	}

	return err
}
