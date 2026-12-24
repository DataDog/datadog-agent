// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && test

package workload

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	vnetns "github.com/vishvananda/netns"

	"github.com/DataDog/datadog-agent/pkg/network"
	"github.com/DataDog/datadog-agent/pkg/network/testutil"
	"github.com/DataDog/datadog-agent/pkg/network/tracer/testutil/parity"
	"github.com/DataDog/datadog-agent/pkg/util/kernel/netns"
)

const ioTimeout = 10 * time.Second

// loopbacks are the loopback addresses each family-parameterized case runs on
var loopbacks = []struct {
	name     string
	ip       string
	wildcard string
}{
	{"v4", "127.0.0.1", "0.0.0.0"},
	{"v6", "::1", "::"},
}

// Default returns every case: TCP short-lived, long-lived and large
// transfers, sendfile, refused and reset connects, writes after the peer
// closed (EPIPE), long-lived TLS, connected and unconnected UDP, musl-style
// DNS lookups, MSG_PEEK, all over loopback in v4 and v6, plus IPv4 clients of
// a dual-stack UDP server, and TCP in a second network namespace.
func Default() []Case {
	var cases []Case
	for _, lo := range loopbacks {
		ip := lo.ip
		cases = append(cases,
			Case{"tcp_short_" + lo.name, func(tb testing.TB, rec *Recorder) { tcpExchange(tb, rec, ip, 4096, 8192) }},
			Case{"tcp_long_lived_" + lo.name, func(tb testing.TB, rec *Recorder) { tcpLongLived(tb, rec, ip, 10, 1500) }},
			Case{"tcp_large_" + lo.name, func(tb testing.TB, rec *Recorder) { tcpExchange(tb, rec, ip, 8<<20, 1<<20) }},
			Case{"tcp_sendfile_" + lo.name, func(tb testing.TB, rec *Recorder) { tcpSendfile(tb, rec, ip, 256<<10) }},
			Case{"tcp_refused_" + lo.name, func(tb testing.TB, rec *Recorder) { tcpRefused(tb, rec, ip) }},
			Case{"tcp_reset_" + lo.name, func(tb testing.TB, rec *Recorder) { tcpReset(tb, rec, ip) }},
			Case{"udp_connected_" + lo.name, func(tb testing.TB, rec *Recorder) { udpExchange(tb, rec, ip, true, 5, 512) }},
			Case{"udp_unconnected_" + lo.name, func(tb testing.TB, rec *Recorder) { udpExchange(tb, rec, ip, false, 5, 512) }},
			Case{"udp_peek_" + lo.name, func(tb testing.TB, rec *Recorder) { udpPeek(tb, rec, ip, 300) }},
			Case{"tcp_epipe_" + lo.name, func(tb testing.TB, rec *Recorder) { tcpEPIPE(tb, rec, ip, 3) }},
			Case{"tls_long_lived_" + lo.name, func(tb testing.TB, rec *Recorder) { tlsLongLived(tb, rec, ip, 5, 1000) }},
			Case{"dns_musl_" + lo.name, func(tb testing.TB, rec *Recorder) { muslDNS(tb, rec, lo.wildcard, ip, 3) }},
		)
	}
	cases = append(cases,
		Case{"dns_musl_v4_on_dual_stack", func(tb testing.TB, rec *Recorder) { muslDNS(tb, rec, "::", "127.0.0.1", 3) }},
		Case{"udp_dual_stack_server_v4_client", func(tb testing.TB, rec *Recorder) { udpDualStackServer(tb, rec, 5, 512) }},
		Case{"tcp_netns_v4", tcpInNetNS},
	)
	return cases
}

func requireLoopback(tb testing.TB, ip string) {
	ln, err := net.Listen("tcp", net.JoinHostPort(ip, "0"))
	if err != nil {
		tb.Skipf("loopback %s unavailable: %v", ip, err)
	}
	ln.Close()
}

func payload(n int) []byte {
	return bytes.Repeat([]byte("parity-workload-"), n/16+1)[:n]
}

