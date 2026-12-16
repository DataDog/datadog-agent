// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && bpf

package tracer

import (
	"math"
	"net/netip"
	"strings"
	"time"

	"go4.org/intern"

	"github.com/DataDog/datadog-agent/pkg/network"
)

// streamLifetimeSlack widens a connection's lifetime bounds when checking that a stream opened while it was open.
// Both sides are bpf_ktime_get_ns, and an application connection's stats are created at tcp_finish_connect,
// before the proxy can accept it and send the CONNECT, so this only absorbs merges of a socket's records
// that keep one record's duration with another's last update.
const streamLifetimeSlack = uint64(100 * time.Millisecond)

// endpointKey is an ip:port in a network namespace.
type endpointKey struct {
	netns uint32
	addr  netip.Addr
	port  uint16
}

// appConnRef is an application connection a stream may carry: its container and the bounds of its lifetime, in
// bpf ktime nanoseconds, when they're known.
type appConnRef struct {
	container *intern.Value
	lifetime  connLifetime
}

// connLifetime bounds the interval a connection was open. The bounds may be wider than the connection's actual
// lifetime, never narrower, so a stream outside them can't belong to it.
type connLifetime struct {
	known    bool
	from, to uint64
}

// lifetimeOf returns bounds for the interval c was open, from its ktime fields:
//
//   - An open connection's Duration still holds the ktime its stats were created at (the eBPF conn_stats entry,
//     created at tcp_finish_connect or inet_csk_accept), and it's open until now.
//   - The eBPF close path turns Duration into the elapsed time, and LastUpdateEpoch is the last send or receive,
//     not the close. So the start is in [last-Duration, last] and the close in [last, last+Duration].
//
// A closed connection merged with its own active record stays closed, so IsClosed says which of the two Duration
// holds. Rolled-up connections (an outgoing one with its source port zeroed) keep one connection's Duration with
// another's last update, and connections closed by expiry in userspace keep the creation ktime; the first is
// reported unknown, and the second gives bounds wider than its lifetime, as do missing or inconsistent fields.
func lifetimeOf(c *network.ConnectionStats) connLifetime {
	last, d := c.LastUpdateEpoch, uint64(c.Duration)
	if last == 0 || d == 0 || d > last || (c.Direction == network.OUTGOING && c.SPort == 0) {
		return connLifetime{}
	}
	if !c.IsClosed {
		return connLifetime{known: true, from: d, to: math.MaxUint64}
	}
	to := last + d
	if to < last {
		to = math.MaxUint64
	}
	return connLifetime{known: true, from: last - d, to: to}
}

// excludes reports whether a stream opened at ktime openedAt can't be carrying a connection with this lifetime.
// An unknown open time or lifetime never excludes it.
func (l connLifetime) excludes(openedAt uint64) bool {
	if !l.known || openedAt == 0 {
		return false
	}
	return openedAt+streamLifetimeSlack < l.from || (l.to != math.MaxUint64 && openedAt > l.to+streamLifetimeSlack)
}

// containersOpenAt returns the containers of refs whose connections could have been open at openedAt, and
// whether any were excluded by their lifetime.
func containersOpenAt(refs []appConnRef, openedAt uint64) (found containerSet, excluded bool) {
	for _, ref := range refs {
		if ref.lifetime.excludes(openedAt) {
			excluded = true
			continue
		}
		found = found.add(ref.container)
	}
	return found, excluded
}

// memberContainersOpenAt returns the containers of refs, among the namespace's members, whose connections could
// have been open at openedAt, and whether any were excluded by their lifetime. Only the namespace's own containers
// count; this drops the proxy's own sockets.
func memberContainersOpenAt(refs []appConnRef, openedAt uint64, members map[*intern.Value]struct{}) (matched containerSet, excluded bool) {
	found, excluded := containersOpenAt(refs, openedAt)
	for _, cid := range found {
		if _, member := members[cid]; member {
			matched = matched.add(cid)
		}
	}
	return matched, excluded
}

// containerSet is the set of containers matched to one stream. It's almost always a single
// container, so it avoids allocating a map.
type containerSet []*intern.Value

