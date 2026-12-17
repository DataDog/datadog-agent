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
	require.False(t, ok, "resolve must leave a two-container pod's sockets on ztunnel")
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

// appConn is an application's connection that istio-cni redirected to ztunnel's outbound capture port (15001);
// the socket keeps its original destination and conntrack holds the redirect.
func appConn(container *intern.Value, sport uint16, dst string, dport uint16) network.ConnectionStats {
	c := tcpConn(tunnelTestPodNS, tunnelTestPodIP, sport, dst, dport, network.OUTGOING, container)
	c.IPTranslation = &network.IPTranslation{
		ReplSrcIP:   util.AddressFromString("127.0.0.1"),
		ReplDstIP:   util.AddressFromString(tunnelTestPodIP),
		ReplSrcPort: 15001,
		ReplDstPort: sport,
	}
	return c
}

// remappedAppConn is an app connection whose source port nf_nat remapped to natPort on its redirect to ztunnel,
// because its reply tuple clashed with an older conntrack entry for the same port; ztunnel sees podIP:natPort.
func remappedAppConn(container *intern.Value, sport uint16, dst string, dport uint16, natPort uint16) network.ConnectionStats {
	c := appConn(container, sport, dst, dport)
	c.IPTranslation.ReplDstPort = natPort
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

func assertUnchanged(t *testing.T, c network.ConnectionStats) {
	t.Helper()
	assert.Equal(t, tunnelTestZtunnel.Get(), c.ContainerID.Source.Get())
	assert.Nil(t, c.NetNSOriginalContainerID)
	assert.NotNil(t, c.Tags)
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

type streamCounters struct {
	matched, ambiguous, noCandidate, lifetimeExcluded, viaTranslation, unknownOnly, deferred float64
}

func readStreamCounters() streamCounters {
	return streamCounters{
		matched:          netnsAttributionTelemetry.streamMatched.WithValues().Get(),
		ambiguous:        netnsAttributionTelemetry.streamAmbiguous.WithValues().Get(),
		noCandidate:      netnsAttributionTelemetry.streamNoCandidate.WithValues().Get(),
		lifetimeExcluded: netnsAttributionTelemetry.streamLifetimeExcluded.WithValues().Get(),
		viaTranslation:   netnsAttributionTelemetry.streamMatchedViaTranslation.WithValues().Get(),
		unknownOnly:      netnsAttributionTelemetry.streamUnknownContainer.WithValues().Get(),
		deferred:         netnsAttributionTelemetry.streamDeferredClosed.WithValues().Get(),
	}
}

func (c streamCounters) since(before streamCounters) streamCounters {
	return streamCounters{
		c.matched - before.matched, c.ambiguous - before.ambiguous, c.noCandidate - before.noCandidate,
		c.lifetimeExcluded - before.lifetimeExcluded, c.viaTranslation - before.viaTranslation,
		c.unknownOnly - before.unknownOnly, c.deferred - before.deferred,
	}
}

func streamContainers(tunnels []network.ProxyTunnel) []string {
	out := make([]string, len(tunnels))
	for i := range tunnels {
		out[i] = tunnels[i].SourceContainerID
	}
	return out
}

func TestAttributeStreamsMultiAppPodSocketStaysOnZtunnel(t *testing.T) {
	r := newTunnelTestResolver(t)
	before := readStreamCounters()

	// like client-two-apps: client (app-a) and sql-proxy (app-b) both call direct-server over one pooled HBONE
	// socket. Only sql-proxy's first stream has its headers decoded; the later streams, client's among them, carry
	// no forwarded address. One decoded stream from one container must not stand for the whole socket.
	sock := hboneSocket(55440, "100.64.0.26")
	cycle := func(tunnels ...network.ProxyTunnel) (network.ConnectionStats, []network.ProxyTunnel) {
		conns := []network.ConnectionStats{
			openSince(appConn(tunnelTestAppA, 51000, "172.20.10.66", 8080), 1000*sec, 1100*sec),
			openSince(appConn(tunnelTestAppB, 52000, "172.20.10.66", 8080), 1000*sec, 1100*sec),
			sock,
		}
		r.attributeStreams(conns, tunnels)
		return conns[2], tunnels
	}

	got, tunnels := cycle(
		streamAt(outboundStream(sock, 1, "100.64.0.24:8080", "10.1.0.7:52000"), 1000*sec+1),
		outboundStream(sock, 3, "100.64.0.24:8080", ""),
		outboundStream(sock, 5, "100.64.0.24:8080", ""),
	)
	assertUnchanged(t, got)
	assert.Equal(t, []string{"tunnel-app-b", "", ""}, streamContainers(tunnels))

	// later cycles with only undecoded streams, or no stream records, leave it there too
	got, tunnels = cycle(outboundStream(sock, 7, "100.64.0.24:8080", ""))
	assertUnchanged(t, got)
	assert.Equal(t, []string{""}, streamContainers(tunnels))
	got, _ = cycle()
	assertUnchanged(t, got)

	assert.Equal(t, streamCounters{matched: 1}, readStreamCounters().since(before))
}

func TestAttributeStreamsPooledSocketCarryingTwoContainers(t *testing.T) {
	r := newTunnelTestResolver(t)
	before := readStreamCounters()

	// one pooled HBONE socket to a direct server carries both containers' streams in pairs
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
	r.attributeStreams(conns, tunnels)

	assert.Equal(t, []string{"tunnel-app-a", "tunnel-app-b"}, streamContainers(tunnels))
	assertUnchanged(t, conns[2])
	assert.Equal(t, tunnelTestAppA, conns[0].ContainerID.Source, "application connections are untouched")
	assert.Equal(t, streamCounters{matched: 2}, readStreamCounters().since(before))
}

func TestAttributeStreamsSharedSourcePortWithDisjointLifetimes(t *testing.T) {
	// app-a and app-b share the pod IP, and the kernel gave both the same ephemeral port, to different destinations,
	// at different times in one cycle: app-a through a waypoint, app-b to a direct service
	sockA := hboneSocket(40000, "10.2.0.9")
	sockB := hboneSocket(40001, "10.3.0.4")
	streamA := streamAt(outboundStream(sockA, 1, "100.64.0.24:8080", "10.1.0.7:51000"), 1000*sec+sec/1000)
	streamB := func(openedAt uint64) network.ProxyTunnel {
		return streamAt(outboundStream(sockB, 1, "10.3.0.4:9090", "10.1.0.7:51000"), openedAt)
	}

	t.Run("both closed", func(t *testing.T) {
		r := newTunnelTestResolver(t)
		before := readStreamCounters()
		conns := []network.ConnectionStats{
			closedAt(appConn(tunnelTestAppA, 51000, "172.20.10.66", 8080), 2*sec, 1001*sec),
			closedAt(appConn(tunnelTestAppB, 51000, "172.20.10.77", 9090), sec, 1010*sec+sec/2),
			sockA, sockB,
		}
		tunnels := []network.ProxyTunnel{streamA, streamB(1010*sec + sec/1000)}
		r.attributeStreams(conns, tunnels)
		assert.Equal(t, []string{"tunnel-app-a", "tunnel-app-b"}, streamContainers(tunnels))
		assertUnchanged(t, conns[2])
		assertUnchanged(t, conns[3])
		assert.Equal(t, streamCounters{matched: 2, lifetimeExcluded: 2}, readStreamCounters().since(before))
	})

	t.Run("the other container's connection is still open", func(t *testing.T) {
		r := newTunnelTestResolver(t)
		conns := []network.ConnectionStats{
			closedAt(appConn(tunnelTestAppA, 51000, "172.20.10.66", 8080), 2*sec, 1001*sec),
			openSince(appConn(tunnelTestAppB, 51000, "172.20.10.77", 9090), 1010*sec, 1020*sec),
		}
		tunnels := []network.ProxyTunnel{streamA, streamB(1015 * sec)}
		r.attributeStreams(conns, tunnels)
		assert.Equal(t, []string{"tunnel-app-a", "tunnel-app-b"}, streamContainers(tunnels))
	})
}

func TestAttributeStreamsSharedSourcePortStaysAmbiguous(t *testing.T) {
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
			before := readStreamCounters()
			tunnels := []network.ProxyTunnel{streamAt(outboundStream(sock, 1, "100.64.0.24:8080", "10.1.0.7:51000"), tc.openedAt)}
			r.attributeStreams([]network.ConnectionStats{tc.appA, tc.appB, sock}, tunnels)
			assert.Equal(t, []string{""}, streamContainers(tunnels))
			// a closed competitor keeps it pending; it's counted once it's final or no longer drained
			r.attributeStreams(nil, nil)
			assert.Equal(t, streamCounters{ambiguous: 1}, readStreamCounters().since(before))
		})
	}
}

func TestAttributeStreamsRemappedSourcePort(t *testing.T) {
	r := newTunnelTestResolver(t)
	before := readStreamCounters()

	// app-b's earlier connection from port 43344 closed and its conntrack entry lingers in TIME_WAIT. app-a's new
	// connection reuses 43344 toward another destination; both are redirected to 127.0.0.1:15001, so nf_nat remaps
	// app-a's source to 22129 and ztunnel forwards for=10.1.0.7:22129, a port no socket has.
	sockOld := hboneSocket(40000, "10.2.0.9")
	sockNew := hboneSocket(40001, "10.3.0.4")
	conns := []network.ConnectionStats{
		closedAt(appConn(tunnelTestAppB, 43344, "172.20.10.77", 9090), sec, 1001*sec),
		openSince(remappedAppConn(tunnelTestAppA, 43344, "172.20.225.91", 8080, 22129), 1030*sec, 1031*sec),
		sockOld, sockNew,
	}
	tunnels := []network.ProxyTunnel{
		streamAt(outboundStream(sockOld, 1, "10.2.0.9:9090", "10.1.0.7:43344"), 1000*sec+sec/2),
		streamAt(outboundStream(sockNew, 1, "10.3.0.4:8080", "10.1.0.7:22129"), 1030*sec+sec/1000),
	}
	r.attributeStreams(conns, tunnels)

	assert.Equal(t, []string{"tunnel-app-b", "tunnel-app-a"}, streamContainers(tunnels))
	assertUnchanged(t, conns[2])
	assertUnchanged(t, conns[3])
	// app-a's remapped connection is indexed only by its NAT'd source, so the old stream never sees it
	assert.Equal(t, streamCounters{matched: 2, viaTranslation: 1}, readStreamCounters().since(before))
}