func tcpBytes(sent, recv int) parity.Expected {
	return parity.Expected{"SentBytes": uint64(sent), "RecvBytes": uint64(recv)}
}

// tcpServer starts a listener whose handler is run for each accepted connection
func tcpServer(tb testing.TB, ip string, handler func(net.Conn)) net.Listener {
	ln, err := net.Listen("tcp", net.JoinHostPort(ip, "0"))
	require.NoError(tb, err)
	tb.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				_ = c.SetDeadline(time.Now().Add(ioTimeout))
				handler(c)
			}()
		}
	}()
	return ln
}

// tcpExchange sends req bytes and reads resp bytes back, then closes, and
// returns once the server has closed too.
//
// Closes are ordered so that no packets are in flight at either side's
// tcp_close: the client closes first, once it has read the full response, and
// the server closes only after it sees the client's EOF. A close that races
// in-flight segments makes the socket's segment counters (and so the reported
// packet counts) depend on exactly when each tracer program reads them.
func tcpExchange(tb testing.TB, rec *Recorder, ip string, req, resp int) {
	tcpExchangeChecked(tb, rec, ip, req, resp, nil)
}

// tcpExchangeChecked is tcpExchange with an extra check on both sides' records
func tcpExchangeChecked(tb testing.TB, rec *Recorder, ip string, req, resp int, check func(*network.ConnectionStats) error) {
	requireLoopback(tb, ip)
	served := make(chan error, 1)
	ln := tcpServer(tb, ip, func(c net.Conn) {
		served <- func() error {
			defer c.Close()
			if _, err := io.ReadFull(c, make([]byte, req)); err != nil {
				return err
			}
			if _, err := c.Write(payload(resp)); err != nil {
				return err
			}
			waitEOF(c)
			return nil
		}()
	})

	c, err := net.DialTimeout("tcp", ln.Addr().String(), ioTimeout)
	require.NoError(tb, err)
	require.NoError(tb, c.SetDeadline(time.Now().Add(ioTimeout)))

	_, err = c.Write(payload(req))
	require.NoError(tb, err)
	_, err = io.ReadFull(c, make([]byte, resp))
	require.NoError(tb, err)

	client, server := addrPort(c.LocalAddr()), addrPort(c.RemoteAddr())
	// both sides were opened, used and closed by this process
	checks := allChecks(requireOwnPid, check)
	rec.Expect(Expectation{Type: network.TCP, Local: client, Remote: server, Want: tcpBytes(req, resp), Check: checks})
	rec.Expect(Expectation{Type: network.TCP, Local: server, Remote: client, Want: tcpBytes(resp, req), Check: checks})
	c.Close()
	// Wait for the server side too. A close that happens after the case
	// returns can race a later fork (e.g. the cleanup running ip), whose
	// child holds a copy of the socket's fd: the last close, and so tcp_close,
	// then runs in the child, under another pid, and no tracer reports it.
	require.NoError(tb, <-served)
}

// requireOwnPid checks that a connection is attributed to this process; the
// comparison alone passes if both tracers get the pid wrong the same way
func requireOwnPid(c *network.ConnectionStats) error {
	if pid := uint32(os.Getpid()); c.Pid != pid {
		return fmt.Errorf("Pid = %d, want this process's %d", c.Pid, pid)
	}
	return nil
}

// allChecks returns a check that runs each non-nil check in turn
func allChecks(checks ...func(*network.ConnectionStats) error) func(*network.ConnectionStats) error {
	return func(c *network.ConnectionStats) error {
		for _, check := range checks {
			if check == nil {
				continue
			}
			if err := check(c); err != nil {
				return err
			}
		}
		return nil
	}
}

// waitEOF blocks until the peer closes, so that the caller's close comes after
// the peer's and races no in-flight data
func waitEOF(c net.Conn) {
	_, _ = io.Copy(io.Discard, c)
}

