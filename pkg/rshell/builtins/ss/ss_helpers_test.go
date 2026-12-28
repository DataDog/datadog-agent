// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// White-box unit tests for the shared helper functions in ss.go.
// These run on all platforms and exercise filterEntry, isListening,
// formatEndpoint, showNetid, netidStr, and printTable output.

package ss

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

// --- isListening ---

func TestIsListeningLISTEN(t *testing.T) {
	assert.True(t, isListening(socketEntry{state: "LISTEN"}))
}

func TestIsListeningUNCONN(t *testing.T) {
	// UDP bound-but-unconnected sockets are treated as "listening".
	assert.True(t, isListening(socketEntry{state: "UNCONN"}))
}

func TestIsListeningESTAB(t *testing.T) {
	assert.False(t, isListening(socketEntry{state: "ESTAB"}))
}

func TestIsListeningCLOSE(t *testing.T) {
	assert.False(t, isListening(socketEntry{state: "CLOSE"}))
}

func TestIsListeningTimeWait(t *testing.T) {
	assert.False(t, isListening(socketEntry{state: "TIME-WAIT"}))
}

// --- formatEndpoint ---

func TestFormatEndpointIPv4Normal(t *testing.T) {
	addr, port := formatEndpoint(sockTCP4, "127.0.0.1", "22", 0, false)
	assert.Equal(t, "127.0.0.1:", addr)
	assert.Equal(t, "22", port)
}

func TestFormatEndpointIPv4ZeroPort(t *testing.T) {
	addr, port := formatEndpoint(sockTCP4, "0.0.0.0", "0", 0, true)
	assert.Equal(t, "0.0.0.0:", addr)
	assert.Equal(t, "*", port)
}

func TestFormatEndpointIPv6Wildcard(t *testing.T) {
	addr, port := formatEndpoint(sockTCP6, "::", "10256", 0, false)
	assert.Equal(t, "*:", addr)
	assert.Equal(t, "10256", port)

	peerAddr, peerPort := formatEndpoint(sockTCP6, "::", "0", 0, true)
	assert.Equal(t, "*:", peerAddr)
	assert.Equal(t, "*", peerPort)
}

func TestFormatEndpointIPv6Bracketed(t *testing.T) {
	addr, port := formatEndpoint(sockTCP6, "::1", "443", 0, false)
	assert.Equal(t, "[::1]:", addr)
	assert.Equal(t, "443", port)
}

func TestFormatEndpointUnix(t *testing.T) {
	addr, port := formatEndpoint(sockUnix, "/test.sock", "", 125, false)
	assert.Equal(t, "/test.sock ", addr)
	assert.Equal(t, "125", port)

	unnamedAddr, unnamedPort := formatEndpoint(sockUnix, "", "", 126, false)
	assert.Equal(t, "* ", unnamedAddr)
	assert.Equal(t, "126", unnamedPort)

	peerAddr, peerPort := formatEndpoint(sockUnix, "*", "", 125, true)
	assert.Equal(t, "* ", peerAddr)
	assert.Equal(t, "0", peerPort)
}

// --- showNetid ---

func TestShowNetid(t *testing.T) {
	assert.False(t, showNetid(options{showTCP: true}))
	assert.False(t, showNetid(options{showUDP: true}))
	assert.True(t, showNetid(options{showUnix: true}))
	assert.True(t, showNetid(options{showTCP: true, showUDP: true}))
	assert.True(t, showNetid(options{showTCP: true, showUDP: true, showUnix: true}))
}

// --- netidStr ---

func TestNetidStrTCP4(t *testing.T) {
	assert.Equal(t, "tcp", netidStr(socketEntry{kind: sockTCP4}))
}

func TestNetidStrTCP6(t *testing.T) {
	assert.Equal(t, "tcp", netidStr(socketEntry{kind: sockTCP6}))
}

func TestNetidStrUDP4(t *testing.T) {
	assert.Equal(t, "udp", netidStr(socketEntry{kind: sockUDP4}))
}

func TestNetidStrUDP6(t *testing.T) {
	assert.Equal(t, "udp", netidStr(socketEntry{kind: sockUDP6}))
}

func TestNetidStrUnix(t *testing.T) {
	assert.Equal(t, "u_str", netidStr(socketEntry{kind: sockUnix}))
}

// --- filterEntry: protocol filter ---

func TestFilterEntryShowOnlyTCP(t *testing.T) {
	opts := options{showTCP: true, showUDP: false, showUnix: false, showAll: true}
	assert.True(t, filterEntry(opts, socketEntry{kind: sockTCP4, state: "ESTAB"}))
	assert.True(t, filterEntry(opts, socketEntry{kind: sockTCP6, state: "ESTAB"}))
	assert.False(t, filterEntry(opts, socketEntry{kind: sockUDP4, state: "ESTAB"}))
	assert.False(t, filterEntry(opts, socketEntry{kind: sockUnix, state: "ESTAB"}))
}