func (s containerSet) add(id *intern.Value) containerSet {
	for _, existing := range s {
		if existing == id {
			return s
		}
	}
	return append(s, id)
}

// streamUndecidedCycles is how many cycles a stream that matched no candidate is decided again before it's kept
// empty. Its connection can be missing from its first cycle (opened after the connections were read, before the
// decoder was drained) and its container can't be a namespace member yet (workloadmeta's event or the namespace read,
// retried every netnsRetryInterval, is still pending). In those early cycles the connection is new and active, so it's
// in the cycle's delta.
const streamUndecidedCycles = 3

// streamKey names one stream: HTTP/2 stream IDs are only unique within their HBONE connection, and a socket's
// 4-tuple can be reused by a later connection.
type streamKey struct {
	netns           uint32
	source, dest    netip.Addr
	sport, dport    uint16
	streamID        uint32
	openTimestampNs uint64
}

func streamKeyOf(t *network.ProxyTunnel) streamKey {
	return streamKey{t.NetNS, t.Source.Addr.Unmap(), t.Dest.Addr.Unmap(), t.SPort, t.DPort, t.StreamID, t.OpenTimestampNs}
}

// streamDecision is the container chosen for a stream, empty when none or several matched. A stream that matched
// no candidate isn't final until it has been tried for streamUndecidedCycles cycles.
type streamDecision struct {
	containerID string
	final       bool
	attempts    int
}

type streamOutcomeKind uint8

const (
	streamOutcomeNoCandidate streamOutcomeKind = iota
	streamOutcomeMatched
	streamOutcomeAmbiguous
)

// streamOutcome is one cycle's attempt at deciding a stream.
type streamOutcome struct {
	kind        streamOutcomeKind
	containerID string
	// unparseable is set when the forwarded address isn't an ip:port, which no later cycle changes
	unparseable    bool
	excluded       bool
	viaTranslation bool
}

// attributeStreams sets SourceContainerID on each outbound ztunnel stream whose forwarded for= address names
// exactly one container's connection, in the stream's network namespace, that was open when the stream opened, so
// the backend can attribute each stream of a pooled HBONE socket on its own. A pod's containers share its IP, and
// Linux reuses an ephemeral port for connections to different destinations, so a source ip:port can name
// connections of several containers in one cycle; their lifetimes tell them apart.
//
// A stream is decided in the cycle it first appears, when the connection it carries has just opened and sent bytes,
// so it's among the cycle's connections; one that matched no candidate is tried again for up to
// streamUndecidedCycles cycles. Its decision is then reused while the decoder keeps draining it: in a later cycle the
// stream's own connection may be idle, so missing from the cycle, which could leave another container's connection
// as the only one with that address. The decoder drains every open stream each cycle, so a decision is dropped as
// soon as its stream closes or is no longer drained. Telemetry counts each stream once, when its decision is final.
//
// nf_nat can remap a redirected connection's source port, so a connection that conntrack shows redirected to the proxy
// in its namespace, with another source port, is matched by that NAT'd port only, with the same checks. Every other
// outgoing or redirected connection is matched by its socket's source; other incoming connections, and the proxy's
// own tunnel sockets, even when resolve moved them to a pod's container, never match. Candidates found either way
// count together: a direct and a translated one open at once leave it empty.
//
// It never guesses: a stream with no forwarded address, or whose address matches no container or several, is left
// empty, and nothing is inferred from the stream's destination. Tunnel sockets themselves aren't touched: in a pod
// with several containers one socket can carry all their streams, and some streams' headers aren't decoded, so no
// one container can stand for the socket; resolve leaves those sockets on the proxy.
//
// conns must have been through addProcessInfo; it's called once per check cycle under the tracer's buffer lock.
func (r *netnsContainerResolver) attributeStreams(conns []network.ConnectionStats, tunnels []network.ProxyTunnel) {
	r.streamMtx.Lock()
	defer r.streamMtx.Unlock()
	if r.streamDecisions == nil {
		r.streamDecisions = make(map[streamKey]streamDecision)
	}

	drained := make(map[streamKey]struct{}, len(tunnels))
	streamNS := make(map[uint32]struct{})
	var undecided []int
	for ti := range tunnels {
		t := &tunnels[ti]
		t.SourceContainerID = ""
		if !isAttributableStream(t) {
			continue
		}
		key := streamKeyOf(t)
		drained[key] = struct{}{}
		if d, ok := r.streamDecisions[key]; ok && d.final {
			t.SourceContainerID = d.containerID
			continue
		}
		undecided = append(undecided, ti)
		streamNS[t.NetNS] = struct{}{}
	}

	if len(undecided) > 0 {
		outcomes := r.decideStreams(conns, tunnels, undecided, streamNS)
		for i, ti := range undecided {
			t, o := &tunnels[ti], outcomes[i]
			key := streamKeyOf(t)
			d := r.streamDecisions[key]
			d.attempts++
			d.containerID = o.containerID
			d.final = o.kind != streamOutcomeNoCandidate || o.unparseable || d.attempts >= streamUndecidedCycles
			t.SourceContainerID = d.containerID
			r.streamDecisions[key] = d
			if d.final {
				countStreamOutcome(o)
			}
		}
	}

	for key, d := range r.streamDecisions {
		if _, ok := drained[key]; ok {
			continue
		}
		if !d.final {
			// it closed or the decoder dropped it before a candidate turned up
			netnsAttributionTelemetry.streamNoCandidate.Inc()
		}
		delete(r.streamDecisions, key)
	}
	for ti := range tunnels {
		t := &tunnels[ti]
		if !t.Closed || !isAttributableStream(t) {
			continue
		}
		key := streamKeyOf(t)
		if d, ok := r.streamDecisions[key]; ok {
			if !d.final {
				netnsAttributionTelemetry.streamNoCandidate.Inc()
			}
			delete(r.streamDecisions, key)
		}
	}
}

