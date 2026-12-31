// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package npm

// Plain unit tests of the kprobe vs fentry parity comparison. They need no
// infrastructure and run in the Bazel test jobs (see BUILD.bazel).

import (
	"strings"
	"testing"

	agentmodel "github.com/DataDog/agent-payload/v5/process"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/test/fakeintake/aggregator"
)

const parityTestPid = 4242

// parityPayload builds one agent's connections payload; tags, when given, are
// encoded for the first connection
func parityPayload(hostname string, tags []string, conns ...*agentmodel.Connection) *aggregator.Connections {
	cc := agentmodel.CollectorConnections{HostName: hostname, Connections: conns}
	for _, c := range conns {
		c.TagsIdx = -1
	}
	if len(tags) > 0 {
		enc := agentmodel.NewV3TagEncoder()
		conns[0].TagsIdx = int32(enc.Encode(tags))
		cc.EncodedConnectionsTags = enc.Buffer()
	}
	return &aggregator.Connections{CollectorConnections: cc}
}

func loopbackConn(typ agentmodel.ConnectionType, family agentmodel.ConnectionFamily, lport, rport int32, sent, recv uint64, closed uint32) *agentmodel.Connection {
	ip := "127.0.0.1"
	if family == agentmodel.ConnectionFamily_v6 {
		ip = "::1"
	}
	return &agentmodel.Connection{
		Pid:               parityTestPid,
		Type:              typ,
		Family:            family,
		Laddr:             &agentmodel.Addr{Ip: ip, Port: lport},
		Raddr:             &agentmodel.Addr{Ip: ip, Port: rport},
		LastBytesSent:     sent,
		LastBytesReceived: recv,
		LastTcpClosed:     closed,
		Direction:         agentmodel.ConnectionDirection_local,
		IntraHost:         true,
	}
}

// tcpConn is a delta record of the IPv4 loopback connection lport -> rport
func tcpConn(lport, rport int32, sent, recv uint64, closed uint32) *agentmodel.Connection {
	return loopbackConn(agentmodel.ConnectionType_tcp, agentmodel.ConnectionFamily_v4, lport, rport, sent, recv, closed)
}

// parityWorkloadJSON is a workload that did one of everything
const parityWorkloadJSON = `{"pid": 4242,
 "tcp": [{"family": "v4", "lport": 40000, "rport": 5000, "sent": 300, "recv": 100},
         {"family": "v6", "lport": 40001, "rport": 5001, "sent": 30, "recv": 10}],
 "tcp_refused": 1,
 "tcp_reset": [{"lport": 40002, "rport": 5002, "kind": "econnreset", "seen": "reset"},
               {"lport": 40003, "rport": 5003, "kind": "epipe", "seen": "epipe"}],
 "udp": [{"name": "udp-dual-stack", "lport": 40004, "rport": 5004, "datagrams": 2, "sent": 300, "recv": 300}],
 "dns": {"lport": 40005, "queries": 2, "responses": 2, "names": ["localhost", "fentry-parity.invalid"]},
 "tls": {"connections": [{"lport": 40006, "rport": 5006}], "error": ""}}`

func paritySummary(t *testing.T) *parityWorkloadSummary {
	// the workload prints one line, after any incidental output
	s, err := parseParityWorkloadSummary("incidental output\n" + strings.ReplaceAll(parityWorkloadJSON, "\n", ""))
	require.NoError(t, err)
	return s
}