func TestFilterEntryShowOnlyUDP(t *testing.T) {
	opts := options{showTCP: false, showUDP: true, showUnix: false, showAll: true}
	assert.False(t, filterEntry(opts, socketEntry{kind: sockTCP4, state: "ESTAB"}))
	assert.True(t, filterEntry(opts, socketEntry{kind: sockUDP4, state: "ESTAB"}))
	assert.True(t, filterEntry(opts, socketEntry{kind: sockUDP6, state: "ESTAB"}))
	assert.False(t, filterEntry(opts, socketEntry{kind: sockUnix, state: "ESTAB"}))
}

func TestFilterEntryShowOnlyUnix(t *testing.T) {
	opts := options{showTCP: false, showUDP: false, showUnix: true, showAll: true}
	assert.False(t, filterEntry(opts, socketEntry{kind: sockTCP4, state: "ESTAB"}))
	assert.False(t, filterEntry(opts, socketEntry{kind: sockUDP4, state: "ESTAB"}))
	assert.True(t, filterEntry(opts, socketEntry{kind: sockUnix, state: "ESTAB"}))
}

// --- filterEntry: IP version filter ---

func TestFilterEntryIPv4OnlyDropsTCP6(t *testing.T) {
	opts := options{showTCP: true, showAll: true, ipv4Only: true}
	assert.True(t, filterEntry(opts, socketEntry{kind: sockTCP4, state: "ESTAB"}))
	assert.False(t, filterEntry(opts, socketEntry{kind: sockTCP6, state: "ESTAB"}))
}

func TestFilterEntryIPv4OnlyDropsUDP6(t *testing.T) {
	opts := options{showUDP: true, showAll: true, ipv4Only: true}
	assert.True(t, filterEntry(opts, socketEntry{kind: sockUDP4, state: "ESTAB"}))
	assert.False(t, filterEntry(opts, socketEntry{kind: sockUDP6, state: "ESTAB"}))
}

func TestFilterEntryIPv4OnlyDoesNotDropUnix(t *testing.T) {
	opts := options{showUnix: true, showAll: true, ipv4Only: true}
	assert.True(t, filterEntry(opts, socketEntry{kind: sockUnix, state: "ESTAB"}))
}

func TestFilterEntryIPv6OnlyDropsTCP4(t *testing.T) {
	opts := options{showTCP: true, showAll: true, ipv6Only: true}
	assert.False(t, filterEntry(opts, socketEntry{kind: sockTCP4, state: "ESTAB"}))
	assert.True(t, filterEntry(opts, socketEntry{kind: sockTCP6, state: "ESTAB"}))
}

func TestFilterEntryIPv6OnlyDoesNotDropUnix(t *testing.T) {
	opts := options{showUnix: true, showAll: true, ipv6Only: true}
	assert.True(t, filterEntry(opts, socketEntry{kind: sockUnix, state: "ESTAB"}))
}

// --- filterEntry: listening / non-listening ---

func TestFilterEntryDefaultNonListeningOnly(t *testing.T) {
	// Default (no showAll, no listenOnly) shows non-listening only.
	opts := options{showTCP: true}
	assert.True(t, filterEntry(opts, socketEntry{kind: sockTCP4, state: "ESTAB"}))
	assert.False(t, filterEntry(opts, socketEntry{kind: sockTCP4, state: "LISTEN"}))
	assert.False(t, filterEntry(opts, socketEntry{kind: sockUDP4, state: "UNCONN"}))
}

func TestFilterEntryListenOnly(t *testing.T) {
	opts := options{showTCP: true, showUDP: true, listenOnly: true}
	assert.False(t, filterEntry(opts, socketEntry{kind: sockTCP4, state: "ESTAB"}))
	assert.True(t, filterEntry(opts, socketEntry{kind: sockTCP4, state: "LISTEN"}))
	assert.True(t, filterEntry(opts, socketEntry{kind: sockUDP4, state: "UNCONN"}))
}

func TestFilterEntryShowAll(t *testing.T) {
	opts := options{showTCP: true, showUDP: true, showAll: true}
	assert.True(t, filterEntry(opts, socketEntry{kind: sockTCP4, state: "ESTAB"}))
	assert.True(t, filterEntry(opts, socketEntry{kind: sockTCP4, state: "LISTEN"}))
	assert.True(t, filterEntry(opts, socketEntry{kind: sockUDP4, state: "UNCONN"}))
}

func TestFilterEntryShowAllVsListenOnly(t *testing.T) {
	// showAll and listenOnly are mutually exclusive in practice but we verify
	// showAll takes precedence (it is checked first in filterEntry).
	opts := options{showTCP: true, showAll: true, listenOnly: true}
	assert.True(t, filterEntry(opts, socketEntry{kind: sockTCP4, state: "ESTAB"}),
		"showAll should override listenOnly")
}

// --- printTable ---

func renderTable(opts options, entries []socketEntry) string {
	var sb strings.Builder
	writeTable(func(s string) { sb.WriteString(s) }, opts, entries)
	return sb.String()
}