func countStreamOutcome(o streamOutcome) {
	if o.excluded {
		netnsAttributionTelemetry.streamLifetimeExcluded.Inc()
	}
	switch o.kind {
	case streamOutcomeMatched:
		netnsAttributionTelemetry.streamMatched.Inc()
		if o.viaTranslation {
			netnsAttributionTelemetry.streamMatchedViaTranslation.Inc()
		}
	case streamOutcomeAmbiguous:
		netnsAttributionTelemetry.streamAmbiguous.Inc()
	default:
		netnsAttributionTelemetry.streamNoCandidate.Inc()
	}
}

// decideStreams tries to decide the streams at the undecided indexes from this cycle's connections, returning one
// outcome per index.
func (r *netnsContainerResolver) decideStreams(conns []network.ConnectionStats, tunnels []network.ProxyTunnel, undecided []int, streamNS map[uint32]struct{}) []streamOutcome {
	bySource := make(map[endpointKey][]appConnRef)
	// byTranslatedSource indexes connections by the source NAT gave them, when it differs from the socket's: when
	// an app reuses an ephemeral port toward another destination while the old redirected connection's conntrack
	// entry lingers, both reply tuples would be 127.0.0.1:15001 -> podIP:port, so nf_nat remaps the new
	// connection's source port, and ztunnel's forwarded for= carries the remapped port, not the socket's.
	byTranslatedSource := make(map[endpointKey][]appConnRef)
	for i := range conns {
		c := &conns[i]
		if _, ok := streamNS[c.NetNS]; !ok || c.ContainerID.Source == nil || c.Type != network.TCP {
			continue
		}
		// the proxy's own tunnel sockets: resolve moves them to a single-app pod's container, but they carry no
		// application connection, and Linux shares their source port with connections to other destinations
		if c.NetNSOriginalContainerID != nil || r.onTunnel(c.SPort, c.DPort) {
			continue
		}
		ref := appConnRef{container: c.ContainerID.Source, lifetime: lifetimeOf(c)}
		k := endpointKey{c.NetNS, c.Source.Addr.Unmap(), c.SPort}
		redirected, natPort := proxyRedirect(c)
		switch {
		case redirected && natPort != c.SPort:
			// ztunnel saw this connection from its NAT'd source, never from the socket's
			tk := endpointKey{c.NetNS, k.addr, natPort}
			byTranslatedSource[tk] = append(byTranslatedSource[tk], ref)
		case redirected || c.Direction == network.OUTGOING:
			// a redirected connection counts whatever its Direction: GetDelta flips an intra-host outgoing
			// connection from a non-ephemeral port to an ephemeral one to incoming, and a redirect is intra-host
			bySource[k] = append(bySource[k], ref)
		}
		// any other incoming connection's Source is the pod's listening address, which no for= carries
	}

	outcomes := make([]streamOutcome, len(undecided))
	members := make(map[uint32]map[*intern.Value]struct{}, len(streamNS))
	for i, ti := range undecided {
		t := &tunnels[ti]
		src, ok := parseHostPort(t.OriginalSource)
		if !ok {
			outcomes[i] = streamOutcome{unparseable: true}
			continue
		}
		nsMembers, ok := members[t.NetNS]
		if !ok {
			nsMembers = r.streamMembers(t.NetNS)
			members[t.NetNS] = nsMembers
		}
		key := endpointKey{t.NetNS, src.Addr(), src.Port()}
		matched, excluded := memberContainersOpenAt(bySource[key], t.OpenTimestampNs, nsMembers)
		translated, translatedExcluded := memberContainersOpenAt(byTranslatedSource[key], t.OpenTimestampNs, nsMembers)
		o := streamOutcome{excluded: excluded || translatedExcluded, viaTranslation: len(matched) == 0 && len(translated) > 0}
		// a direct and a translated candidate that could both have been open are as ambiguous as two direct ones
		for _, cid := range translated {
			matched = matched.add(cid)
		}
		switch len(matched) {
		case 0:
		case 1:
			if id, ok := matched[0].Get().(string); ok {
				o.kind, o.containerID = streamOutcomeMatched, id
			}
		default:
			o.kind = streamOutcomeAmbiguous
		}
		outcomes[i] = o
	}
	return outcomes
}

