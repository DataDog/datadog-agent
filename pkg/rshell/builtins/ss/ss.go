// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package ss implements the ss builtin command.
//
// ss — socket statistics
//
// Usage: ss [OPTION]...
//
// Display information about network sockets. Reads kernel socket state
// directly without executing any external binary. On Linux the data comes
// from /proc/net/tcp, /proc/net/tcp6, /proc/net/udp, /proc/net/udp6, and
// /proc/net/unix via os.Open directly (AllowedPaths sandbox is not used;
// the paths are derived from ProcPath, a hardcoded kernel pseudo-filesystem
// root that is never derived from user input). On macOS kernel data is read
// via syscall.SysctlRaw (no
// unsafe at the call site). On Windows a narrow unsafe exception is used
// to call GetExtendedTcpTable via iphlpapi.dll.
//
// Accepted flags:
//
//	-t, --tcp
//	    Display only TCP sockets.
//
//	-u, --udp
//	    Display only UDP sockets.
//
//	-x, --unix
//	    Display only Unix domain sockets.
//
//	-l, --listening
//	    Display only listening (bound) sockets. By default only
//	    non-listening sockets are shown; -l reverses that.
//
//	-a, --all
//	    Display all sockets regardless of state (listening and
//	    non-listening). Overrides the default non-listening-only filter.
//
//	-n, --numeric
//	    Do not resolve service names or hostnames; display numeric
//	    addresses and port numbers.
//
//	-4, --ipv4
//	    Display only IPv4 sockets (TCP and UDP). Has no effect on Unix
//	    domain sockets.
//
//	-6, --ipv6
//	    Display only IPv6 sockets (TCP and UDP). Has no effect on Unix
//	    domain sockets.
//
//	-s, --summary
//	    Print a one-page summary of socket statistics and exit. No
//	    per-socket rows are printed.
//
//	-H, --no-header
//	    Suppress the column header line.
//
//	-o, --options
//	    Show per-socket timer information as a timer:(...) suffix when
//	    populated by the platform collector. Currently none of the Linux,
//	    macOS, or Windows collectors populate timer data, so -o is accepted
//	    for compatibility and emits no extra output.
//
//	-e, --extended
//	    Show extended socket information: UID and inode number per socket.
//
//	-h, --help
//	    Print usage to stdout and exit 0.
//
// Rejected flags: -F/--filter (GTFOBins file read), -p/--processes (PID
// disclosure), -K/--kill (writes to kernel), -E/--events (infinite stream),
// -N/--net (namespace switching), -b/--bpf, -r/--resolve (DNS),
// -m/--memory, -Z/-z (SELinux), -d/-w/-S/-0 (niche protocols).
//
// Default filter behaviour:
//
//	No -t/-u/-x specified    → show all socket types (TCP + UDP + Unix)
//	No -a, no -l             → show non-listening sockets only
//	-l                       → show listening sockets only
//	-a                       → show all sockets (listening + non-listening)
//	-4 / -6                  → restrict TCP/UDP to the specified IP version
//
// Exit codes:
//
//	0  Success (even if no sockets match the filter).
//	1  An error occurred (unreadable proc file, invalid argument, etc.).
//
// Memory safety:
//
//	Linux: /proc/net/ files are finite. Input is read line-by-line via
//	bufio.Scanner with a MaxLineBytes cap. ctx.Err() is checked at the
//	top of every scan loop.
//
//	macOS: sysctl returns a bounded []byte. Every offset dereference is
//	bounds-checked against len(data) before reading.
//
//	Windows: the DLL grow-loop is capped at winnet.MaxBufSize (5 MiB).
//	unsafe.Pointer is used only to pass &buf[0] to the DLL call; the
//	returned data is parsed entirely with encoding/binary.LittleEndian.
package ss

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/DataDog/datadog-agent/pkg/rshell/builtins"
)

// Cmd is the ss builtin command descriptor.
var Cmd = builtins.Command{
	Name:        "ss",
	Description: "display available socket statistics",
	MakeFlags:   registerFlags,
}

// MaxLineBytes is the per-line buffer cap for the Linux /proc/net/ scanner.
const MaxLineBytes = 1 << 20 // 1 MiB

// socketType identifies the protocol family of a socket entry.
type socketType int

