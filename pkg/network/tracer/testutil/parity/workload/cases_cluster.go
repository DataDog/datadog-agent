// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && test

package workload

// Cases for traffic patterns where the kprobe and fentry tracers diverged on
// real clusters: a dual-stack UDP server answering IPv4 clients (the CoreDNS
// pattern), DNS lookups the way musl's resolver makes them, writes after the
// peer closed (EPIPE), and long-lived TLS.

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"io"
	"math/big"
	"net"
	"net/netip"
	"runtime"
	"syscall"
	"testing"
	"time"

	"github.com/miekg/dns"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/network"
)

// listenDualStackUDP listens on [::]:0 with IPV6_V6ONLY off, so that the
// socket also receives IPv4 datagrams, from v4-mapped addresses
func listenDualStackUDP(tb testing.TB) *net.UDPConn {
	requireLoopback(tb, "::1")
	// Go creates a dual-stack AF_INET6 socket for the "udp" network on a
	// wildcard address when IPv6 is available
	c, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv6unspecified})
	require.NoError(tb, err)
	if !addrPort(c.LocalAddr()).Addr().Is6() {
		c.Close()
		tb.Skip("no dual-stack UDP socket available")
	}
	return c
}

// udpDualStackServer has an IPv4 client exchange n datagrams with a server
// listening on a dual-stack [::] socket, as CoreDNS does. The server's replies
// go through ip6_make_skb with v4-mapped addresses on an unconnected socket,
// and must still be reported on the IPv4 connection.
func udpDualStackServer(tb testing.TB, rec *Recorder, n, size int) {
	srv := listenDualStackUDP(tb)
	defer srv.Close()
	port := addrPort(srv.LocalAddr()).Port()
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

	srvAddr := netipAddrPort("127.0.0.1", port)
	c, err := net.DialUDP("udp4", nil, net.UDPAddrFromAddrPort(srvAddr))
	require.NoError(tb, err)
	defer c.Close()
	require.NoError(tb, c.SetDeadline(time.Now().Add(ioTimeout)))

	msg, buf := payload(size), make([]byte, 65535)
	for range n {
		_, err = c.Write(msg)
		require.NoError(tb, err)
		m, err := c.Read(buf)
		require.NoError(tb, err)
		require.Equal(tb, size, m)
	}
	total := n * size
	rec.ExpectPair(network.UDP, addrPort(c.LocalAddr()), srvAddr,
		udpCounts(total, n, total, n), udpCounts(total, n, total, n))
}

// muslDNS makes n DNS lookups the way musl's resolver does: from an
// unconnected UDP socket bound to the wildcard address of the given family,
// with sendto(2) and recvfrom(2). An IPv6 wildcard with an IPv4 server is how
// musl reaches IPv4 nameservers when any nameserver is IPv6: the socket is
// dual-stack and the server address v4-mapped.
func muslDNS(tb testing.TB, rec *Recorder, wildcard, serverIP string, n int) {
	requireLoopback(tb, serverIP)
	srv, err := net.ListenUDP("udp", net.UDPAddrFromAddrPort(netipAddrPort(serverIP, 0)))
	require.NoError(tb, err)
	defer srv.Close()
	srvAddr := addrPort(srv.LocalAddr())

	go func() {
		buf := make([]byte, 65535)
		for range n {
			_ = srv.SetDeadline(time.Now().Add(ioTimeout))
			m, from, err := srv.ReadFromUDPAddrPort(buf)
			if err != nil {
				return
			}
			resp, err := dnsResponse(buf[:m])
			if err != nil {
				return
			}
			_, _ = srv.WriteToUDPAddrPort(resp, from)
		}
	}()

	var c *net.UDPConn
	if netip.MustParseAddr(wildcard).Is4() {
		c, err = net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero})
	} else if netip.MustParseAddr(serverIP).Is4() {
		c = listenDualStackUDP(tb)
	} else {
		c, err = net.ListenUDP("udp6", &net.UDPAddr{IP: net.IPv6unspecified})
	}
	require.NoError(tb, err)
	defer c.Close()
	require.NoError(tb, c.SetDeadline(time.Now().Add(ioTimeout)))

	sent, recv := 0, 0
	buf := make([]byte, 65535)
	for i := range n {
		q := new(dns.Msg)
		q.SetQuestion("parity.example.", dns.TypeA)
		q.Id = uint16(0x5000 + i)
		query, err := q.Pack()
		require.NoError(tb, err)
		_, err = c.WriteToUDPAddrPort(query, srvAddr)
		require.NoError(tb, err)
		m, _, err := c.ReadFromUDPAddrPort(buf)
		require.NoError(tb, err)
		resp := new(dns.Msg)
		require.NoError(tb, resp.Unpack(buf[:m]))
		require.Equal(tb, q.Id, resp.Id)
		sent += len(query)
		recv += m
	}

	// the socket is bound to the wildcard address, so the tracers report the
	// address the kernel routed from, the loopback address of the server's
	// family
	local := netip.AddrPortFrom(srvAddr.Addr(), addrPort(c.LocalAddr()).Port())
	rec.ExpectPair(network.UDP, local, srvAddr, udpCounts(sent, n, recv, n), udpCounts(recv, n, sent, n))
}

