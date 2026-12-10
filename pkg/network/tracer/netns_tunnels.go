// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && bpf

package tracer

import (
	"math"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"go4.org/intern"

	"github.com/DataDog/datadog-agent/pkg/network"
	"github.com/DataDog/datadog-agent/pkg/process/util"
)

const (
	// ztunnelOutboundCapturePort is the port istio-cni redirects a pod's outbound connections to, inside the pod's
	// network namespace, where ztunnel accepts them before tunnelling them over HBONE
	ztunnelOutboundCapturePort = 15001

	// maxPinnedTunnelSockets bounds the pooled HBONE sockets remembered between check cycles
	maxPinnedTunnelSockets = 65536

	// streamLifetimeSlack widens a connection's lifetime bounds when checking that a stream opened while it was open.
	// Both sides are bpf_ktime_get_ns, and an application connection's stats are created at tcp_finish_connect,
	// before the proxy can accept it and send the CONNECT, so this only absorbs merges of a socket's records
	// that keep one record's duration with another's last update.
	streamLifetimeSlack = uint64(100 * time.Millisecond)
)

// tunnelSocketKey identifies a proxy's tunnel socket. Sockets are matched in both orientations, so the key is
// always built from the connection's own (Source, SPort, Dest, DPort).
type tunnelSocketKey struct {
	netns uint32
	src   util.Address
	dst   util.Address
	sport uint16
	dport uint16
}

func tunnelKeyOf(netns uint32, src, dst util.Address, sport, dport uint16) tunnelSocketKey {
	return tunnelSocketKey{netns: netns, src: src, dst: dst, sport: sport, dport: dport}
}

// endpointKey is an ip:port in a network namespace.
type endpointKey struct {
	netns uint32
	addr  netip.Addr
	port  uint16
}

// portKey is a port in a network namespace, on any address.
type portKey struct {
	netns uint32
	port  uint16
}

