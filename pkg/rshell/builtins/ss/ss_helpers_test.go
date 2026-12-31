// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// White-box unit tests for the shared helper functions in ss.go.
// These run on all platforms and exercise filterEntry, isListening,
// formatAddrPort, netidStr and summary output.

package ss

import (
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

// --- formatAddrPort ---

func TestFormatAddrPortNormal(t *testing.T) {
	assert.Equal(t, "127.0.0.1:22", formatAddrPort("127.0.0.1", "22"))
}

func TestFormatAddrPortZeroPort(t *testing.T) {
	assert.Equal(t, "0.0.0.0:*", formatAddrPort("0.0.0.0", "0"))
}

func TestFormatAddrPortEmptyPort(t *testing.T) {
	assert.Equal(t, "*:*", formatAddrPort("*", ""))
}

func TestFormatAddrPortIPv6(t *testing.T) {
	assert.Equal(t, "::1:443", formatAddrPort("::1", "443"))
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

// --- formatSummary & summaryFromEntries ---

func TestFormatSummaryMatchesIproute2(t *testing.T) {
	got := formatSummary(summaryStats{
		totalSockets: 305,
		tcpTotal:     373,
		tcpEstab:     137,
		tcpClosed:    223,
		tcpOrphans:   0,
		tcpTimeWait:  136,
		tcp4InUse:    135,
		tcp6InUse:    15,
		udp4:         1,
	})
	want := "Total: 305\n" +
		"TCP:   373 (estab 137, closed 223, orphaned 0, timewait 136)\n\n" +
		"Transport Total     IP        IPv6\n" +
		"RAW\t  0         0         0        \n" +
		"UDP\t  1         1         0        \n" +
		"TCP\t  150       135       15       \n" +
		"INET\t  151       136       15       \n" +
		"FRAG\t  0         0         0        \n\n"
	assert.Equal(t, want, got)
}

func TestSummaryFromEntries(t *testing.T) {
	entries := []socketEntry{
		{kind: sockTCP4, state: "ESTAB"},
		{kind: sockTCP4, state: "TIME-WAIT"},
		{kind: sockTCP4, state: "TIME-WAIT"},
		{kind: sockTCP6, state: "TIME-WAIT"},
		{kind: sockTCP4, state: "CLOSE"},
		{kind: sockTCP6, state: "LISTEN"},
		{kind: sockTCP6, state: "CLOSED"},
		{kind: sockUDP4, state: "UNCONN"},
		{kind: sockUDP6, state: "UNCONN"},
		{kind: sockUnix, state: "ESTAB"},
	}
	got := formatSummary(summaryFromEntries(entries))
	want := "Total: 10\n" +
		"TCP:   7 (estab 1, closed 2, orphaned 0, timewait 3)\n\n" +
		"Transport Total     IP        IPv6\n" +
		"RAW\t  -         -         -        \n" +
		"UDP\t  2         1         1        \n" +
		"TCP\t  2         1         1        \n" +
		"INET\t  4         2         2        \n" +
		"FRAG\t  -         -         -        \n\n"
	assert.Equal(t, want, got)
}

func TestSummaryFromEntriesCountsCloseWaitAsEstab(t *testing.T) {
	entries := []socketEntry{
		{kind: sockTCP4, state: "ESTAB"},
		{kind: sockTCP4, state: "CLOSE-WAIT"},
		{kind: sockTCP6, state: "ESTAB"},
		{kind: sockTCP6, state: "CLOSE-WAIT"},
		{kind: sockTCP4, state: "FIN-WAIT-1"},
		{kind: sockTCP6, state: "LISTEN"},
		{kind: sockTCP4, state: "TIME-WAIT"},
		{kind: sockTCP4, state: "CLOSE"},
		{kind: sockTCP6, state: "CLOSED"},
		{kind: sockUnix, state: "CLOSE-WAIT"},
	}
	got := summaryFromEntries(entries)
	assert.Equal(t, int64(10), got.totalSockets)
	assert.Equal(t, int64(9), got.tcpTotal)
	assert.Equal(t, int64(4), got.tcpEstab)
	assert.Equal(t, int64(2), got.tcpClosed)
	assert.Equal(t, int64(3), got.tcp4InUse)
	assert.Equal(t, int64(3), got.tcp6InUse)
	assert.Equal(t, int64(1), got.tcpTimeWait)
	assert.True(t, got.unmeasuredRawFrag)
}
