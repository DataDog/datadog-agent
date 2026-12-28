// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package cnm

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"testing"
	"testing/synctest"
	"time"

	model "github.com/DataDog/agent-payload/v5/process"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/pmetric"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

const (
	nodeIP   = "10.0.0.1"
	remoteIP = "10.0.9.9"
)

type fakeSubmitter struct {
	payloads [][]byte
	headers  []http.Header
	err      error
}

func (f *fakeSubmitter) SubmitConnections(payloads [][]byte, headers http.Header) error {
	f.payloads = append(f.payloads, payloads...)
	f.headers = append(f.headers, headers)
	return f.err
}

func (f *fakeSubmitter) messages(t *testing.T) []*model.CollectorConnections {
	t.Helper()
	out := make([]*model.CollectorConnections, 0, len(f.payloads))
	for _, p := range f.payloads {
		msg, err := model.DecodeMessage(p)
		require.NoError(t, err)
		assert.Equal(t, model.MessageType(model.TypeCollectorConnections), msg.Header.Type)
		// The CNM pipeline only processes this encoding.
		assert.Equal(t, model.MessageEncodingZstd1xPB, msg.Header.Encoding)
		cc, ok := msg.Body.(*model.CollectorConnections)
		require.True(t, ok)
		out = append(out, cc)
	}
	return out
}

func newTestAssembler(t *testing.T, sub Submitter, maxPerMessage int) *Assembler {
	t.Helper()
	a, err := NewAssembler(Settings{
		Interval:           time.Hour,
		MaxConnsPerMessage: maxPerMessage,
		Hostname:           func(context.Context) (string, error) { return "test-host", nil },
		Submitter:          sub,
	})
	require.NoError(t, err)
	return a
}

// metricsBuilder builds OBI-shaped OTLP metrics.
type metricsBuilder struct {
	t  *testing.T
	md pmetric.Metrics
	ms pmetric.MetricSlice
}

func newMetrics(t *testing.T) *metricsBuilder {
	md := pmetric.NewMetrics()
	sm := md.ResourceMetrics().AppendEmpty().ScopeMetrics().AppendEmpty()
	sm.Scope().SetName("go.opentelemetry.io/obi")
	return &metricsBuilder{t: t, md: md, ms: sm.Metrics()}
}

func (b *metricsBuilder) sum(name string, temporality pmetric.AggregationTemporality, value float64, attrs map[string]any) *metricsBuilder {
	return b.sumAt(name, temporality, 0, value, attrs)
}

func (b *metricsBuilder) sumAt(name string, temporality pmetric.AggregationTemporality, start pcommon.Timestamp, value float64, attrs map[string]any) *metricsBuilder {
	m := b.ms.AppendEmpty()
	m.SetName(name)
	s := m.SetEmptySum()
	s.SetIsMonotonic(true)
	s.SetAggregationTemporality(temporality)
	dp := s.DataPoints().AppendEmpty()
	dp.SetStartTimestamp(start)
	dp.SetDoubleValue(value)
	require.NoError(b.t, dp.Attributes().FromRaw(attrs))
	return b
}

func (b *metricsBuilder) rtt(sumSeconds float64, count uint64, attrs map[string]any) *metricsBuilder {
	m := b.ms.AppendEmpty()
	m.SetName(metricTCPRTT)
	h := m.SetEmptyHistogram()
	h.SetAggregationTemporality(pmetric.AggregationTemporalityDelta)
	dp := h.DataPoints().AppendEmpty()
	dp.SetSum(sumSeconds)
	dp.SetCount(count)
	require.NoError(b.t, dp.Attributes().FromRaw(attrs))
	return b
}

// flow returns the attributes of a UDP flow, whose bytes come from flows; TCP bytes come from
// obi.stat.tcp.io (see tcp).
func flow(src string, srcPort int, dst string, dstPort int, direction string, extra map[string]any) map[string]any {
	attrs := map[string]any{
		attrOBIIP:      nodeIP,
		attrTransport:  "UDP",
		attrSrcAddress: src,
		attrSrcPort:    srcPort,
		attrDstAddress: dst,
		attrDstPort:    dstPort,
		attrDirection:  direction,
	}
	for k, v := range extra {
		attrs[k] = v
	}
	return attrs
}