func TestPrintTableTCPListeningMatchesIproute2(t *testing.T) {
	entries := []socketEntry{
		{kind: sockTCP4, state: "LISTEN", recvQ: 0, sendQ: 4096, localAddr: "127.0.0.1", localPort: "2381", peerAddr: "0.0.0.0", peerPort: "0"},
		{kind: sockTCP4, state: "LISTEN", recvQ: 0, sendQ: 4096, localAddr: "127.0.0.1", localPort: "10257", peerAddr: "0.0.0.0", peerPort: "0"},
		{kind: sockTCP4, state: "LISTEN", recvQ: 0, sendQ: 4096, localAddr: "127.0.0.11", localPort: "42505", peerAddr: "0.0.0.0", peerPort: "0"},
		{kind: sockTCP6, state: "LISTEN", recvQ: 0, sendQ: 4096, localAddr: "::", localPort: "10256", peerAddr: "::", peerPort: "0"},
		{kind: sockTCP6, state: "LISTEN", recvQ: 0, sendQ: 4096, localAddr: "::1", localPort: "443", peerAddr: "::", peerPort: "0"},
	}
	got := renderTable(options{showTCP: true, listenOnly: true, numericAddrs: true}, entries)
	want := "" +
		"State  Recv-Q Send-Q Local Address:Port  Peer Address:Port\n" +
		"LISTEN 0      4096       127.0.0.1:2381       0.0.0.0:*\n" +
		"LISTEN 0      4096       127.0.0.1:10257      0.0.0.0:*\n" +
		"LISTEN 0      4096      127.0.0.11:42505      0.0.0.0:*\n" +
		"LISTEN 0      4096               *:10256            *:*\n" +
		"LISTEN 0      4096           [::1]:443              *:*\n"
	assert.Equal(t, want, got)
}

func TestPrintTableMultiProtocolIncludesNetid(t *testing.T) {
	entries := []socketEntry{
		{kind: sockTCP4, state: "LISTEN", localAddr: "127.0.0.1", localPort: "80", peerAddr: "0.0.0.0", peerPort: "0"},
		{kind: sockUDP4, state: "UNCONN", localAddr: "127.0.0.1", localPort: "53", peerAddr: "0.0.0.0", peerPort: "0"},
		{kind: sockUnix, state: "LISTEN", localAddr: "/test.sock", peerAddr: "*", inode: 125},
	}
	got := renderTable(options{showTCP: true, showUDP: true, showUnix: true, showAll: true}, entries)
	want := "" +
		"Netid State  Recv-Q Send-Q Local Address:Port Peer Address:Port\n" +
		"tcp   LISTEN 0      0          127.0.0.1:80        0.0.0.0:*\n" +
		"udp   UNCONN 0      0          127.0.0.1:53        0.0.0.0:*\n" +
		"u_str LISTEN 0      0         /test.sock 125             * 0\n"
	assert.Equal(t, want, got)
}

func TestPrintTableNoHeaderAndEmpty(t *testing.T) {
	entries := []socketEntry{
		{kind: sockTCP4, state: "LISTEN", localAddr: "127.0.0.1", localPort: "80", peerAddr: "0.0.0.0", peerPort: "0"},
		{kind: sockTCP4, state: "TIME-WAIT", localAddr: "127.0.0.1", localPort: "54321", peerAddr: "127.0.0.1", peerPort: "80"},
	}
	got := renderTable(options{showTCP: true, showAll: true, noHeader: true}, entries)
	want := "" +
		"LISTEN    0 0 127.0.0.1:80      0.0.0.0:*\n" +
		"TIME-WAIT 0 0 127.0.0.1:54321 127.0.0.1:80\n"
	assert.Equal(t, want, got)

	assert.Equal(t, "", renderTable(options{showTCP: true, listenOnly: true, noHeader: true}, nil))
	assert.Equal(t, "State Recv-Q Send-Q Local Address:Port Peer Address:Port\n",
		renderTable(options{showTCP: true, listenOnly: true}, nil))
}

func TestPrintTableExtendedAndOptions(t *testing.T) {
	entries := []socketEntry{
		{kind: sockTCP4, state: "LISTEN", localAddr: "127.0.0.1", localPort: "80", peerAddr: "0.0.0.0", peerPort: "0", uid: 1000, inode: 123, hasExtended: true},
		{kind: sockTCP4, state: "ESTAB", localAddr: "127.0.0.1", localPort: "54321", peerAddr: "127.0.0.1", peerPort: "80", uid: 0, inode: 124, hasExtended: true, timer: "keepalive,10sec,0"},
	}
	got := renderTable(options{showTCP: true, showAll: true, extended: true, showOptions: true}, entries)
	want := "" +
		"State  Recv-Q Send-Q Local Address:Port  Peer Address:Port\n" +
		"LISTEN 0      0          127.0.0.1:80         0.0.0.0:*    uid:1000 inode:123\n" +
		"ESTAB  0      0          127.0.0.1:54321    127.0.0.1:80   uid:0 inode:124 timer:(keepalive,10sec,0)\n"
	assert.Equal(t, want, got)
}
