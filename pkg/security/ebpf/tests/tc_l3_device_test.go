// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && ebpf_bindata && pcap && cgo

// Package tests holds tests related files
package tests

import (
	"slices"
	"testing"

	"github.com/google/gopacket/layers"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/security/ebpf/probes"
)

// tcTestL3Packets returns packets as seen on a device without link layer header (WireGuard, tun, ...)
func tcTestL3Packets(t *testing.T) (dnsQuery []byte, tcpSyn []byte) {
	query := &layers.DNS{
		ID:        0x1234,
		RD:        true,
		Questions: []layers.DNSQuestion{{Name: []byte("www.datadoghq.com"), Type: layers.DNSTypeA, Class: layers.DNSClassIN}},
	}
	ip := tcTestIPv4(tcTestHostIP, tcTestPeerIP, layers.IPProtocolUDP)
	udp := &layers.UDP{SrcPort: 41000, DstPort: 53}
	require.NoError(t, udp.SetNetworkLayerForChecksum(ip))
	dnsQuery = tcTestSerialize(t, ip, udp, query)

	ip = tcTestIPv4(tcTestHostIP, tcTestPeerIP, layers.IPProtocolTCP)
	tcp := &layers.TCP{SYN: true, SrcPort: 41001, DstPort: 5555, Seq: 1, Window: 64240}
	require.NoError(t, tcp.SetNetworkLayerForChecksum(ip))
	tcpSyn = tcTestSerialize(t, ip, tcp)

	return dnsQuery, tcpSyn
}

func TestTCL3Device(t *testing.T) {
	spec := loadColSpec(t)
	dnsQuery, tcpSyn := tcTestL3Packets(t)

	for _, l3Device := range []bool{true, false} {
		env := tcTestEnv{name: "cookie-pid", features: true, cookiePid: true, l3Device: l3Device}
		tcSpec := tcTestSpec(t, spec, env)

		name := "l3-device"
		if !l3Device {
			// the classifiers of an Ethernet device can't make sense of a packet that starts with the IP header
			name = "ethernet-device"
		}

		t.Run(name+"/dns", func(t *testing.T) {
			r := newTCTestRun(t, tcSpec, env, -1)
			code := r.run("classifier_egress", dnsQuery, false)
			r.check(code)
			assert.Equal(t, l3Device, slices.Contains(r.ran, "tail_call_classifier_dns_request"), "programs: %v", r.ran)
		})

		t.Run(name+"/raw-packet-filter", func(t *testing.T) {
			// the raw packet filters are compiled for Ethernet frames: they only match with the synthetic header
			r := newTCTestRun(t, tcSpec, env, -1)
			code := r.run("classifier_raw_packet_egress", dnsQuery, false)
			r.check(code)
			assert.Equal(t, l3Device, slices.Contains(r.ran, "tail_call_classifier_raw_packet_sender"), "programs: %v", r.ran)
		})

		t.Run(name+"/raw-packet-drop", func(t *testing.T) {
			r := newTCTestRun(t, tcSpec, env, -1)
			code := r.run("classifier_raw_packet_egress", tcpSyn, false)
			r.check(code)

			want := int32(probes.TCActUnspec)
			if l3Device {
				want = probes.TCActShot
			}
			assert.Equal(t, want, code, "programs: %v", r.ran)
		})
	}
}