// tcp turns flow attributes into a TCP flow's.
func tcp(attrs map[string]any) map[string]any {
	attrs[attrTransport] = "TCP"
	return attrs
}

func stat(src string, srcPort int, dst string, dstPort int, role string, extra map[string]any) map[string]any {
	attrs := map[string]any{
		attrOBIIP:      nodeIP,
		attrSrcAddress: src,
		attrSrcPort:    srcPort,
		attrDstAddress: dst,
		attrDstPort:    dstPort,
		attrRole:       role,
	}
	for k, v := range extra {
		attrs[k] = v
	}
	return attrs
}

const delta = pmetric.AggregationTemporalityDelta

func TestIsCNMMetric(t *testing.T) {
	assert.True(t, IsCNMMetric(metricFlowBytes))
	assert.True(t, IsCNMMetric("obi.network.inter.zone.bytes"))
	assert.True(t, IsCNMMetric(metricTCPRTT))
	assert.False(t, IsCNMMetric("http.server.request.duration"))
	assert.False(t, IsCNMMetric("obi.stat.other"))
}

func TestCrossNodeConnectionPairsDirectionalFlows(t *testing.T) {
	sub := &fakeSubmitter{}
	a := newTestAssembler(t, sub, 600)
	a.ConsumeMetrics(newMetrics(t).
		sum(metricFlowBytes, delta, 1000, flow(nodeIP, 40000, remoteIP, 80, "request", nil)).
		sum(metricFlowPackets, delta, 10, flow(nodeIP, 40000, remoteIP, 80, "request", nil)).
		sum(metricFlowBytes, delta, 5000, flow(remoteIP, 80, nodeIP, 40000, "response", nil)).
		sum(metricFlowPackets, delta, 8, flow(remoteIP, 80, nodeIP, 40000, "response", nil)).md)
	require.NoError(t, a.Flush(context.Background()))

	msgs := sub.messages(t)
	require.Len(t, msgs, 1)
	cc := msgs[0]
	assert.Equal(t, "test-host", cc.HostName)
	assert.Equal(t, int32(1), cc.GroupId)
	assert.Equal(t, int32(1), cc.GroupSize)
	assert.True(t, cc.AgentConfiguration.NpmEnabled)
	require.Len(t, cc.Connections, 1)
	c := cc.Connections[0]
	assert.Equal(t, &model.Addr{Ip: nodeIP, Port: 40000}, c.Laddr)
	assert.Equal(t, &model.Addr{Ip: remoteIP, Port: 80}, c.Raddr)
	assert.Equal(t, model.ConnectionType_udp, c.Type)
	assert.Equal(t, model.ConnectionFamily_v4, c.Family)
	assert.Equal(t, model.ConnectionDirection_outgoing, c.Direction)
	assert.Equal(t, model.EphemeralPortState_ephemeralTrue, c.IsLocalPortEphemeral)
	assert.Equal(t, uint64(1000), c.LastBytesSent)
	assert.Equal(t, uint64(5000), c.LastBytesReceived)
	assert.Equal(t, uint64(10), c.LastPacketsSent)
	assert.Equal(t, uint64(8), c.LastPacketsReceived)
	assert.False(t, c.IntraHost)
	assert.Equal(t, int32(-1), c.TagsIdx)
	assert.Equal(t, int32(-1), c.RouteIdx)
}

func TestSameNodePodsProduceBothEnds(t *testing.T) {
	const client, server = "10.244.0.5", "10.244.0.6"
	pods := map[string]any{attrK8sSrcNodeIP: nodeIP, attrK8sDstNodeIP: nodeIP}
	sub := &fakeSubmitter{}
	a := newTestAssembler(t, sub, 600)
	a.ConsumeMetrics(newMetrics(t).
		sum(metricFlowBytes, delta, 300, flow(client, 50000, server, 8080, "request", pods)).
		sum(metricFlowBytes, delta, 700, flow(server, 8080, client, 50000, "response", pods)).md)
	require.NoError(t, a.Flush(context.Background()))

	conns := sub.messages(t)[0].Connections
	require.Len(t, conns, 2)
	byLocal := map[string]*model.Connection{}
	for _, c := range conns {
		byLocal[c.Laddr.Ip] = c
		assert.True(t, c.IntraHost)
	}
	assert.Equal(t, model.ConnectionDirection_outgoing, byLocal[client].Direction)
	assert.Equal(t, uint64(300), byLocal[client].LastBytesSent)
	assert.Equal(t, uint64(700), byLocal[client].LastBytesReceived)
	assert.Equal(t, model.ConnectionDirection_incoming, byLocal[server].Direction)
	assert.Equal(t, uint64(700), byLocal[server].LastBytesSent)
	assert.Equal(t, uint64(300), byLocal[server].LastBytesReceived)
	assert.Equal(t, model.EphemeralPortState_ephemeralFalse, byLocal[server].IsLocalPortEphemeral)
}