func TestAttributeStreamsTranslatedPortSharedOverTime(t *testing.T) {
	// nf_nat handed the same remapped port, 22129, to app-a's connection and later to app-b's, both from reused
	// ephemeral ports; each stream belongs to the connection open when it opened
	sockA := hboneSocket(40000, "10.2.0.9")
	sockB := hboneSocket(40001, "10.3.0.4")
	streamA := streamAt(outboundStream(sockA, 1, "10.2.0.9:8080", "10.1.0.7:22129"), 1000*sec+sec/1000)
	streamB := streamAt(outboundStream(sockB, 1, "10.3.0.4:9090", "10.1.0.7:22129"), 1020*sec+sec/1000)

	t.Run("lifetimes tell them apart", func(t *testing.T) {
		r := newTunnelTestResolver(t)
		before := readStreamCounters()
		conns := []network.ConnectionStats{
			closedAt(remappedAppConn(tunnelTestAppA, 43344, "172.20.10.66", 8080, 22129), 2*sec, 1001*sec),
			openSince(remappedAppConn(tunnelTestAppB, 45000, "172.20.10.77", 9090, 22129), 1020*sec, 1021*sec),
			sockA, sockB,
		}
		tunnels := []network.ProxyTunnel{streamA, streamB}
		r.attributeStreams(conns, tunnels)
		assert.Equal(t, []string{"tunnel-app-a", "tunnel-app-b"}, streamContainers(tunnels))
		assert.Equal(t, streamCounters{matched: 2, lifetimeExcluded: 2, viaTranslation: 2}, readStreamCounters().since(before))
	})

	t.Run("overlapping lifetimes stay empty", func(t *testing.T) {
		r := newTunnelTestResolver(t)
		before := readStreamCounters()
		conns := []network.ConnectionStats{
			closedAt(remappedAppConn(tunnelTestAppA, 43344, "172.20.10.66", 8080, 22129), 30*sec, 1025*sec),
			openSince(remappedAppConn(tunnelTestAppB, 45000, "172.20.10.77", 9090, 22129), 1010*sec, 1021*sec),
		}
		tunnels := []network.ProxyTunnel{streamB}
		r.attributeStreams(conns, tunnels)
		assert.Equal(t, []string{""}, streamContainers(tunnels))
		r.attributeStreams(nil, nil)
		assert.Equal(t, streamCounters{ambiguous: 1}, readStreamCounters().since(before))
	})

	t.Run("ztunnel's own NAT'd sockets never count", func(t *testing.T) {
		r := newTunnelTestResolver(t)
		own := remappedAppConn(tunnelTestZtunnel, 43344, "172.20.10.66", 8080, 22129)
		tunnels := []network.ProxyTunnel{streamB}
		r.attributeStreams([]network.ConnectionStats{own}, tunnels)
		assert.Equal(t, []string{""}, streamContainers(tunnels))
	})
}

func TestAttributeStreamsSocketPortsThatZtunnelNeverSees(t *testing.T) {
	// nf_nat remapped app-a's connection to 22129; for=10.1.0.7:22129 must not match a connection whose socket
	// port is 22129 but which ztunnel never saw from it
	sock := hboneSocket(40001, "10.3.0.4")
	stream := streamAt(outboundStream(sock, 1, "10.3.0.4:8080", "10.1.0.7:22129"), 1030*sec+sec/1000)
	remappedA := openSince(remappedAppConn(tunnelTestAppA, 43344, "172.20.225.91", 8080, 22129), 1030*sec, 1031*sec)

	for name, other := range map[string]network.ConnectionStats{
		// app-b's own connection from 22129 was remapped too, so ztunnel saw it as 10.1.0.7:30000
		"a remapped connection's socket port": openSince(remappedAppConn(tunnelTestAppB, 22129, "172.20.10.77", 9090, 30000), 1020*sec, 1031*sec),
		// app-b serves on 22129: an incoming connection's Source is the pod's listening address
		"an incoming connection's local port": openSince(tcpConn(tunnelTestPodNS, tunnelTestPodIP, 22129, "10.1.0.9", 51515, network.INCOMING, tunnelTestAppB), 1020*sec, 1031*sec),
	} {
		t.Run(name, func(t *testing.T) {
			r := newTunnelTestResolver(t)
			before := readStreamCounters()
			tunnels := []network.ProxyTunnel{stream}
			r.attributeStreams([]network.ConnectionStats{other, remappedA, sock}, tunnels)
			assert.Equal(t, []string{"tunnel-app-a"}, streamContainers(tunnels))
			assert.Equal(t, streamCounters{matched: 1, viaTranslation: 1}, readStreamCounters().since(before))
		})
	}
}

func TestAttributeStreamsConcurrentSharedPortOneRemapped(t *testing.T) {
	r := newTunnelTestResolver(t)
	before := readStreamCounters()

	// app-a and app-b both hold 43344, to different destinations, at the same time: app-a's redirect kept the port
	// and app-b's was remapped to 22129, so ztunnel saw 10.1.0.7:43344 for app-a only
	sockA := hboneSocket(40000, "10.2.0.9")
	sockB := hboneSocket(40001, "10.3.0.4")
	conns := []network.ConnectionStats{
		openSince(appConn(tunnelTestAppA, 43344, "172.20.10.66", 8080), 1000*sec, 1031*sec),
		openSince(remappedAppConn(tunnelTestAppB, 43344, "172.20.225.91", 8080, 22129), 1030*sec, 1031*sec),
		sockA, sockB,
	}
	tunnels := []network.ProxyTunnel{
		streamAt(outboundStream(sockA, 1, "10.2.0.9:8080", "10.1.0.7:43344"), 1030*sec+sec/2),
		streamAt(outboundStream(sockB, 1, "10.3.0.4:8080", "10.1.0.7:22129"), 1030*sec+sec/2),
	}
	r.attributeStreams(conns, tunnels)
	assert.Equal(t, []string{"tunnel-app-a", "tunnel-app-b"}, streamContainers(tunnels))
	assert.Equal(t, streamCounters{matched: 2, viaTranslation: 1}, readStreamCounters().since(before))
}

func TestAttributeStreamsDirectAndTranslatedCandidatesStayAmbiguous(t *testing.T) {
	sock := hboneSocket(40001, "10.3.0.4")
	// app-a's connection kept 22129 while app-b's was remapped to 22129, and both were open when the stream opened
	direct := openSince(appConn(tunnelTestAppA, 22129, "172.20.10.66", 8080), 1000*sec, 1031*sec)
	stream := streamAt(outboundStream(sock, 1, "10.3.0.4:8080", "10.1.0.7:22129"), 1030*sec+sec/2)

	t.Run("different containers", func(t *testing.T) {
		r := newTunnelTestResolver(t)
		before := readStreamCounters()
		tunnels := []network.ProxyTunnel{stream}
		r.attributeStreams([]network.ConnectionStats{
			direct, openSince(remappedAppConn(tunnelTestAppB, 43344, "172.20.225.91", 8080, 22129), 1030*sec, 1031*sec), sock,
		}, tunnels)
		assert.Equal(t, []string{""}, streamContainers(tunnels))
		assert.Equal(t, streamCounters{ambiguous: 1}, readStreamCounters().since(before))
	})

	t.Run("the same container", func(t *testing.T) {
		r := newTunnelTestResolver(t)
		before := readStreamCounters()
		tunnels := []network.ProxyTunnel{stream}
		r.attributeStreams([]network.ConnectionStats{
			direct, openSince(remappedAppConn(tunnelTestAppA, 43344, "172.20.225.91", 8080, 22129), 1030*sec, 1031*sec), sock,
		}, tunnels)
		assert.Equal(t, []string{"tunnel-app-a"}, streamContainers(tunnels))
		assert.Equal(t, streamCounters{matched: 1}, readStreamCounters().since(before))
	})
}

// A redirected app connection's translation has ReplSrcIP 127.0.0.1, so GetDelta marks it IntraHost, and
// fixOutgoingConnectionDirection flips an IntraHost OUTGOING connection from a non-ephemeral source port (by the
// host's ip_local_port_range) to an ephemeral destination port to INCOMING. A pod with a wider
// net.ipv4.ip_local_port_range (a k8s safe sysctl) calling a service on 50051 hits this; the redirect, not the
// Direction, must decide that the connection is a candidate.
func TestAttributeStreamsRedirectedConnFlippedToIncoming(t *testing.T) {
	lo, hi := network.EphemeralRange()
	require.True(t, lo > 20000 && hi >= 50051, "needs the default ephemeral range, got %d-%d", lo, hi)

	run := func(t *testing.T, extra ...network.ConnectionStats) ([]string, []network.ConnectionStats) {
		state := network.NewState(nil, 2*time.Minute, 50000, 75000, 75000, 7500, 7500, 7500, 7500, false, false, []int{53})
		state.RegisterClient("c")
		sock := hboneSocket(40001, "10.3.0.4")
		active := append([]network.ConnectionStats{
			openSince(appConn(tunnelTestAppA, 20000, "172.20.10.66", 50051), 1000*sec, 1031*sec),
			sock,
		}, extra...)
		for i := range active {
			active[i].Monotonic.SentBytes = 100
			active[i].Cookie = network.StatCookie(i + 1)
		}
		delta := state.GetDelta("c", 1031*sec, active, nil, nil)
		require.NotEmpty(t, delta.Conns)
		r := newTunnelTestResolver(t)
		tunnels := []network.ProxyTunnel{streamAt(outboundStream(sock, 1, "10.3.0.4:50051", "10.1.0.7:20000"), 1020*sec)}
		r.attributeStreams(delta.Conns, tunnels)
		return streamContainers(tunnels), delta.Conns
	}

	t.Run("only candidate dropped", func(t *testing.T) {
		got, conns := run(t)
		for _, c := range conns {
			if c.SPort == 20000 {
				require.Equal(t, network.INCOMING, c.Direction, "GetDelta no longer flips the redirected connection")
			}
		}
		assert.Equal(t, []string{"tunnel-app-a"}, got)
	})

	t.Run("a sibling on the same port stays ambiguous", func(t *testing.T) {
		// app-b holds 20000 toward another destination at the same time; its dport is not ephemeral, so it stays
		// OUTGOING. Both are candidates, so the stream must not be pinned on app-b.
		got, _ := run(t, openSince(appConn(tunnelTestAppB, 20000, "172.20.10.77", 443), 1000*sec, 1031*sec))
		assert.Equal(t, []string{""}, got)
	})
}

