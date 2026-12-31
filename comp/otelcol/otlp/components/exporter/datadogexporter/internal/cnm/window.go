// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package cnm

import (
	"cmp"
	"math"
	"net/netip"
	"slices"

	model "github.com/DataDog/agent-payload/v5/process"
	"go.opentelemetry.io/collector/pdata/pcommon"
)

// Linux's default net.ipv4.ip_local_port_range; DDOT can't read the host sysctl.
const (
	ephemeralPortMin = 32768
	ephemeralPortMax = 60999
)

// connKey identifies a connection from its local socket's point of view.
type connKey struct {
	proto  model.ConnectionType
	local  netip.AddrPort
	remote netip.AddrPort
}

// connAgg holds one connection's counters for the current window.
type connAgg struct {
	bytesSent, bytesRecv     uint64
	packetsSent, packetsRecv uint64
	retransmits              uint32
	established              uint32
	failures                 map[uint32]uint32
	rttSumMicros             float64
	rttCount                 uint64
	direction                model.ConnectionDirection
	directionFromRole        bool
	intraHost                bool
	socket                   bool // has TCP stats, which are socket-level
	flow                     bool // has flow counters
	translation              *model.IPTranslation
}

// setRole sets the direction from the TCP handshake role, which wins over flow direction.
func (c *connAgg) setRole(role string) {
	switch role {
	case roleClient:
		c.direction, c.directionFromRole = model.ConnectionDirection_outgoing, true
	case roleServer:
		c.direction, c.directionFromRole = model.ConnectionDirection_incoming, true
	}
}

// setFlowDirection sets the direction from OBI's flow direction ("request" means the flow's
// source initiated the connection), unless the handshake role already set it.
func (c *connAgg) setFlowDirection(direction string, localIsSrc bool) {
	if c.directionFromRole {
		return
	}
	switch {
	case direction == "request" && localIsSrc, direction == "response" && !localIsSrc:
		c.direction = model.ConnectionDirection_outgoing
	case direction == "request" && !localIsSrc, direction == "response" && localIsSrc:
		c.direction = model.ConnectionDirection_incoming
	}
}

func (c *connAgg) empty() bool {
	return c.bytesSent == 0 && c.bytesRecv == 0 && c.packetsSent == 0 && c.packetsRecv == 0 &&
		c.retransmits == 0 && c.established == 0 && len(c.failures) == 0 && c.rttCount == 0
}

type window struct {
	conns        map[connKey]*connAgg
	names        map[netip.Addr][]string
	flowAddrs    map[netip.Addr]struct{} // addresses seen on the wire
	missingAttrs map[string]struct{}     // needed attributes that points lacked
	unattributed int
}

func newWindow() *window {
	return &window{
		conns:        make(map[connKey]*connAgg),
		names:        make(map[netip.Addr][]string),
		flowAddrs:    make(map[netip.Addr]struct{}),
		missingAttrs: make(map[string]struct{}),
	}
}

// noteMissing records which of keys a point lacks, to warn about OBI's attribute selection.
func (w *window) noteMissing(attrs pcommon.Map, keys ...string) {
	for _, k := range keys {
		if _, ok := attrs.Get(k); !ok {
			w.missingAttrs[k] = struct{}{}
		}
	}
}

func (w *window) conn(k connKey) *connAgg {
	c, ok := w.conns[k]
	if !ok {
		c = &connAgg{}
		w.conns[k] = c
	}
	return c
}

// addName records the reverse-DNS name OBI attached to a remote endpoint. Endpoints with
// Kubernetes metadata are skipped, since their name is a workload name, not a domain.
func (w *window) addName(addr netip.Addr, attrs pcommon.Map, nameKey, k8sNameKey string) {
	name := stringOf(attrs, nameKey)
	if name == "" || name == addr.String() || stringOf(attrs, k8sNameKey) != "" {
		return
	}
	if !slices.Contains(w.names[addr], name) {
		w.names[addr] = append(w.names[addr], name)
	}
}

// record is one connection ready to encode.
type record struct {
	key connKey
	agg *connAgg
}

// pairNAT merges the two records a NAT'd TCP client connection leaves when OBI follows NAT:
// socket stats keyed by the address the client dialed, and flows keyed by the translated one.
// A dialed address that never appears on the wire is virtual, like a ClusterIP. Its
// socket-only record takes the flows of the one flow-only record with the same local
// endpoint and records the translation as system-probe does. It runs before records, which
// drops TCP records without socket data.
func (w *window) pairNAT() {
	socketOnly := make(map[netip.AddrPort][]connKey)
	flowOnly := make(map[netip.AddrPort][]connKey)
	for k, c := range w.conns {
		if k.proto != model.ConnectionType_tcp {
			continue
		}
		switch {
		case c.socket && !c.flow:
			if _, onWire := w.flowAddrs[k.remote.Addr()]; !onWire {
				socketOnly[k.local] = append(socketOnly[k.local], k)
			}
		case c.flow && !c.socket:
			flowOnly[k.local] = append(flowOnly[k.local], k)
		}
	}
	for local, sk := range socketOnly {
		fk := flowOnly[local]
		if len(sk) != 1 || len(fk) != 1 {
			continue
		}
		s, f := w.conns[sk[0]], w.conns[fk[0]]
		s.packetsSent += f.packetsSent
		s.packetsRecv += f.packetsRecv
		s.intraHost = s.intraHost || f.intraHost
		s.flow = true
		s.translation = &model.IPTranslation{
			ReplSrcIP:   fk[0].remote.Addr().String(),
			ReplSrcPort: int32(fk[0].remote.Port()),
			ReplDstIP:   local.Addr().String(),
			ReplDstPort: int32(local.Port()),
		}
		delete(w.conns, fk[0])
	}
}

