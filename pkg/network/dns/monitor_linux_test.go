// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && bpf

package dns

import (
	"fmt"
	"net"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/google/gopacket"
	"github.com/google/gopacket/layers"
	mdns "github.com/miekg/dns"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"

	"github.com/DataDog/datadog-agent/pkg/process/util"
)

// TestDNSOverRawIPDevice checks that DNS traffic on a device without a
// link-layer header (ARPHRD_NONE), such as a WireGuard tunnel, is monitored.
// Packets on such a device start at their IP header, with no Ethernet header,
// and a filter or parser expecting one drops them: every query whose response
// came back through the tunnel was then reported as a timeout.
//
// The test injects a query and its response into a tun device, which is
// ARPHRD_NONE like a WireGuard device, and checks both the reverse DNS cache
// and the DNS stats, with the eBPF and the classic BPF socket filters.
func TestDNSOverRawIPDevice(t *testing.T) {
	filters := []struct {
		name     string
		ebpfless bool
	}{
		{name: "eBPF filter", ebpfless: false},
		{name: "classic BPF filter", ebpfless: true},
	}
	families := []struct {
		name   string
		client net.IP
		server net.IP
	}{
		{name: "IPv4", client: net.ParseIP("192.0.2.10"), server: net.ParseIP("192.0.2.53")},
		{name: "IPv6", client: net.ParseIP("2001:db8::10"), server: net.ParseIP("2001:db8::53")},
	}

	for _, f := range filters {
		t.Run(f.name, func(t *testing.T) {
			cfg := testConfig()
			cfg.CollectDNSStats = true
			cfg.CollectDNSDomains = true
			cfg.CollectLocalDNS = false
			cfg.EnableEbpfless = f.ebpfless

			rdns, err := NewReverseDNS(cfg, nil)
			require.NoError(t, err)
			t.Cleanup(rdns.Close)
			require.NoError(t, rdns.Start())
			monitor := rdns.(*dnsMonitor)

			tun := newRawIPDevice(t)

			for i, fam := range families {
				t.Run(fam.name, func(t *testing.T) {
					domain := fmt.Sprintf("raw-ip-%d.example.com", i)
					answer := net.IPv4(198, 51, 100, byte(i+1)).To4()
					clientPort := uint16(40000 + i)
					query, response := dnsExchange(t, domain, answer)

					writeRawIPPacket(t, tun, fam.client, fam.server, clientPort, 53, query)
					writeRawIPPacket(t, tun, fam.server, fam.client, 53, clientPort, response)

					answerAddr := util.AddressFromNetIP(answer)
					require.Eventually(t, func() bool {
						names := monitor.Resolve(map[util.Address]struct{}{answerAddr: {}})
						for _, h := range names[answerAddr] {
							if h == ToHostname(domain) {
								return true
							}
						}
						return false
					}, 3*time.Second, 10*time.Millisecond, "the response on the raw-IP device was not captured")

					key := getKey(fam.client.String(), int(clientPort), fam.server.String(), syscall.IPPROTO_UDP)
					var allStats StatsByKeyByNameByType
					require.Eventually(t, func() bool {
						allStats = monitor.statKeeper.Snapshot()
						return allStats[key] != nil
					}, 3*time.Second, 10*time.Millisecond, "missing DNS stats for key %v", key)

					stats := allStats[key][ToHostname(domain)][TypeA]
					assert.Equal(t, uint32(1), stats.CountByRcode[uint32(layers.DNSResponseCodeNoErr)], "the response was not matched to its query")
					assert.Equal(t, uint32(0), stats.Timeouts)
				})
			}
		})
	}
}