// A translation whose ReplDstIP isn't the socket's address isn't the pod-namespace redirect remap: it's a root-namespace
// SNAT entry (the ebpf conntracker looks there first), e.g. a lingering masquerade entry from an earlier
// non-redirected connection with the same 4-tuple, which deferredTranslationDeletes keeps while an active connection
// reuses the tuple. ztunnel still saw the socket's own source, but the connection is now only indexed by node IP.
func TestAttributeStreamsOtherTranslationKeepsSocketSource(t *testing.T) {
	sock := hboneSocket(40001, "10.3.0.4")
	stale := openSince(appConn(tunnelTestAppA, 43344, "93.184.216.34", 443), 1000*sec, 1031*sec)
	stale.IPTranslation = &network.IPTranslation{
		ReplSrcIP:   util.AddressFromString("93.184.216.34"),
		ReplSrcPort: 443,
		ReplDstIP:   util.AddressFromString("10.0.0.5"), // node IP
		ReplDstPort: 43344,
	}
	stream := streamAt(outboundStream(sock, 1, "93.184.216.34:443", "10.1.0.7:43344"), 1020*sec)

	t.Run("only candidate", func(t *testing.T) {
		r := newTunnelTestResolver(t)
		tunnels := []network.ProxyTunnel{stream}
		r.attributeStreams([]network.ConnectionStats{stale, sock}, tunnels)
		assert.Equal(t, []string{"tunnel-app-a"}, streamContainers(tunnels))
	})

	t.Run("concurrent sibling on the same port", func(t *testing.T) {
		r := newTunnelTestResolver(t)
		tunnels := []network.ProxyTunnel{stream}
		r.attributeStreams([]network.ConnectionStats{
			stale, openSince(appConn(tunnelTestAppB, 43344, "172.20.10.77", 9090), 1000*sec, 1031*sec), sock,
		}, tunnels)
		assert.Equal(t, []string{""}, streamContainers(tunnels), "must be ambiguous, never app-b")
	})
}

// A non-redirected connection (an excluded port) goes through the root namespace, where kube-proxy DNAT plus a
// reply-tuple clash can remap its source port onto a port a redirected sibling holds. Its translation keeps the pod
// IP, so it lands in byTranslatedSource under the sibling's key, and the union now makes the sibling's stream
// ambiguous though ztunnel never sees non-redirected traffic.
func TestAttributeStreamsNonRedirectedRemapNeverCompetes(t *testing.T) {
	r := newTunnelTestResolver(t)
	sock := hboneSocket(40001, "10.3.0.4")
	nonRedirected := openSince(tcpConn(tunnelTestPodNS, tunnelTestPodIP, 51000, "10.96.0.10", 5432, network.OUTGOING, tunnelTestAppB), 1000*sec, 1031*sec)
	nonRedirected.IPTranslation = &network.IPTranslation{
		ReplSrcIP:   util.AddressFromString("10.1.0.20"),
		ReplSrcPort: 5432,
		ReplDstIP:   util.AddressFromString(tunnelTestPodIP),
		ReplDstPort: 43344,
	}
	tunnels := []network.ProxyTunnel{streamAt(outboundStream(sock, 1, "10.3.0.4:8080", "10.1.0.7:43344"), 1020*sec)}
	r.attributeStreams([]network.ConnectionStats{
		openSince(appConn(tunnelTestAppA, 43344, "172.20.10.66", 8080), 1000*sec, 1031*sec), nonRedirected, sock,
	}, tunnels)
	assert.Equal(t, []string{"tunnel-app-a"}, streamContainers(tunnels))
}

// GetDelta drops an active connection that moved no bytes since the last check, but the decoder emits every
// open stream every cycle. In a cycle where the stream's own connection was idle, another container's connection with
// the same source ip:port (here app-b's non-redirected call to the pod's own IP, which istio-cni's `-o lo` rule never
// redirects) would be the only candidate; the stream keeps the decision of the cycle it first appeared in.
func TestAttributeStreamsIdleOwnConnLaterCycle(t *testing.T) {
	lo, hi := network.EphemeralRange()
	const port = 40100
	require.True(t, lo <= port && port <= hi)

	state := network.NewState(nil, 2*time.Minute, 50000, 75000, 75000, 7500, 7500, 7500, 7500, false, false, []int{53})
	state.RegisterClient("c")

	// app-a's connection, redirected to ztunnel; the stream below carries it
	ownConn := openSince(appConn(tunnelTestAppA, port, "10.96.0.10", 80), 1000*sec, 1015*sec)
	ownConn.Cookie = 1
	// app-b's connection to the pod's own IP from the same ephemeral port (a different 4-tuple), never redirected
	other := openSince(tcpConn(tunnelTestPodNS, tunnelTestPodIP, port, tunnelTestPodIP, 9090, network.OUTGOING, tunnelTestAppB), 1010*sec, 1015*sec)
	other.Cookie = 2
	sock := hboneSocket(40001, "10.3.0.4")
	sock.Cookie = 3

	cycle := func(now uint64, ownBytes, otherBytes uint64) []network.ConnectionStats {
		a, b, s := ownConn, other, sock
		a.Monotonic.SentBytes, b.Monotonic.SentBytes, s.Monotonic.SentBytes = ownBytes, otherBytes, now
		a.LastUpdateEpoch, b.LastUpdateEpoch, s.LastUpdateEpoch = now, now, now
		return state.GetDelta("c", now, []network.ConnectionStats{a, b, s}, nil, nil).Conns
	}
	stream := func() []network.ProxyTunnel {
		return []network.ProxyTunnel{streamAt(outboundStream(sock, 1, "10.96.0.10:80", "10.1.0.7:40100"), 1020*sec)}
	}
	r := newTunnelTestResolver(t)

	// cycle 1: both connections moved bytes; two candidates, correctly left empty
	t1 := stream()
	r.attributeStreams(cycle(1030*sec, 100, 100), t1)
	require.Equal(t, []string{""}, streamContainers(t1))

	// cycle 2: app-a's connection is idle and dropped from the delta, app-b's moved bytes
	conns := cycle(1060*sec, 100, 200)
	for _, c := range conns {
		require.NotEqual(t, tunnelTestAppA, c.ContainerID.Source, "the idle connection should be absent from the delta")
	}
	t2 := stream()
	r.attributeStreams(conns, t2)
	assert.Equal(t, []string{""}, streamContainers(t2), "the stream's own connection is absent, so nothing proves app-b")
}

// In a pod with one application container and a helper, addProcessInfo reattributes ztunnel's HBONE socket
// (dport 15008) to the application container, so the membership filter doesn't drop it; it must still never compete
// at its own source port, which Linux shares across destinations.
func TestAttributeStreamsReattributedTunnelSocketNeverCompetes(t *testing.T) {
	const (
		ns     = 3001
		podIP  = "10.1.0.9"
		port   = 40200
		helper = "vault-agent"
	)
	r := newTestNetNSResolver(map[int]uint32{10: tunnelTestZtunnelNS, 40: ns, 41: ns})
	r.tunnelPorts = map[uint16]struct{}{15008: {}}
	r.process([]workloadmeta.Event{
		testContainerEvent(workloadmeta.EventTypeSet, "tunnel-ztunnel", "ztunnel", 10),
		testContainerEvent(workloadmeta.EventTypeSet, "zz4-app", "app", 40),
		testContainerEvent(workloadmeta.EventTypeSet, helper, "vault", 41),
	})
	app, helperID := intern.GetByString("zz4-app"), intern.GetByString(helper)

	// what addProcessInfo leaves on ztunnel's pooled HBONE socket in this pod
	sock := tcpConn(ns, podIP, port, "10.3.0.4", 15008, network.OUTGOING, tunnelTestZtunnel)
	require.True(t, r.onTunnel(sock.SPort, sock.DPort))
	cid, ok := r.resolve(ns, tunnelTestZtunnel)
	require.True(t, ok)
	require.Equal(t, app, cid)
	sock.NetNSOriginalContainerID, sock.ContainerID.Source = sock.ContainerID.Source, cid
	sock = openSince(sock, 900*sec, 1030*sec)

	// vault-agent's redirected connection from the same source port, to another destination
	helperConn := tcpConn(ns, podIP, port, "10.96.5.5", 8200, network.OUTGOING, helperID)
	helperConn.IPTranslation = &network.IPTranslation{
		ReplSrcIP: util.AddressFromString("127.0.0.1"), ReplSrcPort: 15001,
		ReplDstIP: util.AddressFromString(podIP), ReplDstPort: port,
	}
	helperConn = openSince(helperConn, 1000*sec, 1030*sec)

	newStream := func(streamID uint32) []network.ProxyTunnel {
		return []network.ProxyTunnel{streamAt(outboundStream(sock, streamID, "10.96.5.5:8200", "10.1.0.9:40200"), 1001*sec)}
	}

	// the helper's connection is in the cycle: the stream should be the helper's
	withHelper := newStream(5)
	r.attributeStreams([]network.ConnectionStats{helperConn, sock}, withHelper)
	assert.Equal(t, []string{helper}, streamContainers(withHelper), "ztunnel's own socket must not compete")

	// another stream first seen in a cycle where the helper's connection was idle: nothing proves the app
	idle := newStream(7)
	r.attributeStreams([]network.ConnectionStats{sock}, idle)
	assert.Equal(t, []string{""}, streamContainers(idle), "only ztunnel's socket matched the forwarded address")
}

