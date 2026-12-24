// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && test

package workload

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	vnetns "github.com/vishvananda/netns"
	"golang.org/x/sys/unix"

	"github.com/DataDog/datadog-agent/pkg/network"
	netlinktestutil "github.com/DataDog/datadog-agent/pkg/network/netlink/testutil"
	"github.com/DataDog/datadog-agent/pkg/network/testutil"
	"github.com/DataDog/datadog-agent/pkg/util/kernel/netns"
)

// Semantics returns cases that probe how a tracer defines TCP byte counts at the edges: half-closed
// connections compared while active, data left unread at close, MSG_ZEROCOPY, MSG_PEEK.
// They matter most for tracers that read the kernel's socket counters instead of hooking syscalls.
//
// Opt-in extras: PARITY_WRAP=1 adds a transfer larger than 4 GiB (TCP sequence-number wrap), and
// PARITY_KNOWN_DIFFS=1 adds cases known to differ between syscall probes and socket counters: a
// process other than the connection's owner sending on it, and a splice(2) receive, which the
// tcp_read_sock probes don't see on 6.x kernels (the syscall probes report 0 bytes received).
func Semantics() []Case {
	var cases []Case
	for _, lo := range loopbacks {
		ip := lo.ip
		cases = append(cases,
			Case{"tcp_half_close_active_" + lo.name, func(tb testing.TB, rec *Recorder) { tcpHalfCloseActive(tb, rec, ip, 3000, 5000) }},
			Case{"tcp_unread_at_close_" + lo.name, func(tb testing.TB, rec *Recorder) { tcpUnreadAtClose(tb, rec, ip, 64<<10) }},
			Case{"tcp_zerocopy_send_" + lo.name, func(tb testing.TB, rec *Recorder) { tcpZerocopySend(tb, rec, ip, 200<<10) }},
			Case{"tcp_peek_" + lo.name, func(tb testing.TB, rec *Recorder) { tcpPeek(tb, rec, ip, 4096) }},
			Case{"tcp_http_local_" + lo.name, func(tb testing.TB, rec *Recorder) { tcpHTTPLocal(tb, rec, ip) }},
		)
	}
	cases = append(cases, Case{"tcp_fastopen_v4", tcpFastOpen})
	if os.Getenv("PARITY_WRAP") != "" {
		cases = append(cases, Case{"tcp_wrap_v4", func(tb testing.TB, rec *Recorder) { tcpOneWay(tb, rec, "127.0.0.1", 4<<30+300<<20) }})
	}
	if os.Getenv("PARITY_KNOWN_DIFFS") != "" {
		cases = append(cases,
			Case{"tcp_other_pid_send_v4", func(tb testing.TB, rec *Recorder) { tcpOtherPidSend(tb, rec, "127.0.0.1", 10000) }},
			Case{"tcp_splice_recv_v4", func(tb testing.TB, rec *Recorder) { tcpSpliceRecv(tb, rec, "127.0.0.1", 300<<10) }},
			Case{"tcp_prefork_server_v4", func(tb testing.TB, rec *Recorder) { tcpPreforkServer(tb, rec, "127.0.0.1", 5000) }},
		)
	}
	return cases
}

// keepOpenUntilEnd blocks a server handler until the test that called Run ends
func keepOpenUntilEnd(rec *Recorder) func() {
	done := make(chan struct{})
	rec.KeepOpen(closerFunc(func() error { close(done); return nil }))
	return func() { <-done }
}

type closerFunc func() error

func (f closerFunc) Close() error { return f() }