// proxyRedirect reports whether conntrack shows c redirected to a proxy's capture port in its own namespace (istio-cni's
// in-pod REDIRECT to 127.0.0.1:15001): the reply comes from loopback to the socket's own address. natPort is the source
// port the proxy saw, which nf_nat may have remapped. Any other translation (a root-namespace SNAT or DNAT entry)
// says nothing about the source the proxy saw, so the connection keeps its socket's source.
func proxyRedirect(c *network.ConnectionStats) (redirected bool, natPort uint16) {
	tr := c.IPTranslation
	if tr == nil || tr.ReplDstPort == 0 || !tr.ReplSrcIP.IsLoopback() || tr.ReplDstIP.Addr.Unmap() != c.Source.Addr.Unmap() {
		return false, 0
	}
	return true, tr.ReplDstPort
}

// isAttributableStream reports whether a decoded stream is one attributeStreams can name a container for: an
// outbound ztunnel stream carrying a forwarded address.
func isAttributableStream(t *network.ProxyTunnel) bool {
	return t.ProxyType == network.ProxyTypeZtunnel && t.Direction == network.OUTGOING && t.OriginalSource != ""
}

// streamMembers returns the containers of a pod's network namespace that a stream's connection may belong to:
// every live application and helper container, never an allowlisted proxy.
func (r *netnsContainerResolver) streamMembers(netns uint32) map[*intern.Value]struct{} {
	if netns == 0 || netns == r.rootNetNS {
		return nil
	}
	r.mtx.RLock()
	defer r.mtx.RUnlock()
	now := r.now()
	out := make(map[*intern.Value]struct{}, len(r.byNetNS[netns]))
	for id, m := range r.byNetNS[netns] {
		if m.expired(now) || r.containers[id].owner {
			continue
		}
		out[id] = struct{}{}
	}
	return out
}

// parseHostPort parses an "ip:port" or "[ip]:port" value, as found in a forwarded for= or an :authority.
func parseHostPort(s string) (netip.AddrPort, bool) {
	ap, err := netip.ParseAddrPort(strings.Trim(s, `"`))
	if err != nil {
		return netip.AddrPort{}, false
	}
	return netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port()), true
}
