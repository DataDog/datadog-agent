// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && bpf

package tracer

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go4.org/intern"

	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	"github.com/DataDog/datadog-agent/pkg/network"
	"github.com/DataDog/datadog-agent/pkg/process/util"
)

const (
	tunnelTestZtunnelNS = 1001
	tunnelTestPodNS     = 2001
	tunnelTestSoloNS    = 2002
	tunnelTestPodIP     = "10.1.0.7"
)

var (
	tunnelTestZtunnel = intern.GetByString("tunnel-ztunnel")
	tunnelTestAppA    = intern.GetByString("tunnel-app-a")
	tunnelTestAppB    = intern.GetByString("tunnel-app-b")
	tunnelTestSolo    = intern.GetByString("tunnel-solo")
)

// newTunnelTestResolver returns a resolver tracking ztunnel, a two-container pod (app-a and app-b, like the lab's
// control-two-apps pod) and a single-container pod.
func newTunnelTestResolver(t *testing.T) *netnsContainerResolver {
	r := newTestNetNSResolver(map[int]uint32{
		10: tunnelTestZtunnelNS,
		20: tunnelTestPodNS,
		21: tunnelTestPodNS,
		30: tunnelTestSoloNS,
	})
	r.tunnelPorts = map[uint16]struct{}{15008: {}}
	r.process([]workloadmeta.Event{
		testContainerEvent(workloadmeta.EventTypeSet, "tunnel-ztunnel", "ztunnel", 10),
		testContainerEvent(workloadmeta.EventTypeSet, "tunnel-app-a", "app-a", 20),
		testContainerEvent(workloadmeta.EventTypeSet, "tunnel-app-b", "app-b", 21),
		testContainerEvent(workloadmeta.EventTypeSet, "tunnel-solo", "solo", 30),
	})
	_, ok := r.resolve(tunnelTestPodNS, tunnelTestZtunnel)
	require.False(t, ok, "a two-container pod must be left to attributeTunnels")
	return r
}

func tcpConn(netns uint32, src string, sport uint16, dst string, dport uint16, dir network.ConnectionDirection, container *intern.Value) network.ConnectionStats {
	c := network.ConnectionStats{}
	c.Source = util.AddressFromString(src)
	c.Dest = util.AddressFromString(dst)
	c.SPort, c.DPort = sport, dport
	c.NetNS = netns
	c.Type = network.TCP
	c.Family = network.AFINET
	c.Direction = dir
	c.ContainerID.Source = container
	c.Tags = []*intern.Value{intern.GetByString("service:ztunnel")}
	return c
}

// appConn is an application's connection that istio-cni redirected to ztunnel's outbound capture port; the
// socket keeps its original destination and conntrack holds the redirect.
func appConn(container *intern.Value, sport uint16, dst string, dport uint16) network.ConnectionStats {
	c := tcpConn(tunnelTestPodNS, tunnelTestPodIP, sport, dst, dport, network.OUTGOING, container)
	c.IPTranslation = &network.IPTranslation{
		ReplSrcIP:   util.AddressFromString("127.0.0.1"),
		ReplDstIP:   util.AddressFromString(tunnelTestPodIP),
		ReplSrcPort: ztunnelOutboundCapturePort,
		ReplDstPort: sport,
	}
	return c
}

// hboneSocket is ztunnel's outbound HBONE socket inside the pod's namespace, as addProcessInfo leaves it.
func hboneSocket(sport uint16, dst string) network.ConnectionStats {
	return tcpConn(tunnelTestPodNS, tunnelTestPodIP, sport, dst, 15008, network.OUTGOING, tunnelTestZtunnel)
}

func outboundStream(socket network.ConnectionStats, streamID uint32, authority, forwardedFor string) network.ProxyTunnel {
	return network.ProxyTunnel{
		Source: socket.Source, Dest: socket.Dest, SPort: socket.SPort, DPort: socket.DPort,
		NetNS: socket.NetNS, ProxyType: network.ProxyTypeZtunnel, Direction: network.OUTGOING,
		StreamID: streamID, TunnelDestination: authority, OriginalSource: forwardedFor,
	}
}