func TestTCPStatsJoinConnection(t *testing.T) {
	sub := &fakeSubmitter{}
	a := newTestAssembler(t, sub, 600)
	a.ConsumeMetrics(newMetrics(t).
		// The flow says "response" from the local side, but the handshake role wins.
		sum(metricFlowBytes, delta, 100, tcp(flow(nodeIP, 40000, remoteIP, 443, "response", nil))).
		sum(metricFlowPackets, delta, 4, tcp(flow(nodeIP, 40000, remoteIP, 443, "response", nil))).
		sum(metricTCPIO, delta, 600, stat(nodeIP, 40000, remoteIP, 443, "client", map[string]any{attrIODirection: "transmit"})).
		sum(metricTCPIO, delta, 50, stat(nodeIP, 40000, remoteIP, 443, "client", map[string]any{attrIODirection: "receive"})).
		sum(metricTCPRetransmits, delta, 3, stat(nodeIP, 40000, remoteIP, 443, "client", nil)).
		sum(metricTCPSuccessful, delta, 1, stat(nodeIP, 40000, remoteIP, 443, "client", nil)).
		sum(metricTCPFailed, delta, 2, stat(nodeIP, 40000, remoteIP, 443, "client", map[string]any{attrReason: "refused"})).
		sum(metricTCPFailed, delta, 1, stat(nodeIP, 40000, remoteIP, 443, "client", map[string]any{attrReason: "unknown"})).
		sum(metricTCPFailed, delta, 4, stat(nodeIP, 40000, remoteIP, 443, "client", map[string]any{attrReason: "other"})).
		rtt(0.006, 3, stat(nodeIP, 40000, remoteIP, 443, "client", nil)).md)
	require.NoError(t, a.Flush(context.Background()))

	conns := sub.messages(t)[0].Connections
	require.Len(t, conns, 1)
	c := conns[0]
	assert.Equal(t, model.ConnectionDirection_outgoing, c.Direction)
	// Payload bytes come from the socket; the flow's bytes, which count headers, don't.
	assert.Equal(t, uint64(600), c.LastBytesSent)
	assert.Equal(t, uint64(50), c.LastBytesReceived)
	assert.Equal(t, uint64(4), c.LastPacketsSent)
	assert.Equal(t, uint32(3), c.LastRetransmits)
	assert.Equal(t, uint32(1), c.LastTcpEstablished)
	assert.Equal(t, map[uint32]uint32{111: 2, 125: 1}, c.TcpFailuresByErrCode)
	assert.Equal(t, uint32(2000), c.Rtt) // 6 ms over 3 samples, in µs
	assert.Equal(t, uint32(0), c.RttVar)
}

func TestFailedConnectionWithoutTrafficIsReported(t *testing.T) {
	sub := &fakeSubmitter{}
	a := newTestAssembler(t, sub, 600)
	a.ConsumeMetrics(newMetrics(t).
		sum(metricTCPFailed, delta, 1, stat(nodeIP, 41000, remoteIP, 9, "client", map[string]any{attrReason: "timed-out"})).md)
	require.NoError(t, a.Flush(context.Background()))

	conns := sub.messages(t)[0].Connections
	require.Len(t, conns, 1)
	assert.Equal(t, map[uint32]uint32{110: 1}, conns[0].TcpFailuresByErrCode)
	assert.Equal(t, uint32(1), conns[0].LastTcpClosed)
}

