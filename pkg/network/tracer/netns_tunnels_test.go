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
	matched, ambiguous, noCandidate, lifetimeExcluded, viaTranslation float64
}

func readStreamCounters() streamCounters {
	return streamCounters{
		matched:          netnsAttributionTelemetry.streamMatched.WithValues().Get(),
		ambiguous:        netnsAttributionTelemetry.streamAmbiguous.WithValues().Get(),
		noCandidate:      netnsAttributionTelemetry.streamNoCandidate.WithValues().Get(),
		lifetimeExcluded: netnsAttributionTelemetry.streamLifetimeExcluded.WithValues().Get(),
		viaTranslation:   netnsAttributionTelemetry.streamMatchedViaTranslation.WithValues().Get(),
	}
}

func (c streamCounters) since(before streamCounters) streamCounters {
	return streamCounters{
		c.matched - before.matched, c.ambiguous - before.ambiguous, c.noCandidate - before.noCandidate,
		c.lifetimeExcluded - before.lifetimeExcluded, c.viaTranslation - before.viaTranslation,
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