// parityWorkloadPayload is what a correct agent reports for parityWorkloadJSON
func parityWorkloadPayload(t *testing.T, hostname string) *aggregator.Connections {
	v6 := agentmodel.ConnectionFamily_v6
	v4 := agentmodel.ConnectionFamily_v4
	tcp, udp := agentmodel.ConnectionType_tcp, agentmodel.ConnectionType_udp

	resetClient := tcpConn(40002, 5002, 1024, 0, 1)
	resetClient.TcpFailuresByErrCode = map[uint32]uint32{errnoECONNRESET: 1}
	refused := tcpConn(40007, 5007, 0, 0, 1)
	refused.TcpFailuresByErrCode = map[uint32]uint32{errnoECONNREFUSED: 1}
	tlsClient := tcpConn(40006, 5006, 2500, 4500, 1)
	tlsClient.Protocol = &agentmodel.ProtocolStack{Stack: []agentmodel.ProtocolType{agentmodel.ProtocolType_protocolTLS}}
	// the dual-stack server's side is reported as IPv6, the client's as IPv4
	udpServer := loopbackConn(udp, v6, 5004, 40004, 300, 300, 0)

	domains := []string{"localhost", "fentry-parity.invalid"}
	db, offsets, err := agentmodel.NewV2DNSEncoder().EncodeDomainDatabase(domains)
	require.NoError(t, err)
	dnsClient := loopbackConn(udp, v4, 40005, 53, 60, 120, 0)
	dnsClient.Raddr.Ip = "127.0.0.53"
	dnsClient.DnsStatsByDomainOffsetByQueryType = map[int32]*agentmodel.DNSStatsByQueryType{
		offsets[0]: {DnsStatsByQueryType: map[int32]*agentmodel.DNSStats{1: {DnsCountByRcode: map[uint32]uint32{0: 1}}}},
		offsets[1]: {DnsStatsByQueryType: map[int32]*agentmodel.DNSStats{1: {DnsCountByRcode: map[uint32]uint32{3: 1}}}},
	}

	p := parityPayload(hostname, nil,
		tcpConn(40000, 5000, 300, 100, 1), tcpConn(5000, 40000, 100, 300, 1),
		loopbackConn(tcp, v6, 40001, 5001, 30, 10, 1), loopbackConn(tcp, v6, 5001, 40001, 10, 30, 1),
		resetClient, tcpConn(5002, 40002, 0, 1024, 1),
		tcpConn(40003, 5003, 1025, 0, 1), tcpConn(5003, 40003, 0, 1025, 1),
		refused,
		loopbackConn(udp, v4, 40004, 5004, 300, 300, 0), udpServer,
		dnsClient,
		tlsClient, tcpConn(5006, 40006, 4500, 2500, 1),
	)
	p.EncodedDomainDatabase = db
	return p
}

func TestParityWorkloadComplete(t *testing.T) {
	s := paritySummary(t)
	assert.Empty(t, s.incomplete())
	totals := collectParityTotals([]*aggregator.Connections{parityWorkloadPayload(t, "a")}, "a", parityTestPid)
	assert.Empty(t, missingFromParityTotals(s, totals))
	_, dns := findParityConn(totals, agentmodel.ConnectionType_udp, 40005, 53)
	require.NotNil(t, dns)
	assert.Equal(t, map[string]uint64{"localhost/1/0": 1, "fentry-parity.invalid/1/3": 1}, dns.DNSRcodes)
}

func TestParityTotalsIgnoreReportTiming(t *testing.T) {
	// the same traffic, split differently between payloads by each agent's check timing
	payloads := []*aggregator.Connections{
		parityPayload("a", nil, tcpConn(40000, 5000, 300, 100, 1), tcpConn(5000, 40000, 100, 300, 1)),
		parityPayload("b", nil, tcpConn(40000, 5000, 200, 0, 0), tcpConn(5000, 40000, 100, 300, 1)),
		parityPayload("b", nil, tcpConn(40000, 5000, 100, 100, 1)),
		// other processes and hosts are left out
		parityPayload("b", nil, &agentmodel.Connection{Pid: 1, Type: agentmodel.ConnectionType_tcp, LastBytesSent: 7}),
		parityPayload("c", nil, tcpConn(40000, 5000, 999, 999, 1)),
	}
	a := collectParityTotals(payloads, "a", parityTestPid)
	b := collectParityTotals(payloads, "b", parityTestPid)
	require.Len(t, a, 2)
	assert.Empty(t, diffParityTotals("a", a, "b", b))
}