func TestDirectionWithoutRoleFollowsPorts(t *testing.T) {
	sub := &fakeSubmitter{}
	a := newTestAssembler(t, sub, 600)
	a.ConsumeMetrics(newMetrics(t).
		sum(metricFlowBytes, delta, 100, flow(remoteIP, 46001, nodeIP, 9000, "", nil)).
		sum(metricFlowBytes, delta, 50, flow(nodeIP, 46002, remoteIP, 53, "", nil)).md)
	require.NoError(t, a.Flush(context.Background()))

	byPort := map[int32]*model.Connection{}
	for _, c := range sub.messages(t)[0].Connections {
		byPort[c.Laddr.Port] = c
	}
	require.Len(t, byPort, 2)
	assert.Equal(t, model.ConnectionDirection_incoming, byPort[9000].Direction)
	assert.Equal(t, model.ConnectionDirection_outgoing, byPort[46002].Direction)
}

func TestTCPStatsWithoutLocalPortKeepOnlyClientEnds(t *testing.T) {
	sub := &fakeSubmitter{}
	a := newTestAssembler(t, sub, 600)
	a.ConsumeMetrics(newMetrics(t).
		sum(metricTCPFailed, delta, 1, stat(nodeIP, 0, remoteIP, 443, "client", map[string]any{attrReason: "refused"})).
		sum(metricTCPFailed, delta, 1, stat(nodeIP, 0, remoteIP, 52000, "server", map[string]any{attrReason: "reset"})).
		rtt(0.001, 1, stat(nodeIP, 0, remoteIP, 6443, "", nil)).
		rtt(0.001, 1, stat(nodeIP, 0, remoteIP, 51000, "server", nil)).
		rtt(0.001, 1, stat(nodeIP, 0, remoteIP, 50156, "", nil)).md)
	require.NoError(t, a.Flush(context.Background()))

	remotePorts := map[int32]bool{}
	for _, c := range sub.messages(t)[0].Connections {
		remotePorts[c.Raddr.Port] = true
		assert.Equal(t, model.ConnectionDirection_outgoing, c.Direction)
	}
	assert.Equal(t, map[int32]bool{443: true, 6443: true}, remotePorts)
}

func TestTCPFlowsWithoutSocketDataAreDropped(t *testing.T) {
	sub := &fakeSubmitter{}
	a := newTestAssembler(t, sub, 600)
	a.ConsumeMetrics(newMetrics(t).
		// SYN and RST to a closed port: packets on the wire, no socket.
		sum(metricFlowPackets, delta, 2, tcp(flow(nodeIP, 40000, remoteIP, 9999, "request", nil))).
		sum(metricFlowBytes, delta, 50, flow(nodeIP, 5000, remoteIP, 53, "request", nil)).md)
	require.NoError(t, a.Flush(context.Background()))

	conns := sub.messages(t)[0].Connections
	require.Len(t, conns, 1)
	assert.Equal(t, model.ConnectionType_udp, conns[0].Type)
}

// natClient feeds a client connection to a ClusterIP that kube-proxy translated to a pod on
// another node: socket stats name the ClusterIP, flows the pod.
func natClient(b *metricsBuilder) *metricsBuilder {
	const clusterIP = "10.96.0.10"
	return b.
		sum(metricFlowPackets, delta, 7, tcp(flow(nodeIP, 40000, remoteIP, 8080, "request", nil))).
		sum(metricFlowPackets, delta, 5, tcp(flow(remoteIP, 8080, nodeIP, 40000, "response", nil))).
		sum(metricTCPIO, delta, 300, stat(nodeIP, 40000, clusterIP, 80, "client", map[string]any{attrIODirection: "transmit"})).
		sum(metricTCPIO, delta, 900, stat(nodeIP, 40000, clusterIP, 80, "client", map[string]any{attrIODirection: "receive"})).
		sum(metricTCPSuccessful, delta, 1, stat(nodeIP, 40000, clusterIP, 80, "client", nil))
}