// tcpLongLived does several request/response rounds on one connection and
// leaves it open, so the connection is compared as active
func tcpLongLived(tb testing.TB, rec *Recorder, ip string, rounds, size int) {
	requireLoopback(tb, ip)
	ln := tcpServer(tb, ip, func(c net.Conn) {
		_ = c.SetDeadline(time.Time{})
		buf := make([]byte, size)
		for {
			if _, err := io.ReadFull(c, buf); err != nil {
				return
			}
			if _, err := c.Write(buf); err != nil {
				return
			}
		}
	})

	c, err := net.DialTimeout("tcp", ln.Addr().String(), ioTimeout)
	require.NoError(tb, err)
	// keep it open until the tracers have been read
	rec.Defer(func() { c.Close() })
	require.NoError(tb, c.SetDeadline(time.Now().Add(ioTimeout)))

	msg, buf := payload(size), make([]byte, size)
	for range rounds {
		_, err = c.Write(msg)
		require.NoError(tb, err)
		_, err = io.ReadFull(c, buf)
		require.NoError(tb, err)
	}
	total := rounds * size
	rec.ExpectOpenPair(network.TCP, addrPort(c.LocalAddr()), addrPort(c.RemoteAddr()), tcpBytes(total, total), tcpBytes(total, total))
}

// tcpSendfile sends size bytes with sendfile(2), exercising tcp_sendpage /
// splice paths rather than tcp_sendmsg. The server acknowledges receipt with a
// single byte, and the client closes only after reading it, so that its close
// doesn't race the data still in flight (see tcpExchange).
func tcpSendfile(tb testing.TB, rec *Recorder, ip string, size int) {
	requireLoopback(tb, ip)
	served := make(chan error, 1)
	ln := tcpServer(tb, ip, func(c net.Conn) {
		served <- func() error {
			defer c.Close()
			if _, err := io.ReadFull(c, make([]byte, size)); err != nil {
				return err
			}
			if _, err := c.Write([]byte{1}); err != nil {
				return err
			}
			waitEOF(c)
			return nil
		}()
	})

	path := filepath.Join(tb.TempDir(), "sendfile_source")
	require.NoError(tb, os.WriteFile(path, payload(size), 0o600))
	f, err := os.Open(path)
	require.NoError(tb, err)
	defer f.Close()

	c, err := net.DialTimeout("tcp", ln.Addr().String(), ioTimeout)
	require.NoError(tb, err)
	require.NoError(tb, c.SetDeadline(time.Now().Add(ioTimeout)))
	raw, err := c.(*net.TCPConn).SyscallConn()
	require.NoError(tb, err)
	sent := 0
	var serr error
	require.NoError(tb, raw.Write(func(fd uintptr) bool {
		var n int
		n, serr = syscall.Sendfile(int(fd), int(f.Fd()), nil, size-sent)
		if n > 0 {
			sent += n
		}
		if errors.Is(serr, syscall.EAGAIN) {
			return false
		}
		return serr != nil || sent >= size
	}))
	require.NoError(tb, serr)
	require.Equal(tb, size, sent)

	_, err = io.ReadFull(c, make([]byte, 1))
	require.NoError(tb, err, "sendfile server did not acknowledge the data")
	rec.ExpectPair(network.TCP, addrPort(c.LocalAddr()), addrPort(c.RemoteAddr()), tcpBytes(size, 1), tcpBytes(1, size))
	c.Close()
	// see tcpExchange
	require.NoError(tb, <-served)
}

