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
// and the device_ip tag). It comes from the instance's device_ip_interface when
// set, otherwise from the softwareLoopback interfaces (oper-up first, then by
// name, e.g. Loopback0 or system0). IPv4 is preferred: an IPv6 address is only
// used when none of those interfaces has an IPv4 one. It falls back to the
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
	ipv4ByInterface := addressesByInterface(resolved, index, resolved.IPAddress.IP, false)
	ipv6ByInterface := addressesByInterface(resolved, index, resolved.IPAddress.IPv6, true)
	if len(ipv4ByInterface) == 0 && len(ipv6ByInterface) == 0 {
		return ""
	}

	if name := cfg.Instance.DeviceIPInterface; name != "" {
		if ip := firstAddress(ipv4ByInterface[name]); ip != "" {
			return ip
		}
		return firstAddress(ipv6ByInterface[name])
	}

	type candidate struct {
		name string
		up   bool
	}
	names := make(map[string]struct{}, len(ipv4ByInterface)+len(ipv6ByInterface))
	for name := range ipv4ByInterface {
		names[name] = struct{}{}
	}
	for name := range ipv6ByInterface {
		names[name] = struct{}{}
	}
	var candidates []candidate
	for name := range names {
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
	for _, byInterface := range []map[string][]netip.Addr{ipv4ByInterface, ipv6ByInterface} {
		for _, c := range candidates {
			if ip := firstAddress(byInterface[c.name]); ip != "" {
				return ip
			}
		}
	}
	return ""
}

// addressesByInterface collects usable addresses of one family from the
// profile's ip_address.ip (IPv4) or ip_address.ipv6 path, keyed by interface name.
func addressesByInterface(resolved config.MetadataConfig, index snapshotIndex, path string, ipv6 bool) map[string][]netip.Addr {
	if path == "" {
		return nil
	}
	interfaceKey := metadataKeyName(resolved.IPAddress.Keys, "interface", "name")
	addressKey := metadataKeyName(resolved.IPAddress.Keys, "address", "ip")

	out := make(map[string][]netip.Addr)
	for _, cached := range selectSnapshotValues(index, path) {
		name := cached.Key.Keys[interfaceKey]
		if name == "" {
			continue
		}
		raw, _ := stringValue(cached.Entry.Value)
		if raw == "" {
			raw = cached.Key.Keys[addressKey]
		}
		addr, err := netip.ParseAddr(raw)
		if err != nil || !usableDeviceIP(addr, ipv6) {
			continue
		}
		out[name] = append(out[name], addr.Unmap())
	}
	return out
}

func usableDeviceIP(addr netip.Addr, ipv6 bool) bool {
	addr = addr.Unmap()
	if addr.Is4() == ipv6 {
		return false
	}
	return !addr.IsLoopback() && !addr.IsUnspecified() && !addr.IsLinkLocalUnicast() && !addr.IsMulticast()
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