func TestNATClientRecordsArePaired(t *testing.T) {
	sub := &fakeSubmitter{}
	a := newTestAssembler(t, sub, 600)
	a.ConsumeMetrics(natClient(newMetrics(t)).md)
	require.NoError(t, a.Flush(context.Background()))

	conns := sub.messages(t)[0].Connections
	require.Len(t, conns, 1)
	c := conns[0]
	assert.Equal(t, &model.Addr{Ip: nodeIP, Port: 40000}, c.Laddr)
	assert.Equal(t, &model.Addr{Ip: "10.96.0.10", Port: 80}, c.Raddr)
	assert.Equal(t, uint64(300), c.LastBytesSent)
	assert.Equal(t, uint64(900), c.LastBytesReceived)
	assert.Equal(t, uint64(7), c.LastPacketsSent)
	assert.Equal(t, uint64(5), c.LastPacketsReceived)
	assert.Equal(t, uint32(1), c.LastTcpEstablished)
	assert.Equal(t, &model.IPTranslation{ReplSrcIP: remoteIP, ReplSrcPort: 8080, ReplDstIP: nodeIP, ReplDstPort: 40000}, c.IpTranslation)
}

func TestNATPairingSkipsAmbiguousCases(t *testing.T) {
	for name, extra := range map[string]func(*metricsBuilder) *metricsBuilder{
		// A dialed address seen on the wire isn't virtual.
		"dialed address on the wire": func(b *metricsBuilder) *metricsBuilder {
			return b.sum(metricFlowBytes, delta, 40, flow(nodeIP, 5353, "10.96.0.10", 53, "request", nil))
		},
		"two translated candidates": func(b *metricsBuilder) *metricsBuilder {
			return b.sum(metricFlowPackets, delta, 3, tcp(flow(nodeIP, 40000, "10.0.9.8", 8080, "request", nil)))
		},
	} {
		t.Run(name, func(t *testing.T) {
			sub := &fakeSubmitter{}
			a := newTestAssembler(t, sub, 600)
			a.ConsumeMetrics(extra(natClient(newMetrics(t))).md)
			require.NoError(t, a.Flush(context.Background()))

			var tcpConns []*model.Connection
			for _, c := range sub.messages(t)[0].Connections {
				if c.Type == model.ConnectionType_tcp {
					tcpConns = append(tcpConns, c)
				}
			}
			require.Len(t, tcpConns, 1)
			assert.Equal(t, "10.96.0.10", tcpConns[0].Raddr.Ip)
			assert.Nil(t, tcpConns[0].IpTranslation)
			assert.Zero(t, tcpConns[0].LastPacketsSent)
		})
	}
}

func TestClosedCounts(t *testing.T) {
	sub := &fakeSubmitter{}
	a := newTestAssembler(t, sub, 600)
	a.ConsumeMetrics(newMetrics(t).
		// Two connected sockets closed, one of them on a reset.
		rtt(0.002, 2, stat(nodeIP, 40010, remoteIP, 443, "client", nil)).
		sum(metricTCPFailed, delta, 1, stat(nodeIP, 40010, remoteIP, 443, "client", map[string]any{attrReason: "reset"})).
		// Three attempts that never connected.
		sum(metricTCPFailed, delta, 3, stat(nodeIP, 40011, remoteIP, 443, "client", map[string]any{attrReason: "refused"})).
		// Still open.
		sum(metricTCPSuccessful, delta, 1, stat(nodeIP, 40012, remoteIP, 443, "client", nil)).md)
	require.NoError(t, a.Flush(context.Background()))

	closed := map[int32]uint32{}
	for _, c := range sub.messages(t)[0].Connections {
		closed[c.Laddr.Port] = c.LastTcpClosed
	}
	assert.Equal(t, map[int32]uint32{40010: 2, 40011: 3, 40012: 0}, closed)
}

// fakeContainers resolves local endpoints to containers and counts tag lookups.
type fakeContainers struct {
	endpoints map[netip.AddrPort]string
	tags      map[string][]string
	tagCalls  map[string]int
}

func (f *fakeContainers) ContainerForEndpoint(ep netip.AddrPort) (string, bool) {
	id, ok := f.endpoints[ep]
	return id, ok
}

func (f *fakeContainers) ContainerTags(id string) []string {
	f.tagCalls[id]++
	return f.tags[id]
}