// tcpHalfCloseActive: the client sends req bytes and shuts down its write side (FIN), the server
// reads to EOF (consuming the FIN) and replies with resp bytes, and both keep the connection open, so
// it is compared as active with the client in FIN_WAIT2 and the server in CLOSE_WAIT
func tcpHalfCloseActive(tb testing.TB, rec *Recorder, ip string, req, resp int) {
	requireLoopback(tb, ip)
	wait := keepOpenUntilEnd(rec)
	ln := tcpServer(tb, ip, func(c net.Conn) {
		_ = c.SetDeadline(time.Time{})
		if _, err := io.ReadFull(c, make([]byte, req)); err != nil {
			return
		}
		// read the EOF too
		if n, _ := c.Read(make([]byte, 1)); n != 0 {
			return
		}
		if _, err := c.Write(payload(resp)); err != nil {
			return
		}
		wait()
	})

	c, err := net.DialTimeout("tcp", ln.Addr().String(), ioTimeout)
	require.NoError(tb, err)
	rec.KeepOpen(c)
	require.NoError(tb, c.SetDeadline(time.Now().Add(ioTimeout)))
	_, err = c.Write(payload(req))
	require.NoError(tb, err)
	require.NoError(tb, c.(*net.TCPConn).CloseWrite())
	_, err = io.ReadFull(c, make([]byte, resp))
	require.NoError(tb, err)
	rec.ExpectPair(network.TCP, addrPort(c.LocalAddr()), addrPort(c.RemoteAddr()), tcpBytes(req, resp), tcpBytes(resp, req))
}

// tcpUnreadAtClose: the client sends size bytes and shuts down its write side, and the server closes
// without reading them (the kernel answers with an RST). The application on the server side read
// nothing, though the kernel received everything.
func tcpUnreadAtClose(tb testing.TB, rec *Recorder, ip string, size int) {
	requireLoopback(tb, ip)
	ln := tcpServer(tb, ip, func(c net.Conn) {
		raw, err := c.(*net.TCPConn).SyscallConn()
		if err != nil {
			return
		}
		// wait for all the data and the FIN to be queued, without reading
		deadline := time.Now().Add(ioTimeout)
		for time.Now().Before(deadline) {
			var inq int
			_ = raw.Control(func(fd uintptr) { inq, _ = unix.IoctlGetInt(int(fd), unix.SIOCINQ) })
			if inq >= size {
				break
			}
			time.Sleep(time.Millisecond)
		}
	})

	c, err := net.DialTimeout("tcp", ln.Addr().String(), ioTimeout)
	require.NoError(tb, err)
	require.NoError(tb, c.SetDeadline(time.Now().Add(ioTimeout)))
	_, err = c.Write(payload(size))
	require.NoError(tb, err)
	require.NoError(tb, c.(*net.TCPConn).CloseWrite())
	// EOF or ECONNRESET once the server closes
	_, _ = io.Copy(io.Discard, c)
	rec.ExpectPair(network.TCP, addrPort(c.LocalAddr()), addrPort(c.RemoteAddr()), tcpBytes(size, 0), tcpBytes(0, 0))
	c.Close()
}

// tcpSpliceRecv: the server reads with splice(2) into a pipe (tcp_read_sock rather than tcp_recvmsg)
func tcpSpliceRecv(tb testing.TB, rec *Recorder, ip string, size int) {
	requireLoopback(tb, ip)
	ln := tcpServer(tb, ip, func(c net.Conn) {
		var p [2]int
		if unix.Pipe2(p[:], unix.O_CLOEXEC) != nil {
			return
		}
		defer unix.Close(p[0])
		defer unix.Close(p[1])
		raw, err := c.(*net.TCPConn).SyscallConn()
		if err != nil {
			return
		}
		got := 0
		buf := make([]byte, 64<<10)
		for got < size {
			var n64 int64
			var serr error
			if err := raw.Read(func(fd uintptr) bool {
				n64, serr = unix.Splice(int(fd), nil, p[1], nil, min(size-got, 64<<10), unix.SPLICE_F_NONBLOCK)
				return !errors.Is(serr, unix.EAGAIN)
			}); err != nil || serr != nil || n64 == 0 {
				return
			}
			n := int(n64)
			for drained := 0; drained < n; {
				m, err := unix.Read(p[0], buf[:n-drained])
				if err != nil {
					return
				}
				drained += m
			}
			got += n
		}
		if _, err := c.Write([]byte{1}); err != nil {
			return
		}
		waitEOF(c)
	})

	c, err := net.DialTimeout("tcp", ln.Addr().String(), ioTimeout)
	require.NoError(tb, err)
	require.NoError(tb, c.SetDeadline(time.Now().Add(ioTimeout)))
	_, err = c.Write(payload(size))
	require.NoError(tb, err)
	_, err = io.ReadFull(c, make([]byte, 1))
	require.NoError(tb, err, "splice server did not acknowledge the data")
	rec.ExpectPair(network.TCP, addrPort(c.LocalAddr()), addrPort(c.RemoteAddr()), tcpBytes(size, 1), tcpBytes(1, size))
	c.Close()
}

