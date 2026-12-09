// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && bpf

package tracer

import (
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
	bySource := make(map[endpointKey]containerSet)
	byRedirectedDest := make(map[endpointKey]containerSet)
	byListenPort := make(map[portKey]containerSet)
	for i := range conns {
		c := &conns[i]
		if _, ok := candidateNS[c.NetNS]; !ok || c.ContainerID.Source == nil || c.Type != network.TCP {
			continue
		}
		cid := c.ContainerID.Source
		sk := endpointKey{c.NetNS, c.Source.Addr.Unmap(), c.SPort}
		bySource[sk] = bySource[sk].add(cid)
		switch c.Direction {
		case network.OUTGOING:
			if c.IPTranslation != nil && c.IPTranslation.ReplSrcPort == ztunnelOutboundCapturePort {
				k := endpointKey{c.NetNS, c.Dest.Addr.Unmap(), c.DPort}
				byRedirectedDest[k] = byRedirectedDest[k].add(cid)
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
		switch t.Direction {
		case network.OUTGOING:
			if src, ok := parseHostPort(t.OriginalSource); ok {
				// the forwarded address names the caller exactly; when its connection isn't in this cycle, another
				// container's connection to the same destination must not stand in for it
				found = bySource[endpointKey{t.NetNS, src.Addr(), src.Port()}]
			} else if dst, ok := parseHostPort(t.TunnelDestination); ok {
				found = byRedirectedDest[endpointKey{t.NetNS, dst.Addr(), dst.Port()}]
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