func TestContainersFromResolver(t *testing.T) {
	const client, server = "10.244.0.5", "10.244.0.6"
	pods := map[string]any{attrK8sSrcNodeIP: nodeIP, attrK8sDstNodeIP: nodeIP}
	ep := netip.MustParseAddrPort
	containers := &fakeContainers{
		endpoints: map[netip.AddrPort]string{
			ep(client + ":50000"): "c-client",
			ep(client + ":50001"): "c-client",
			ep(server + ":8080"):  "c-server",
			ep(remoteIP + ":80"):  "c-remote",
		},
		tags:     map[string][]string{"c-server": {"kube_namespace:cnm", "pod_name:server"}},
		tagCalls: map[string]int{},
	}
	sub := &fakeSubmitter{}
	a := newTestAssembler(t, sub, 600)
	a.SetContainerResolver(containers)
	a.ConsumeMetrics(newMetrics(t).
		sum(metricFlowBytes, delta, 300, flow(client, 50000, server, 8080, "request", pods)).
		sum(metricFlowBytes, delta, 200, flow(client, 50001, server, 8080, "request", pods)).
		sum(metricFlowBytes, delta, 100, flow(nodeIP, 40000, remoteIP, 80, "request", nil)).md)
	require.NoError(t, a.Flush(context.Background()))

	cc := sub.messages(t)[0]
	byEnds := map[string]*model.Connection{}
	for _, c := range cc.Connections {
		byEnds[fmt.Sprintf("%s:%d>%s:%d", c.Laddr.Ip, c.Laddr.Port, c.Raddr.Ip, c.Raddr.Port)] = c
	}
	require.Len(t, byEnds, 5)

	clientEnd := byEnds[client+":50000>"+server+":8080"]
	assert.Equal(t, "c-client", clientEnd.Laddr.ContainerId)
	assert.Equal(t, "c-server", clientEnd.Raddr.ContainerId)
	assert.Equal(t, int32(-1), clientEnd.LocalContainerTagsIndex, "c-client has no tags")

	serverEnd := byEnds[server+":8080>"+client+":50000"]
	assert.Equal(t, "c-server", serverEnd.Laddr.ContainerId)
	assert.Equal(t, "c-client", serverEnd.Raddr.ContainerId)
	assert.Equal(t, []string{"kube_namespace:cnm", "pod_name:server"}, cc.GetTags(int(serverEnd.LocalContainerTagsIndex)))
	assert.Equal(t, serverEnd.LocalContainerTagsIndex, byEnds[server+":8080>"+client+":50001"].LocalContainerTagsIndex)
	assert.Equal(t, 1, containers.tagCalls["c-server"], "tags are looked up once per message")

	// A peer on another node isn't this host's, even if the resolver knows the address.
	crossNode := byEnds[nodeIP+":40000>"+remoteIP+":80"]
	assert.Empty(t, crossNode.Laddr.ContainerId)
	assert.Empty(t, crossNode.Raddr.ContainerId)
	assert.Equal(t, int32(-1), crossNode.LocalContainerTagsIndex)
}

func TestCumulativeCountersBecomeDeltas(t *testing.T) {
	cumulative := pmetric.AggregationTemporalityCumulative
	attrs := flow(nodeIP, 40000, remoteIP, 80, "request", nil)
	sub := &fakeSubmitter{}
	a := newTestAssembler(t, sub, 600)

	// The first point only sets the baseline.
	a.ConsumeMetrics(newMetrics(t).sumAt(metricFlowBytes, cumulative, 1, 1000, attrs).md)
	require.NoError(t, a.Flush(context.Background()))
	assert.Empty(t, sub.payloads)

	a.ConsumeMetrics(newMetrics(t).sumAt(metricFlowBytes, cumulative, 1, 1500, attrs).md)
	require.NoError(t, a.Flush(context.Background()))
	// A new start time is a reset: the whole value is new.
	a.ConsumeMetrics(newMetrics(t).sumAt(metricFlowBytes, cumulative, 2, 200, attrs).md)
	require.NoError(t, a.Flush(context.Background()))

	msgs := sub.messages(t)
	require.Len(t, msgs, 2)
	assert.Equal(t, uint64(500), msgs[0].Connections[0].LastBytesSent)
	assert.Equal(t, uint64(200), msgs[1].Connections[0].LastBytesSent)
	assert.Equal(t, int32(2), msgs[1].GroupId)
}

