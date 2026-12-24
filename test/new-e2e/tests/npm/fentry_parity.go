// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package npm

// Comparison of the connections that two agents on one host, one on the kprobe
// connection tracer and one on fentry, report to the fakeintake for the same
// workload. Each payload carries per-connection deltas since that agent's
// previous report, so summing them over the whole run gives per-connection
// totals that don't depend on when each agent happened to report. Once every
// workload connection has closed and both agents have flushed, the totals must
// be identical.

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"

	agentmodel "github.com/DataDog/agent-payload/v5/process"

	"github.com/DataDog/datadog-agent/test/fakeintake/aggregator"
)

//go:embed config/fentry_parity_workload.py
var fentryParityWorkloadScript string

// parityWorkloadSummary is what config/fentry_parity_workload.py prints
type parityWorkloadSummary struct {
	Pid int32 `json:"pid"`
	TCP []struct {
		Family string `json:"family"`
		LPort  int32  `json:"lport"`
		RPort  int32  `json:"rport"`
		Sent   uint64 `json:"sent"`
		Recv   uint64 `json:"recv"`
	} `json:"tcp"`
	TCPRefused int `json:"tcp_refused"`
	TCPReset   int `json:"tcp_reset"`
	UDP        []struct {
		Name      string `json:"name"`
		Datagrams int    `json:"datagrams"`
		Sent      uint64 `json:"sent"`
		Recv      uint64 `json:"recv"`
	} `json:"udp"`
	DNS struct {
		Queries   int `json:"queries"`
		Responses int `json:"responses"`
	} `json:"dns"`
	TLS struct {
		Connections int    `json:"connections"`
		Error       string `json:"error"`
	} `json:"tls"`
}

func parseParityWorkloadSummary(out string) (*parityWorkloadSummary, error) {
	// the summary is the last line; anything before it is incidental output
	lines := strings.Split(strings.TrimSpace(out), "\n")
	var s parityWorkloadSummary
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &s); err != nil {
		return nil, fmt.Errorf("parsing workload summary %q: %w", out, err)
	}
	if s.Pid == 0 {
		return nil, fmt.Errorf("workload summary has no pid: %q", out)
	}
	return &s, nil
}

// parityConnKey identifies a connection the same way on both sides: both
// tracers observe the same sockets, so the tuple, PID and network namespace match
type parityConnKey struct {
	Type   agentmodel.ConnectionType
	Family agentmodel.ConnectionFamily
	Laddr  string
	Raddr  string
	NetNS  uint32
}

func (k parityConnKey) String() string {
	return fmt.Sprintf("%s %s %s->%s netns:%d", k.Type, k.Family, k.Laddr, k.Raddr, k.NetNS)
}

// parityConnTotals is one connection's data summed over every payload of one agent
type parityConnTotals struct {
	BytesSent      uint64
	BytesRecv      uint64
	PacketsSent    uint64
	PacketsRecv    uint64
	Retransmits    uint64
	TCPEstablished uint64
	TCPClosed      uint64
	TCPFailures    map[uint32]uint64 // by errno
	DNSSuccesses   uint64
	DNSFailures    uint64
	DNSTimeouts    uint64
	DNSRcodes      map[string]uint64 // "domain/query type/rcode" or "domain/query type/timeout"
	// values seen in any payload; empty values are left out, because a
	// connection reported before classification finished is reported again
	// with the result, at a point that depends on timing
	Directions map[string]bool
	IntraHost  map[bool]bool
	Protocols  map[string]bool
	Tags       map[string]bool
}

func newParityConnTotals() *parityConnTotals {
	return &parityConnTotals{
		TCPFailures: map[uint32]uint64{},
		DNSRcodes:   map[string]uint64{},
		Directions:  map[string]bool{},
		IntraHost:   map[bool]bool{},
		Protocols:   map[string]bool{},
		Tags:        map[string]bool{},
	}
}

// parityTotals maps each workload connection to its totals, for one agent
type parityTotals map[parityConnKey]*parityConnTotals

func addrString(a *agentmodel.Addr) string {
	if a == nil {
		return ""
	}
	return fmt.Sprintf("%s:%d", a.Ip, a.Port)
}

func protocolString(p *agentmodel.ProtocolStack) string {
	if p == nil || len(p.Stack) == 0 {
		return ""
	}
	parts := make([]string, len(p.Stack))
	for i, s := range p.Stack {
		parts[i] = s.String()
	}
	return strings.Join(parts, ",")
}