// dnsResponse answers a DNS query with one A record
func dnsResponse(query []byte) ([]byte, error) {
	q := new(dns.Msg)
	if err := q.Unpack(query); err != nil {
		return nil, err
	}
	if len(q.Question) == 0 {
		return nil, errors.New("query has no question")
	}
	r := new(dns.Msg)
	r.SetReply(q)
	r.Answer = append(r.Answer, &dns.A{
		Hdr: dns.RR_Header{Name: q.Question[0].Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 60},
		A:   net.IPv4(192, 0, 2, 1),
	})
	return r.Pack()
}

// tcpEPIPE makes n connections fail with EPIPE: the server closes after
// reading the request, and the client, once it has seen the server's FIN,
// writes again. The server's orphaned socket answers that data with an RST,
// which reaches the client in CLOSE_WAIT, where the kernel reports it as EPIPE
// rather than ECONNRESET. The tracers don't attach EPIPE to the connection,
// but count it in their unsupported-failure telemetry, from tcp_done.
func tcpEPIPE(tb testing.TB, rec *Recorder, ip string, n int) {
	requireLoopback(tb, ip)
	const req = 512
	ln := tcpServer(tb, ip, func(c net.Conn) {
		_, _ = io.ReadFull(c, make([]byte, req))
	})

	for range n {
		c, err := net.DialTimeout("tcp", ln.Addr().String(), ioTimeout)
		require.NoError(tb, err)
		require.NoError(tb, c.SetDeadline(time.Now().Add(ioTimeout)))
		local, remote := addrPort(c.LocalAddr()), addrPort(c.RemoteAddr())

		_, err = c.Write(payload(req))
		require.NoError(tb, err)
		// wait for the server's FIN
		got, err := c.Read(make([]byte, 1))
		require.Zero(tb, got)
		require.ErrorIs(tb, err, io.EOF)

		// the first write after the FIN succeeds and draws the RST; a later
		// one fails with the error the RST left. How many writes that takes
		// depends on when the RST is processed, so write until then (or until
		// the connection's deadline)
		var werr error
		for werr == nil {
			if _, werr = c.Write(payload(64)); werr == nil {
				runtime.Gosched()
			}
		}
		require.ErrorIs(tb, werr, syscall.EPIPE)
		c.Close()

		// which writes succeeded isn't known, so no counters are expected
		rec.ExpectPair(network.TCP, local, remote, nil, nil)
	}
	rec.ExpectFailureTelemetry(int32(syscall.EPIPE), uint64(n))
}

// tlsLongLived does rounds of size-byte request/response exchanges over TLS on
// one connection, and leaves it open so it's compared as active. Both sides
// must be reported with TLS tags, so that a classifier broken in both tracers
// doesn't pass as parity.
func tlsLongLived(tb testing.TB, rec *Recorder, ip string, rounds, size int) {
	requireLoopback(tb, ip)
	cert, pool := selfSignedCert(tb, ip)
	inner, err := net.Listen("tcp", net.JoinHostPort(ip, "0"))
	require.NoError(tb, err)
	ln := tls.NewListener(inner, &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12})
	tb.Cleanup(func() { ln.Close() })
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		rec.Defer(func() { c.Close() })
		buf := make([]byte, size)
		for {
			if _, err := io.ReadFull(c, buf); err != nil {
				return
			}
			if _, err := c.Write(buf); err != nil {
				return
			}
		}
	}()

	d := &net.Dialer{Timeout: ioTimeout}
	c, err := tls.DialWithDialer(d, "tcp", ln.Addr().String(), &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12})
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

	// TLS record overhead makes the byte counts unknown here; the tracers are
	// compared with each other on them
	client, server := addrPort(c.LocalAddr()), addrPort(c.RemoteAddr())
	rec.Expect(Expectation{Type: network.TCP, Local: client, Remote: server, Open: true, Check: requireTLSTags})
	rec.Expect(Expectation{Type: network.TCP, Local: server, Remote: client, Open: true, Check: requireTLSTags})
}

func requireTLSTags(c *network.ConnectionStats) error {
	if !c.TLSTags.HasHandshakeTags() {
		return errors.New("no TLS handshake tags")
	}
	return nil
}

// selfSignedCert returns a certificate for ip, and a pool that trusts it
func selfSignedCert(tb testing.TB, ip string) (tls.Certificate, *x509.CertPool) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(tb, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "parity-workload"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP(ip)},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(tb, err)
	parsed, err := x509.ParseCertificate(der)
	require.NoError(tb, err)
	pool := x509.NewCertPool()
	pool.AddCert(parsed)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: parsed}, pool
}