func TestAttributeStreamsDecisionLifecycle(t *testing.T) {
	sock := hboneSocket(40000, "10.2.0.9")
	stream := streamAt(outboundStream(sock, 1, "10.2.0.9:8080", "10.1.0.7:51000"), 1000*sec+sec/2)
	conn := openSince(appConn(tunnelTestAppA, 51000, "172.20.10.66", 8080), 1000*sec, 1001*sec)
	// in a later cycle app-a's connection is idle and app-b holds the same port toward the pod's own IP
	other := openSince(tcpConn(tunnelTestPodNS, tunnelTestPodIP, 51000, tunnelTestPodIP, 9090, network.OUTGOING, tunnelTestAppB), 999*sec, 1030*sec)
	attribute := func(r *netnsContainerResolver, s network.ProxyTunnel, conns ...network.ConnectionStats) string {
		tunnels := []network.ProxyTunnel{s}
		r.attributeStreams(conns, tunnels)
		return tunnels[0].SourceContainerID
	}

	t.Run("reused while open, counted once", func(t *testing.T) {
		r := newTunnelTestResolver(t)
		before := readStreamCounters()
		assert.Equal(t, "tunnel-app-a", attribute(r, stream, conn, sock))
		assert.Equal(t, "tunnel-app-a", attribute(r, stream, other, sock))
		assert.Equal(t, "tunnel-app-a", attribute(r, stream, sock))
		assert.Equal(t, streamCounters{matched: 1}, readStreamCounters().since(before))
	})

	t.Run("no candidate is retried within the window, then kept", func(t *testing.T) {
		r := newTunnelTestResolver(t)
		now := time.Unix(1_000_000, 0)
		r.now = func() time.Time { return now }
		before := readStreamCounters()
		for range 5 {
			assert.Equal(t, "", attribute(r, stream, sock), "back-to-back calls don't spend the window")
		}
		assert.Equal(t, streamCounters{}, readStreamCounters().since(before), "not counted until final")
		now = now.Add(streamRetryWindow - time.Second)
		assert.Equal(t, "tunnel-app-a", attribute(r, stream, conn, sock), "a retry within the window finds it")

		r = newTunnelTestResolver(t)
		r.now = func() time.Time { return now }
		before = readStreamCounters()
		assert.Equal(t, "", attribute(r, stream, sock))
		now = now.Add(streamRetryWindow)
		assert.Equal(t, "", attribute(r, stream, sock), "the window has passed")
		assert.Equal(t, "", attribute(r, stream, conn, sock), "kept empty after the window")
		assert.Equal(t, streamCounters{noCandidate: 1}, readStreamCounters().since(before))
	})

	t.Run("an ambiguous decision between open connections is kept at once", func(t *testing.T) {
		r := newTunnelTestResolver(t)
		sibling := openSince(appConn(tunnelTestAppB, 51000, "172.20.10.77", 9090), 1000*sec, 1001*sec)
		assert.Equal(t, "", attribute(r, stream, conn, sibling, sock))
		assert.Equal(t, "", attribute(r, stream, conn, sock))
	})

	t.Run("another stream on the same socket is decided on its own", func(t *testing.T) {
		r := newTunnelTestResolver(t)
		assert.Equal(t, "tunnel-app-a", attribute(r, stream, conn, sock))
		later := streamAt(outboundStream(sock, 3, "10.2.0.9:8080", "10.1.0.7:51000"), 1030*sec)
		assert.Equal(t, "tunnel-app-b", attribute(r, later, other, sock))
	})

	t.Run("dropped when the stream closes", func(t *testing.T) {
		r := newTunnelTestResolver(t)
		closed := stream
		closed.Closed = true
		assert.Equal(t, "tunnel-app-a", attribute(r, closed, conn, sock), "a stream that closes in its first cycle is still decided")
		assert.Empty(t, r.streamDecisions)
		assert.Equal(t, "", attribute(r, stream, sock), "a record after the close is decided again")
	})

	t.Run("dropped when no longer drained", func(t *testing.T) {
		r := newTunnelTestResolver(t)
		before := readStreamCounters()
		assert.Equal(t, "tunnel-app-a", attribute(r, stream, conn, sock))
		pending := streamAt(outboundStream(sock, 3, "10.2.0.9:8080", "10.1.0.7:59999"), 1000*sec)
		assert.Equal(t, "", attribute(r, pending, sock))
		assert.Len(t, r.streamDecisions, 1, "only this cycle's stream is kept")
		r.attributeStreams(nil, nil)
		assert.Empty(t, r.streamDecisions)
		assert.Equal(t, streamCounters{matched: 1, noCandidate: 1}, readStreamCounters().since(before),
			"a stream that vanished while pending counts as no candidate")
	})
}

// GetActiveConnections reads the eBPF connection map (latestTime = ktime of the read) before it drains the
// mesh decoder. An app connection established after the read, whose CONNECT ztunnel sends and the decoder decodes
// before the drain, puts the stream in cycle N while its connection is only in cycle N+1's delta. The stream is
// decided empty in cycle N and that empty decision is cached for the stream's whole life, though cycle N+1 has the
// connection (newly established, so certainly in the delta) and no other candidate.
func TestAttributeStreamsStreamOpenedAfterConnRead(t *testing.T) {
	const port = 40300
	state := network.NewState(nil, 2*time.Minute, 50000, 75000, 75000, 7500, 7500, 7500, 7500, false, false, []int{53})
	state.RegisterClient("c")

	sock := openSince(hboneSocket(40002, "10.3.0.4"), 900*sec, 1029*sec)
	sock.Cookie = 3
	sock.Monotonic.SentBytes = 10

	// cycle N: the map is read at ktime 1030s; app-a's connection is established at 1030.05s, after the read
	readN := 1030 * sec
	connsN := state.GetDelta("c", readN, []network.ConnectionStats{sock}, nil, nil).Conns
	// ztunnel sends the CONNECT at 1030.08s and the decoder has it before the drain that follows the read
	stream := streamAt(outboundStream(sock, 1, "10.96.0.10:80", "10.1.0.7:40300"), readN+80*uint64(time.Millisecond))

	r := newTunnelTestResolver(t)
	tN := []network.ProxyTunnel{stream}
	r.attributeStreams(connsN, tN)
	require.Equal(t, []string{""}, streamContainers(tN), "the connection isn't in this cycle's read")

	// cycle N+1: the connection is new, so it's in the delta; it's the only candidate
	own := openSince(appConn(tunnelTestAppA, port, "10.96.0.10", 80), readN+50*uint64(time.Millisecond), 1059*sec)
	own.Cookie = 1
	own.Monotonic.SentBytes = 500
	sock.Monotonic.SentBytes = 20
	sock.LastUpdateEpoch = 1059 * sec
	connsN1 := state.GetDelta("c", 1060*sec, []network.ConnectionStats{own, sock}, nil, nil).Conns
	require.Len(t, connsN1, 2)

	tN1 := []network.ProxyTunnel{stream}
	r.attributeStreams(connsN1, tN1)
	assert.Equal(t, []string{"tunnel-app-a"}, streamContainers(tN1),
		"opened after cycle N's read, so cycle N couldn't decide it; cycle N+1 has its only candidate")
}

// a container's own connection is attributed by the process cache (cgroup) immediately, but it only counts
// as a namespace member once workloadmeta's event reaches system-probe and its namespace is read (a failed read is
// retried every 30s). An app that opens a pooled connection at startup, inside that window, gets an empty decision
// in the stream's first cycle; the next cycle must decide it again.
func TestAttributeStreamsStreamFromNotYetKnownContainer(t *testing.T) {
	r := newTestNetNSResolver(map[int]uint32{10: tunnelTestZtunnelNS, 20: tunnelTestPodNS, 21: tunnelTestPodNS})
	r.tunnelPorts = map[uint16]struct{}{15008: {}}
	// app-a just started: workloadmeta hasn't delivered it yet
	r.process([]workloadmeta.Event{
		testContainerEvent(workloadmeta.EventTypeSet, "tunnel-ztunnel", "ztunnel", 10),
		testContainerEvent(workloadmeta.EventTypeSet, "tunnel-app-b", "app-b", 21),
	})

	sock := openSince(hboneSocket(40003, "10.3.0.4"), 900*sec, 1029*sec)
	own := openSince(appConn(tunnelTestAppA, 40400, "10.96.0.20", 5432), 1000*sec, 1029*sec)
	stream := streamAt(outboundStream(sock, 1, "10.96.0.20:5432", "10.1.0.7:40400"), 1000*sec+sec/2)

	t1 := []network.ProxyTunnel{stream}
	r.attributeStreams([]network.ConnectionStats{own, sock}, t1)
	require.Equal(t, []string{""}, streamContainers(t1), "app-a isn't a member yet")

	// workloadmeta catches up a second later; the pooled connection keeps sending
	r.process([]workloadmeta.Event{testContainerEvent(workloadmeta.EventTypeSet, "tunnel-app-a", "app-a", 20)})
	own.LastUpdateEpoch = 1059 * sec
	t2 := []network.ProxyTunnel{stream}
	r.attributeStreams([]network.ConnectionStats{own, sock}, t2)
	assert.Equal(t, []string{"tunnel-app-a"}, streamContainers(t2),
		"the stream's only candidate is now a member; the cached empty decision hides it")
}

// Drain returns every open tunnel every cycle, so a stream missing from a cycle's tunnels is closed or was
// evicted by the decoder (MaxTrackedTunnels, no closed record; the decoder's tunnel map has no idle expiry, so
// missed closes fill it and steady-state eviction follows). Its decision must go, so the map holds at most what the
// decoder tracks.
func TestAttributeStreamsDecisionsDontOutliveTheDrain(t *testing.T) {
	r := newTunnelTestResolver(t)
	sock := openSince(hboneSocket(40004, "10.3.0.4"), 900*sec, 1029*sec)
	for cycle := 0; cycle < 20; cycle++ {
		tunnels := make([]network.ProxyTunnel, 0, 100)
		for i := 0; i < 100; i++ {
			// each cycle's streams replace the last cycle's, which the decoder evicted without a close
			tunnels = append(tunnels, streamAt(outboundStream(sock, uint32(cycle*100+i)*2+1, "10.96.0.10:80", "10.1.0.7:40500"), uint64(1000+cycle)*sec))
		}
		r.attributeStreams([]network.ConnectionStats{sock}, tunnels)
	}
	assert.LessOrEqual(t, len(r.streamDecisions), 100, "only the streams the last drain returned can still be open")
}

// newPendingAppAResolver returns a resolver where app-a isn't a namespace member yet (workloadmeta pending).
func newPendingAppAResolver() *netnsContainerResolver {
	r := newTestNetNSResolver(map[int]uint32{10: tunnelTestZtunnelNS, 20: tunnelTestPodNS, 21: tunnelTestPodNS})
	r.tunnelPorts = map[uint16]struct{}{15008: {}}
	r.process([]workloadmeta.Event{
		testContainerEvent(workloadmeta.EventTypeSet, "tunnel-ztunnel", "ztunnel", 10),
		testContainerEvent(workloadmeta.EventTypeSet, "tunnel-app-b", "app-b", 21),
	})
	return r
}

