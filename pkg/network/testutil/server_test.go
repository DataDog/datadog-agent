// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux

package testutil

import (
	"bufio"
	"encoding/binary"
	"net"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestStartServerTCPProbeLeavesNoSocket checks that the readiness probe of
// StartServerTCP doesn't leave a socket behind, such as a TIME_WAIT end that
// would take a later connection with the same 4-tuple for an old duplicate.
func TestStartServerTCPProbeLeavesNoSocket(t *testing.T) {
	srv := StartServerTCP(t, net.ParseIP("127.0.0.1"), 0)
	t.Cleanup(func() { _ = srv.Close() })
	port := srv.(net.Listener).Addr().(*net.TCPAddr).Port

	// the probe is the only connection made to srv, so only the listener may
	// use its address once the end of the probe is processed. A TIME_WAIT end
	// would stay for a minute
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Empty(c, tcpSocketsOn(c, net.ParseIP("127.0.0.1"), port))
	}, 2*time.Second, 10*time.Millisecond, "the readiness probe left a socket behind")
}

// tcpSocketsOn returns the /proc/net/tcp entries of the sockets, other than
// listeners, that have ip:port as their local or remote address.
func tcpSocketsOn(t require.TestingT, ip net.IP, port int) []string {
	const listenState = "0A"

	f, err := os.Open("/proc/net/tcp")
	require.NoError(t, err)
	defer f.Close()

	var entries []string
	scanner := bufio.NewScanner(f)
	scanner.Scan() // header
	for scanner.Scan() {
		// sl local_address rem_address st ..., with addresses as hex IP:port
		fields := strings.Fields(scanner.Text())
		require.GreaterOrEqual(t, len(fields), 4, "unexpected /proc/net/tcp entry %q", scanner.Text())
		if fields[3] == listenState {
			continue
		}
		for _, addr := range fields[1:3] {
			if procNetTCPAddrIs(t, addr, ip, port) {
				entries = append(entries, scanner.Text())
				break
			}
		}
	}
	require.NoError(t, scanner.Err())
	return entries
}

// procNetTCPAddrIs reports whether addr, an IPv4 address from /proc/net/tcp
// (the address as a hex u32 in host byte order, a colon, and the hex port), is
// ip:port.
func procNetTCPAddrIs(t require.TestingT, addr string, ip net.IP, port int) bool {
	hexIP, hexPort, ok := strings.Cut(addr, ":")
	require.True(t, ok, "unexpected /proc/net/tcp address %q", addr)
	p, err := strconv.ParseUint(hexPort, 16, 16)
	require.NoError(t, err)
	a, err := strconv.ParseUint(hexIP, 16, 32)
	require.NoError(t, err)
	b := make([]byte, 4)
	binary.NativeEndian.PutUint32(b, uint32(a))
	return int(p) == port && net.IP(b).Equal(ip)
}