func TestCumulativeFirstPointCountsWhenSeriesIsNew(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cumulative := pmetric.AggregationTemporalityCumulative
		existing := flow(nodeIP, 40000, remoteIP, 80, "request", nil)
		split := flow(nodeIP, 40001, remoteIP, 80, "request", nil)
		short := flow(nodeIP, 40002, remoteIP, 80, "request", nil)
		sub := &fakeSubmitter{}
		a := newTestAssembler(t, sub, 600)

		// The producer's first export can hold history from before the assembler started, even
		// when it arrives split across calls.
		a.ConsumeMetrics(newMetrics(t).sumAt(metricFlowBytes, cumulative, 1, 1000, existing).md)
		a.ConsumeMetrics(newMetrics(t).sumAt(metricFlowBytes, cumulative, 1, 2000, split).md)
		// A series missing from the producer's earlier exports is new, so all of it counts.
		time.Sleep(10 * time.Second)
		a.ConsumeMetrics(newMetrics(t).
			sumAt(metricFlowBytes, cumulative, 1, 1000, existing).
			sumAt(metricFlowBytes, cumulative, 1, 2000, split).
			sumAt(metricFlowBytes, cumulative, 1, 300, short).md)
		require.NoError(t, a.Flush(context.Background()))

		conns := sub.messages(t)[0].Connections
		require.Len(t, conns, 1)
		assert.Equal(t, int32(40002), conns[0].Laddr.Port)
		assert.Equal(t, uint64(300), conns[0].LastBytesSent)
	})
}

func TestCumulativeFirstPointCountsWhenProducerStartedLater(t *testing.T) {
	sub := &fakeSubmitter{}
	a := newTestAssembler(t, sub, 600)
	start := pcommon.NewTimestampFromTime(a.startTime.Add(time.Second))
	attrs := flow(nodeIP, 40000, remoteIP, 80, "request", nil)
	a.ConsumeMetrics(newMetrics(t).sumAt(metricFlowBytes, pmetric.AggregationTemporalityCumulative, start, 700, attrs).md)
	require.NoError(t, a.Flush(context.Background()))

	conns := sub.messages(t)[0].Connections
	require.Len(t, conns, 1)
	assert.Equal(t, uint64(700), conns[0].LastBytesSent)
}

func TestFlowsWithoutLocalEndpointAreSkipped(t *testing.T) {
	sub := &fakeSubmitter{}
	a := newTestAssembler(t, sub, 600)
	attrs := flow("192.168.1.1", 40000, "192.168.1.2", 80, "request", nil)
	delete(attrs, attrOBIIP)
	a.ConsumeMetrics(newMetrics(t).sum(metricFlowBytes, delta, 1000, attrs).md)
	require.NoError(t, a.Flush(context.Background()))
	assert.Empty(t, sub.payloads)
}

func TestMissingOBIAttributesWarnOnce(t *testing.T) {
	core, logs := observer.New(zap.WarnLevel)
	sub := &fakeSubmitter{}
	a, err := NewAssembler(Settings{
		Interval:           time.Hour,
		MaxConnsPerMessage: 600,
		Hostname:           func(context.Context) (string, error) { return "test-host", nil },
		Submitter:          sub,
		Logger:             zap.New(core),
	})
	require.NoError(t, err)
	for range 2 {
		// OBI's default attribute selection: flows without transport, addresses or ports, and
		// stats without ports or the handshake role.
		a.ConsumeMetrics(newMetrics(t).
			sum(metricFlowBytes, delta, 100, map[string]any{attrOBIIP: nodeIP}).
			sum(metricTCPRetransmits, delta, 1, map[string]any{attrSrcAddress: nodeIP, attrDstAddress: remoteIP}).md)
		require.NoError(t, a.Flush(context.Background()))
	}

	assert.Empty(t, sub.payloads)
	require.Equal(t, 1, logs.Len())
	assert.Equal(t, []any{attrDstAddress, attrDstPort, attrRole, attrSrcAddress, attrSrcPort, attrTransport}, logs.All()[0].ContextMap()["attributes"])
}