// add folds one payload's record of a connection into t
func (t *parityConnTotals) add(c *agentmodel.Connection, cc *agentmodel.CollectorConnections) {
	t.BytesSent += c.LastBytesSent
	t.BytesRecv += c.LastBytesReceived
	t.PacketsSent += c.LastPacketsSent
	t.PacketsRecv += c.LastPacketsReceived
	t.Retransmits += uint64(c.LastRetransmits)
	t.TCPEstablished += uint64(c.LastTcpEstablished)
	t.TCPClosed += uint64(c.LastTcpClosed)
	for errno, n := range c.TcpFailuresByErrCode {
		t.TCPFailures[errno] += uint64(n)
	}
	t.DNSSuccesses += uint64(c.DnsSuccessfulResponses)
	t.DNSFailures += uint64(c.DnsFailedResponses)
	t.DNSTimeouts += uint64(c.DnsTimeouts)
	for off, byType := range c.DnsStatsByDomainOffsetByQueryType {
		domain, err := cc.GetDNSNameByOffset(off)
		if err != nil {
			domain = fmt.Sprintf("<offset %d: %s>", off, err)
		}
		for qtype, stats := range byType.GetDnsStatsByQueryType() {
			for rcode, n := range stats.DnsCountByRcode {
				t.DNSRcodes[fmt.Sprintf("%s/%d/%d", domain, qtype, rcode)] += uint64(n)
			}
			if stats.DnsTimeouts > 0 {
				t.DNSRcodes[fmt.Sprintf("%s/%d/timeout", domain, qtype)] += uint64(stats.DnsTimeouts)
			}
		}
	}
	t.Directions[c.Direction.String()] = true
	t.IntraHost[c.IntraHost] = true
	if p := protocolString(c.Protocol); p != "" {
		t.Protocols[p] = true
	}
	for _, tag := range cc.GetConnectionsTags(c.TagsIdx) {
		t.Tags[tag] = true
	}
}

// allConnectionsPayloads returns every connections payload the fakeintake holds
func allConnectionsPayloads(cnx *aggregator.ConnectionsAggregator) []*aggregator.Connections {
	var payloads []*aggregator.Connections
	cnx.ForeachHostnameConnections(func(payload *aggregator.Connections, _ string) {
		payloads = append(payloads, payload)
	})
	return payloads
}

// collectParityTotals sums the connections of process pid that hostname reported
func collectParityTotals(payloads []*aggregator.Connections, hostname string, pid int32) parityTotals {
	totals := parityTotals{}
	for _, payload := range payloads {
		if payload.HostName != hostname {
			continue
		}
		for _, c := range payload.Connections {
			if c.Pid != pid {
				continue
			}
			k := parityConnKey{Type: c.Type, Family: c.Family, Laddr: addrString(c.Laddr), Raddr: addrString(c.Raddr), NetNS: c.NetNS}
			t, ok := totals[k]
			if !ok {
				t = newParityConnTotals()
				totals[k] = t
			}
			t.add(c, &payload.CollectorConnections)
		}
	}
	return totals
}

func setString[K comparable](m map[K]bool) string {
	vals := make([]string, 0, len(m))
	for v := range m {
		vals = append(vals, fmt.Sprint(v))
	}
	sort.Strings(vals)
	return "[" + strings.Join(vals, " ") + "]"
}

func mapString[K comparable](m map[K]uint64) string {
	vals := make([]string, 0, len(m))
	for k, v := range m {
		vals = append(vals, fmt.Sprintf("%v:%d", k, v))
	}
	sort.Strings(vals)
	return "{" + strings.Join(vals, " ") + "}"
}