// tcpRefused connects to a port with no listener (ECONNREFUSED). The socket is
// bound before connecting, so that its port, and so the failed connection's
// tuple, is known. It's bound before the target port is picked: a port picked
// first and freed could be handed to the bind, and connecting a socket to its
// own address succeeds.
func tcpRefused(tb testing.TB, rec *Recorder, ip string) {
	requireLoopback(tb, ip)
	addr := netip.MustParseAddr(ip)
	sockaddr := func(port int) syscall.Sockaddr {
		if addr.Is4() {
			return &syscall.SockaddrInet4{Addr: addr.As4(), Port: port}
		}
		return &syscall.SockaddrInet6{Addr: addr.As16(), Port: port}
	}
	family := syscall.AF_INET
	if !addr.Is4() {
		family = syscall.AF_INET6
	}
	fd, err := syscall.Socket(family, syscall.SOCK_STREAM|syscall.SOCK_CLOEXEC, 0)
	require.NoError(tb, err)
	defer syscall.Close(fd)
	require.NoError(tb, syscall.Bind(fd, sockaddr(0)))
	sa, err := syscall.Getsockname(fd)
	require.NoError(tb, err)
	var client netip.AddrPort
	switch v := sa.(type) {
	case *syscall.SockaddrInet4:
		client = netip.AddrPortFrom(netip.AddrFrom4(v.Addr), uint16(v.Port))
	case *syscall.SockaddrInet6:
		client = netip.AddrPortFrom(netip.AddrFrom16(v.Addr), uint16(v.Port))
	}

	ln, err := net.Listen("tcp", net.JoinHostPort(ip, "0"))
	require.NoError(tb, err)
	server := addrPort(ln.Addr())
	ln.Close()
	require.NotEqual(tb, client.Port(), server.Port())

	require.ErrorIs(tb, syscall.Connect(fd, sockaddr(int(server.Port()))), syscall.ECONNREFUSED)
	rec.Expect(Expectation{Type: network.TCP, Local: client, Remote: server, Check: requireTCPFailure(syscall.ECONNREFUSED)})
}

// tcpReset has the server abort the connection with an RST (SO_LINGER 0)
// after reading the client's request
func tcpReset(tb testing.TB, rec *Recorder, ip string) {
	requireLoopback(tb, ip)
	const req = 1024
	ln := tcpServer(tb, ip, func(c net.Conn) {
		_, _ = io.ReadFull(c, make([]byte, req))
		_ = c.(*net.TCPConn).SetLinger(0)
	})

	c, err := net.DialTimeout("tcp", ln.Addr().String(), ioTimeout)
	require.NoError(tb, err)
	defer c.Close()
	require.NoError(tb, c.SetDeadline(time.Now().Add(ioTimeout)))
	client, server := addrPort(c.LocalAddr()), addrPort(c.RemoteAddr())

	_, err = c.Write(payload(req))
	require.NoError(tb, err)
	_, err = c.Read(make([]byte, 1))
	require.ErrorIs(tb, err, syscall.ECONNRESET)

	rec.Expect(Expectation{Type: network.TCP, Local: client, Remote: server, Want: tcpBytes(req, 0), Check: requireTCPFailure(syscall.ECONNRESET)})
	rec.Expect(Expectation{Type: network.TCP, Local: server, Remote: client, Want: tcpBytes(0, req)})
}

// requireTCPFailure returns a Check that the connection was reported with
// exactly one failure, with errno
func requireTCPFailure(errno syscall.Errno) func(c *network.ConnectionStats) error {
	return func(c *network.ConnectionStats) error {
		want := map[uint16]uint32{uint16(errno): 1}
		if !maps.Equal(c.TCPFailures, want) {
			return fmt.Errorf("TCP failures %v, want %v", c.TCPFailures, want)
		}
		return nil
	}
}

func udpCounts(sentBytes, sentPkts, recvBytes, recvPkts int) parity.Expected {
	return parity.Expected{
		"SentBytes":   uint64(sentBytes),
		"SentPackets": uint64(sentPkts),
		"RecvBytes":   uint64(recvBytes),
		"RecvPackets": uint64(recvPkts),
	}
}