func assertAttributed(t *testing.T, c network.ConnectionStats, want *intern.Value) {
	t.Helper()
	assert.Equal(t, want.Get(), c.ContainerID.Source.Get())
	assert.Equal(t, tunnelTestZtunnel, c.NetNSOriginalContainerID)
	assert.Nil(t, c.Tags, "the proxy's process tags must be dropped")
}

func assertUnchanged(t *testing.T, c network.ConnectionStats) {
	t.Helper()
	assert.Equal(t, tunnelTestZtunnel.Get(), c.ContainerID.Source.Get())
	assert.Nil(t, c.NetNSOriginalContainerID)
	assert.NotNil(t, c.Tags)
}

type tunnelCounters struct{ matched, ambiguous, noCandidate, conflict float64 }

func readTunnelCounters() tunnelCounters {
	return tunnelCounters{
		matched:     netnsAttributionTelemetry.multiContainerMatched.WithValues().Get(),
		ambiguous:   netnsAttributionTelemetry.multiContainerAmbiguous.WithValues().Get(),
		noCandidate: netnsAttributionTelemetry.multiContainerNoCandidate.WithValues().Get(),
		conflict:    netnsAttributionTelemetry.multiContainerPooledConflict.WithValues().Get(),
	}
}

func (c tunnelCounters) since(before tunnelCounters) tunnelCounters {
	return tunnelCounters{c.matched - before.matched, c.ambiguous - before.ambiguous, c.noCandidate - before.noCandidate, c.conflict - before.conflict}
}

func TestAttributeTunnelsEachContainerCallsADifferentDestination(t *testing.T) {
	r := newTunnelTestResolver(t)
	before := readTunnelCounters()

	// app-a calls a service behind a waypoint, app-b a direct service; ztunnel opens one HBONE socket for each
	sockA := hboneSocket(40000, "10.2.0.9") // waypoint
	sockB := hboneSocket(40001, "10.3.0.4") // destination pod
	conns := []network.ConnectionStats{
		appConn(tunnelTestAppA, 51000, "10.96.0.10", 80),
		appConn(tunnelTestAppB, 52000, "10.96.0.20", 80),
		sockA,
		sockB,
	}
	tunnels := []network.ProxyTunnel{
		outboundStream(sockA, 1, "10.96.0.10:80", `10.1.0.7:51000`),
		outboundStream(sockB, 1, "10.3.0.4:8080", `10.1.0.7:52000`),
	}

	r.attributeTunnels(conns, tunnels)

	assertAttributed(t, conns[2], tunnelTestAppA)
	assertAttributed(t, conns[3], tunnelTestAppB)
	assert.Equal(t, tunnelTestAppA, conns[0].ContainerID.Source, "application connections are untouched")
	assert.Nil(t, conns[0].NetNSOriginalContainerID)
	assert.Equal(t, tunnelCounters{matched: 2}, readTunnelCounters().since(before))
}

func TestAttributeTunnelsBothContainersCallTheSameDestination(t *testing.T) {
	r := newTunnelTestResolver(t)
	before := readTunnelCounters()

	// HBONE connections are pooled per destination, so both apps' streams share one socket
	sock := hboneSocket(40000, "10.3.0.4")
	conns := []network.ConnectionStats{
		appConn(tunnelTestAppA, 51000, "10.96.0.30", 80),
		appConn(tunnelTestAppB, 52000, "10.96.0.30", 80),
		sock,
	}
	tunnels := []network.ProxyTunnel{
		outboundStream(sock, 1, "10.3.0.4:8080", "10.1.0.7:51000"),
		outboundStream(sock, 3, "10.3.0.4:8080", "10.1.0.7:52000"),
	}

	r.attributeTunnels(conns, tunnels)

	assertUnchanged(t, conns[2])
	assert.Equal(t, tunnelCounters{ambiguous: 1}, readTunnelCounters().since(before))

	t.Run("without forwarded headers the shared original destination is ambiguous too", func(t *testing.T) {
		before := readTunnelCounters()
		sock := hboneSocket(40002, "10.2.0.9")
		conns := []network.ConnectionStats{
			appConn(tunnelTestAppA, 51010, "10.96.0.30", 80),
			appConn(tunnelTestAppB, 52010, "10.96.0.30", 80),
			sock,
		}
		r.attributeTunnels(conns, []network.ProxyTunnel{outboundStream(sock, 1, "10.96.0.30:80", "")})
		assertUnchanged(t, conns[2])
		assert.Equal(t, tunnelCounters{ambiguous: 1}, readTunnelCounters().since(before))
	})
}

