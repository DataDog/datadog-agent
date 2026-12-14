// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package report

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/network-devices/gnmi/client"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/network-devices/gnmi/config"
)

type testInterface struct {
	name   string
	ifType string
	oper   string
	ips    []string
}

func deviceIPSnapshot(interfaces ...testInterface) []client.CachedValue {
	metadata := config.DefaultOpenConfigMetadata()
	var snapshot []client.CachedValue
	for _, iface := range interfaces {
		keys := map[string]string{"name": iface.name}
		if iface.ifType != "" {
			snapshot = append(snapshot, client.CachedValue{Key: client.CacheKey{Path: metadata.Interface.Type, Keys: keys}, Entry: client.CacheEntry{Value: iface.ifType}})
		}
		if iface.oper != "" {
			snapshot = append(snapshot, client.CachedValue{Key: client.CacheKey{Path: metadata.Interface.OperStatus, Keys: keys}, Entry: client.CacheEntry{Value: iface.oper}})
		}
		for _, ip := range iface.ips {
			path := metadata.IPAddress.IP
			if strings.Contains(ip, ":") {
				path = metadata.IPAddress.IPv6
			}
			snapshot = append(snapshot, client.CachedValue{
				Key:   client.CacheKey{Path: path, Keys: map[string]string{"name": iface.name, "index": "0", "ip": ip}},
				Entry: client.CacheEntry{Value: ip, Timestamp: time.Unix(0, 0)},
			})
		}
	}
	return snapshot
}

func TestResolveDeviceIP(t *testing.T) {
	ethernet := testInterface{name: "GigabitEthernet0/0/0/0", ifType: "iana-if-type:ethernetCsmacd", oper: "UP", ips: []string{"10.1.0.0"}}
	mgmt := testInterface{name: "MgmtEth0/RP0/CPU0/0", ifType: "iana-if-type:ethernetCsmacd", oper: "UP", ips: []string{"192.168.255.40"}}

	tests := []struct {
		name       string
		override   string
		interfaces []testInterface
		want       string
	}{
		{
			name:       "IOS-XR Loopback0",
			interfaces: []testInterface{ethernet, mgmt, {name: "Loopback0", ifType: "iana-if-type:softwareLoopback", oper: "UP", ips: []string{"10.255.0.1"}}},
			want:       "10.255.0.1",
		},
		{
			name:       "SR Linux system0",
			interfaces: []testInterface{{name: "mgmt0", ifType: "ianaift:ethernetCsmacd", oper: "UP", ips: []string{"172.20.20.4"}}, {name: "system0", ifType: "ianaift:softwareLoopback", oper: "UP", ips: []string{"10.0.0.1"}}},
			want:       "10.0.0.1",
		},
		{
			name: "oper-up loopback wins over a lower-named down one",
			interfaces: []testInterface{
				{name: "Loopback0", ifType: "softwareLoopback", oper: "DOWN", ips: []string{"10.255.0.1"}},
				{name: "Loopback1", ifType: "softwareLoopback", oper: "UP", ips: []string{"10.255.0.2"}},
			},
			want: "10.255.0.2",
		},
		{
			name: "lowest interface name, then lowest address",
			interfaces: []testInterface{
				{name: "Loopback1", ifType: "softwareLoopback", oper: "UP", ips: []string{"10.255.1.1"}},
				{name: "Loopback0", ifType: "softwareLoopback", oper: "UP", ips: []string{"10.255.0.9", "10.255.0.3"}},
			},
			want: "10.255.0.3",
		},
		{
			name:       "127/8 is skipped and IPv6 is used when no IPv4 exists",
			interfaces: []testInterface{ethernet, {name: "lo", ifType: "softwareLoopback", oper: "UP", ips: []string{"127.0.0.1", "2001:db8::1"}}},
			want:       "2001:db8::1",
		},
		{
			name:       "dual-stack loopback prefers IPv4",
			interfaces: []testInterface{{name: "Loopback0", ifType: "softwareLoopback", oper: "UP", ips: []string{"2001:db8::1", "10.255.0.1"}}},
			want:       "10.255.0.1",
		},
		{
			name: "IPv4 on any loopback wins over IPv6 on a preferred one",
			interfaces: []testInterface{
				{name: "Loopback0", ifType: "softwareLoopback", oper: "UP", ips: []string{"2001:db8::1"}},
				{name: "Loopback1", ifType: "softwareLoopback", oper: "UP", ips: []string{"10.255.1.1"}},
			},
			want: "10.255.1.1",
		},
		{
			name: "IPv6 follows the same oper-up and name order",
			interfaces: []testInterface{
				{name: "Loopback0", ifType: "softwareLoopback", oper: "DOWN", ips: []string{"2001:db8::a"}},
				{name: "Loopback1", ifType: "softwareLoopback", oper: "UP", ips: []string{"2001:db8::b"}},
			},
			want: "2001:db8::b",
		},
		{
			name:       "IPv6 link-local and ::1 are skipped",
			interfaces: []testInterface{{name: "lo", ifType: "softwareLoopback", oper: "UP", ips: []string{"fe80::1", "::1"}}},
			want:       "router-1",
		},
		{
			name:       "device_ip_interface with IPv6 only uses its IPv6",
			override:   "Loopback6",
			interfaces: []testInterface{{name: "Loopback6", ifType: "softwareLoopback", oper: "UP", ips: []string{"2001:db8::6"}}, {name: "Loopback0", ifType: "softwareLoopback", oper: "UP", ips: []string{"10.255.0.1"}}},
			want:       "2001:db8::6",
		},
		{
			name:       "no loopback falls back to the configured address",
			interfaces: []testInterface{ethernet, mgmt},
			want:       "router-1",
		},
		{
			name:       "device_ip_interface overrides the loopback",
			override:   "MgmtEth0/RP0/CPU0/0",
			interfaces: []testInterface{mgmt, {name: "Loopback0", ifType: "softwareLoopback", oper: "UP", ips: []string{"10.255.0.1"}}},
			want:       "192.168.255.40",
		},
		{
			name:       "device_ip_interface without any address falls back to the configured address",
			override:   "Loopback9",
			interfaces: []testInterface{{name: "Loopback0", ifType: "softwareLoopback", oper: "UP", ips: []string{"10.255.0.1"}}},
			want:       "router-1",
		},
		{
			name: "empty snapshot",
			want: "router-1",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &config.CheckConfig{Instance: config.InstanceConfig{Address: "router-1", DeviceIPInterface: tt.override}}
			assert.Equal(t, tt.want, resolveDeviceIP(cfg, deviceIPSnapshot(tt.interfaces...)))
		})
	}
}

func TestDeviceIPUsedForTagAndMetadataButNotIdentity(t *testing.T) {
	cfg := &config.CheckConfig{Instance: config.InstanceConfig{Address: "dc-edge.gnmi-lab"}}
	snapshot := deviceIPSnapshot(testInterface{name: "Loopback0", ifType: "softwareLoopback", oper: "UP", ips: []string{"10.255.0.1"}})

	tags := buildBaseTags(cfg, snapshot)
	assert.Contains(t, tags, "device_ip:10.255.0.1")
	assert.Contains(t, tags, "device_id:default:dc-edge.gnmi-lab")
	assert.Contains(t, tags, "snmp_device:dc-edge.gnmi-lab")
	assert.NotContains(t, tags, "device_ip:dc-edge.gnmi-lab")

	device := buildDeviceMetadata(buildDeviceID(cfg), cfg, snapshot, tags)
	assert.Equal(t, "10.255.0.1", device.IPAddress)
	assert.Equal(t, "default:dc-edge.gnmi-lab", device.ID)
}
