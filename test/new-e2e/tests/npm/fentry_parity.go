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
	"strconv"
	"strings"

	agentmodel "github.com/DataDog/agent-payload/v5/process"

	"github.com/DataDog/datadog-agent/test/fakeintake/aggregator"
)

//go:embed config/fentry_parity_workload.py
var fentryParityWorkloadScript string

const (
	errnoECONNRESET   = 104
	errnoECONNREFUSED = 111
)

type parityPorts struct {
	LPort int32 `json:"lport"`
	RPort int32 `json:"rport"`
}

// parityWorkloadSummary is what config/fentry_parity_workload.py prints
type parityWorkloadSummary struct {
	Pid int32 `json:"pid"`
	TCP []struct {
		parityPorts
		Family string `json:"family"`
		Sent   uint64 `json:"sent"`
		Recv   uint64 `json:"recv"`
	} `json:"tcp"`
	TCPRefused int `json:"tcp_refused"`
	TCPReset   []struct {
		parityPorts
		Kind string `json:"kind"`
		Seen string `json:"seen"`
	} `json:"tcp_reset"`
	UDP []struct {
		parityPorts
		Name      string `json:"name"`
		Datagrams int    `json:"datagrams"`
		Sent      uint64 `json:"sent"`
		Recv      uint64 `json:"recv"`
	} `json:"udp"`
	DNS struct {
		LPort     int32    `json:"lport"`
		Queries   int      `json:"queries"`
		Responses int      `json:"responses"`
		Names     []string `json:"names"`
	} `json:"dns"`
	TLS struct {
		Connections []parityPorts `json:"connections"`
		Error       string        `json:"error"`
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

// incomplete says what the workload itself didn't manage to do, which leaves
// part of the comparison without traffic to compare
func (s *parityWorkloadSummary) incomplete() []string {
	var problems []string
	if s.TLS.Error != "" {
		problems = append(problems, "TLS: "+s.TLS.Error)
	}
	if s.DNS.Responses == 0 {
		problems = append(problems, fmt.Sprintf("no answer to any of %d DNS queries to the local resolver", s.DNS.Queries))
	}
	for _, r := range s.TCPReset {
		want := map[string]string{"econnreset": "reset", "epipe": "epipe"}[r.Kind]
		if r.Seen != want {
			problems = append(problems, fmt.Sprintf("reset connection %d->%d (%s): client saw %q, want %q", r.LPort, r.RPort, r.Kind, r.Seen, want))
		}
	}
	return problems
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
	// RTT and its variance as read when the connection closed (a gauge, not a delta)
	ClosingRtt    uint32
	ClosingRttVar uint32
	// every value seen in any payload. Protocols leave out the empty stack of a
	// connection reported before classification finished, since it's reported
	// again with the result, at a point that depends on timing.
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

func addrPort(addr string) string {
	return addr[strings.LastIndex(addr, ":")+1:]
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
	if c.LastTcpClosed > 0 {
		t.ClosingRtt, t.ClosingRttVar = c.Rtt, c.RttVar
	}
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

// workloadRecords returns every record of a connection of process pid that hostname reported
func workloadRecords(payloads []*aggregator.Connections, hostname string, pid int32) []parityRecord {
	var records []parityRecord
	for _, payload := range payloads {
		if payload.HostName != hostname {
			continue
		}
		for _, c := range payload.Connections {
			if c.Pid == pid {
				records = append(records, parityRecord{c, &payload.CollectorConnections})
			}
		}
	}
	return records
}

type parityRecord struct {
	Conn    *agentmodel.Connection
	Payload *agentmodel.CollectorConnections
}

// collectParityTotals sums the connections of process pid that hostname reported
func collectParityTotals(payloads []*aggregator.Connections, hostname string, pid int32) parityTotals {
	totals := parityTotals{}
	for _, r := range workloadRecords(payloads, hostname, pid) {
		c := r.Conn
		k := parityConnKey{Type: c.Type, Family: c.Family, Laddr: addrString(c.Laddr), Raddr: addrString(c.Raddr), NetNS: c.NetNS}
		t, ok := totals[k]
		if !ok {
			t = newParityConnTotals()
			totals[k] = t
		}
		t.add(c, r.Payload)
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

func u64(v uint64) string { return strconv.FormatUint(v, 10) }

// fields lists t's values as strings, in a fixed order, for comparing and printing
func (t *parityConnTotals) fields() [][2]string {
	return [][2]string{
		{"bytes_sent", u64(t.BytesSent)},
		{"bytes_recv", u64(t.BytesRecv)},
		{"packets_sent", u64(t.PacketsSent)},
		{"packets_recv", u64(t.PacketsRecv)},
		{"retransmits", u64(t.Retransmits)},
		{"tcp_established", u64(t.TCPEstablished)},
		{"tcp_closed", u64(t.TCPClosed)},
		{"tcp_failures_by_errno", mapString(t.TCPFailures)},
		{"closing_rtt", u64(uint64(t.ClosingRtt))},
		{"closing_rtt_var", u64(uint64(t.ClosingRttVar))},
		{"dns_successes", u64(t.DNSSuccesses)},
		{"dns_failures", u64(t.DNSFailures)},
		{"dns_timeouts", u64(t.DNSTimeouts)},
		{"dns_by_domain", mapString(t.DNSRcodes)},
		{"direction", setString(t.Directions)},
		{"intra_host", setString(t.IntraHost)},
		{"protocol", setString(t.Protocols)},
		{"tags", setString(t.Tags)},
	}
}

func sortedKeys(a, b parityTotals) []parityConnKey {
	keys := slices.Collect(maps.Keys(a))
	for k := range b {
		if _, ok := a[k]; !ok {
			keys = append(keys, k)
		}
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i].String() < keys[j].String() })
	return keys
}

// diffParityTotals lists every difference between the two sides, one line per
// connection field, in a stable order; it is empty when the sides agree
func diffParityTotals(labelA string, a parityTotals, labelB string, b parityTotals) []string {
	var diffs []string
	for _, k := range sortedKeys(a, b) {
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
		fa, fb := ta.fields(), tb.fields()
		for i := range fa {
			if fa[i][1] != fb[i][1] {
				diffs = append(diffs, fmt.Sprintf("%s: %s %s=%s %s=%s", k, fa[i][0], labelA, fa[i][1], labelB, fb[i][1]))
			}
		}
	}
	return diffs
}

// sideBySideParityTotals prints every field of every connection for both sides,
// marking the fields that differ, for reading after a run
func sideBySideParityTotals(labelA string, a parityTotals, labelB string, b parityTotals) string {
	var out strings.Builder
	for _, k := range sortedKeys(a, b) {
		fmt.Fprintf(&out, "%s\n", k)
		ta, tb := a[k], b[k]
		if ta == nil || tb == nil {
			only := labelA
			if ta == nil {
				only = labelB
			}
			fmt.Fprintf(&out, "  only reported by %s\n", only)
			continue
		}
		fa, fb := ta.fields(), tb.fields()
		for i := range fa {
			mark := " "
			if fa[i][1] != fb[i][1] {
				mark = "!"
			}
			fmt.Fprintf(&out, " %s %-22s %s=%s %s=%s\n", mark, fa[i][0], labelA, fa[i][1], labelB, fb[i][1])
		}
	}
	return out.String()
}

// parityTotalsJSON turns totals into something encoding/json can write
func parityTotalsJSON(totals parityTotals) map[string]map[string]string {
	out := make(map[string]map[string]string, len(totals))
	for k, t := range totals {
		fields := map[string]string{}
		for _, f := range t.fields() {
			fields[f[0]] = f[1]
		}
		out[k.String()] = fields
	}
	return out
}

// findParityConn returns the connection of the given type between the given
// local and remote ports, whatever the addresses and family: the IPs of a
// dual-stack socket's connections depend on how each side is reported
func findParityConn(totals parityTotals, typ agentmodel.ConnectionType, lport, rport int32) (parityConnKey, *parityConnTotals) {
	for k, t := range totals {
		if k.Type == typ && addrPort(k.Laddr) == strconv.Itoa(int(lport)) && addrPort(k.Raddr) == strconv.Itoa(int(rport)) {
			return k, t
		}
	}
	return parityConnKey{}, nil
}

// missingFromParityTotals lists what the workload did that totals doesn't show,
// so that two sides agreeing on an incomplete or wrong picture (e.g. before both
// have flushed, with the workload filtered out entirely, or with the same bug on
// both tracers) is not taken for parity. Byte counts are checked against what
// the workload itself counted, which neither tracer can influence.
func missingFromParityTotals(s *parityWorkloadSummary, totals parityTotals) []string {
	var missing []string
	// both sides of a TCP connection: reported, closed, and with the bytes the
	// workload counted, when it counted them
	checkTCP := func(what string, ports parityPorts, sent, recv uint64, counted bool) (client, server *parityConnTotals) {
		for _, side := range []struct {
			name         string
			lport, rport int32
			sent, recv   uint64
		}{
			{"client", ports.LPort, ports.RPort, sent, recv},
			{"server", ports.RPort, ports.LPort, recv, sent},
		} {
			_, t := findParityConn(totals, agentmodel.ConnectionType_tcp, side.lport, side.rport)
			switch {
			case t == nil:
				missing = append(missing, fmt.Sprintf("%s %s %d->%d not reported", what, side.name, side.lport, side.rport))
			case t.TCPClosed == 0:
				missing = append(missing, fmt.Sprintf("%s %s %d->%d not closed yet", what, side.name, side.lport, side.rport))
			case counted && (t.BytesSent != side.sent || t.BytesRecv != side.recv):
				missing = append(missing, fmt.Sprintf("%s %s %d->%d sent/recv %d/%d, workload counted %d/%d",
					what, side.name, side.lport, side.rport, t.BytesSent, t.BytesRecv, side.sent, side.recv))
			}
			if side.name == "client" {
				client = t
			} else {
				server = t
			}
		}
		return client, server
	}

	for _, c := range s.TCP {
		checkTCP("tcp "+c.Family, c.parityPorts, c.Sent, c.Recv, true)
	}
	for _, r := range s.TCPReset {
		client, _ := checkTCP("reset ("+r.Kind+")", r.parityPorts, 0, 0, false)
		// a reset reaching an established socket is recorded as an ECONNRESET
		// failure (at tcp_done); the tracers don't record EPIPE, the error a
		// reset in CLOSE_WAIT gives, so the epipe connections have none
		if r.Kind == "econnreset" && client != nil && client.TCPFailures[errnoECONNRESET] == 0 {
			missing = append(missing, fmt.Sprintf("reset (econnreset) client %d->%d: no ECONNRESET failure (failures %s)",
				r.LPort, r.RPort, mapString(client.TCPFailures)))
		}
	}
	for _, c := range s.TLS.Connections {
		client, _ := checkTCP("tls", c, 0, 0, false)
		if client != nil && !strings.Contains(setString(client.Protocols), "TLS") {
			missing = append(missing, fmt.Sprintf("tls client %d->%d not classified as TLS (protocols %s)", c.LPort, c.RPort, setString(client.Protocols)))
		}
	}

	var refused uint64
	for _, t := range totals {
		refused += t.TCPFailures[errnoECONNREFUSED]
	}
	if refused != uint64(s.TCPRefused) {
		missing = append(missing, fmt.Sprintf("%d refused connections, workload made %d", refused, s.TCPRefused))
	}

	// each datagram is sent by the client and echoed back by the server
	for _, u := range s.UDP {
		for _, side := range []struct {
			name         string
			lport, rport int32
			sent, recv   uint64
		}{
			{"client", u.LPort, u.RPort, u.Sent, u.Recv},
			{"server", u.RPort, u.LPort, u.Recv, u.Sent},
		} {
			_, t := findParityConn(totals, agentmodel.ConnectionType_udp, side.lport, side.rport)
			switch {
			case t == nil:
				missing = append(missing, fmt.Sprintf("%s %s %d->%d not reported", u.Name, side.name, side.lport, side.rport))
			case t.BytesSent != side.sent || t.BytesRecv != side.recv:
				missing = append(missing, fmt.Sprintf("%s %s %d->%d sent/recv %d/%d, workload counted %d/%d",
					u.Name, side.name, side.lport, side.rport, t.BytesSent, t.BytesRecv, side.sent, side.recv))
			}
		}
	}

	if s.DNS.Responses > 0 {
		_, t := findParityConn(totals, agentmodel.ConnectionType_udp, s.DNS.LPort, 53)
		if t == nil {
			missing = append(missing, fmt.Sprintf("DNS client %d->53 not reported", s.DNS.LPort))
		} else {
			var answered uint64
			for k, n := range t.DNSRcodes {
				if !strings.HasSuffix(k, "/timeout") {
					answered += n
				}
			}
			if answered != uint64(s.DNS.Responses) {
				missing = append(missing, fmt.Sprintf("DNS client %d->53: %d answers in DNS stats %s, workload got %d",
					s.DNS.LPort, answered, mapString(t.DNSRcodes), s.DNS.Responses))
			}
			for _, name := range s.DNS.Names {
				found := false
				for k := range t.DNSRcodes {
					found = found || strings.HasPrefix(k, name+"/")
				}
				if !found {
					missing = append(missing, fmt.Sprintf("DNS client %d->53: no stats for %s (have %s)", s.DNS.LPort, name, mapString(t.DNSRcodes)))
				}
			}
		}
	}
	return missing
}