func TestAttributeTunnelsPooledSocketLaterSeesTheOtherContainer(t *testing.T) {
	r := newTunnelTestResolver(t)
	sock := hboneSocket(40000, "10.3.0.4")
	cycle := func(tunnels ...network.ProxyTunnel) network.ConnectionStats {
		conns := []network.ConnectionStats{
			appConn(tunnelTestAppA, 51000, "10.96.0.30", 80),
			appConn(tunnelTestAppB, 52000, "10.96.0.30", 80),
			sock,
		}
		r.attributeTunnels(conns, tunnels)
		return conns[2]
	}
	before := readTunnelCounters()

	// cycle 1: only app-a's stream
	assertAttributed(t, cycle(outboundStream(sock, 1, "10.3.0.4:8080", "10.1.0.7:51000")), tunnelTestAppA)
	// cycle 2: the pooled socket carries no new stream and keeps app-a
	assertAttributed(t, cycle(), tunnelTestAppA)
	// cycle 3: app-b reuses the pooled socket; it goes back to ztunnel
	assertUnchanged(t, cycle(outboundStream(sock, 3, "10.3.0.4:8080", "10.1.0.7:52000")))
	// cycle 4: a socket that carried both containers never picks one again
	assertUnchanged(t, cycle(outboundStream(sock, 5, "10.3.0.4:8080", "10.1.0.7:51000")))
	assertUnchanged(t, cycle())

	assert.Equal(t, tunnelCounters{matched: 2, ambiguous: 3, conflict: 1}, readTunnelCounters().since(before))
}

func TestAttributeTunnelsFallsBackToRedirectedDestination(t *testing.T) {
	r := newTunnelTestResolver(t)
	sock := hboneSocket(40000, "10.2.0.9")
	notRedirected := tcpConn(tunnelTestPodNS, tunnelTestPodIP, 52000, "10.96.0.10", 80, network.OUTGOING, tunnelTestAppB)
	conns := []network.ConnectionStats{
		appConn(tunnelTestAppA, 51000, "10.96.0.10", 80),
		// a connection with the same destination that conntrack didn't redirect to ztunnel isn't on the tunnel
		notRedirected,
		sock,
	}
	r.attributeTunnels(conns, []network.ProxyTunnel{outboundStream(sock, 1, "10.96.0.10:80", "")})
	assertAttributed(t, conns[2], tunnelTestAppA)

	t.Run("a forwarded caller missing from the cycle isn't replaced by a destination match", func(t *testing.T) {
		// app-a's short call has already gone; app-b has a redirected connection to the same destination
		sock := hboneSocket(40001, "10.2.0.9")
		conns := []network.ConnectionStats{appConn(tunnelTestAppB, 52000, "10.96.0.10", 80), sock}
		r.attributeTunnels(conns, []network.ProxyTunnel{outboundStream(sock, 1, "10.96.0.10:80", "10.1.0.7:51000")})
		assertUnchanged(t, conns[1])
	})
}