// tcpZerocopySend: the client sends with MSG_ZEROCOPY
func tcpZerocopySend(tb testing.TB, rec *Recorder, ip string, size int) {
	requireLoopback(tb, ip)
	ln := tcpServer(tb, ip, func(c net.Conn) {
		if _, err := io.ReadFull(c, make([]byte, size)); err != nil {
			return
		}
		if _, err := c.Write([]byte{1}); err != nil {
			return
		}
		waitEOF(c)
	})

	c, err := net.DialTimeout("tcp", ln.Addr().String(), ioTimeout)
	require.NoError(tb, err)
	require.NoError(tb, c.SetDeadline(time.Now().Add(ioTimeout)))
	raw, err := c.(*net.TCPConn).SyscallConn()
	require.NoError(tb, err)
	var serr error
	require.NoError(tb, raw.Control(func(fd uintptr) { serr = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_ZEROCOPY, 1) }))
	require.NoError(tb, serr)
	data := payload(size)
	sent := 0
	require.NoError(tb, raw.Write(func(fd uintptr) bool {
		var n int
		n, serr = unix.SendmsgN(int(fd), data[sent:], nil, nil, unix.MSG_ZEROCOPY)
		if n > 0 {
			sent += n
		}
		if errors.Is(serr, unix.EAGAIN) || errors.Is(serr, unix.ENOBUFS) {
			serr = nil
			return false
		}
		return serr != nil || sent >= size
	}))
	require.NoError(tb, serr)
	_, err = io.ReadFull(c, make([]byte, 1))
	require.NoError(tb, err, "zerocopy server did not acknowledge the data")
	rec.ExpectPair(network.TCP, addrPort(c.LocalAddr()), addrPort(c.RemoteAddr()), tcpBytes(size, 1), tcpBytes(1, size))
	c.Close()
}

// tcpPeek: the server peeks at the request before reading it
func tcpPeek(tb testing.TB, rec *Recorder, ip string, size int) {
	requireLoopback(tb, ip)
	ln := tcpServer(tb, ip, func(c net.Conn) {
		raw, err := c.(*net.TCPConn).SyscallConn()
		if err != nil {
			return
		}
		peek := make([]byte, size)
		peeked := 0
		_ = raw.Read(func(fd uintptr) bool {
			n, _, err := unix.Recvfrom(int(fd), peek, unix.MSG_PEEK)
			if n > 0 {
				peeked = n
			}
			return !errors.Is(err, unix.EAGAIN) && (err != nil || peeked >= size)
		})
		if _, err := io.ReadFull(c, make([]byte, size)); err != nil {
			return
		}
		if _, err := c.Write([]byte{1}); err != nil {
			return
		}
		waitEOF(c)
	})

	c, err := net.DialTimeout("tcp", ln.Addr().String(), ioTimeout)
	require.NoError(tb, err)
	require.NoError(tb, c.SetDeadline(time.Now().Add(ioTimeout)))
	_, err = c.Write(payload(size))
	require.NoError(tb, err)
	_, err = io.ReadFull(c, make([]byte, 1))
	require.NoError(tb, err)
	rec.ExpectPair(network.TCP, addrPort(c.LocalAddr()), addrPort(c.RemoteAddr()), tcpBytes(size, 1), tcpBytes(1, size))
	c.Close()
}

// tcpHTTPLocal makes one HTTP/1.1 request and response between a client and a server on this host,
// both closing before the tracers are read, so that the second end to close relies on the first one
// leaving the shared protocol classification entry in place
func tcpHTTPLocal(tb testing.TB, rec *Recorder, ip string) {
	requireLoopback(tb, ip)
	req := []byte("GET /parity HTTP/1.1\r\nHost: parity\r\nUser-Agent: parity\r\n\r\n")
	resp := []byte("HTTP/1.1 200 OK\r\nContent-Length: 2\r\nContent-Type: text/plain\r\n\r\nok")
	serverClosed := make(chan struct{})
	ln := tcpServer(tb, ip, func(c net.Conn) {
		defer close(serverClosed)
		defer c.Close()
		if _, err := io.ReadFull(c, make([]byte, len(req))); err != nil {
			return
		}
		if _, err := c.Write(resp); err != nil {
			return
		}
		waitEOF(c)
	})

	c, err := net.DialTimeout("tcp", ln.Addr().String(), ioTimeout)
	require.NoError(tb, err)
	require.NoError(tb, c.SetDeadline(time.Now().Add(ioTimeout)))
	_, err = c.Write(req)
	require.NoError(tb, err)
	_, err = io.ReadFull(c, make([]byte, len(resp)))
	require.NoError(tb, err)
	rec.ExpectPair(network.TCP, addrPort(c.LocalAddr()), addrPort(c.RemoteAddr()), tcpBytes(len(req), len(resp)), tcpBytes(len(resp), len(req)))
	c.Close()
	// wait for the server's close too, so neither end is read before both have closed
	select {
	case <-serverClosed:
	case <-time.After(ioTimeout):
		tb.Fatal("server did not close")
	}
}

