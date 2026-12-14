// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package report

import (
	"net/netip"
	"sort"

	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/network-devices/gnmi/client"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/network-devices/gnmi/config"
	devicemetadata "github.com/DataDog/datadog-agent/pkg/networkdevice/metadata"
)

// ifTypeSoftwareLoopback is IANAifType softwareLoopback.
const ifTypeSoftwareLoopback = 24

// resolveDeviceIP returns the IP reported as the device IP (metadata ip_address
// and the device_ip tag). It is the first IPv4 address of the instance's
// device_ip_interface when set, otherwise of a softwareLoopback interface
// (oper-up first, then by name, e.g. Loopback0 or system0). It falls back to the
// configured address when no such address is in the snapshot. The device ID is
// never derived from it.
//
// Until the loopback is first received (for example right after the Agent
// starts), series are tagged with the configured address.
func resolveDeviceIP(cfg *config.CheckConfig, snapshot []client.CachedValue) string {
	if cfg.DeviceIP != "" {
		return cfg.DeviceIP
	}
	if ip := deviceIPFromInterfaces(cfg, snapshot); ip != "" {
		return ip
	}
	return cfg.Instance.Address
}

func deviceIPFromInterfaces(cfg *config.CheckConfig, snapshot []client.CachedValue) string {
	if len(snapshot) == 0 {
		return ""
	}
	metadata := cfg.Profile.Metadata
	resolved := metadata.Resolved()
	index := indexSnapshot(snapshot)
	ipv4ByInterface := ipv4AddressesByInterface(resolved, index)
	if len(ipv4ByInterface) == 0 {
		return ""
	}

	if name := cfg.Instance.DeviceIPInterface; name != "" {
		return firstAddress(ipv4ByInterface[name])
	}

	type candidate struct {
		name string
		up   bool
	}
	var candidates []candidate
	for name := range ipv4ByInterface {
		keys := metadata.InterfaceKeyValues(name)
		if parseIANAIfType(firstStringValue(index, resolved.Interface.Type, keys)) != ifTypeSoftwareLoopback {
			continue
		}
		up := parseOperStatus(firstStringValue(index, resolved.Interface.OperStatus, keys)) == devicemetadata.OperStatusUp
		candidates = append(candidates, candidate{name: name, up: up})
	}
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].up != candidates[j].up {
			return candidates[i].up
		}
		return candidates[i].name < candidates[j].name
	})
	for _, c := range candidates {
		if ip := firstAddress(ipv4ByInterface[c.name]); ip != "" {
			return ip
		}
	}
	return ""
}

// ipv4AddressesByInterface collects usable IPv4 addresses from the profile's
// ip_address.ip path, keyed by interface name.
func ipv4AddressesByInterface(resolved config.MetadataConfig, index snapshotIndex) map[string][]netip.Addr {
	if resolved.IPAddress.IP == "" {
		return nil
	}
	interfaceKey := metadataKeyName(resolved.IPAddress.Keys, "interface", "name")
	addressKey := metadataKeyName(resolved.IPAddress.Keys, "address", "ip")

	out := make(map[string][]netip.Addr)
	for _, cached := range selectSnapshotValues(index, resolved.IPAddress.IP) {
		name := cached.Key.Keys[interfaceKey]
		if name == "" {
			continue
		}
		raw, _ := stringValue(cached.Entry.Value)
		if raw == "" {
			raw = cached.Key.Keys[addressKey]
		}
		addr, err := netip.ParseAddr(raw)
		if err != nil || !usableDeviceIPv4(addr) {
			continue
		}
		out[name] = append(out[name], addr.Unmap())
	}
	return out
}

func usableDeviceIPv4(addr netip.Addr) bool {
	addr = addr.Unmap()
	return addr.Is4() && !addr.IsLoopback() && !addr.IsUnspecified() && !addr.IsLinkLocalUnicast() && !addr.IsMulticast()
}

// firstAddress returns the lowest address so the choice is stable across runs.
func firstAddress(addrs []netip.Addr) string {
	if len(addrs) == 0 {
		return ""
	}
	sorted := append([]netip.Addr(nil), addrs...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Less(sorted[j]) })
	return sorted[0].String()
}