func TestParityDivergencesAreReported(t *testing.T) {
	tests := []struct {
		name  string
		a, b  *aggregator.Connections
		wants []string
	}{
		{
			name:  "bytes",
			a:     parityPayload("a", nil, tcpConn(40000, 5000, 300, 100, 1)),
			b:     parityPayload("b", nil, tcpConn(40000, 5000, 299, 100, 1)),
			wants: []string{"tcp v4 127.0.0.1:40000->127.0.0.1:5000 netns:0: bytes_sent a=300 b=299"},
		},
		{
			name: "packets",
			a:    parityPayload("a", nil, tcpConn(40000, 5000, 0, 0, 1)),
			b: func() *aggregator.Connections {
				c := tcpConn(40000, 5000, 0, 0, 1)
				c.LastPacketsReceived = 1
				return parityPayload("b", nil, c)
			}(),
			wants: []string{"tcp v4 127.0.0.1:40000->127.0.0.1:5000 netns:0: packets_recv a=0 b=1"},
		},
		{
			name:  "missing connection",
			a:     parityPayload("a", nil, tcpConn(40000, 5000, 300, 100, 1), tcpConn(5000, 40000, 100, 300, 1)),
			b:     parityPayload("b", nil, tcpConn(40000, 5000, 300, 100, 1)),
			wants: []string{"tcp v4 127.0.0.1:5000->127.0.0.1:40000 netns:0: only reported by a"},
		},
		{
			name: "failures by errno",
			a: func() *aggregator.Connections {
				c := tcpConn(40000, 5000, 0, 0, 1)
				c.TcpFailuresByErrCode = map[uint32]uint32{111: 1}
				return parityPayload("a", nil, c)
			}(),
			b: func() *aggregator.Connections {
				c := tcpConn(40000, 5000, 0, 0, 1)
				c.TcpFailuresByErrCode = map[uint32]uint32{111: 1, 104: 1}
				return parityPayload("b", nil, c)
			}(),
			wants: []string{"tcp v4 127.0.0.1:40000->127.0.0.1:5000 netns:0: tcp_failures_by_errno a={111:1} b={104:1 111:1}"},
		},
		{
			name: "closing rtt",
			a: func() *aggregator.Connections {
				// an open connection's RTT doesn't count, only the one read at close
				open, closed := tcpConn(40000, 5000, 0, 0, 0), tcpConn(40000, 5000, 0, 0, 1)
				open.Rtt, closed.Rtt = 99, 40
				return parityPayload("a", nil, open, closed)
			}(),
			b: func() *aggregator.Connections {
				c := tcpConn(40000, 5000, 0, 0, 1)
				c.Rtt = 0
				return parityPayload("b", nil, c)
			}(),
			wants: []string{"tcp v4 127.0.0.1:40000->127.0.0.1:5000 netns:0: closing_rtt a=40 b=0"},
		},
		{
			name: "dns",
			a:    parityWorkloadPayload(t, "a"),
			b: func() *aggregator.Connections {
				p := parityWorkloadPayload(t, "b")
				for _, c := range p.Connections {
					if c.Raddr.Port == 53 {
						for _, byType := range c.DnsStatsByDomainOffsetByQueryType {
							for _, st := range byType.DnsStatsByQueryType {
								if st.DnsCountByRcode[3] == 1 {
									st.DnsCountByRcode = map[uint32]uint32{3: 2}
								}
							}
						}
					}
				}
				return p
			}(),
			wants: []string{"udp v4 127.0.0.1:40005->127.0.0.53:53 netns:0: dns_by_domain a={fentry-parity.invalid/1/3:1 localhost/1/0:1} b={fentry-parity.invalid/1/3:2 localhost/1/0:1}"},
		},
		{
			name: "protocol",
			a:    parityWorkloadPayload(t, "a"),
			b: func() *aggregator.Connections {
				p := parityWorkloadPayload(t, "b")
				p.Connections[12].Protocol = nil // the TLS client
				return p
			}(),
			wants: []string{"tcp v4 127.0.0.1:40006->127.0.0.1:5006 netns:0: protocol a=[protocolTLS] b=[]"},
		},
		{
			name: "direction and intra-host",
			a:    parityPayload("a", nil, tcpConn(40000, 5000, 0, 0, 1)),
			b: func() *aggregator.Connections {
				c := tcpConn(40000, 5000, 0, 0, 1)
				c.Direction = agentmodel.ConnectionDirection_outgoing
				c.IntraHost = false
				return parityPayload("b", nil, c)
			}(),
			wants: []string{
				"tcp v4 127.0.0.1:40000->127.0.0.1:5000 netns:0: direction a=[local] b=[outgoing]",
				"tcp v4 127.0.0.1:40000->127.0.0.1:5000 netns:0: intra_host a=[true] b=[false]",
			},
		},
		{
			name:  "tags",
			a:     parityPayload("a", []string{"tls.version:tls_1.3"}, tcpConn(40000, 5000, 0, 0, 1)),
			b:     parityPayload("b", []string{"tls.version:tls_1.2"}, tcpConn(40000, 5000, 0, 0, 1)),
			wants: []string{"tcp v4 127.0.0.1:40000->127.0.0.1:5000 netns:0: tags a=[tls.version:tls_1.3] b=[tls.version:tls_1.2]"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			payloads := []*aggregator.Connections{tt.a, tt.b}
			a, b := collectParityTotals(payloads, "a", parityTestPid), collectParityTotals(payloads, "b", parityTestPid)
			assert.Equal(t, tt.wants, diffParityTotals("a", a, "b", b))
			side := sideBySideParityTotals("a", a, "b", b)
			for _, want := range tt.wants {
				// the side-by-side view marks the same fields
				if _, field, ok := strings.Cut(want, ": "); ok && !strings.HasPrefix(field, "only reported") {
					name, _, _ := strings.Cut(field, " ")
					assert.Contains(t, side, " ! "+name, "side-by-side view:\n%s", side)
				}
			}
		})
	}
}