// tcpOneWay sends size bytes from the client to the server, which acknowledges with one byte
func tcpOneWay(tb testing.TB, rec *Recorder, ip string, size int) {
	requireLoopback(tb, ip)
	ln := tcpServer(tb, ip, func(c net.Conn) {
		_ = c.SetDeadline(time.Now().Add(5 * time.Minute))
		if n, err := io.CopyN(io.Discard, c, int64(size)); err != nil || n != int64(size) {
			return
		}
		if _, err := c.Write([]byte{1}); err != nil {
			return
		}
		waitEOF(c)
	})

	c, err := net.DialTimeout("tcp", ln.Addr().String(), ioTimeout)
	require.NoError(tb, err)
	require.NoError(tb, c.SetDeadline(time.Now().Add(5*time.Minute)))
	chunk := payload(1 << 20)
	for left := size; left > 0; {
		n, err := c.Write(chunk[:min(left, len(chunk))])
		require.NoError(tb, err)
		left -= n
	}
	_, err = io.ReadFull(c, make([]byte, 1))
	require.NoError(tb, err)
	rec.ExpectPair(network.TCP, addrPort(c.LocalAddr()), addrPort(c.RemoteAddr()), tcpBytes(size, 1), tcpBytes(1, size))
	c.Close()
}

// tcpPreforkServer: the server accepts in this process and hands the connection to a child process,
// which reads size bytes and replies with one, while this process closes its copy right away, like a
// pre-fork server (postgres, sshd, netserver). The syscall probes report the server side's bytes under
// the child; socket counters under this process, or under the child with tcp_socket_counters_pid: closer.
func tcpPreforkServer(tb testing.TB, rec *Recorder, ip string, size int) {
	requireLoopback(tb, ip)
	ln, err := net.Listen("tcp", net.JoinHostPort(ip, "0"))
	require.NoError(tb, err)
	defer ln.Close()
	handed := make(chan error, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			handed <- err
			return
		}
		f, err := c.(*net.TCPConn).File()
		c.Close()
		if err != nil {
			handed <- err
			return
		}
		cmd := exec.Command("sh", "-c", "head -c \"$0\" <&3 >/dev/null && printf x >&3", strconv.Itoa(size))
		cmd.ExtraFiles = []*os.File{f}
		err = cmd.Start()
		f.Close()
		if err == nil {
			err = cmd.Wait()
		}
		handed <- err
	}()

	c, err := net.DialTimeout("tcp", ln.Addr().String(), ioTimeout)
	require.NoError(tb, err)
	require.NoError(tb, c.SetDeadline(time.Now().Add(ioTimeout)))
	_, err = c.Write(payload(size))
	require.NoError(tb, err)
	_, err = io.ReadFull(c, make([]byte, 1))
	require.NoError(tb, err)
	require.NoError(tb, <-handed)
	rec.ExpectPair(network.TCP, addrPort(c.LocalAddr()), addrPort(c.RemoteAddr()), tcpBytes(size, 1), tcpBytes(1, size))
	c.Close()
}