// cycle 1 has app-a's own connection, but app-a isn't a member yet, so
// the stream has no candidate and stays pending. App-b holds a non-redirected connection from the same ephemeral
// port (different 4-tuple), open since before the stream, but idle in cycle 1. In cycle 2 app-a is a member, its
// pooled connection is idle and absent, and app-b's connection moves bytes. App-b's connection wasn't a candidate in
// cycle 1 and is too old to have missed its read, so the retry must not accept it; app-a's known one decides.
func TestAttributeStreamsRetryRejectsIdleSibling(t *testing.T) {
	const port = 40600
	r := newPendingAppAResolver()
	sock := openSince(hboneSocket(40010, "10.3.0.4"), 900*sec, 1029*sec)
	own := openSince(appConn(tunnelTestAppA, port, "10.96.0.20", 5432), 1000*sec, 1029*sec)
	sibling := openSince(tcpConn(tunnelTestPodNS, tunnelTestPodIP, port, tunnelTestPodIP, 9090, network.OUTGOING, tunnelTestAppB), 990*sec, 1059*sec)
	stream := streamAt(outboundStream(sock, 1, "10.96.0.20:5432", "10.1.0.7:40600"), 1000*sec+sec/2)

	// cycle 1: own present (not a member), sibling idle
	t1 := []network.ProxyTunnel{stream}
	r.attributeStreams([]network.ConnectionStats{own, sock}, t1)
	require.Equal(t, []string{""}, streamContainers(t1))

	// cycle 2: app-a now a member; own idle, sibling active
	r.process([]workloadmeta.Event{testContainerEvent(workloadmeta.EventTypeSet, "tunnel-app-a", "app-a", 20)})
	t2 := []network.ProxyTunnel{stream}
	r.attributeStreams([]network.ConnectionStats{sibling, sock}, t2)
	assert.Equal(t, []string{"tunnel-app-a"}, streamContainers(t2),
		"app-b's same-port connection must not become a candidate; app-a's known connection is now a member's")
}

// attempts count attributeStreams calls, one per GetActiveConnections, not check cycles.
// Several clients (a second clientID, a /debug endpoint, a process-agent restart with a new ID) each call it; the
// retry window must be measured in time, so back-to-back calls don't spend it before the container is a member.
func TestAttributeStreamsRetryWindowIsTime(t *testing.T) {
	r := newPendingAppAResolver()
	sock := openSince(hboneSocket(40011, "10.3.0.4"), 900*sec, 1029*sec)
	own := openSince(appConn(tunnelTestAppA, 40601, "10.96.0.20", 5432), 1000*sec, 1029*sec)
	stream := streamAt(outboundStream(sock, 1, "10.96.0.20:5432", "10.1.0.7:40601"), 1000*sec+sec/2)

	// three clients call within the same second
	for i := 0; i < 3; i++ {
		ts := []network.ProxyTunnel{stream}
		r.attributeStreams([]network.ConnectionStats{own, sock}, ts)
		require.Equal(t, []string{""}, streamContainers(ts))
	}
	// app-a becomes a member a few seconds later, well within one check interval of the stream's first cycle
	r.process([]workloadmeta.Event{testContainerEvent(workloadmeta.EventTypeSet, "tunnel-app-a", "app-a", 20)})
	ts := []network.ProxyTunnel{stream}
	r.attributeStreams([]network.ConnectionStats{own, sock}, ts)
	assert.Equal(t, []string{"tunnel-app-a"}, streamContainers(ts),
		"the window was spent by back-to-back calls, not by cycles")
}

// app-b's non-redirected connection from the same port closed 2s before the
// stream opened, after living 60s; lifetimeOf's close bound (last+Duration) can't exclude it, so cycle 1 is
// ambiguous. The only competitor was closed, so it's retried: cycle 2 has only app-a's connection (the closed one
// is reported once).
func TestAttributeStreamsAmbiguityWithClosedCompetitorRetried(t *testing.T) {
	const port = 40602
	r := newTunnelTestResolver(t)
	sock := openSince(hboneSocket(40012, "10.3.0.4"), 900*sec, 1029*sec)
	pred := closedAt(tcpConn(tunnelTestPodNS, tunnelTestPodIP, port, tunnelTestPodIP, 9090, network.OUTGOING, tunnelTestAppB), 60*sec, 1018*sec)
	own := openSince(appConn(tunnelTestAppA, port, "10.96.0.20", 5432), 1020*sec, 1029*sec)
	stream := streamAt(outboundStream(sock, 1, "10.96.0.20:5432", "10.1.0.7:40602"), 1020*sec+sec/2)

	t1 := []network.ProxyTunnel{stream}
	r.attributeStreams([]network.ConnectionStats{pred, own, sock}, t1)
	require.Equal(t, []string{""}, streamContainers(t1), "both could have been open")

	own.LastUpdateEpoch = 1059 * sec
	t2 := []network.ProxyTunnel{stream}
	r.attributeStreams([]network.ConnectionStats{own, sock}, t2)
	assert.Equal(t, []string{"tunnel-app-a"}, streamContainers(t2), "the closed predecessor is gone; only app-a remains")
}

// each stream counts once. A pending stream that vanishes, one that closes while pending, one
// that matches on retry, and one that exhausts the window each count exactly one outcome.
func TestAttributeStreamsTelemetryOncePerStream(t *testing.T) {
	r := newPendingAppAResolver()
	sock := openSince(hboneSocket(40013, "10.3.0.4"), 900*sec, 1029*sec)
	own := openSince(appConn(tunnelTestAppA, 40603, "10.96.0.20", 5432), 1000*sec, 1029*sec)
	mk := func(id uint32, fwd string) network.ProxyTunnel {
		return streamAt(outboundStream(sock, id, "10.96.0.20:5432", fwd), 1000*sec+sec/2)
	}
	vanish := mk(1, "10.1.0.7:41001")
	closes := mk(3, "10.1.0.7:41002")
	retry := mk(5, "10.1.0.7:40603")
	exhaust := mk(7, "10.1.0.7:41003")

	before := readStreamCounters()
	r.attributeStreams([]network.ConnectionStats{own, sock}, []network.ProxyTunnel{vanish, closes, retry, exhaust})
	c := closes
	c.Closed = true
	r.attributeStreams([]network.ConnectionStats{own, sock}, []network.ProxyTunnel{c, retry, exhaust})
	r.process([]workloadmeta.Event{testContainerEvent(workloadmeta.EventTypeSet, "tunnel-app-a", "app-a", 20)})
	ts := []network.ProxyTunnel{retry, exhaust}
	r.attributeStreams([]network.ConnectionStats{own, sock}, ts)
	require.Equal(t, []string{"tunnel-app-a", ""}, streamContainers(ts))
	for i := 0; i < 3; i++ {
		r.attributeStreams([]network.ConnectionStats{own, sock}, []network.ProxyTunnel{retry, exhaust})
	}
	r.attributeStreams(nil, nil)
	got := readStreamCounters().since(before)
	assert.Equal(t, float64(1), got.matched)
	assert.Equal(t, float64(3), got.noCandidate)
	assert.Equal(t, float64(0), got.ambiguous)
	assert.Empty(t, r.streamDecisions)
}

// a stream whose decision is final keeps it while drained even after its own connection goes idle and a
// sibling with the same port appears (the 365eb4c386 property survives the retry change for matched decisions).
func TestAttributeStreamsFinalMatchSurvivesIdleOwnConn(t *testing.T) {
	const port = 40604
	r := newTunnelTestResolver(t)
	sock := openSince(hboneSocket(40014, "10.3.0.4"), 900*sec, 1029*sec)
	own := openSince(appConn(tunnelTestAppA, port, "10.96.0.20", 5432), 1000*sec, 1029*sec)
	sibling := openSince(tcpConn(tunnelTestPodNS, tunnelTestPodIP, port, tunnelTestPodIP, 9090, network.OUTGOING, tunnelTestAppB), 990*sec, 1059*sec)
	stream := streamAt(outboundStream(sock, 1, "10.96.0.20:5432", "10.1.0.7:40604"), 1000*sec+sec/2)
	t1 := []network.ProxyTunnel{stream}
	r.attributeStreams([]network.ConnectionStats{own, sock}, t1)
	require.Equal(t, []string{"tunnel-app-a"}, streamContainers(t1))
	for i := 0; i < 4; i++ {
		ts := []network.ProxyTunnel{stream}
		r.attributeStreams([]network.ConnectionStats{sibling, sock}, ts)
		assert.Equal(t, []string{"tunnel-app-a"}, streamContainers(ts))
	}
}

// newPendingAppsResolver tracks ztunnel only: neither app-a nor app-b is a namespace member yet (a new two-container pod).
func newPendingAppsResolver() *netnsContainerResolver {
	r := newTestNetNSResolver(map[int]uint32{10: tunnelTestZtunnelNS, 20: tunnelTestPodNS, 21: tunnelTestPodNS})
	r.tunnelPorts = map[uint16]struct{}{15008: {}}
	r.process([]workloadmeta.Event{testContainerEvent(workloadmeta.EventTypeSet, "tunnel-ztunnel", "ztunnel", 10)})
	return r
}

// Both containers of a new pod are pending. Attempt 1 sees app-a's own connection and app-b's same-port
// connection: two containers' candidates, so the truth is ambiguous. On the retry both are members; app-a's pooled
// connection is idle and absent, app-b's moves bytes. The retry decides over both known candidates, so it stays empty.
func TestAttributeStreamsBothPendingStaysAmbiguous(t *testing.T) {
	const port = 40700
	r := newPendingAppsResolver()
	sock := openSince(hboneSocket(40020, "10.3.0.4"), 900*sec, 1029*sec)
	own := openSince(appConn(tunnelTestAppA, port, "10.96.0.20", 5432), 1000*sec, 1029*sec)
	sibling := openSince(tcpConn(tunnelTestPodNS, tunnelTestPodIP, port, tunnelTestPodIP, 9090, network.OUTGOING, tunnelTestAppB), 990*sec, 1029*sec)
	stream := streamAt(outboundStream(sock, 1, "10.96.0.20:5432", "10.1.0.7:40700"), 1000*sec+sec/2)

	t1 := []network.ProxyTunnel{stream}
	r.attributeStreams([]network.ConnectionStats{own, sibling, sock}, t1)
	require.Equal(t, []string{""}, streamContainers(t1))

	r.process([]workloadmeta.Event{
		testContainerEvent(workloadmeta.EventTypeSet, "tunnel-app-a", "app-a", 20),
		testContainerEvent(workloadmeta.EventTypeSet, "tunnel-app-b", "app-b", 21),
	})
	sibling.LastUpdateEpoch = 1059 * sec
	t2 := []network.ProxyTunnel{stream}
	r.attributeStreams([]network.ConnectionStats{sibling, sock}, t2)
	assert.Equal(t, []string{""}, streamContainers(t2),
		"attempt 1 saw candidates of two containers; app-b reappearing alone doesn't make it the stream's")
}