func TestBatchingSharesGroup(t *testing.T) {
	sub := &fakeSubmitter{}
	a := newTestAssembler(t, sub, 2)
	b := newMetrics(t)
	for port := 40000; port < 40005; port++ {
		b.sum(metricFlowBytes, delta, 10, flow(nodeIP, port, remoteIP, 80, "request", nil))
	}
	a.ConsumeMetrics(b.md)
	require.NoError(t, a.Flush(context.Background()))

	msgs := sub.messages(t)
	require.Len(t, msgs, 3)
	total := 0
	for _, cc := range msgs {
		assert.Equal(t, int32(1), cc.GroupId)
		assert.Equal(t, int32(3), cc.GroupSize)
		total += len(cc.Connections)
	}
	assert.Equal(t, 5, total)
	require.Len(t, sub.headers, 1)
	h := sub.headers[0]
	assert.Equal(t, "test-host", h.Get(headerHostname))
	assert.Equal(t, protobufContentType, h.Get(headerContentType))
	assert.NotEmpty(t, h.Get(headerTimestamp))
}

func TestReverseDNSNamesForRemoteEndpoints(t *testing.T) {
	const external = "52.1.2.3"
	sub := &fakeSubmitter{}
	a := newTestAssembler(t, sub, 600)
	a.ConsumeMetrics(newMetrics(t).
		sum(metricFlowBytes, delta, 10, flow(nodeIP, 40000, external, 443, "request", map[string]any{attrDstName: "api.example.com"})).
		// A Kubernetes workload name is not a domain.
		sum(metricFlowBytes, delta, 10, flow(nodeIP, 40001, remoteIP, 80, "request", map[string]any{attrDstName: "frontend", attrK8sDstName: "frontend-abc"})).md)
	require.NoError(t, a.Flush(context.Background()))

	cc := sub.messages(t)[0]
	// GetDNS returns the first name, then any additional names.
	first, more, err := cc.GetDNS(&model.Addr{Ip: external})
	require.NoError(t, err)
	assert.Equal(t, "api.example.com", first)
	assert.Empty(t, more)
	// No entry: the lookup table reports offset -1.
	offset, _, err := model.GetDNSV2(cc.EncodedDnsLookups, remoteIP)
	require.NoError(t, err)
	assert.Equal(t, int32(-1), offset)
}

func TestFlushSkipsEmptyWindowAndReportsErrors(t *testing.T) {
	sub := &fakeSubmitter{}
	a := newTestAssembler(t, sub, 600)
	require.NoError(t, a.Flush(context.Background()))
	assert.Empty(t, sub.payloads)

	a.set.Hostname = func(context.Context) (string, error) { return "", errors.New("no hostname") }
	a.ConsumeMetrics(newMetrics(t).sum(metricFlowBytes, delta, 10, flow(nodeIP, 40000, remoteIP, 80, "request", nil)).md)
	assert.ErrorContains(t, a.Flush(context.Background()), "no hostname")
	assert.Empty(t, sub.payloads)
}

func TestShutdownFlushesWithoutStart(t *testing.T) {
	sub := &fakeSubmitter{}
	a := newTestAssembler(t, sub, 600)
	a.ConsumeMetrics(newMetrics(t).sum(metricFlowBytes, delta, 10, flow(nodeIP, 40000, remoteIP, 80, "request", nil)).md)
	require.NoError(t, a.Shutdown(context.Background()))
	assert.Len(t, sub.payloads, 1)
}

func TestNewAssemblerValidatesSettings(t *testing.T) {
	_, err := NewAssembler(Settings{Interval: time.Second, MaxConnsPerMessage: 1, Hostname: func(context.Context) (string, error) { return "", nil }})
	assert.ErrorContains(t, err, "no submitter")
	_, err = NewAssembler(Settings{Interval: time.Second, MaxConnsPerMessage: 1, Submitter: &fakeSubmitter{}})
	assert.ErrorContains(t, err, "no hostname provider")
	_, err = NewAssembler(Settings{MaxConnsPerMessage: 1, Submitter: &fakeSubmitter{}, Hostname: func(context.Context) (string, error) { return "", nil }})
	assert.ErrorContains(t, err, "invalid interval")
}