func TestAttributeTunnelsInboundListener(t *testing.T) {
	r := newTunnelTestResolver(t)
	// ztunnel terminates inbound HBONE in the pod's namespace and delivers to the pod's port 8080, which app-b
	// listens on; ztunnel's own delivery leg is in the same namespace
	inbound := tcpConn(tunnelTestPodNS, tunnelTestPodIP, 15008, "10.4.0.2", 45000, network.INCOMING, tunnelTestZtunnel)
	conns := []network.ConnectionStats{
		tcpConn(tunnelTestPodNS, tunnelTestPodIP, 8080, "10.4.0.2", 33000, network.INCOMING, tunnelTestAppB),
		tcpConn(tunnelTestPodNS, "10.4.0.2", 33000, tunnelTestPodIP, 8080, network.OUTGOING, tunnelTestZtunnel),
		tcpConn(tunnelTestPodNS, tunnelTestPodIP, 9090, "10.4.0.3", 33001, network.INCOMING, tunnelTestAppA),
		inbound,
	}
	// the decoder keys the stream by its socket in either orientation
	stream := network.ProxyTunnel{
		Source: inbound.Dest, Dest: inbound.Source, SPort: inbound.DPort, DPort: inbound.SPort,
		NetNS: tunnelTestPodNS, Direction: network.INCOMING, StreamID: 1, TunnelDestination: "10.1.0.7:8080",
	}
	r.attributeTunnels(conns, []network.ProxyTunnel{stream})
	assertAttributed(t, conns[3], tunnelTestAppB)
}

func TestAttributeTunnelsLeavesOtherSocketsAlone(t *testing.T) {
	r := newTunnelTestResolver(t)
	before := readTunnelCounters()

	// already attributed by the single-container path
	solo := tcpConn(tunnelTestSoloNS, "10.1.0.8", 40000, "10.3.0.4", 15008, network.OUTGOING, tunnelTestSolo)
	solo.NetNSOriginalContainerID = tunnelTestZtunnel
	// not on a tunnel port
	plain := tcpConn(tunnelTestPodNS, tunnelTestPodIP, 40001, "10.3.0.4", 443, network.OUTGOING, tunnelTestZtunnel)
	// no stream matches either container
	unmatched := hboneSocket(40002, "10.3.0.4")
	conns := []network.ConnectionStats{
		appConn(tunnelTestAppA, 51000, "10.96.0.10", 80),
		solo, plain, unmatched,
	}
	tunnels := []network.ProxyTunnel{
		outboundStream(unmatched, 1, "10.3.0.4:8080", "10.1.0.7:59999"),
		// streams on sockets attributeTunnels isn't considering are ignored
		outboundStream(plain, 1, "10.96.0.10:80", "10.1.0.7:51000"),
	}
	r.attributeTunnels(conns, tunnels)

	assert.Equal(t, tunnelTestSolo, conns[1].ContainerID.Source)
	assert.Equal(t, tunnelTestZtunnel, conns[1].NetNSOriginalContainerID)
	assertUnchanged(t, conns[2])
	assertUnchanged(t, conns[3])
	assert.Equal(t, tunnelCounters{noCandidate: 1}, readTunnelCounters().since(before))
}

func TestAttributeTunnelsForgetsIdlePooledSockets(t *testing.T) {
	r := newTunnelTestResolver(t)
	now := time.Now()
	r.now = func() time.Time { return now }
	sock := hboneSocket(40000, "10.3.0.4")
	conns := []network.ConnectionStats{appConn(tunnelTestAppA, 51000, "10.96.0.30", 80), sock}
	r.attributeTunnels(conns, []network.ProxyTunnel{outboundStream(sock, 1, "10.3.0.4:8080", "10.1.0.7:51000")})
	require.Len(t, r.pinnedTunnels, 1)

	now = now.Add(removedContainerGrace + time.Second)
	r.attributeTunnels(nil, nil)
	assert.Empty(t, r.pinnedTunnels)
}

func TestParseTunnelAddresses(t *testing.T) {
	ap, ok := parseHostPort(`"10.1.0.7:51000"`)
	require.True(t, ok)
	assert.Equal(t, "10.1.0.7:51000", ap.String())
	ap, ok = parseHostPort("[::ffff:10.1.0.7]:80")
	require.True(t, ok)
	assert.Equal(t, "10.1.0.7:80", ap.String())
	_, ok = parseHostPort("svc.ns.svc.cluster.local:80")
	assert.False(t, ok)

	port, ok := authorityPort("svc.ns.svc.cluster.local:8079")
	require.True(t, ok)
	assert.Equal(t, uint16(8079), port)
	_, ok = authorityPort("svc")
	assert.False(t, ok)
}