// app-a is pending; app-b is a member whose same-port connection closed after the stream opened could have
// been open (lifetime overlaps). Attempt 1 has app-a's open own connection (not a member yet) and app-b's closed one:
// app-a still competes, so app-b mustn't win.
func TestAttributeStreamsPendingContainerCompetes(t *testing.T) {
	const port = 40701
	r := newPendingAppAResolver()
	sock := openSince(hboneSocket(40021, "10.3.0.4"), 900*sec, 1029*sec)
	own := openSince(appConn(tunnelTestAppA, port, "10.96.0.20", 5432), 1000*sec, 1029*sec)
	// lived 60s, last activity at 998s: the close bound is 1058s, so it can't be excluded at 1000.5s
	pred := closedAt(tcpConn(tunnelTestPodNS, tunnelTestPodIP, port, tunnelTestPodIP, 9090, network.OUTGOING, tunnelTestAppB), 60*sec, 998*sec)
	stream := streamAt(outboundStream(sock, 1, "10.96.0.20:5432", "10.1.0.7:40701"), 1000*sec+sec/2)

	t1 := []network.ProxyTunnel{stream}
	r.attributeStreams([]network.ConnectionStats{own, pred, sock}, t1)
	assert.Equal(t, []string{""}, streamContainers(t1),
		"a not-yet-member container's candidate competes; app-b must not win because app-a isn't a member yet")
}

// The stream's own short-lived connection is created between attempt 1's connection read and drain, so it's
// missing from attempt 1. By the retry the connection and the stream have both closed; the retry must still accept
// it as new.
func TestAttributeStreamsMissedReadShortLivedConn(t *testing.T) {
	const port = 40702
	r := newTunnelTestResolver(t)
	sock := openSince(hboneSocket(40022, "10.3.0.4"), 900*sec, 1029*sec)
	read := 1030 * sec
	stream := streamAt(outboundStream(sock, 1, "10.96.0.10:80", "10.1.0.7:40702"), read+80*uint64(time.Millisecond))

	t1 := []network.ProxyTunnel{stream}
	r.attributeStreams([]network.ConnectionStats{sock}, t1)
	require.Equal(t, []string{""}, streamContainers(t1))

	// created at read+50ms, lived 200ms
	created := read + 50*uint64(time.Millisecond)
	own := closedAt(appConn(tunnelTestAppA, port, "10.96.0.10", 80), 200*uint64(time.Millisecond), created+200*uint64(time.Millisecond))
	closed := stream
	closed.Closed = true
	t2 := []network.ProxyTunnel{closed}
	r.attributeStreams([]network.ConnectionStats{own, sock}, t2)
	assert.Equal(t, []string{"tunnel-app-a"}, streamContainers(t2),
		"the only candidate was created 30ms before the stream opened; it's the stream's own even though closed")
}

// A pending stream that goes away is counted with everything its attempts found, lifetime exclusion included.
func TestAttributeStreamsPendingVanishKeepsExcluded(t *testing.T) {
	const port = 40703
	r := newTunnelTestResolver(t)
	sock := openSince(hboneSocket(40023, "10.3.0.4"), 900*sec, 1029*sec)
	// closed long before the stream opened: excluded by lifetime
	old := closedAt(appConn(tunnelTestAppB, port, "10.96.0.10", 80), sec, 500*sec)
	stream := streamAt(outboundStream(sock, 1, "10.96.0.10:80", "10.1.0.7:40703"), 1000*sec)

	before := readStreamCounters()
	r.attributeStreams([]network.ConnectionStats{old, sock}, []network.ProxyTunnel{stream})
	r.attributeStreams(nil, nil)
	got := readStreamCounters().since(before)
	assert.Equal(t, float64(1), got.noCandidate)
	assert.Equal(t, float64(1), got.lifetimeExcluded, "the excluded candidate isn't counted when the pending stream goes away")
}

// Ambiguous (closed competitor) then nothing on retries: the stream is counted as ambiguous, not as no candidate.
func TestAttributeStreamsAmbiguousRetryCountedAmbiguous(t *testing.T) {
	const port = 40704
	r := newTunnelTestResolver(t)
	base := time.Unix(10000, 0)
	now := base
	r.now = func() time.Time { return now }
	sock := openSince(hboneSocket(40024, "10.3.0.4"), 900*sec, 1029*sec)
	pred := closedAt(tcpConn(tunnelTestPodNS, tunnelTestPodIP, port, tunnelTestPodIP, 9090, network.OUTGOING, tunnelTestAppB), 60*sec, 1018*sec)
	own := openSince(appConn(tunnelTestAppA, port, "10.96.0.20", 5432), 1020*sec, 1029*sec)
	stream := streamAt(outboundStream(sock, 1, "10.96.0.20:5432", "10.1.0.7:40704"), 1020*sec+sec/2)

	before := readStreamCounters()
	r.attributeStreams([]network.ConnectionStats{pred, own, sock}, []network.ProxyTunnel{stream})
	// app-a's pooled connection stays idle for the whole window
	for i := 1; i <= 4; i++ {
		now = base.Add(time.Duration(i) * netnsRetryInterval)
		r.attributeStreams([]network.ConnectionStats{sock}, []network.ProxyTunnel{stream})
	}
	got := readStreamCounters().since(before)
	assert.Equal(t, float64(1), got.ambiguous, "the stream named two containers' connections")
	assert.Equal(t, float64(0), got.noCandidate)
}

// A new pod's first connection: app-a is not known yet in attempt 1, so the stream stays undecided. workloadmeta
// catches up seconds later, but the pooled connection then goes idle (empty delta, absent from every later read).
// The retry must still apply the new membership to the known, still-open connection.
func TestAttributeStreamsMembershipArrivesWhileConnIdle(t *testing.T) {
	const port = 40800
	r := newPendingAppAResolver()
	base := time.Unix(20000, 0)
	now := base
	r.now = func() time.Time { return now }
	sock := openSince(hboneSocket(40080, "10.3.0.4"), 900*sec, 1029*sec)
	own := openSince(appConn(tunnelTestAppA, port, "10.96.0.20", 5432), 1000*sec, 1029*sec)
	stream := streamAt(outboundStream(sock, 1, "10.96.0.20:5432", "10.1.0.7:40800"), 1000*sec+sec/2)

	t1 := []network.ProxyTunnel{stream}
	r.attributeStreams([]network.ConnectionStats{own, sock}, t1)
	require.Equal(t, []string{""}, streamContainers(t1))

	r.process([]workloadmeta.Event{testContainerEvent(workloadmeta.EventTypeSet, "tunnel-app-a", "app-a", 20)})
	var last []network.ProxyTunnel
	for i := 1; i <= 4; i++ {
		now = base.Add(time.Duration(i) * netnsRetryInterval)
		last = []network.ProxyTunnel{stream}
		// the pooled connection is idle: absent from the delta
		r.attributeStreams([]network.ConnectionStats{sock}, last)
	}
	assert.Equal(t, []string{"tunnel-app-a"}, streamContainers(last),
		"the only known candidate is open and its container is now a member; nothing else can carry the stream")
}

// Attempt 1: app-a's connection (closed, the stream's carrier) and app-b's open connection both held the port when
// the stream opened: ambiguous, retryable because only one is still open. The stream's close is decoded one cycle
// after its connection's: the retry runs on the closing stream, app-b's connection moves bytes, app-a's closed one
// isn't reported again. A closing stream is exactly the case where a closed candidate is still its likely carrier,
// so it must stay known.
func TestAttributeStreamsClosingStreamKeepsClosedCandidate(t *testing.T) {
	const port = 40801
	r := newTunnelTestResolver(t)
	sock := openSince(hboneSocket(40081, "10.3.0.4"), 900*sec, 1029*sec)
	// created 1000s, closed at ~1002s after a short request
	own := closedAt(appConn(tunnelTestAppA, port, "10.96.0.20", 5432), 2*sec, 1002*sec)
	other := openSince(tcpConn(tunnelTestPodNS, tunnelTestPodIP, port, tunnelTestPodIP, 9090, network.OUTGOING, tunnelTestAppB), 990*sec, 1029*sec)
	stream := streamAt(outboundStream(sock, 1, "10.96.0.20:5432", "10.1.0.7:40801"), 1000*sec+sec/2)

	t1 := []network.ProxyTunnel{stream}
	r.attributeStreams([]network.ConnectionStats{own, other, sock}, t1)
	require.Equal(t, []string{""}, streamContainers(t1))

	closing := stream
	closing.Closed = true
	other.LastUpdateEpoch = 1059 * sec
	t2 := []network.ProxyTunnel{closing}
	r.attributeStreams([]network.ConnectionStats{other, sock}, t2)
	assert.Equal(t, []string{""}, streamContainers(t2),
		"both connections held the port when the stream opened; the closing stream may be app-a's closed one")
}

// purgeRemovedLocked deletes expired members, after which a removed container is neither tracked nor in the
// namespace. It must still classify as other, not unknown: a removed container's lingering open connection
// (tcp_close missed, awaiting userspace expiry) mustn't make a member's stream ambiguous.
func TestAttributeStreamsRemovedContainerNeverCompetes(t *testing.T) {
	const port = 40802
	r := newTunnelTestResolver(t)
	base := time.Unix(30000, 0)
	now := base
	r.now = func() time.Time { return now }
	r.process([]workloadmeta.Event{testContainerEvent(workloadmeta.EventTypeUnset, "tunnel-app-b", "app-b", 21)})
	now = base.Add(removedContainerGrace + time.Minute)
	r.purgeRemoved()

	got := r.classify(tunnelTestPodNS, map[*intern.Value]uint32{tunnelTestAppB: 0})
	assert.Equal(t, containerOther, got[tunnelTestAppB], "documented: removed longer ago than its grace is other")

	sock := openSince(hboneSocket(40082, "10.3.0.4"), 900*sec, 1029*sec)
	own := openSince(appConn(tunnelTestAppA, port, "10.96.0.20", 5432), 1000*sec, 1029*sec)
	stale := openSince(tcpConn(tunnelTestPodNS, tunnelTestPodIP, port, tunnelTestPodIP, 9090, network.OUTGOING, tunnelTestAppB), 800*sec, 1029*sec)
	stream := streamAt(outboundStream(sock, 1, "10.96.0.20:5432", "10.1.0.7:40802"), 1000*sec+sec/2)
	t1 := []network.ProxyTunnel{stream}
	r.attributeStreams([]network.ConnectionStats{own, stale, sock}, t1)
	assert.Equal(t, []string{"tunnel-app-a"}, streamContainers(t1),
		"a container removed minutes ago isn't a candidate")
}