func TestParityMissingWorkload(t *testing.T) {
	s := paritySummary(t)
	// without* returns the complete payload with one change made to it
	with := func(change func(conns []*agentmodel.Connection) []*agentmodel.Connection) parityTotals {
		p := parityWorkloadPayload(t, "a")
		p.Connections = change(p.Connections)
		return collectParityTotals([]*aggregator.Connections{p}, "a", parityTestPid)
	}
	dropPorts := func(lport, rport int32) func([]*agentmodel.Connection) []*agentmodel.Connection {
		return func(conns []*agentmodel.Connection) []*agentmodel.Connection {
			var out []*agentmodel.Connection
			for _, c := range conns {
				if c.Laddr.Port != lport || c.Raddr.Port != rport {
					out = append(out, c)
				}
			}
			return out
		}
	}
	edit := func(lport, rport int32, f func(*agentmodel.Connection)) func([]*agentmodel.Connection) []*agentmodel.Connection {
		return func(conns []*agentmodel.Connection) []*agentmodel.Connection {
			for _, c := range conns {
				if c.Laddr.Port == lport && c.Raddr.Port == rport {
					f(c)
				}
			}
			return conns
		}
	}

	tests := []struct {
		name   string
		totals parityTotals
		want   []string
	}{
		{"tcp v4 client missing", with(dropPorts(40000, 5000)), []string{"tcp v4 client 40000->5000 not reported"}},
		{"tcp v6 server missing", with(dropPorts(5001, 40001)), []string{"tcp v6 server 5001->40001 not reported"}},
		{"not closed yet", with(edit(40000, 5000, func(c *agentmodel.Connection) { c.LastTcpClosed = 0 })),
			[]string{"tcp v4 client 40000->5000 not closed yet"}},
		// both agents could agree on these and still be wrong
		{"tcp bytes", with(edit(5000, 40000, func(c *agentmodel.Connection) { c.LastBytesReceived = 200 })),
			[]string{"tcp v4 server 5000->40000 sent/recv 100/200, workload counted 100/300"}},
		{"reset failure", with(edit(40002, 5002, func(c *agentmodel.Connection) { c.TcpFailuresByErrCode = nil })),
			[]string{"reset (econnreset) client 40002->5002: no ECONNRESET failure (failures {})"}},
		{"reset connection missing", with(dropPorts(5003, 40003)), []string{"reset (epipe) server 5003->40003 not reported"}},
		{"tls not classified", with(edit(40006, 5006, func(c *agentmodel.Connection) { c.Protocol = nil })),
			[]string{"tls client 40006->5006 not classified as TLS (protocols [])"}},
		{"tls missing", with(dropPorts(5006, 40006)), []string{"tls server 5006->40006 not reported"}},
		{"refused counted twice", with(edit(40007, 5007, func(c *agentmodel.Connection) { c.TcpFailuresByErrCode[errnoECONNREFUSED] = 2 })),
			[]string{"2 refused connections, workload made 1"}},
		{"udp bytes", with(edit(40004, 5004, func(c *agentmodel.Connection) { c.LastBytesSent = 600 })),
			[]string{"udp-dual-stack client 40004->5004 sent/recv 600/300, workload counted 300/300"}},
		{"udp server missing", with(dropPorts(5004, 40004)), []string{"udp-dual-stack server 5004->40004 not reported"}},
		{"dns missing", with(dropPorts(40005, 53)), []string{"DNS client 40005->53 not reported"}},
		{"dns stats missing", with(edit(40005, 53, func(c *agentmodel.Connection) { c.DnsStatsByDomainOffsetByQueryType = nil })),
			[]string{
				"DNS client 40005->53: 0 answers in DNS stats {}, workload got 2",
				"DNS client 40005->53: no stats for localhost (have {})",
				"DNS client 40005->53: no stats for fentry-parity.invalid (have {})",
			}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, missingFromParityTotals(s, tt.totals))
		})
	}
}

func TestParityWorkloadIncomplete(t *testing.T) {
	s := paritySummary(t)
	s.DNS.Responses = 0
	s.TLS.Error = "tls: handshake failed"
	s.TCPReset[0].Seen = "none"
	s.TCPReset[1].Seen = "econnreset"
	assert.Equal(t, []string{
		"TLS: tls: handshake failed",
		"no answer to any of 2 DNS queries to the local resolver",
		`reset connection 40002->5002 (econnreset): client saw "none", want "reset"`,
		`reset connection 40003->5003 (epipe): client saw "econnreset", want "epipe"`,
	}, s.incomplete())
}

func TestParseParityWorkloadSummary(t *testing.T) {
	_, err := parseParityWorkloadSummary("Traceback (most recent call last):\n  ...")
	assert.Error(t, err)
	_, err = parseParityWorkloadSummary(`{"tcp": []}`)
	assert.ErrorContains(t, err, "no pid")
}