const sec = uint64(time.Second)

// closedAt makes c a closed connection that lasted d and last sent or received at last, as
// the eBPF close path reports it: Duration is the elapsed time.
func closedAt(c network.ConnectionStats, d, last uint64) network.ConnectionStats {
	c.IsClosed = true
	c.Duration = time.Duration(d)
	c.LastUpdateEpoch = last
	return c
}

// openSince makes c an open connection created at created: Duration still holds the creation ktime.
func openSince(c network.ConnectionStats, created, last uint64) network.ConnectionStats {
	c.Duration = time.Duration(created)
	c.LastUpdateEpoch = last
	return c
}

func streamAt(s network.ProxyTunnel, openedAt uint64) network.ProxyTunnel {
	s.OpenTimestampNs = openedAt
	return s
}

func TestAttributeTunnelsSharedSourcePortWithDisjointLifetimes(t *testing.T) {
	// app-a and app-b share the pod IP, and the kernel gave both the same ephemeral port, to different destinations,
	// at different times in one cycle: app-a through a waypoint, app-b to a direct service
	sockA := hboneSocket(40000, "10.2.0.9")
	sockB := hboneSocket(40001, "10.3.0.4")
	streamA := streamAt(outboundStream(sockA, 1, "100.64.0.24:8080", "10.1.0.7:51000"), 1000*sec+sec/1000)

	t.Run("both closed", func(t *testing.T) {
		r := newTunnelTestResolver(t)
		before := readTunnelCounters()
		excludedBefore := netnsAttributionTelemetry.multiContainerLifetimeExcluded.WithValues().Get()
		conns := []network.ConnectionStats{
			closedAt(appConn(tunnelTestAppA, 51000, "172.20.10.66", 8080), 2*sec, 1001*sec),
			closedAt(appConn(tunnelTestAppB, 51000, "172.20.10.77", 9090), sec, 1010*sec+sec/2),
			sockA, sockB,
		}
		tunnels := []network.ProxyTunnel{
			streamA,
			streamAt(outboundStream(sockB, 1, "10.3.0.4:9090", "10.1.0.7:51000"), 1010*sec+sec/1000),
		}
		// a second cycle with the same records must not see a conflict on the pinned sockets
		for range 2 {
			cycle := append([]network.ConnectionStats(nil), conns...)
			r.attributeTunnels(cycle, tunnels)
			assertAttributed(t, cycle[2], tunnelTestAppA)
			assertAttributed(t, cycle[3], tunnelTestAppB)
		}
		assert.Equal(t, tunnelCounters{matched: 4}, readTunnelCounters().since(before))
		assert.Equal(t, float64(4), netnsAttributionTelemetry.multiContainerLifetimeExcluded.WithValues().Get()-excludedBefore)
	})

	t.Run("the other container's connection is still open", func(t *testing.T) {
		r := newTunnelTestResolver(t)
		conns := []network.ConnectionStats{
			closedAt(appConn(tunnelTestAppA, 51000, "172.20.10.66", 8080), 2*sec, 1001*sec),
			openSince(appConn(tunnelTestAppB, 51000, "172.20.10.77", 9090), 1010*sec, 1020*sec),
			sockA,
		}
		r.attributeTunnels(conns, []network.ProxyTunnel{streamA})
		assertAttributed(t, conns[2], tunnelTestAppA)
	})

	t.Run("a stream opened while only the open connection existed", func(t *testing.T) {
		r := newTunnelTestResolver(t)
		conns := []network.ConnectionStats{
			closedAt(appConn(tunnelTestAppA, 51000, "172.20.10.66", 8080), 2*sec, 1001*sec),
			openSince(appConn(tunnelTestAppB, 51000, "172.20.10.77", 9090), 1010*sec, 1020*sec),
			sockB,
		}
		r.attributeTunnels(conns, []network.ProxyTunnel{streamAt(outboundStream(sockB, 1, "10.3.0.4:9090", "10.1.0.7:51000"), 1015*sec)})
		assertAttributed(t, conns[2], tunnelTestAppB)
	})
}

