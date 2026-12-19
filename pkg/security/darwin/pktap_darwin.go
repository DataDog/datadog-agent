// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build darwin

package darwin

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/DataDog/datadog-agent/pkg/util/log"
)

type pktapPacket struct {
	at            time.Time
	iface         string
	local, remote netip.AddrPort
	pid           uint32
	seq           uint32 // Client's initial sequence number, including on the reply.
	reply         bool
}

// Apple tcpdump's text format is a PoC transport. -tt prints wall time and
// -S keeps ACK numbers absolute so a reply can be tied to the initiating SYN.
var pktapLine = regexp.MustCompile(`^([0-9]+\.[0-9]+) \(([^)]*)\) IP (\S+) > (\S+): Flags \[([^]]+)\], (.*)$`)

func parsePktapPacket(line string) (pktapPacket, bool) {
	m := pktapLine.FindStringSubmatch(line)
	if m == nil || !strings.Contains(m[5], "S") || strings.ContainsAny(m[5], "RF") {
		return pktapPacket{}, false
	}
	sec, fraction, _ := strings.Cut(m[1], ".")
	seconds, err := strconv.ParseInt(sec, 10, 64)
	if err != nil || len(fraction) > 9 {
		return pktapPacket{}, false
	}
	nanos, err := strconv.ParseInt(fraction+strings.Repeat("0", 9-len(fraction)), 10, 64)
	if err != nil {
		return pktapPacket{}, false
	}
	meta := strings.Split(m[2], ", ")
	if len(meta) < 2 {
		return pktapPacket{}, false
	}
	direction := meta[len(meta)-1]
	reply := strings.Contains(m[5], ".")
	if (!reply && direction != "out") || (reply && direction != "in") {
		return pktapPacket{}, false
	}
	src, srcOK := parsePktapEndpoint(m[3])
	dst, dstOK := parsePktapEndpoint(m[4])
	if !srcOK || !dstOK {
		return pktapPacket{}, false
	}
	p := pktapPacket{at: time.Unix(seconds, nanos), iface: meta[0], local: src, remote: dst, reply: reply}
	if reply {
		p.local, p.remote = dst, src
	}
	var pid, effectivePID uint32
	for _, attr := range meta[1 : len(meta)-1] {
		name, value, ok := strings.Cut(attr, " ")
		if !ok || (name != "proc" && name != "eproc") {
			continue
		}
		i := strings.LastIndexByte(value, ':')
		if i == -1 {
			continue
		}
		n, err := strconv.ParseUint(value[i+1:], 10, 32)
		if err != nil {
			continue
		}
		if name == "eproc" {
			effectivePID = uint32(n)
		} else {
			pid = uint32(n)
		}
	}
	p.pid = effectivePID
	if p.pid == 0 {
		p.pid = pid
	}
	// The reply acknowledges the client SYN, which consumes one sequence number.
	// Parse all fields separately, without consuming the next field's separator.
	for _, field := range strings.Split(m[6], ", ") {
		kind, value, _ := strings.Cut(field, " ")
		if (reply && kind != "ack") || (!reply && kind != "seq") {
			continue
		}
		n, err := strconv.ParseUint(value, 10, 32)
		if err != nil {
			return pktapPacket{}, false
		}
		p.seq = uint32(n)
		if reply {
			p.seq--
		}
		return p, true
	}
	return pktapPacket{}, false
}

func parsePktapEndpoint(s string) (netip.AddrPort, bool) {
	i := strings.LastIndexByte(s, '.')
	if i < 0 {
		return netip.AddrPort{}, false
	}
	ip, err := netip.ParseAddr(s[:i])
	if err != nil || !ip.Is4() {
		return netip.AddrPort{}, false
	}
	port, err := strconv.ParseUint(s[i+1:], 10, 16)
	if err != nil {
		return netip.AddrPort{}, false
	}
	return netip.AddrPortFrom(ip, uint16(port)), true
}

func readPktap(ctx context.Context, cfg PktapConfig, packets chan<- pktapPacket) error {
	// Restrict the collector to IPv4 handshakes, including when the user passes
	// a broad filter. tcpdump emits metadata and headers only, never payload.
	filter := "ip and tcp and (tcp[tcpflags] & tcp-syn != 0) and (" + cfg.Filter + ")"
	cmd := exec.CommandContext(ctx, "/usr/sbin/tcpdump", "-i", "pktap,"+cfg.Interfaces,
		"-k", "INPD", "-tt", "-nn", "-l", "-S", "-s", "256", filter)
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGINT) }
	cmd.WaitDelay = 2 * time.Second
	cmd.Stderr = os.Stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	var rejected int
	scanner := bufio.NewScanner(stdout)
	for scanner.Scan() {
		packet, ok := parsePktapPacket(scanner.Text())
		if !ok {
			rejected++
			continue
		}
		select {
		case packets <- packet:
		case <-ctx.Done():
			// Drain stdout until tcpdump exits so it can print its drop counters.
		}
	}
	if rejected != 0 {
		log.Infof("pktap ignored %d unsupported or malformed rows", rejected)
	}
	readErr := scanner.Err()
	if readErr != nil {
		_ = cmd.Process.Kill()
	}
	_ = stdout.Close()
	waitErr := cmd.Wait()
	if ctx.Err() != nil {
		return nil
	}
	if readErr != nil {
		return fmt.Errorf("read pktap output: %w", readErr)
	}
	if waitErr != nil {
		return fmt.Errorf("tcpdump: %w", waitErr)
	}
	return errors.New("tcpdump ended while collection was active")
}