// tcpOtherPidSend: a child process writes size bytes on the client's socket, which it inherited.
// The syscall probes attribute those bytes to the child's pid; socket counters attribute every byte
// of the connection to the pid that connected it.
func tcpOtherPidSend(tb testing.TB, rec *Recorder, ip string, size int) {
	requireLoopback(tb, ip)
	ln := tcpServer(tb, ip, func(c net.Conn) {
		if _, err := io.ReadFull(c, make([]byte, size)); err != nil {
			return
		}
		if _, err := c.Write([]byte{1}); err != nil {
			return
		}
		waitEOF(c)
	})

	c, err := net.DialTimeout("tcp", ln.Addr().String(), ioTimeout)
	require.NoError(tb, err)
	require.NoError(tb, c.SetDeadline(time.Now().Add(ioTimeout)))
	f, err := c.(*net.TCPConn).File()
	require.NoError(tb, err)
	cmd := exec.Command("sh", "-c", "head -c \"$0\" /dev/zero >&3", strconv.Itoa(size))
	cmd.ExtraFiles = []*os.File{f}
	require.NoError(tb, cmd.Run())
	f.Close()
	_, err = io.ReadFull(c, make([]byte, 1))
	require.NoError(tb, err)
	rec.ExpectPair(network.TCP, addrPort(c.LocalAddr()), addrPort(c.RemoteAddr()), tcpBytes(size, 1), tcpBytes(1, size))
	c.Close()
}

// tcpFastOpen: the client's first request goes out in the SYN (TCP Fast Open, without a cookie), in a
// network namespace of its own so that the case can enable it there. The syscall probes count the SYN's
// data through tcp_sendmsg; socket counters must not take it as part of the baseline.
func tcpFastOpen(tb testing.TB, rec *Recorder) {
	requireRoot(tb)
	const req, resp = 1000, 3000
	ns := netlinktestutil.AddNS(tb)
	testutil.RunCommands(tb, []string{
		fmt.Sprintf("ip -n %s link set lo up", ns),
		// client and server enabled, and neither needs a cookie
		fmt.Sprintf("ip netns exec %s sysctl -q -w net.ipv4.tcp_fastopen=%d", ns, 0x1|0x2|0x4|0x200),
	}, false)
	h, err := vnetns.GetFromName(ns)
	require.NoError(tb, err)
	defer h.Close()

	err = netns.WithNS(h, func() error {
		lc := net.ListenConfig{Control: func(_, _ string, rc syscall.RawConn) error {
			var serr error
			if err := rc.Control(func(fd uintptr) { serr = unix.SetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_FASTOPEN, 16) }); err != nil {
				return err
			}
			return serr
		}}
		ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
		require.NoError(tb, err)
		defer ln.Close()
		go func() {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			defer c.Close()
			_ = c.SetDeadline(time.Now().Add(ioTimeout))
			if _, err := io.ReadFull(c, make([]byte, req)); err != nil {
				return
			}
			if _, err := c.Write(payload(resp)); err != nil {
				return
			}
			waitEOF(c)
		}()

		// with TCP_FASTOPEN_CONNECT, connect() returns at once and the first write sends the SYN with its data
		d := net.Dialer{Timeout: ioTimeout, Control: func(_, _ string, rc syscall.RawConn) error {
			var serr error
			if err := rc.Control(func(fd uintptr) { serr = unix.SetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_FASTOPEN_CONNECT, 1) }); err != nil {
				return err
			}
			return serr
		}}
		c, err := d.Dial("tcp", ln.Addr().String())
		require.NoError(tb, err)
		require.NoError(tb, c.SetDeadline(time.Now().Add(ioTimeout)))
		_, err = c.Write(payload(req))
		require.NoError(tb, err)
		_, err = io.ReadFull(c, make([]byte, resp))
		require.NoError(tb, err)

		// the case is only meaningful if the SYN carried the data
		rc, err := c.(*net.TCPConn).SyscallConn()
		require.NoError(tb, err)
		var info *unix.TCPInfo
		var ierr error
		require.NoError(tb, rc.Control(func(fd uintptr) { info, ierr = unix.GetsockoptTCPInfo(int(fd), unix.IPPROTO_TCP, unix.TCP_INFO) }))
		require.NoError(tb, ierr)
		const tcpiOptSynData = 0x20
		require.NotZero(tb, info.Options&tcpiOptSynData, "the SYN didn't carry the request: TCP Fast Open wasn't used")

		rec.ExpectPair(network.TCP, addrPort(c.LocalAddr()), addrPort(c.RemoteAddr()), tcpBytes(req, resp), tcpBytes(resp, req))
		c.Close()
		return nil
	})
	require.NoError(tb, err)
}
