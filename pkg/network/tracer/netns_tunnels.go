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

// appConnRef is an application connection a stream may carry: its container, its identity across cycles, whether
// it's closed, and the bounds of its lifetime, in bpf ktime nanoseconds, when they're known.
type appConnRef struct {
	container *intern.Value
	id        connIdentity
	closed    bool
	pid       uint32
	lifetime  connLifetime
}

// connIdentity names a connection across check cycles.
type connIdentity struct {
	container    *intern.Value
	source, dest netip.Addr
	sport, dport uint16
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

// streamRetryWindow is how long a stream that matched no candidate, or only competitors that had closed, is decided
// again before its decision is final. Its connection can be missing from its first cycle (opened after the
// connections were read, before the decoder was drained), and its container can't be a namespace member yet
// (workloadmeta's event or the namespace read, retried every netnsRetryInterval, is still pending). It's measured in
// time, not calls, since every client's GetActiveConnections calls attributeStreams.
const streamRetryWindow = 3 * netnsRetryInterval

// streamNewConnWindow is how long before a stream opened a connection first seen on a retry may have been created and
// still be taken as the stream's own: ztunnel opens the stream as soon as it accepts the connection, so the
// connection that missed the first attempt's read was created just before the stream opened. Older connections first
// seen on a retry are other connections, idle in the first attempt, that happen to share the address.
const streamNewConnWindow = uint64(time.Second)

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

// streamDecision is a stream's decision: the container chosen for it, empty when none or several matched, and
// whether it's final. A pending decision keeps what a retry builds on.
type streamDecision struct {
	containerID string
	final       bool
	// firstAttempt is when the stream was first tried, which starts its retry window
	firstAttempt time.Time
	attempted    bool
	// last is the outcome of the last attempt, counted if the stream goes away while pending
	last streamOutcome
	// excluded is set once any attempt ruled a connection out by its lifetime
	excluded bool
	// known are the connections that could have carried the stream, from every container but the proxy's, seen in
	// an earlier attempt or accepted by a retry as new. A retry accepts no other connection, and decides over every
	// known one that's still open and those seen again, with the namespace's current membership.
	known map[connIdentity]knownCandidate
}

// knownCandidate is a connection a pending stream may carry.
type knownCandidate struct {
	container  *intern.Value
	pid        uint32
	closed     bool
	translated bool
}

type streamOutcomeKind uint8

const (
	streamOutcomeNoCandidate streamOutcomeKind = iota
	streamOutcomeMatched
	streamOutcomeAmbiguous
	// streamOutcomeUnknownOnly is undecided because only containers not known yet matched
	streamOutcomeUnknownOnly
)

// streamOutcome is one attempt at deciding a stream.
type streamOutcome struct {
	kind        streamOutcomeKind
	containerID string
	// unparseable is set when the forwarded address isn't an ip:port, which no later attempt changes
	unparseable bool
	// retryable is set on an ambiguous outcome when at most one of the containers had a connection still open:
	// a later attempt, once the closed connections are gone, may find one container
	retryable      bool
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
// so it's among the cycle's connections. A stream that matched no member, or several containers of which all but one
// had only closed connections, is tried again until streamRetryWindow has passed. A container that isn't known yet
// counts as a candidate that can't be chosen: alone it leaves the stream undecided, and beside a member it makes it
// ambiguous. The proxy's not-yet-tracked containers and removed ones never count. A retry accepts only connections that were candidates before, of any container, or new ones started just
// before the stream opened, so another container's connection that was idle in the first attempt can't win when the
// stream's own connection goes idle. Each attempt decides over the known candidates with the current membership; a
// closed one from an earlier attempt is dropped once other candidates come back, unless the stream itself is closing. The decision is then reused while the
// decoder keeps draining the stream, for the same reason, and dropped as soon as the stream closes or is no longer
// drained (the decoder drains every open stream each cycle). Telemetry counts each stream once, when its decision is
// final or with its last outcome when the stream goes away.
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
// A stream that closes with no candidate is held back from this call's tunnels and decided once more, finally,
// against the next call's connections, closed ones included, then returned with them: a stream that opens and closes
// within one cycle has only that cycle, and the connection it carried, opened after that cycle's connections were
// read, is only in the next one.
//
// conns must have been through addProcessInfo; it's called once per check cycle under the tracer's buffer lock. It
// returns the tunnels to report, which are tunnels without the streams held back and with those held back last time.
func (r *netnsContainerResolver) attributeStreams(conns []network.ConnectionStats, tunnels []network.ProxyTunnel) []network.ProxyTunnel {
	r.streamMtx.Lock()
	defer r.streamMtx.Unlock()
	if r.streamDecisions == nil {
		r.streamDecisions = make(map[streamKey]*streamDecision)
	}
	now := r.now()

	// last call's held streams get their final attempt now, unless the decoder drained them again; they're appended to
	// a copy, so the caller's tunnels are still updated in place
	input := tunnels
	defer func() { copy(input, tunnels) }()
	secondChance := make(map[streamKey]struct{}, len(r.deferredStreams))
	if len(r.deferredStreams) > 0 {
		tunnels = tunnels[:len(tunnels):len(tunnels)]
		present := make(map[streamKey]struct{}, len(tunnels))
		for ti := range tunnels {
			present[streamKeyOf(&tunnels[ti])] = struct{}{}
		}
		for _, held := range r.deferredStreams {
			key := streamKeyOf(&held)
			secondChance[key] = struct{}{}
			if _, ok := present[key]; !ok {
				tunnels = append(tunnels, held)
			}
		}
		r.deferredStreams = nil
	}

	drained := make(map[streamKey]struct{}, len(tunnels))
	streamNS := make(map[uint32]struct{})
	var undecided []int
	var pending []*streamDecision
	for ti := range tunnels {
		t := &tunnels[ti]
		t.SourceContainerID = ""
		if !isAttributableStream(t) {
			continue
		}
		key := streamKeyOf(t)
		drained[key] = struct{}{}
		d, ok := r.streamDecisions[key]
		if ok && d.final {
			t.SourceContainerID = d.containerID
			continue
		}
		if !ok {
			d = &streamDecision{firstAttempt: now}
			r.streamDecisions[key] = d
		}
		undecided = append(undecided, ti)
		pending = append(pending, d)
		streamNS[t.NetNS] = struct{}{}
	}

	var held map[int]struct{}
	if len(undecided) > 0 {
		outcomes := r.decideStreams(conns, tunnels, undecided, pending, streamNS)
		for i, ti := range undecided {
			t, d, o := &tunnels[ti], pending[i], outcomes[i]
			d.containerID, d.last = o.containerID, o
			switch o.kind {
			case streamOutcomeMatched:
				d.final = true
			case streamOutcomeAmbiguous:
				d.final = !o.retryable
			case streamOutcomeUnknownOnly:
			default:
				d.final = o.unparseable
			}
			_, lastChance := secondChance[streamKeyOf(t)]
			if !d.final && t.Closed && o.kind == streamOutcomeNoCandidate && !o.unparseable && !lastChance {
				if held == nil {
					held = make(map[int]struct{})
				}
				held[ti] = struct{}{}
				netnsAttributionTelemetry.streamDeferredClosed.Inc()
				continue
			}
			if !d.final && (lastChance || now.Sub(d.firstAttempt) >= streamRetryWindow) {
				d.final = true
			}
			if d.final {
				d.known = nil
				countStreamOutcome(o)
			}
			t.SourceContainerID = d.containerID
		}
	}

	for ti := range tunnels {
		if _, ok := held[ti]; ok {
			// kept, pending, for its last attempt
			continue
		}
		if t := &tunnels[ti]; t.Closed && isAttributableStream(t) {
			delete(drained, streamKeyOf(t))
		}
	}
	for key, d := range r.streamDecisions {
		if _, ok := drained[key]; ok {
			continue
		}
		if !d.final {
			// it closed or the decoder dropped it while pending
			countStreamOutcome(d.last)
		}
		delete(r.streamDecisions, key)
	}

	if len(held) == 0 {
		return tunnels
	}
	out := make([]network.ProxyTunnel, 0, len(tunnels)-len(held))
	for ti := range tunnels {
		if _, ok := held[ti]; ok {
			r.deferredStreams = append(r.deferredStreams, tunnels[ti])
			continue
		}
		out = append(out, tunnels[ti])
	}
	return out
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
	case streamOutcomeUnknownOnly:
		netnsAttributionTelemetry.streamUnknownContainer.Inc()
	default:
		netnsAttributionTelemetry.streamNoCandidate.Inc()
	}
}

// decideStreams makes one attempt at deciding each stream at the undecided indexes from this cycle's connections,
// returning one outcome per index. pending holds each stream's decision so far, whose candidates it updates.
func (r *netnsContainerResolver) decideStreams(conns []network.ConnectionStats, tunnels []network.ProxyTunnel, undecided []int, pending []*streamDecision, streamNS map[uint32]struct{}) []streamOutcome {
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
		k := endpointKey{c.NetNS, c.Source.Addr.Unmap(), c.SPort}
		ref := appConnRef{
			container: c.ContainerID.Source,
			id:        connIdentity{c.ContainerID.Source, k.addr, c.Dest.Addr.Unmap(), c.SPort, c.DPort},
			closed:    c.IsClosed,
			pid:       c.Pid,
			lifetime:  lifetimeOf(c),
		}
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
	decide := make([]bool, len(undecided))
	// the containers to classify, per namespace, with a pid of one of their connections
	toClassify := make(map[uint32]map[*intern.Value]uint32, len(streamNS))
	for i, ti := range undecided {
		t, d := &tunnels[ti], pending[i]
		src, ok := parseHostPort(t.OriginalSource)
		if !ok {
			outcomes[i] = streamOutcome{unparseable: true}
			continue
		}
		key := endpointKey{t.NetNS, src.Addr(), src.Port()}
		retry := d.attempted
		d.attempted = true
		if d.known == nil {
			d.known = make(map[connIdentity]knownCandidate)
		}

		seen := make(map[connIdentity]struct{})
		consider := func(refs []appConnRef, translated bool) {
			for _, ref := range refs {
				if ref.lifetime.excludes(t.OpenTimestampNs) {
					d.excluded = true
					continue
				}
				if _, known := d.known[ref.id]; retry && !known && !newConnFor(ref, t.OpenTimestampNs) {
					// another connection with the address, idle when the stream was first tried
					continue
				}
				d.known[ref.id] = knownCandidate{container: ref.container, pid: ref.pid, closed: ref.closed, translated: translated}
				seen[ref.id] = struct{}{}
			}
		}
		consider(bySource[key], false)
		consider(byTranslatedSource[key], true)

		// A closed connection is reported once, so one from an earlier attempt is gone; when candidates came back,
		// the stream is decided over them and the known ones still open. With none back there's nothing new but
		// membership, so every known candidate still counts. A closing stream keeps them too: the closed connection
		// may well be the one it carried.
		if len(seen) > 0 && !t.Closed {
			for id, k := range d.known {
				if _, ok := seen[id]; !ok && k.closed {
					delete(d.known, id)
				}
			}
		}
		ns := toClassify[t.NetNS]
		if ns == nil {
			ns = make(map[*intern.Value]uint32)
			toClassify[t.NetNS] = ns
		}
		for _, k := range d.known {
			ns[k.container] = k.pid
		}
		decide[i] = true
	}

	classes := make(map[uint32]map[*intern.Value]containerClass, len(toClassify))
	for netns, ids := range toClassify {
		classes[netns] = r.classify(netns, ids)
	}
	for i, ti := range undecided {
		if decide[i] {
			outcomes[i] = decideOver(pending[i], classes[tunnels[ti].NetNS])
		}
	}
	return outcomes
}

// decideOver decides a stream over its known candidates. Only the namespace's members count, which drops the proxy's
// own sockets, but a container that's not known yet (workloadmeta's event or its namespace read is pending) can
// still be the stream's: it leaves the stream undecided, or ambiguous alongside a member.
func decideOver(d *streamDecision, classes map[*intern.Value]containerClass) streamOutcome {
	type candidateContainer struct {
		open, allTranslated bool
	}
	byContainer := make(map[*intern.Value]*candidateContainer, 2)
	var members, unknown containerSet
	for _, k := range d.known {
		c, ok := byContainer[k.container]
		if !ok {
			c = &candidateContainer{allTranslated: true}
			byContainer[k.container] = c
			switch classes[k.container] {
			case containerMember:
				members = members.add(k.container)
			case containerUnknown:
				unknown = unknown.add(k.container)
			}
		}
		c.open = c.open || !k.closed
		c.allTranslated = c.allTranslated && k.translated
	}

	o := streamOutcome{excluded: d.excluded}
	switch {
	case len(members) == 0 && len(unknown) > 0:
		o.kind = streamOutcomeUnknownOnly
	case len(members) == 0:
		// no candidate
	case len(members) == 1 && len(unknown) == 0:
		if id, ok := members[0].Get().(string); ok {
			o.kind, o.containerID, o.viaTranslation = streamOutcomeMatched, id, byContainer[members[0]].allTranslated
		}
	default:
		// a direct and a translated candidate that could both have been open are as ambiguous as two direct ones
		o.kind = streamOutcomeAmbiguous
		stillOpen := 0
		for _, id := range append(members, unknown...) {
			if byContainer[id].open {
				stillOpen++
			}
		}
		o.retryable = stillOpen <= 1
	}
	return o
}

// newConnFor reports whether a connection first seen on a retry can be the stream's own: it started within
// streamNewConnWindow before the stream opened, so it could have missed the first attempt's read. A closed one's
// lifetime starts no earlier than its from bound, so the same check holds for it.
func newConnFor(ref appConnRef, openedAt uint64) bool {
	l := ref.lifetime
	return l.known && openedAt != 0 && l.from+streamNewConnWindow >= openedAt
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

type containerClass uint8

const (
	// containerOther is the proxy, a container tracked outside the namespace, or one removed from it
	containerOther containerClass = iota
	// containerMember is a live application or helper container of the namespace
	containerMember
	// containerUnknown isn't tracked yet, or its namespace read is pending
	containerUnknown
)

// classify says, for each container, whether a stream in netns may belong to it. ids maps each container to the pid
// of one of its connections in netns. A container workloadmeta hasn't reported yet is unknown unless its process
// lives in another namespace (the proxy calls setns before connecting, so its sockets are in the pod's namespace and
// its process isn't), and a pending one is unknown unless its image is an allowlisted proxy.
func (r *netnsContainerResolver) classify(netns uint32, ids map[*intern.Value]uint32) map[*intern.Value]containerClass {
	out := make(map[*intern.Value]containerClass, len(ids))
	if netns == 0 || netns == r.rootNetNS {
		return out
	}
	var untracked []*intern.Value
	func() {
		r.mtx.RLock()
		defer r.mtx.RUnlock()
		now := r.now()
		for id := range ids {
			tracked, isTracked := r.containers[id]
			pendingContainer, isPending := r.pending[id]
			m, inNS := r.byNetNS[netns][id]
			_, removed := r.removed[id]
			switch {
			case isTracked && tracked.owner:
				out[id] = containerOther
			case inNS && !m.expired(now):
				out[id] = containerMember
			case inNS || isTracked || removed:
				// tracked in another namespace, or removed
				out[id] = containerOther
			case isPending:
				if _, owner := r.ownerImages[pendingContainer.Image.ShortName]; owner {
					out[id] = containerOther
				} else {
					out[id] = containerUnknown
				}
			default:
				untracked = append(untracked, id)
			}
		}
	}()
	for _, id := range untracked {
		out[id] = containerUnknown
		if procNS, ok := r.untrackedProcessNetNS(id, ids[id]); ok && procNS != netns {
			out[id] = containerOther
		}
	}
	return out
}

// untrackedNetNS is the namespace an untracked container's process was found in.
type untrackedNetNS struct {
	netns  uint32
	readAt time.Time
}

// untrackedProcessNetNS returns the namespace of an untracked container's process, from the pid of one of its
// connections. The first successful read is kept for streamRetryWindow, which bounds both the cost of reading it (it
// stats the process's threads) and the chance that the pid was reused by another namespace's process. The caller holds
// streamMtx.
func (r *netnsContainerResolver) untrackedProcessNetNS(id *intern.Value, pid uint32) (uint32, bool) {
	now := r.now()
	if cached, ok := r.untrackedNetNS[id]; ok && now.Sub(cached.readAt) < streamRetryWindow {
		return cached.netns, true
	}
	if pid == 0 {
		return 0, false
	}
	netns, err := r.readNetNS(int(pid))
	if err != nil {
		return 0, false
	}
	if r.untrackedNetNS == nil {
		r.untrackedNetNS = make(map[*intern.Value]untrackedNetNS)
	}
	for cid, cached := range r.untrackedNetNS {
		if now.Sub(cached.readAt) >= streamRetryWindow {
			delete(r.untrackedNetNS, cid)
		}
	}
	r.untrackedNetNS[id] = untrackedNetNS{netns: netns, readAt: now}
	return netns, true
}

// parseHostPort parses an "ip:port" or "[ip]:port" value, as found in a forwarded for= or an :authority.
func parseHostPort(s string) (netip.AddrPort, bool) {
	ap, err := netip.ParseAddrPort(strings.Trim(s, `"`))
	if err != nil {
		return netip.AddrPort{}, false
	}
	return netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port()), true
}