const (
	sockTCP4 socketType = iota
	sockTCP6
	sockUDP4
	sockUDP6
	sockUnix
)

// socketEntry holds the parsed fields common to all socket types.
type socketEntry struct {
	kind      socketType
	state     string
	recvQ     uint64
	sendQ     uint64
	localAddr string
	localPort string
	peerAddr  string
	peerPort  string
	// Extended fields — uid and inode are only populated by the Linux
	// collector (read from /proc/net columns); hasExtended is true only
	// when those fields carry real values so that non-Linux platforms do
	// not emit misleading uid:0 inode:0 output when -e is requested.
	uid         uint32
	inode       uint64
	hasExtended bool
	// Timer info rendered as timer:(...) when -o is set. Only emitted when
	// non-empty; currently none of the Linux, macOS, or Windows collectors
	// populate this field.
	timer string
}

// options holds the resolved flag values after pflag parsing.
type options struct {
	showTCP    bool
	showUDP    bool
	showUnix   bool
	showAll    bool // -a: listening + non-listening
	listenOnly bool // -l: listening only
	// numericAddrs is accepted for compatibility (-n/--numeric) but has no
	// runtime effect: this implementation never performs DNS or service-name
	// lookups, so output is always in numeric form.
	numericAddrs bool // -n
	ipv4Only     bool // -4
	ipv6Only     bool // -6
	summary      bool // -s
	noHeader     bool // -H
	showOptions  bool // -o: emit timer:(...) when populated (currently unused by platform collectors)
	extended     bool // -e
}

// registerFlags registers all ss flags on the framework-provided FlagSet and
// returns the bound handler. The framework parses args and passes positional
// arguments (none expected for ss) to the handler.
func registerFlags(fs *builtins.FlagSet) builtins.HandlerFunc {
	help := fs.BoolP("help", "h", false, "print usage and exit")
	tcp := fs.BoolP("tcp", "t", false, "display only TCP sockets")
	udp := fs.BoolP("udp", "u", false, "display only UDP sockets")
	unix := fs.BoolP("unix", "x", false, "display only Unix domain sockets")
	listening := fs.BoolP("listening", "l", false, "display only listening sockets")
	all := fs.BoolP("all", "a", false, "display all sockets (listening and non-listening)")
	numeric := fs.BoolP("numeric", "n", false, "do not resolve service names")
	ipv4 := fs.BoolP("ipv4", "4", false, "display only IPv4 sockets")
	ipv6 := fs.BoolP("ipv6", "6", false, "display only IPv6 sockets")
	summary := fs.BoolP("summary", "s", false, "print summary statistics only")
	noHeader := fs.BoolP("no-header", "H", false, "suppress column header")
	showOpts := fs.BoolP("options", "o", false, "show timer information when available (currently not populated by platform collectors)")
	extended := fs.BoolP("extended", "e", false, "show extended socket info (uid, inode)")

	return func(ctx context.Context, callCtx *builtins.CallContext, _ []string) builtins.Result {
		if *help {
			callCtx.Out("Usage: ss [OPTION]...\n")
			callCtx.Out("Display information about network sockets.\n\n")
			fs.SetOutput(callCtx.Stdout)
			fs.PrintDefaults()
			return builtins.Result{}
		}

		showAny := *tcp || *udp || *unix
		opts := options{
			showTCP:      !showAny || *tcp,
			showUDP:      !showAny || *udp,
			showUnix:     !showAny || *unix,
			showAll:      *all,
			listenOnly:   *listening,
			numericAddrs: *numeric,
			ipv4Only:     *ipv4,
			ipv6Only:     *ipv6,
			summary:      *summary,
			noHeader:     *noHeader,
			showOptions:  *showOpts,
			extended:     *extended,
		}

		return run(ctx, callCtx, opts)
	}
}

// netidStr returns the Netid column string for a socket entry.
func netidStr(e socketEntry) string {
	switch e.kind {
	case sockTCP4, sockTCP6:
		return "tcp"
	case sockUDP4, sockUDP6:
		return "udp"
	case sockUnix:
		return "u_str"
	default:
		return "???"
	}
}

// isListening reports whether the entry represents a listening/bound socket.
// TCP/Unix listening sockets have state "LISTEN"; UDP sockets in UNCONN state
// are considered "listening" (bound but not connected).
// Unix sockets with unknown states are mapped to "UNKNOWN" (not "UNCONN") so
// that they are not mistakenly classified as listening/bound sockets.
func isListening(e socketEntry) bool {
	return e.state == "LISTEN" || e.state == "UNCONN"
}

