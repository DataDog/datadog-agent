// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package npm

// Plain unit tests of the kprobe vs fentry parity comparison. They need no
// infrastructure and run in the Bazel test jobs (see BUILD.bazel).

import (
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

// tcpConn is a delta record of the loopback connection lport -> rport
func tcpConn(lport, rport int32, sent, recv uint64, closed uint32) *agentmodel.Connection {
	return &agentmodel.Connection{
		Pid:               parityTestPid,
		Type:              agentmodel.ConnectionType_tcp,
		Family:            agentmodel.ConnectionFamily_v4,
		Laddr:             &agentmodel.Addr{Ip: "127.0.0.1", Port: lport},
		Raddr:             &agentmodel.Addr{Ip: "127.0.0.1", Port: rport},
		LastBytesSent:     sent,
		LastBytesReceived: recv,
		LastTcpClosed:     closed,
		Direction:         agentmodel.ConnectionDirection_local,
		IntraHost:         true,
	}
}

// paritySummary is a workload that made one TCP exchange from port 40000 to 5000
func paritySummary() *parityWorkloadSummary {
	s, err := parseParityWorkloadSummary(`incidental output
{"pid": 4242, "tcp": [{"family": "v4", "lport": 40000, "rport": 5000, "sent": 300, "recv": 100}], "tcp_refused": 0, "tcp_reset": 0, "udp": [], "dns": {"queries": 0, "responses": 0}, "tls": {"connections": 0, "error": ""}}`) // the workload prints one line
	if err != nil {
		panic(err)
	}
	return s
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
	assert.Empty(t, missingFromParityTotals(paritySummary(), a))
	assert.Empty(t, missingFromParityTotals(paritySummary(), b))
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
				c.TcpFailuresByErrCode = map[uint32]uint32{111: 1, 32: 1}
				return parityPayload("b", nil, c)
			}(),
			wants: []string{"tcp v4 127.0.0.1:40000->127.0.0.1:5000 netns:0: tcp_failures_by_errno a={111:1} b={111:1 32:1}"},
		},
		{
			name: "direction",
			a:    parityPayload("a", nil, tcpConn(40000, 5000, 0, 0, 1)),
			b: func() *aggregator.Connections {
				c := tcpConn(40000, 5000, 0, 0, 1)
				c.Direction = agentmodel.ConnectionDirection_outgoing
				return parityPayload("b", nil, c)
			}(),
			wants: []string{"tcp v4 127.0.0.1:40000->127.0.0.1:5000 netns:0: direction a=[local] b=[outgoing]"},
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
			got := diffParityTotals("a", collectParityTotals(payloads, "a", parityTestPid), "b", collectParityTotals(payloads, "b", parityTestPid))
			assert.Equal(t, tt.wants, got)
		})
	}
}

func TestParityMissingWorkload(t *testing.T) {
	s := paritySummary()
	t.Run("nothing reported", func(t *testing.T) {
		assert.Equal(t, []string{
			"tcp client 127.0.0.1:40000->127.0.0.1:5000 not reported",
			"tcp server 127.0.0.1:5000->127.0.0.1:40000 not reported",
		}, missingFromParityTotals(s, parityTotals{}))
	})
	t.Run("not closed yet", func(t *testing.T) {
		totals := collectParityTotals([]*aggregator.Connections{
			parityPayload("a", nil, tcpConn(40000, 5000, 300, 100, 0), tcpConn(5000, 40000, 100, 300, 1)),
		}, "a", parityTestPid)
		assert.Equal(t, []string{"tcp client 127.0.0.1:40000->127.0.0.1:5000 not closed yet"}, missingFromParityTotals(s, totals))
	})
	t.Run("bytes differ from the workload's count", func(t *testing.T) {
		// both agents could agree on this and still be wrong
		totals := collectParityTotals([]*aggregator.Connections{
			parityPayload("a", nil, tcpConn(40000, 5000, 300, 100, 1), tcpConn(5000, 40000, 100, 200, 1)),
		}, "a", parityTestPid)
		assert.Equal(t, []string{"tcp server 127.0.0.1:5000->127.0.0.1:40000 sent/recv 100/200, workload counted 100/300"},
			missingFromParityTotals(s, totals))
	})
	t.Run("refused connections, UDP and DNS", func(t *testing.T) {
		s := paritySummary()
		s.TCP = nil
		s.TCPRefused = 2
		s.UDP = append(s.UDP, struct {
			Name      string `json:"name"`
			Datagrams int    `json:"datagrams"`
			Sent      uint64 `json:"sent"`
			Recv      uint64 `json:"recv"`
		}{Name: "udp4", Datagrams: 1, Sent: 100, Recv: 100})
		s.DNS.Responses = 1
		assert.Equal(t, []string{
			"0 refused connections, workload made 2",
			"0 UDP bytes sent, workload sent at least 200",
			"no DNS stats, workload got 1 responses",
		}, missingFromParityTotals(s, parityTotals{}))
	})
}

func TestParseParityWorkloadSummary(t *testing.T) {
	_, err := parseParityWorkloadSummary("Traceback (most recent call last):\n  ...")
	assert.Error(t, err)
	_, err = parseParityWorkloadSummary(`{"tcp": []}`)
	assert.ErrorContains(t, err, "no pid")
}