// newRawIPDevice creates a tun device (ARPHRD_NONE, no packet information
// header) and returns its file: each write injects an IP packet as received on
// the device. The device is removed when the test ends.
//
// IPv4 forwarding and IPv6 are disabled on the device, so the IP stack drops
// the injected packets quietly once packet sockets have seen them, rather than
// forwarding them or answering them with ICMP errors.
func newRawIPDevice(t *testing.T) *os.File {
	t.Helper()

	fd, err := unix.Open("/dev/net/tun", unix.O_RDWR|unix.O_CLOEXEC, 0)
	if os.IsNotExist(err) {
		t.Skip("/dev/net/tun is not available")
	}
	require.NoError(t, err)
	tun := os.NewFile(uintptr(fd), "/dev/net/tun")
	// Closing the last file of a tun device that isn't persistent removes it.
	t.Cleanup(func() { _ = tun.Close() })

	ifr, err := unix.NewIfreq("dnstun%d")
	require.NoError(t, err)
	ifr.SetUint16(unix.IFF_TUN | unix.IFF_NO_PI)
	require.NoError(t, unix.IoctlIfreq(fd, unix.TUNSETIFF, ifr))
	name := ifr.Name()

	writeSysctl(t, "/proc/sys/net/ipv4/conf/"+name+"/forwarding", "0")
	writeSysctl(t, "/proc/sys/net/ipv6/conf/"+name+"/disable_ipv6", "1")

	link, err := netlink.LinkByName(name)
	require.NoError(t, err)
	// "none" is ARPHRD_NONE: no link-layer header, as on WireGuard devices.
	require.Equal(t, "none", link.Attrs().EncapType)
	require.NoError(t, netlink.LinkSetUp(link))
	return tun
}

func writeSysctl(t *testing.T, path, value string) {
	t.Helper()
	if _, err := os.Stat(path); os.IsNotExist(err) && strings.Contains(path, "/ipv6/") {
		// IPv6 is disabled on the host: nothing to disable on the device.
		return
	}
	require.NoError(t, os.WriteFile(path, []byte(value), 0))
}

// dnsExchange returns a packed A query for domain and a packed successful
// response to it, answering ip.
func dnsExchange(t *testing.T, domain string, ip net.IP) (query, response []byte) {
	t.Helper()

	q := new(mdns.Msg)
	q.SetQuestion(mdns.Fqdn(domain), mdns.TypeA)
	query, err := q.Pack()
	require.NoError(t, err)

	r := new(mdns.Msg)
	r.SetReply(q)
	r.Answer = append(r.Answer, &mdns.A{
		Hdr: mdns.RR_Header{Name: mdns.Fqdn(domain), Rrtype: mdns.TypeA, Class: mdns.ClassINET, Ttl: 60},
		A:   ip,
	})
	response, err = r.Pack()
	require.NoError(t, err)
	return query, response
}

// writeRawIPPacket writes a UDP packet carrying payload, starting at its IP
// header, into the tun device.
func writeRawIPPacket(t *testing.T, tun *os.File, src, dst net.IP, srcPort, dstPort uint16, payload []byte) {
	t.Helper()

	udp := &layers.UDP{SrcPort: layers.UDPPort(srcPort), DstPort: layers.UDPPort(dstPort)}
	var ip gopacket.NetworkLayer
	if src.To4() != nil {
		ip = &layers.IPv4{Version: 4, IHL: 5, TTL: 64, Protocol: layers.IPProtocolUDP, SrcIP: src.To4(), DstIP: dst.To4()}
	} else {
		ip = &layers.IPv6{Version: 6, HopLimit: 64, NextHeader: layers.IPProtocolUDP, SrcIP: src, DstIP: dst}
	}
	require.NoError(t, udp.SetNetworkLayerForChecksum(ip))

	buf := gopacket.NewSerializeBuffer()
	opts := gopacket.SerializeOptions{FixLengths: true, ComputeChecksums: true}
	require.NoError(t, gopacket.SerializeLayers(buf, opts, ip.(gopacket.SerializableLayer), udp, gopacket.Payload(payload)))

	_, err := tun.Write(buf.Bytes())
	require.NoError(t, err)
}