// filterEntry returns true if the entry should be included in the output
// given the current filter options.
func filterEntry(opts options, e socketEntry) bool {
	// Protocol filter.
	switch e.kind {
	case sockTCP4, sockTCP6:
		if !opts.showTCP {
			return false
		}
	case sockUDP4, sockUDP6:
		if !opts.showUDP {
			return false
		}
	case sockUnix:
		if !opts.showUnix {
			return false
		}
	}

	// IP version filter (TCP/UDP only). When both -4 and -6 are given they
	// act as an inclusive OR: both families are shown (matching ss behaviour).
	if opts.ipv4Only && !opts.ipv6Only && (e.kind == sockTCP6 || e.kind == sockUDP6) {
		return false
	}
	if opts.ipv6Only && !opts.ipv4Only && (e.kind == sockTCP4 || e.kind == sockUDP4) {
		return false
	}

	// Listening state filter.
	listening := isListening(e)
	if opts.showAll {
		return true
	}
	if opts.listenOnly {
		return listening
	}
	// Default: non-listening only.
	return !listening
}

// showNetid reports whether the Netid column should be rendered.
// Matches iproute2 ss: Netid is omitted when a single transport protocol
// (TCP only or UDP only) is selected, and shown for Unix (-x covers multiple
// Unix socket types) or when multiple protocols are selected.
func showNetid(opts options) bool {
	if opts.showUnix {
		return true
	}
	return opts.showTCP && opts.showUDP
}

// formatEndpoint formats an address and port into separate address (including
// its trailing separator) and port strings matching Linux iproute2 ss.
func formatEndpoint(kind socketType, addr, port string, inode uint64, isPeer bool) (string, string) {
	if kind == sockUnix {
		if addr == "" {
			addr = "*"
		}
		if port == "" {
			if isPeer {
				port = "0"
			} else if inode != 0 {
				port = strconv.FormatUint(inode, 10)
			} else {
				port = "*"
			}
		}
		return addr + " ", port
	}

	if port == "" || port == "0" {
		port = "*"
	}
	if kind == sockTCP6 || kind == sockUDP6 {
		if addr == "" || addr == "::" || addr == "*" {
			return "*:", port
		}
		if len(addr) >= 2 && addr[0] == '[' && addr[len(addr)-1] == ']' {
			return addr + ":", port
		}
		return "[" + addr + "]:", port
	}
	if addr == "" {
		addr = "*"
	}
	return addr + ":", port
}

type formattedRow struct {
	netid     string
	state     string
	recvQ     string
	sendQ     string
	localAddr string
	localPort string
	peerAddr  string
	peerPort  string
	suffix    string
}

type colWidths struct {
	netid     int
	state     int
	recvQ     int
	sendQ     int
	localAddr int
	localPort int
	peerAddr  int
	peerPort  int
}

func writePadLeft(sb *strings.Builder, s string, width int) {
	sb.WriteString(s)
	for i := len(s); i < width; i++ {
		sb.WriteByte(' ')
	}
}

func writePadRight(sb *strings.Builder, s string, width int) {
	for i := len(s); i < width; i++ {
		sb.WriteByte(' ')
	}
	sb.WriteString(s)
}

func writeRow(sb *strings.Builder, withNetid bool, r formattedRow, w colWidths) {
	if withNetid {
		writePadLeft(sb, r.netid, w.netid)
		sb.WriteByte(' ')
	}
	writePadLeft(sb, r.state, w.state)
	sb.WriteByte(' ')
	writePadLeft(sb, r.recvQ, w.recvQ)
	sb.WriteByte(' ')
	writePadLeft(sb, r.sendQ, w.sendQ)
	sb.WriteByte(' ')
	writePadRight(sb, r.localAddr, w.localAddr)
	writePadLeft(sb, r.localPort, w.localPort)
	sb.WriteByte(' ')
	writePadRight(sb, r.peerAddr, w.peerAddr)
	if r.suffix != "" {
		writePadLeft(sb, r.peerPort, w.peerPort)
		sb.WriteByte(' ')
		sb.WriteString(r.suffix)
	} else {
		sb.WriteString(r.peerPort)
	}
	sb.WriteByte('\n')
}