// ztunnel restarted: its new container isn't tracked yet (workloadmeta lag), so it isn't recognized as the owner. Its
// passthrough socket in the pod's namespace (podIP, not on the tunnel port) shares the app's ephemeral source port
// toward another destination. Its process lives in ztunnel's own namespace, so it must not compete.
func TestAttributeStreamsUntrackedProxyNeverCompetes(t *testing.T) {
	const port = 40803
	r := newTunnelTestResolver(t)
	newZtunnel := intern.GetByString("tunnel-ztunnel-restarted")
	sock := openSince(hboneSocket(40083, "10.3.0.4"), 900*sec, 1029*sec)
	own := openSince(appConn(tunnelTestAppA, port, "10.96.0.20", 5432), 1000*sec, 1029*sec)
	passthrough := openSince(tcpConn(tunnelTestPodNS, tunnelTestPodIP, port, "52.1.2.3", 443, network.OUTGOING, newZtunnel), 999*sec, 1029*sec)
	passthrough.Pid = 10 // ztunnel's process, in its own namespace
	stream := streamAt(outboundStream(sock, 1, "10.96.0.20:5432", "10.1.0.7:40803"), 1000*sec+sec/2)
	t1 := []network.ProxyTunnel{stream}
	r.attributeStreams([]network.ConnectionStats{own, passthrough, sock}, t1)
	assert.Equal(t, []string{"tunnel-app-a"}, streamContainers(t1),
		"the proxy's own socket shouldn't compete, tracked or not")
}

// An untracked container whose process is in the pod's namespace is a real not-yet-known container and still competes.
func TestAttributeStreamsUntrackedAppStillCompetes(t *testing.T) {
	r := newTunnelTestResolver(t)
	r.readNetNS = func(pid int) (uint32, error) {
		if pid == 22 {
			return tunnelTestPodNS, nil
		}
		return 0, assert.AnError
	}
	newApp := intern.GetByString("tunnel-app-c")
	sock := openSince(hboneSocket(40084, "10.3.0.4"), 900*sec, 1029*sec)
	own := openSince(appConn(tunnelTestAppA, 40804, "10.96.0.20", 5432), 1000*sec, 1029*sec)
	sibling := openSince(tcpConn(tunnelTestPodNS, tunnelTestPodIP, 40804, tunnelTestPodIP, 9090, network.OUTGOING, newApp), 999*sec, 1029*sec)
	sibling.Pid = 22
	tunnels := []network.ProxyTunnel{streamAt(outboundStream(sock, 1, "10.96.0.20:5432", "10.1.0.7:40804"), 1000*sec+sec/2)}
	r.attributeStreams([]network.ConnectionStats{own, sibling, sock}, tunnels)
	assert.Equal(t, []string{""}, streamContainers(tunnels))
}

// A stream whose only candidate is a not-yet-known container counts as such once the window passes.
func TestAttributeStreamsUnknownOnlyCounted(t *testing.T) {
	r := newPendingAppAResolver()
	now := time.Unix(40000, 0)
	r.now = func() time.Time { return now }
	sock := openSince(hboneSocket(40085, "10.3.0.4"), 900*sec, 1029*sec)
	own := openSince(appConn(tunnelTestAppA, 40805, "10.96.0.20", 5432), 1000*sec, 1029*sec)
	stream := streamAt(outboundStream(sock, 1, "10.96.0.20:5432", "10.1.0.7:40805"), 1000*sec+sec/2)
	before := readStreamCounters()
	r.attributeStreams([]network.ConnectionStats{own, sock}, []network.ProxyTunnel{stream})
	now = now.Add(streamRetryWindow)
	r.attributeStreams([]network.ConnectionStats{own, sock}, []network.ProxyTunnel{stream})
	assert.Equal(t, streamCounters{unknownOnly: 1}, readStreamCounters().since(before))
}

// A restarted proxy whose namespace read is still pending is recognized by its image and never competes.
func TestAttributeStreamsPendingProxyNeverCompetes(t *testing.T) {
	r := newTunnelTestResolver(t)
	// pid 99 has no namespace to read, so the container stays pending
	r.process([]workloadmeta.Event{testContainerEvent(workloadmeta.EventTypeSet, "tunnel-ztunnel-pending", "ztunnel", 99)})
	require.Contains(t, r.pending, intern.GetByString("tunnel-ztunnel-pending"))
	sock := openSince(hboneSocket(40086, "10.3.0.4"), 900*sec, 1029*sec)
	own := openSince(appConn(tunnelTestAppA, 40806, "10.96.0.20", 5432), 1000*sec, 1029*sec)
	passthrough := openSince(tcpConn(tunnelTestPodNS, tunnelTestPodIP, 40806, "52.1.2.3", 443, network.OUTGOING, intern.GetByString("tunnel-ztunnel-pending")), 999*sec, 1029*sec)
	tunnels := []network.ProxyTunnel{streamAt(outboundStream(sock, 1, "10.96.0.20:5432", "10.1.0.7:40806"), 1000*sec+sec/2)}
	r.attributeStreams([]network.ConnectionStats{own, passthrough, sock}, tunnels)
	assert.Equal(t, []string{"tunnel-app-a"}, streamContainers(tunnels))
}

// createdContainerEvent is what the containerd collector sends on /containers/create, before /tasks/start: a Set
// event with Running false and no PID (container_builder.go: the task doesn't exist yet).
func createdContainerEvent(id, image string) workloadmeta.Event {
	ev := testContainerEvent(workloadmeta.EventTypeSet, id, image, 0)
	c := ev.Entity.(*workloadmeta.Container)
	c.State = workloadmeta.ContainerState{Running: false, Status: workloadmeta.ContainerStatusCreated}
	return ev
}

// A new container's create event arrives before its start event. Until the start event, it's a container not
// known yet, never a removed one, so its connection competes with a member sibling's on the same podIP:port.
func TestAttributeStreamsCreatedContainerCompetes(t *testing.T) {
	const port = 40900
	r := newPendingAppAResolver() // app-b member; app-a not tracked
	r.process([]workloadmeta.Event{createdContainerEvent("tunnel-app-a", "app-a")})

	got := r.classify(tunnelTestPodNS, map[*intern.Value]uint32{tunnelTestAppA: 20})
	assert.Equal(t, containerUnknown, got[tunnelTestAppA],
		"a created-but-not-started container is a not-yet-known container, not a removed one")

	sock := openSince(hboneSocket(40090, "10.3.0.4"), 900*sec, 1029*sec)
	own := openSince(appConn(tunnelTestAppA, port, "10.96.0.20", 5432), 1000*sec, 1029*sec)
	own.Pid = 20 // app-a's process, in the pod's namespace
	sibling := openSince(tcpConn(tunnelTestPodNS, tunnelTestPodIP, port, tunnelTestPodIP, 9090, network.OUTGOING, tunnelTestAppB), 990*sec, 1029*sec)
	sibling.Pid = 21
	stream := streamAt(outboundStream(sock, 1, "10.96.0.20:5432", "10.1.0.7:40900"), 1000*sec+sec/2)

	t1 := []network.ProxyTunnel{stream}
	r.attributeStreams([]network.ConnectionStats{own, sibling, sock}, t1)
	assert.Equal(t, []string{""}, streamContainers(t1),
		"app-a's own connection held the port too; app-b must not win because app-a's start event is late")

	// the start event arrives; the decision was already final
	r.process([]workloadmeta.Event{testContainerEvent(workloadmeta.EventTypeSet, "tunnel-app-a", "app-a", 20)})
	t2 := []network.ProxyTunnel{stream}
	r.attributeStreams([]network.ConnectionStats{own, sibling, sock}, t2)
	assert.Equal(t, []string{""}, streamContainers(t2), "still both containers' candidates")
}

// Control: the same scenario with no create event (container simply untracked) is correctly left empty.
func TestAttributeStreamsUntrackedContainerControl(t *testing.T) {
	const port = 40901
	r := newPendingAppAResolver()
	sock := openSince(hboneSocket(40091, "10.3.0.4"), 900*sec, 1029*sec)
	own := openSince(appConn(tunnelTestAppA, port, "10.96.0.20", 5432), 1000*sec, 1029*sec)
	own.Pid = 20
	sibling := openSince(tcpConn(tunnelTestPodNS, tunnelTestPodIP, port, tunnelTestPodIP, 9090, network.OUTGOING, tunnelTestAppB), 990*sec, 1029*sec)
	sibling.Pid = 21
	stream := streamAt(outboundStream(sock, 1, "10.96.0.20:5432", "10.1.0.7:40901"), 1000*sec+sec/2)
	t1 := []network.ProxyTunnel{stream}
	r.attributeStreams([]network.ConnectionStats{own, sibling, sock}, t1)
	require.Equal(t, []string{""}, streamContainers(t1))
}

// A merged workloadmeta entity can be Running with PID 0 until the runtime source fills the PID in; it hasn't
// stopped, so it's unknown, not removed.
func TestAttributeStreamsRunningWithoutPIDIsUnknown(t *testing.T) {
	r := newPendingAppAResolver()
	r.process([]workloadmeta.Event{testContainerEvent(workloadmeta.EventTypeSet, "tunnel-app-a", "app-a", 0)})
	got := r.classify(tunnelTestPodNS, map[*intern.Value]uint32{tunnelTestAppA: 20})
	assert.Equal(t, containerUnknown, got[tunnelTestAppA])
}