// pinnedTunnel is the container a pooled tunnel socket was attributed to. A conflicted socket saw streams from a
// second container after being pinned, and stays on the proxy for as long as it lives.
type pinnedTunnel struct {
	container  *intern.Value
	conflicted bool
	lastSeen   time.Time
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

// containerSet is the set of containers matched to one tunnel socket in a cycle. It's almost always a single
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

// multiContainerMembers returns the containers a socket could be reattributed to when resolve left it on its
// owner because its namespace holds several of them: the application containers, or the helpers when there are
// no application containers.
func (r *netnsContainerResolver) multiContainerMembers(netns uint32, ownerContainer *intern.Value) map[*intern.Value]struct{} {
	if ownerContainer == nil || netns == 0 || netns == r.rootNetNS {
		return nil
	}

	r.mtx.RLock()
	defer r.mtx.RUnlock()

	if !r.containers[ownerContainer].owner {
		return nil
	}
	members := r.byNetNS[netns]
	if _, ownNamespace := members[ownerContainer]; ownNamespace {
		return nil
	}

	now := r.now()
	apps := make(map[*intern.Value]struct{}, len(members))
	helpers := make(map[*intern.Value]struct{})
	for id, m := range members {
		switch {
		case m.expired(now):
		case m.helper:
			helpers[id] = struct{}{}
		default:
			apps[id] = struct{}{}
		}
	}
	switch {
	case len(apps) > 1:
		return apps
	case len(apps) == 0 && len(helpers) > 1:
		return helpers
	}
	return nil
}

// attributeTunnels reattributes the proxy's tunnel sockets that resolve left on the proxy because their network
// namespace holds several containers. It matches each tunnel socket's decoded HBONE streams to the application
// connections they carry, in the same namespace, and moves the socket to their container when every stream
// matched in this cycle comes from one container.
//
//   - Outbound (the proxy sent the CONNECT): the stream's forwarded for= address is the application connection's
//     own source ip:port, which names it exactly. Only a stream without one has its :authority compared with the
//     original destination of the namespace's connections that conntrack shows were redirected to the proxy's
//     capture port.
//   - Inbound (the proxy received the CONNECT): the container whose accepted connections use the :authority's port
//     in that namespace is the one listening on it.
//
// An outbound stream only matches connections that could have been open when it was opened, so another
// container's connection reusing the same source port at another time doesn't count; when the timestamps are
// missing, or both connections could have been open, both count.
//
// A pooled socket keeps its container across cycles with no new streams, until a stream from another container
// shows up on it; then it goes back to the proxy for the rest of its life. Nothing is ever guessed: a socket with
// no matched stream, or matched streams from several containers, stays on the proxy.
//
// conns must have been through addProcessInfo; it's called once per check cycle under the tracer's buffer lock.
func (r *netnsContainerResolver) attributeTunnels(conns []network.ConnectionStats, tunnels []network.ProxyTunnel) {
	now := r.now()
	defer r.purgePinnedTunnels(now)

	type candidate struct {
		idx     int
		members map[*intern.Value]struct{}
		matched containerSet
	}
	var candidates []candidate
	candidateNS := make(map[uint32]struct{})
	for i := range conns {
		c := &conns[i]
		if c.NetNSOriginalContainerID != nil || !r.onTunnel(c.SPort, c.DPort) {
			continue
		}
		members := r.multiContainerMembers(c.NetNS, c.ContainerID.Source)
		if members == nil {
			continue
		}
		candidates = append(candidates, candidate{idx: i, members: members})
		candidateNS[c.NetNS] = struct{}{}
	}
	if len(candidates) == 0 {
		return
	}

	bySocket := make(map[tunnelSocketKey]int, 2*len(candidates))
	for ci, cand := range candidates {
		c := &conns[cand.idx]
		bySocket[tunnelKeyOf(c.NetNS, c.Source, c.Dest, c.SPort, c.DPort)] = ci
		bySocket[tunnelKeyOf(c.NetNS, c.Dest, c.Source, c.DPort, c.SPort)] = ci
	}

	// index the application connections of the candidates' namespaces
	// a pod's containers share its IP, and Linux reuses an ephemeral port for connections to different destinations,
	// so a source ip:port can name connections of several containers in one cycle; their lifetimes tell them apart
	bySource := make(map[endpointKey][]appConnRef)
	byRedirectedDest := make(map[endpointKey][]appConnRef)
	byListenPort := make(map[portKey]containerSet)
	for i := range conns {
		c := &conns[i]
		if _, ok := candidateNS[c.NetNS]; !ok || c.ContainerID.Source == nil || c.Type != network.TCP {
			continue
		}
		cid := c.ContainerID.Source
		ref := appConnRef{container: cid, lifetime: lifetimeOf(c)}
		sk := endpointKey{c.NetNS, c.Source.Addr.Unmap(), c.SPort}
		bySource[sk] = append(bySource[sk], ref)
		switch c.Direction {
		case network.OUTGOING:
			if c.IPTranslation != nil && c.IPTranslation.ReplSrcPort == ztunnelOutboundCapturePort {
				k := endpointKey{c.NetNS, c.Dest.Addr.Unmap(), c.DPort}
				byRedirectedDest[k] = append(byRedirectedDest[k], ref)
			}
		case network.INCOMING:
			k := portKey{c.NetNS, c.SPort}
			byListenPort[k] = byListenPort[k].add(cid)
		}
	}

	for ti := range tunnels {
		t := &tunnels[ti]
		ci, ok := bySocket[tunnelKeyOf(t.NetNS, t.Source, t.Dest, t.SPort, t.DPort)]
		if !ok {
			continue
		}
		cand := &candidates[ci]
		var found containerSet
		var excluded bool
		switch t.Direction {
		case network.OUTGOING:
			if src, ok := parseHostPort(t.OriginalSource); ok {
				// the forwarded address names the caller exactly; when its connection isn't in this cycle, another
				// container's connection to the same destination must not stand in for it
				found, excluded = containersOpenAt(bySource[endpointKey{t.NetNS, src.Addr(), src.Port()}], t.OpenTimestampNs)
			} else if dst, ok := parseHostPort(t.TunnelDestination); ok {
				found, excluded = containersOpenAt(byRedirectedDest[endpointKey{t.NetNS, dst.Addr(), dst.Port()}], t.OpenTimestampNs)
			}
			if excluded {
				netnsAttributionTelemetry.multiContainerLifetimeExcluded.Inc()
			}
		case network.INCOMING:
			if port, ok := authorityPort(t.TunnelDestination); ok {
				found = byListenPort[portKey{t.NetNS, port}]
			}
		}
		for _, cid := range found {
			// only the namespace's own containers count; this also drops the proxy's own legs
			if _, member := cand.members[cid]; member {
				cand.matched = cand.matched.add(cid)
			}
		}
	}

	r.tunnelMtx.Lock()
	defer r.tunnelMtx.Unlock()
	if r.pinnedTunnels == nil {
		r.pinnedTunnels = make(map[tunnelSocketKey]*pinnedTunnel)
	}
	for _, cand := range candidates {
		c := &conns[cand.idx]
		key := tunnelKeyOf(c.NetNS, c.Source, c.Dest, c.SPort, c.DPort)
		pin := r.pinnedTunnels[key]
		if pin != nil {
			pin.lastSeen = now
			if _, member := cand.members[pin.container]; !member && !pin.conflicted {
				// the pinned container left the namespace; start over
				delete(r.pinnedTunnels, key)
				pin = nil
			}
		}

		var target *intern.Value
		switch {
		case pin != nil && pin.conflicted:
			netnsAttributionTelemetry.multiContainerAmbiguous.Inc()
		case len(cand.matched) > 1:
			if pin != nil {
				pin.conflicted = true
				netnsAttributionTelemetry.multiContainerPooledConflict.Inc()
			}
			netnsAttributionTelemetry.multiContainerAmbiguous.Inc()
		case len(cand.matched) == 1 && pin != nil && pin.container != cand.matched[0]:
			pin.conflicted = true
			netnsAttributionTelemetry.multiContainerPooledConflict.Inc()
			netnsAttributionTelemetry.multiContainerAmbiguous.Inc()
		case len(cand.matched) == 1:
			target = cand.matched[0]
			if pin == nil && len(r.pinnedTunnels) < maxPinnedTunnelSockets {
				r.pinnedTunnels[key] = &pinnedTunnel{container: target, lastSeen: now}
			}
		case pin != nil:
			// a pooled socket with no new streams this cycle keeps its container
			target = pin.container
		default:
			netnsAttributionTelemetry.multiContainerNoCandidate.Inc()
		}
		if target == nil {
			continue
		}
		netnsAttributionTelemetry.multiContainerMatched.Inc()
		c.NetNSOriginalContainerID = c.ContainerID.Source
		c.ContainerID.Source = target
		// the process tags (service, env, version) describe the proxy, not the pod
		c.Tags = nil
	}
}

// purgePinnedTunnels forgets pooled sockets no check cycle has reported for removedContainerGrace.
func (r *netnsContainerResolver) purgePinnedTunnels(now time.Time) {
	r.tunnelMtx.Lock()
	defer r.tunnelMtx.Unlock()
	for key, pin := range r.pinnedTunnels {
		if now.Sub(pin.lastSeen) > removedContainerGrace {
			delete(r.pinnedTunnels, key)
		}
	}
}

// parseHostPort parses an "ip:port" or "[ip]:port" value, as found in a forwarded for= or an :authority.
func parseHostPort(s string) (netip.AddrPort, bool) {
	ap, err := netip.ParseAddrPort(strings.Trim(s, `"`))
	if err != nil {
		return netip.AddrPort{}, false
	}
	return netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port()), true
}

// authorityPort returns the port of an :authority, which may name a host rather than an address.
func authorityPort(authority string) (uint16, bool) {
	i := strings.LastIndexByte(authority, ':')
	if i < 0 {
		return 0, false
	}
	port, err := strconv.ParseUint(authority[i+1:], 10, 16)
	if err != nil || port == 0 {
		return 0, false
	}
	return uint16(port), true
}