func TestAttributeTunnelsSharedSourcePortStaysAmbiguous(t *testing.T) {
	sock := hboneSocket(40000, "10.2.0.9")
	for name, tc := range map[string]struct {
		appA, appB network.ConnectionStats
		openedAt   uint64
	}{
		"overlapping lifetimes": {
			appA:     closedAt(appConn(tunnelTestAppA, 51000, "172.20.10.66", 8080), 5*sec, 1004*sec),
			appB:     openSince(appConn(tunnelTestAppB, 51000, "172.20.10.77", 9090), 1001*sec, 1003*sec),
			openedAt: 1002 * sec,
		},
		"no stream open time": {
			appA: closedAt(appConn(tunnelTestAppA, 51000, "172.20.10.66", 8080), 2*sec, 1001*sec),
			appB: closedAt(appConn(tunnelTestAppB, 51000, "172.20.10.77", 9090), sec, 1010*sec),
		},
		"no connection timestamps": {
			appA:     appConn(tunnelTestAppA, 51000, "172.20.10.66", 8080),
			appB:     appConn(tunnelTestAppB, 51000, "172.20.10.77", 9090),
			openedAt: 1000 * sec,
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newTunnelTestResolver(t)
			before := readTunnelCounters()
			conns := []network.ConnectionStats{tc.appA, tc.appB, sock}
			r.attributeTunnels(conns, []network.ProxyTunnel{streamAt(outboundStream(sock, 1, "100.64.0.24:8080", "10.1.0.7:51000"), tc.openedAt)})
			assertUnchanged(t, conns[2])
			assert.Equal(t, tunnelCounters{ambiguous: 1}, readTunnelCounters().since(before))
		})
	}
}

func TestConnLifetime(t *testing.T) {
	outgoing := tcpConn(tunnelTestPodNS, tunnelTestPodIP, 51000, "10.96.0.10", 80, network.OUTGOING, tunnelTestAppA)

	openConn := openSince(outgoing, 100*sec, 150*sec)
	open := lifetimeOf(&openConn)
	assert.True(t, open.known)
	assert.True(t, open.excludes(99*sec), "before creation")
	assert.False(t, open.excludes(100*sec-streamLifetimeSlack/2), "within the slack")
	assert.False(t, open.excludes(10000*sec), "an open connection has no end")

	// started in [140s, 150s], closed in [150s, 160s]
	closedConn := closedAt(outgoing, 10*sec, 150*sec)
	closed := lifetimeOf(&closedConn)
	assert.True(t, closed.known)
	assert.True(t, closed.excludes(139*sec))
	assert.False(t, closed.excludes(140*sec))
	assert.False(t, closed.excludes(160*sec))
	assert.True(t, closed.excludes(161*sec))
	assert.False(t, closed.excludes(0), "an unknown open time never excludes")

	rolledUp := closedAt(outgoing, 10*sec, 150*sec)
	rolledUp.SPort = 0
	assert.False(t, lifetimeOf(&rolledUp).known, "a rolled-up connection mixes several connections' fields")

	inconsistent := closedAt(outgoing, 200*sec, 150*sec)
	assert.False(t, lifetimeOf(&inconsistent).known)
	assert.False(t, lifetimeOf(&outgoing).known, "no timestamps")
}

func streamContainers(tunnels []network.ProxyTunnel) []string {
	out := make([]string, len(tunnels))
	for i := range tunnels {
		out[i] = tunnels[i].SourceContainerID
	}
	return out
}