// udpExchange sends n datagrams of size bytes, each echoed by the server. The
// client socket is connect(2)ed when connected is true, and uses sendto(2)
// on an unconnected socket otherwise.
func udpExchange(tb testing.TB, rec *Recorder, ip string, connected bool, n, size int) {
	requireLoopback(tb, ip)
	srv, err := net.ListenUDP("udp", net.UDPAddrFromAddrPort(netipAddrPort(ip, 0)))
	require.NoError(tb, err)
	defer srv.Close()
	go func() {
		buf := make([]byte, 65535)
		for range n {
			_ = srv.SetDeadline(time.Now().Add(ioTimeout))
			m, from, err := srv.ReadFromUDPAddrPort(buf)
			if err != nil {
				return
			}
			_, _ = srv.WriteToUDPAddrPort(buf[:m], from)
		}
	}()
	srvAddr := addrPort(srv.LocalAddr())

	var c *net.UDPConn
	if connected {
		c, err = net.DialUDP("udp", nil, net.UDPAddrFromAddrPort(srvAddr))
	} else {
		c, err = net.ListenUDP("udp", net.UDPAddrFromAddrPort(netipAddrPort(ip, 0)))
	}
	require.NoError(tb, err)
	defer c.Close()
	require.NoError(tb, c.SetDeadline(time.Now().Add(ioTimeout)))

	msg, buf := payload(size), make([]byte, 65535)
	for range n {
		if connected {
			_, err = c.Write(msg)
		} else {
			_, err = c.WriteToUDPAddrPort(msg, srvAddr)
		}
		require.NoError(tb, err)
		m, _, err := c.ReadFromUDPAddrPort(buf)
		require.NoError(tb, err)
		require.Equal(tb, size, m)
	}
	total := n * size
	rec.ExpectPair(network.UDP, addrPort(c.LocalAddr()), srvAddr,
		udpCounts(total, n, total, n), udpCounts(total, n, total, n))
}

// udpPeek has the server MSG_PEEK a datagram before reading it, which must not
// be counted twice
func udpPeek(tb testing.TB, rec *Recorder, ip string, size int) {
	requireLoopback(tb, ip)
	srv, err := net.ListenUDP("udp", net.UDPAddrFromAddrPort(netipAddrPort(ip, 0)))
	require.NoError(tb, err)
	defer srv.Close()

	c, err := net.DialUDP("udp", nil, srv.LocalAddr().(*net.UDPAddr))
	require.NoError(tb, err)
	defer c.Close()
	_, err = c.Write(payload(size))
	require.NoError(tb, err)

	raw, err := srv.SyscallConn()
	require.NoError(tb, err)
	buf := make([]byte, 65535)
	for _, flags := range []int{syscall.MSG_PEEK, 0} {
		var n int
		var rerr error
		require.NoError(tb, raw.Read(func(fd uintptr) bool {
			n, _, rerr = syscall.Recvfrom(int(fd), buf, flags)
			return !errors.Is(rerr, syscall.EAGAIN)
		}))
		require.NoError(tb, rerr)
		require.Equal(tb, size, n)
	}
	rec.ExpectPair(network.UDP, addrPort(c.LocalAddr()), addrPort(srv.LocalAddr()),
		udpCounts(size, 1, 0, 0), udpCounts(0, 0, size, 1))
}

// tcpInNetNS runs a short TCP exchange entirely inside a new network namespace
func tcpInNetNS(tb testing.TB, rec *Recorder) {
	if os.Geteuid() != 0 {
		tb.Skip("creating a network namespace requires root")
	}
	if _, err := exec.LookPath("ip"); err != nil {
		tb.Skipf("creating a network namespace requires the ip command: %v", err)
	}
	// root may still be unable to create one, e.g. in a container without
	// CAP_SYS_ADMIN or with a read-only /run
	ns := fmt.Sprintf("parity%d-%d", os.Getpid(), time.Now().UnixNano()%1e6)
	if out, err := exec.Command("ip", "netns", "add", ns).CombinedOutput(); err != nil {
		tb.Skipf("can't create a network namespace: %v: %s", err, out)
	}
	tb.Cleanup(func() { _ = exec.Command("ip", "netns", "del", ns).Run() })
	testutil.RunCommands(tb, []string{fmt.Sprintf("ip -n %s link set lo up", ns)}, false)
	h, err := vnetns.GetFromName(ns)
	require.NoError(tb, err)
	defer h.Close()
	ino, err := netns.GetInoForNs(h)
	require.NoError(tb, err)
	// both tracers reporting the wrong namespace would be no divergence
	inNS := func(c *network.ConnectionStats) error {
		if c.NetNS != ino {
			return fmt.Errorf("NetNS = %d, want the test namespace %d", c.NetNS, ino)
		}
		return nil
	}

	err = netns.WithNS(h, func() error {
		tcpExchangeChecked(tb, rec, "127.0.0.1", 2048, 4096, inNS)
		return nil
	})
	require.NoError(tb, err)
}