// A tracked container that stops is removed: past its grace, a connection it left behind never competes.
func TestAttributeStreamsStoppedContainerIsRemoved(t *testing.T) {
	r := newTunnelTestResolver(t)
	now := time.Unix(60000, 0)
	r.now = func() time.Time { return now }
	ev := testContainerEvent(workloadmeta.EventTypeSet, "tunnel-app-b", "app-b", 0)
	ev.Entity.(*workloadmeta.Container).State = workloadmeta.ContainerState{Running: false, Status: workloadmeta.ContainerStatusStopped}
	r.process([]workloadmeta.Event{ev})
	now = now.Add(removedContainerGrace + time.Minute)
	r.purgeRemoved()
	got := r.classify(tunnelTestPodNS, map[*intern.Value]uint32{tunnelTestAppB: 0})
	assert.Equal(t, containerOther, got[tunnelTestAppB])
}

// An untracked container's process namespace is read once per retry window.
func TestAttributeStreamsUntrackedNetNSCached(t *testing.T) {
	r := newTunnelTestResolver(t)
	now := time.Unix(50000, 0)
	r.now = func() time.Time { return now }
	reads := 0
	r.readNetNS = func(int) (uint32, error) {
		reads++
		return tunnelTestZtunnelNS, nil
	}
	proxy := intern.GetByString("tunnel-ztunnel-new")
	ids := map[*intern.Value]uint32{proxy: 10}
	assert.Equal(t, containerOther, r.classify(tunnelTestPodNS, ids)[proxy])
	assert.Equal(t, containerOther, r.classify(tunnelTestPodNS, ids)[proxy])
	assert.Equal(t, 1, reads)
	now = now.Add(streamRetryWindow)
	assert.Equal(t, containerOther, r.classify(tunnelTestPodNS, ids)[proxy])
	assert.Equal(t, 2, reads, "read again once the window has passed")
}

// Only a container that stopped after being seen is remembered as removed: an unseen container's first, non-running
// event, a running one that lost its PID, and a pending one's create event all leave it a container not known yet.
func TestAttributeStreamsOnlyStoppedContainersAreRemoved(t *testing.T) {
	withState := func(id string, pid int, state workloadmeta.ContainerState) workloadmeta.Event {
		ev := testContainerEvent(workloadmeta.EventTypeSet, id, id, pid)
		ev.Entity.(*workloadmeta.Container).State = state
		return ev
	}
	pastGrace := func(r *netnsContainerResolver, id *intern.Value) containerClass {
		now := time.Now().Add(removedContainerGrace + time.Minute)
		r.now = func() time.Time { return now }
		r.purgeRemoved()
		return r.classify(tunnelTestPodNS, map[*intern.Value]uint32{id: 0})[id]
	}

	t.Run("unseen container, not running", func(t *testing.T) {
		r := newTunnelTestResolver(t)
		r.process([]workloadmeta.Event{withState("tunnel-new", 0, workloadmeta.ContainerState{Status: workloadmeta.ContainerStatusUnknown})})
		assert.Equal(t, containerUnknown, pastGrace(r, intern.GetByString("tunnel-new")))
	})
	t.Run("tracked container loses its PID", func(t *testing.T) {
		r := newTunnelTestResolver(t)
		r.process([]workloadmeta.Event{withState("tunnel-app-b", 0, workloadmeta.ContainerState{Running: true, Status: workloadmeta.ContainerStatusRunning})})
		assert.Equal(t, containerUnknown, pastGrace(r, tunnelTestAppB))
	})
	t.Run("pending container's create event", func(t *testing.T) {
		r := newTunnelTestResolver(t)
		r.process([]workloadmeta.Event{testContainerEvent(workloadmeta.EventTypeSet, "tunnel-pending", "app-c", 99)})
		require.Contains(t, r.pending, intern.GetByString("tunnel-pending"))
		r.process([]workloadmeta.Event{withState("tunnel-pending", 0, workloadmeta.ContainerState{Status: workloadmeta.ContainerStatusCreated})})
		assert.Equal(t, containerUnknown, pastGrace(r, intern.GetByString("tunnel-pending")))
	})
}

// A stream that opens and closes within one cycle, whose app connection opened after that cycle's connections were
// read, is held back and decided against the next cycle's connections, as the lab showed (+30s).
func TestAttributeStreamsClosedInOneCycleIsDeferred(t *testing.T) {
	const port = 41000
	read := 1030 * sec
	ms := uint64(time.Millisecond)
	sock := openSince(hboneSocket(41001, "10.3.0.4"), 900*sec, 1029*sec)
	closedStream := func(id uint32, fwd string) network.ProxyTunnel {
		s := streamAt(outboundStream(sock, id, "10.96.0.10:80", fwd), read+80*ms)
		s.Closed = true
		return s
	}
	// created after the read, lived 200ms: only in the next cycle's connections
	own := closedAt(appConn(tunnelTestAppA, port, "10.96.0.10", 80), 200*ms, read+250*ms)

	t.Run("matched in the next cycle", func(t *testing.T) {
		r := newTunnelTestResolver(t)
		before := readStreamCounters()
		stream := closedStream(1, "10.1.0.7:41000")
		out := r.attributeStreams([]network.ConnectionStats{sock}, []network.ProxyTunnel{stream})
		assert.Empty(t, out, "held back, not reported empty")
		out = r.attributeStreams([]network.ConnectionStats{own, sock}, nil)
		require.Len(t, out, 1)
		assert.Equal(t, uint32(1), out[0].StreamID)
		assert.Equal(t, "tunnel-app-a", out[0].SourceContainerID)
		assert.Empty(t, r.streamDecisions)
		assert.Empty(t, r.deferredStreams)
		assert.Equal(t, streamCounters{matched: 1, deferred: 1}, readStreamCounters().since(before))
	})

	t.Run("still nothing in the next cycle", func(t *testing.T) {
		r := newTunnelTestResolver(t)
		before := readStreamCounters()
		assert.Empty(t, r.attributeStreams([]network.ConnectionStats{sock}, []network.ProxyTunnel{closedStream(1, "10.1.0.7:41000")}))
		out := r.attributeStreams([]network.ConnectionStats{sock}, nil)
		assert.Equal(t, []string{""}, streamContainers(out), "held for one cycle only")
		assert.Empty(t, r.attributeStreams(nil, nil))
		assert.Empty(t, r.streamDecisions)
		assert.Equal(t, streamCounters{noCandidate: 1, deferred: 1}, readStreamCounters().since(before))
	})

	t.Run("a closed stream with a candidate isn't held", func(t *testing.T) {
		r := newTunnelTestResolver(t)
		before := readStreamCounters()
		out := r.attributeStreams([]network.ConnectionStats{own, sock}, []network.ProxyTunnel{closedStream(1, "10.1.0.7:41000")})
		assert.Equal(t, []string{"tunnel-app-a"}, streamContainers(out))
		assert.Equal(t, streamCounters{matched: 1}, readStreamCounters().since(before))
	})

	t.Run("reported once if drained again", func(t *testing.T) {
		r := newTunnelTestResolver(t)
		stream := closedStream(1, "10.1.0.7:41000")
		assert.Empty(t, r.attributeStreams([]network.ConnectionStats{sock}, []network.ProxyTunnel{stream}))
		out := r.attributeStreams([]network.ConnectionStats{own, sock}, []network.ProxyTunnel{stream})
		assert.Equal(t, []string{"tunnel-app-a"}, streamContainers(out))
	})

	t.Run("other streams of the cycle are reported as usual", func(t *testing.T) {
		r := newTunnelTestResolver(t)
		open := streamAt(outboundStream(sock, 3, "10.96.0.10:80", "10.1.0.7:41002"), read)
		mate := openSince(appConn(tunnelTestAppB, 41002, "10.96.0.10", 80), read-sec, read)
		out := r.attributeStreams([]network.ConnectionStats{mate, sock}, []network.ProxyTunnel{closedStream(1, "10.1.0.7:41000"), open})
		assert.Equal(t, []string{"tunnel-app-b"}, streamContainers(out))
		out = r.attributeStreams([]network.ConnectionStats{own, mate, sock}, []network.ProxyTunnel{open})
		assert.Equal(t, []string{"tunnel-app-b", "tunnel-app-a"}, streamContainers(out), "this cycle's streams, then the held one")
	})

	t.Run("an idle sibling isn't taken on the last attempt", func(t *testing.T) {
		r := newTunnelTestResolver(t)
		sibling := openSince(tcpConn(tunnelTestPodNS, tunnelTestPodIP, port, tunnelTestPodIP, 9090, network.OUTGOING, tunnelTestAppB), 990*sec, 1059*sec)
		assert.Empty(t, r.attributeStreams([]network.ConnectionStats{sock}, []network.ProxyTunnel{closedStream(1, "10.1.0.7:41000")}))
		out := r.attributeStreams([]network.ConnectionStats{sibling, sock}, nil)
		assert.Equal(t, []string{""}, streamContainers(out))
	})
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
	r.attributeStreams(conns, tunnels)
	assert.Equal(t, []string{"tunnel-solo"}, streamContainers(tunnels))
	assert.Equal(t, tunnelTestSolo, conns[2].ContainerID.Source)
	assert.Equal(t, tunnelTestZtunnel, conns[2].NetNSOriginalContainerID)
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
		// no forwarded address: only app-a has a connection to this destination, but that's an inference
		outboundStream(sock, 1, "10.96.0.10:80", ""),
		// both containers' connections with this source port were open at the stream's open time
		streamAt(outboundStream(sock, 3, "10.3.0.4:8080", "10.1.0.7:51000"), 1002*sec),
		// no container's connection has this source
		outboundStream(sock, 5, "10.3.0.4:8080", "10.1.0.7:59999"),
		// a forwarded value that isn't an ip:port
		outboundStream(sock, 7, "10.3.0.4:8080", "unknown"),
		// inbound streams and other proxies' streams aren't attributed, and a stale value is cleared
		{Source: sock.Source, Dest: sock.Dest, SPort: sock.SPort, DPort: sock.DPort, NetNS: sock.NetNS,
			ProxyType: network.ProxyTypeZtunnel, Direction: network.INCOMING, OriginalSource: "10.1.0.7:51000"},
		{Source: sock.Source, Dest: sock.Dest, SPort: sock.SPort, DPort: sock.DPort, NetNS: sock.NetNS,
			ProxyType: network.ProxyTypeEnvoy, Direction: network.OUTGOING, OriginalSource: "10.1.0.7:51000", SourceContainerID: "stale"},
	}
	r.attributeStreams(conns, tunnels)
	assert.Equal(t, []string{"", "", "", "", "", ""}, streamContainers(tunnels))
	assertUnchanged(t, conns[2])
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