func TestAttributeStreamsPooledSocketCarryingTwoContainers(t *testing.T) {
	r := newTunnelTestResolver(t)
	before := readTunnelCounters()

	// like client-two-apps: one pooled HBONE socket to a direct server carries both containers' streams in pairs
	sock := hboneSocket(40000, "10.3.0.4")
	conns := []network.ConnectionStats{
		openSince(appConn(tunnelTestAppA, 51000, "10.96.0.30", 80), 1000*sec, 1001*sec),
		openSince(appConn(tunnelTestAppB, 52000, "10.96.0.30", 80), 1000*sec, 1001*sec),
		sock,
	}
	tunnels := []network.ProxyTunnel{
		streamAt(outboundStream(sock, 1, "10.3.0.4:8080", "10.1.0.7:51000"), 1000*sec+1),
		streamAt(outboundStream(sock, 3, "10.3.0.4:8080", "10.1.0.7:52000"), 1000*sec+2),
	}
	r.attributeTunnels(conns, tunnels)

	assert.Equal(t, []string{"tunnel-app-a", "tunnel-app-b"}, streamContainers(tunnels))
	assertUnchanged(t, conns[2])
	assert.Equal(t, tunnelCounters{ambiguous: 1}, readTunnelCounters().since(before), "the socket decision is unchanged")
}

func TestAttributeStreamsSingleContainerPod(t *testing.T) {
	r := newTunnelTestResolver(t)
	// the single-container path already attributed the socket; the stream still gets its own container
	sock := tcpConn(tunnelTestSoloNS, "10.1.0.8", 40000, "10.3.0.4", 15008, network.OUTGOING, tunnelTestSolo)
	sock.NetNSOriginalContainerID = tunnelTestZtunnel
	conns := []network.ConnectionStats{
		tcpConn(tunnelTestSoloNS, "10.1.0.8", 51000, "10.96.0.10", 80, network.OUTGOING, tunnelTestSolo),
		// ztunnel's own socket in the pod's namespace with the same source port never counts
		tcpConn(tunnelTestSoloNS, "10.1.0.8", 51000, "10.3.0.9", 15008, network.OUTGOING, tunnelTestZtunnel),
		sock,
	}
	tunnels := []network.ProxyTunnel{outboundStream(sock, 1, "10.3.0.4:8080", "10.1.0.8:51000")}
	r.attributeTunnels(conns, tunnels)
	assert.Equal(t, []string{"tunnel-solo"}, streamContainers(tunnels))
	assert.Equal(t, tunnelTestSolo, conns[2].ContainerID.Source)
}

func TestAttributeStreamsLeavesUnprovenStreamsEmpty(t *testing.T) {
	r := newTunnelTestResolver(t)
	sock := hboneSocket(40000, "10.2.0.9")
	conns := []network.ConnectionStats{
		closedAt(appConn(tunnelTestAppA, 51000, "10.96.0.10", 80), 5*sec, 1004*sec),
		openSince(appConn(tunnelTestAppB, 51000, "10.96.0.20", 80), 1001*sec, 1003*sec),
		sock,
	}
	tunnels := []network.ProxyTunnel{
		// no forwarded address: the destination fallback would name app-a, but it's an inference
		outboundStream(sock, 1, "10.96.0.10:80", ""),
		// both containers' connections with this source port were open at the stream's open time
		streamAt(outboundStream(sock, 3, "10.3.0.4:8080", "10.1.0.7:51000"), 1002*sec),
		// no container's connection has this source
		outboundStream(sock, 5, "10.3.0.4:8080", "10.1.0.7:59999"),
		// inbound streams and other proxies' streams aren't attributed
		{Source: sock.Source, Dest: sock.Dest, SPort: sock.SPort, DPort: sock.DPort, NetNS: sock.NetNS,
			ProxyType: network.ProxyTypeZtunnel, Direction: network.INCOMING, OriginalSource: "10.1.0.7:51000"},
		{Source: sock.Source, Dest: sock.Dest, SPort: sock.SPort, DPort: sock.DPort, NetNS: sock.NetNS,
			ProxyType: network.ProxyTypeEnvoy, Direction: network.OUTGOING, OriginalSource: "10.1.0.7:51000", SourceContainerID: "stale"},
	}
	r.attributeTunnels(conns, tunnels)
	assert.Equal(t, []string{"", "", "", "", ""}, streamContainers(tunnels))
}