// records returns the window's connections, sorted by remote then local endpoint. TCP
// connections only flows saw (e.g. SYN/RST to a closed port) are dropped, as system-probe
// never reports them.
func (w *window) records() []record {
	out := make([]record, 0, len(w.conns))
	for k, c := range w.conns {
		if !c.empty() && (k.proto != model.ConnectionType_tcp || c.socket) {
			out = append(out, record{key: k, agg: c})
		}
	}
	slices.SortFunc(out, func(a, b record) int {
		return cmp.Or(
			a.key.remote.Compare(b.key.remote),
			a.key.local.Compare(b.key.local),
			cmp.Compare(a.key.proto, b.key.proto),
		)
	})
	return out
}

func (r record) toProto() *model.Connection {
	c := &model.Connection{
		Laddr:                   &model.Addr{Ip: r.key.local.Addr().String(), Port: int32(r.key.local.Port())},
		Raddr:                   &model.Addr{Ip: r.key.remote.Addr().String(), Port: int32(r.key.remote.Port())},
		Family:                  model.ConnectionFamily_v4,
		Type:                    r.key.proto,
		IsLocalPortEphemeral:    model.EphemeralPortState_ephemeralFalse,
		LastBytesSent:           r.agg.bytesSent,
		LastBytesReceived:       r.agg.bytesRecv,
		LastPacketsSent:         r.agg.packetsSent,
		LastPacketsReceived:     r.agg.packetsRecv,
		LastRetransmits:         r.agg.retransmits,
		LastTcpEstablished:      r.agg.established,
		Direction:               r.agg.direction,
		IntraHost:               r.agg.intraHost,
		RouteIdx:                -1,
		TagsIdx:                 -1,
		LocalContainerTagsIndex: -1,
		ResolvConfIdx:           -1,
		RemoteServiceTagsIdx:    -1,
	}
	if r.key.local.Addr().Is6() {
		c.Family = model.ConnectionFamily_v6
	}
	if isEphemeral(r.key.local.Port()) {
		c.IsLocalPortEphemeral = model.EphemeralPortState_ephemeralTrue
	}
	if c.Direction == model.ConnectionDirection_unspecified {
		c.Direction = inferDirection(r.key.local.Port(), r.key.remote.Port())
	}
	if r.agg.rttCount > 0 {
		c.Rtt = uint32(min(r.agg.rttSumMicros/float64(r.agg.rttCount), float64(^uint32(0))))
	}
	if len(r.agg.failures) > 0 {
		c.TcpFailuresByErrCode = r.agg.failures
	}
	if r.key.proto == model.ConnectionType_tcp {
		c.LastTcpClosed = closedCount(r.agg)
	}
	c.IpTranslation = r.agg.translation
	return c
}

// closedCount counts closed TCP connections. OBI emits one RTT sample when each connected
// socket closes, and a failure for each failed attempt. A failure on a record with RTT
// samples was one of those closes, so failures count only where no connected socket closed.
func closedCount(c *connAgg) uint32 {
	if c.rttCount > 0 {
		return uint32(min(c.rttCount, math.MaxUint32))
	}
	var n uint32
	for _, v := range c.failures {
		n = satAdd32(n, uint64(v))
	}
	return n
}

func isEphemeral(port uint16) bool {
	return port >= ephemeralPortMin && port <= ephemeralPortMax
}

// inferDirection guesses the direction OBI gave no role or flow direction for, as with UDP: a
// fixed local port facing an ephemeral remote one is a server. Like system-probe, the rest is
// outgoing.
func inferDirection(local, remote uint16) model.ConnectionDirection {
	if local != 0 && !isEphemeral(local) && isEphemeral(remote) {
		return model.ConnectionDirection_incoming
	}
	return model.ConnectionDirection_outgoing
}

// clientWithoutPort reports whether a TCP stat whose local port is unknown is still
// attributable, as the client end: a server end without its port would invent a service.
func clientWithoutPort(remote uint16, role string) bool {
	switch role {
	case roleClient:
		return true
	case roleServer:
		return false
	default:
		return !isEphemeral(remote)
	}
}