// diffParityTotals lists every difference between the two sides, one line per
// connection field, in a stable order; it is empty when the sides agree
func diffParityTotals(labelA string, a parityTotals, labelB string, b parityTotals) []string {
	keys := slices.Collect(maps.Keys(a))
	for k := range b {
		if _, ok := a[k]; !ok {
			keys = append(keys, k)
		}
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i].String() < keys[j].String() })

	var diffs []string
	for _, k := range keys {
		ta, okA := a[k]
		tb, okB := b[k]
		switch {
		case !okA:
			diffs = append(diffs, fmt.Sprintf("%s: only reported by %s", k, labelB))
			continue
		case !okB:
			diffs = append(diffs, fmt.Sprintf("%s: only reported by %s", k, labelA))
			continue
		}
		field := func(name string, va, vb any) {
			if fmt.Sprint(va) != fmt.Sprint(vb) {
				diffs = append(diffs, fmt.Sprintf("%s: %s %s=%v %s=%v", k, name, labelA, va, labelB, vb))
			}
		}
		field("bytes_sent", ta.BytesSent, tb.BytesSent)
		field("bytes_recv", ta.BytesRecv, tb.BytesRecv)
		field("packets_sent", ta.PacketsSent, tb.PacketsSent)
		field("packets_recv", ta.PacketsRecv, tb.PacketsRecv)
		field("retransmits", ta.Retransmits, tb.Retransmits)
		field("tcp_established", ta.TCPEstablished, tb.TCPEstablished)
		field("tcp_closed", ta.TCPClosed, tb.TCPClosed)
		field("tcp_failures_by_errno", mapString(ta.TCPFailures), mapString(tb.TCPFailures))
		field("dns_successes", ta.DNSSuccesses, tb.DNSSuccesses)
		field("dns_failures", ta.DNSFailures, tb.DNSFailures)
		field("dns_timeouts", ta.DNSTimeouts, tb.DNSTimeouts)
		field("dns_by_domain", mapString(ta.DNSRcodes), mapString(tb.DNSRcodes))
		field("direction", setString(ta.Directions), setString(tb.Directions))
		field("intra_host", setString(ta.IntraHost), setString(tb.IntraHost))
		field("protocol", setString(ta.Protocols), setString(tb.Protocols))
		field("tags", setString(ta.Tags), setString(tb.Tags))
	}
	return diffs
}

// missingFromParityTotals lists what the workload did that totals doesn't show,
// so that two sides agreeing on an incomplete picture (e.g. before both have
// flushed, or with the workload filtered out entirely) is not taken for parity.
// Plain TCP connections are checked against the bytes the workload itself
// counted, which neither tracer can influence.
func missingFromParityTotals(s *parityWorkloadSummary, totals parityTotals) []string {
	var missing []string
	loopback := map[string]string{"v4": "127.0.0.1", "v6": "::1"}
	for _, c := range s.TCP {
		ip := loopback[c.Family]
		family := agentmodel.ConnectionFamily_v4
		if c.Family == "v6" {
			family = agentmodel.ConnectionFamily_v6
		}
		client := fmt.Sprintf("%s:%d", ip, c.LPort)
		server := fmt.Sprintf("%s:%d", ip, c.RPort)
		check := func(side, laddr, raddr string, sent, recv uint64) {
			var found *parityConnTotals
			for k, t := range totals {
				if k.Type == agentmodel.ConnectionType_tcp && k.Family == family && k.Laddr == laddr && k.Raddr == raddr {
					found = t
					break
				}
			}
			switch {
			case found == nil:
				missing = append(missing, fmt.Sprintf("tcp %s %s->%s not reported", side, laddr, raddr))
			case found.TCPClosed == 0:
				missing = append(missing, fmt.Sprintf("tcp %s %s->%s not closed yet", side, laddr, raddr))
			case found.BytesSent != sent || found.BytesRecv != recv:
				missing = append(missing, fmt.Sprintf("tcp %s %s->%s sent/recv %d/%d, workload counted %d/%d",
					side, laddr, raddr, found.BytesSent, found.BytesRecv, sent, recv))
			}
		}
		check("client", client, server, c.Sent, c.Recv)
		check("server", server, client, c.Recv, c.Sent)
	}

	var refused uint64
	var udpSent, wantUDP uint64
	var dnsStats bool
	for k, t := range totals {
		refused += t.TCPFailures[111] // ECONNREFUSED
		if k.Type == agentmodel.ConnectionType_udp {
			udpSent += t.BytesSent
			if strings.HasSuffix(k.Raddr, ":53") && (len(t.DNSRcodes) > 0 || t.DNSSuccesses+t.DNSFailures+t.DNSTimeouts > 0) {
				dnsStats = true
			}
		}
	}
	if refused < uint64(s.TCPRefused) {
		missing = append(missing, fmt.Sprintf("%d refused connections, workload made %d", refused, s.TCPRefused))
	}
	// each datagram is sent by the client and echoed back by the server
	for _, u := range s.UDP {
		wantUDP += u.Sent + u.Recv
	}
	if udpSent < wantUDP {
		missing = append(missing, fmt.Sprintf("%d UDP bytes sent, workload sent at least %d", udpSent, wantUDP))
	}
	if s.DNS.Responses > 0 && !dnsStats {
		missing = append(missing, fmt.Sprintf("no DNS stats, workload got %d responses", s.DNS.Responses))
	}
	return missing
}