// printTable filters entries and renders the aligned socket listing table
// matching Linux iproute2 ss column layout.
func printTable(callCtx *builtins.CallContext, opts options, entries []socketEntry) {
	writeTable(callCtx.Out, opts, entries)
}

func writeTable(emit func(string), opts options, entries []socketEntry) {
	withNetid := showNetid(opts)

	var w colWidths
	if !opts.noHeader {
		if withNetid {
			w.netid = len("Netid")
		}
		w.state = len("State")
		w.recvQ = len("Recv-Q")
		w.sendQ = len("Send-Q")
		w.localAddr = len("Local Address:")
		w.localPort = len("Port")
		w.peerAddr = len("Peer Address:")
		w.peerPort = len("Port")
	}

	rows := make([]formattedRow, 0, len(entries))
	for _, e := range entries {
		if !filterEntry(opts, e) {
			continue
		}
		localAddr, localPort := formatEndpoint(e.kind, e.localAddr, e.localPort, e.inode, false)
		peerAddr, peerPort := formatEndpoint(e.kind, e.peerAddr, e.peerPort, e.inode, true)

		var suffix string
		if opts.extended && e.hasExtended {
			suffix = fmt.Sprintf("uid:%d inode:%d", e.uid, e.inode)
		}
		if opts.showOptions && e.timer != "" {
			timerPart := fmt.Sprintf("timer:(%s)", e.timer)
			if suffix != "" {
				suffix += " " + timerPart
			} else {
				suffix = timerPart
			}
		}

		r := formattedRow{
			netid:     netidStr(e),
			state:     e.state,
			recvQ:     strconv.FormatUint(e.recvQ, 10),
			sendQ:     strconv.FormatUint(e.sendQ, 10),
			localAddr: localAddr,
			localPort: localPort,
			peerAddr:  peerAddr,
			peerPort:  peerPort,
			suffix:    suffix,
		}
		if withNetid && len(r.netid) > w.netid {
			w.netid = len(r.netid)
		}
		if len(r.state) > w.state {
			w.state = len(r.state)
		}
		if len(r.recvQ) > w.recvQ {
			w.recvQ = len(r.recvQ)
		}
		if len(r.sendQ) > w.sendQ {
			w.sendQ = len(r.sendQ)
		}
		if len(r.localAddr) > w.localAddr {
			w.localAddr = len(r.localAddr)
		}
		if len(r.localPort) > w.localPort {
			w.localPort = len(r.localPort)
		}
		if len(r.peerAddr) > w.peerAddr {
			w.peerAddr = len(r.peerAddr)
		}
		if len(r.peerPort) > w.peerPort {
			w.peerPort = len(r.peerPort)
		}
		rows = append(rows, r)
	}

	var sb strings.Builder
	if !opts.noHeader {
		writeRow(&sb, withNetid, formattedRow{
			netid:     "Netid",
			state:     "State",
			recvQ:     "Recv-Q",
			sendQ:     "Send-Q",
			localAddr: "Local Address:",
			localPort: "Port",
			peerAddr:  "Peer Address:",
			peerPort:  "Port",
		}, w)
		emit(sb.String())
	}
	for _, r := range rows {
		sb.Reset()
		writeRow(&sb, withNetid, r, w)
		emit(sb.String())
	}
}

// printSummary writes a summary of socket counts derived from the provided
// entries.
func printSummary(callCtx *builtins.CallContext, entries []socketEntry) {
	var tcp4, tcp6, udp4, udp6, unix int
	for _, e := range entries {
		switch e.kind {
		case sockTCP4:
			tcp4++
		case sockTCP6:
			tcp6++
		case sockUDP4:
			udp4++
		case sockUDP6:
			udp6++
		case sockUnix:
			unix++
		}
	}
	total := tcp4 + tcp6 + udp4 + udp6 + unix
	callCtx.Outf("Total: %d\n", total)
	callCtx.Outf("TCP:   %d (ipv4: %d, ipv6: %d)\n", tcp4+tcp6, tcp4, tcp6)
	callCtx.Outf("UDP:   %d (ipv4: %d, ipv6: %d)\n", udp4+udp6, udp4, udp6)
	callCtx.Outf("Unix:  %d\n", unix)
}
