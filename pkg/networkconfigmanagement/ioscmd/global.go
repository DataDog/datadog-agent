// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package ioscmd

import (
	"errors"
	"fmt"
	"strconv"
)

// IPRouteCommand is `[no] ip route <network> <mask> <next-hop>`.
type IPRouteCommand struct {
	// Type is always "ip route".
	Type    string `json:"type"`
	Network string `json:"network"`
	Mask    string `json:"mask"`
	NextHop string `json:"next_hop"`
	Remove  bool   `json:"remove,omitempty"`
}

func (IPRouteCommand) isConfig() bool { return true }

func (c IPRouteCommand) render() ([]string, error) {
	if err := checkIPv4("network", c.Network); err != nil {
		return nil, err
	}
	if err := checkIPv4Mask("mask", c.Mask); err != nil {
		return nil, err
	}
	if err := checkIPv4("next_hop", c.NextHop); err != nil {
		return nil, err
	}
	return []string{negate(c.Remove, "ip route "+c.Network+" "+c.Mask+" "+c.NextHop)}, nil
}

// IPv6RouteCommand is `[no] ipv6 route <prefix> <next-hop>`.
type IPv6RouteCommand struct {
	// Type is always "ipv6 route".
	Type    string `json:"type"`
	Prefix  string `json:"prefix"`
	NextHop string `json:"next_hop"`
	Remove  bool   `json:"remove,omitempty"`
}

func (IPv6RouteCommand) isConfig() bool { return true }

func (c IPv6RouteCommand) render() ([]string, error) {
	prefix, err := parseIPv6Prefix("prefix", c.Prefix)
	if err != nil {
		return nil, err
	}
	next, err := parseIPv6Addr("next_hop", c.NextHop)
	if err != nil {
		return nil, err
	}
	return []string{negate(c.Remove, "ipv6 route "+prefix+" "+next)}, nil
}

// GlobalAddrCommand is a global setting that takes one address:
// `[no] ip default-gateway <addr>`, `[no] ip name-server <addr>`,
// `[no] ntp server <addr-or-hostname>`, or `[no] logging host <addr>`.
type GlobalAddrCommand struct {
	// Type is "ip default-gateway", "ip name-server", "ntp server", or
	// "logging host".
	Type   string `json:"type"`
	Addr   string `json:"addr"`
	Remove bool   `json:"remove,omitempty"`
}

func (GlobalAddrCommand) isConfig() bool { return true }

func (c GlobalAddrCommand) render() ([]string, error) {
	switch c.Type {
	case "ip default-gateway", "ip name-server", "logging host":
		if err := checkIPv4("addr", c.Addr); err != nil {
			return nil, err
		}
	case "ntp server":
		if err := checkHost("addr", c.Addr); err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("unknown address setting type %q", c.Type)
	}
	return []string{negate(c.Remove, c.Type+" "+c.Addr)}, nil
}

// TrackCommand is `track <id> ip sla <sla> reachability`, or `no track <id>`
// if Remove is true.
type TrackCommand struct {
	// Type is always "track".
	Type   string `json:"type"`
	ID     int    `json:"id"`
	SLA    int    `json:"sla,omitempty"`
	Remove bool   `json:"remove,omitempty"`
}

func (TrackCommand) isConfig() bool { return true }

func (c TrackCommand) render() ([]string, error) {
	if err := checkRange("id", c.ID, 1, 1000); err != nil {
		return nil, err
	}
	if c.Remove {
		if c.SLA != 0 {
			return nil, errors.New("track: remove takes no sla")
		}
		return []string{"no track " + strconv.Itoa(c.ID)}, nil
	}
	if err := checkRange("sla", c.SLA, 1, 2147483647); err != nil {
		return nil, err
	}
	return []string{fmt.Sprintf("track %d ip sla %d reachability", c.ID, c.SLA)}, nil
}

// DHCPExcludedAddressCommand is `[no] ip dhcp excluded-address <first> [<last>]`.
type DHCPExcludedAddressCommand struct {
	// Type is always "ip dhcp excluded-address".
	Type   string `json:"type"`
	First  string `json:"first"`
	Last   string `json:"last,omitempty"`
	Remove bool   `json:"remove,omitempty"`
}

func (DHCPExcludedAddressCommand) isConfig() bool { return true }

func (c DHCPExcludedAddressCommand) render() ([]string, error) {
	if err := checkIPv4("first", c.First); err != nil {
		return nil, err
	}
	cmd := "ip dhcp excluded-address " + c.First
	if c.Last != "" {
		if err := checkIPv4("last", c.Last); err != nil {
			return nil, err
		}
		cmd += " " + c.Last
	}
	return []string{negate(c.Remove, cmd)}, nil
}

// NatSourceList is the `list <acl> interface <name> overload` form of
// IPNatInsideSourceCommand.
type NatSourceList struct {
	ACL       string `json:"acl"`
	Interface string `json:"interface"`
}

// NatStatic is the `static <inside> <outside>` form of
// IPNatInsideSourceCommand.
type NatStatic struct {
	Inside  string `json:"inside"`
	Outside string `json:"outside"`
}

// IPNatInsideSourceCommand is
// `[no] ip nat inside source list <acl> interface <name> overload` or
// `[no] ip nat inside source static <inside> <outside>`. Exactly one of List
// and Static must be set.
type IPNatInsideSourceCommand struct {
	// Type is always "ip nat inside source".
	Type   string         `json:"type"`
	List   *NatSourceList `json:"list,omitempty"`
	Static *NatStatic     `json:"static,omitempty"`
	Remove bool           `json:"remove,omitempty"`
}

func (IPNatInsideSourceCommand) isConfig() bool { return true }

func (c IPNatInsideSourceCommand) render() ([]string, error) {
	var cmd string
	switch {
	case c.List != nil && c.Static == nil:
		if err := checkName("list acl", c.List.ACL); err != nil {
			return nil, err
		}
		if err := checkInterfaceName("list interface", c.List.Interface); err != nil {
			return nil, err
		}
		cmd = "ip nat inside source list " + c.List.ACL + " interface " + c.List.Interface + " overload"
	case c.List == nil && c.Static != nil:
		if err := checkIPv4("static inside", c.Static.Inside); err != nil {
			return nil, err
		}
		if err := checkIPv4("static outside", c.Static.Outside); err != nil {
			return nil, err
		}
		cmd = "ip nat inside source static " + c.Static.Inside + " " + c.Static.Outside
	default:
		return nil, errors.New(`ip nat inside source must set exactly one of "list" and "static"`)
	}
	return []string{negate(c.Remove, cmd)}, nil
}

// LoggingTrapCommand is `logging trap <level>`, or `no logging trap` if Value
// is null.
type LoggingTrapCommand struct {
	// Type is always "logging trap".
	Type string `json:"type"`
	// Value is a syslog severity name, e.g. "informational".
	Value Nullable[string] `json:"value"`
}

func (LoggingTrapCommand) isConfig() bool { return true }

func (c LoggingTrapCommand) render() ([]string, error) {
	if !c.Value.Set {
		return nil, errors.New("logging trap: value is required")
	}
	if c.Value.Value == nil {
		return []string{"no logging trap"}, nil
	}
	if err := checkOneOf("value", *c.Value.Value, "emergencies", "alerts", "critical", "errors",
		"warnings", "notifications", "informational", "debugging"); err != nil {
		return nil, err
	}
	return []string{"logging trap " + *c.Value.Value}, nil
}

// SNMPGroupCommand is `[no] snmp-server group <name> v3 <security>`.
type SNMPGroupCommand struct {
	// Type is always "snmp-server group".
	Type string `json:"type"`
	Name string `json:"name"`
	// Security is "noauth", "auth", or "priv".
	Security string `json:"security"`
	Remove   bool   `json:"remove,omitempty"`
}

func (SNMPGroupCommand) isConfig() bool { return true }

func (c SNMPGroupCommand) render() ([]string, error) {
	if err := checkName("name", c.Name); err != nil {
		return nil, err
	}
	if err := checkOneOf("security", c.Security, "noauth", "auth", "priv"); err != nil {
		return nil, err
	}
	return []string{negate(c.Remove, "snmp-server group "+c.Name+" v3 "+c.Security)}, nil
}

// GlobalVlanListCommand is `[no] ip dhcp snooping vlan <vlans>` or
// `[no] ip arp inspection vlan <vlans>`.
type GlobalVlanListCommand struct {
	// Type is "ip dhcp snooping vlan" or "ip arp inspection vlan".
	Type string `json:"type"`
	// Vlans is a VLAN list like "10,20,30-40".
	Vlans  string `json:"vlans"`
	Remove bool   `json:"remove,omitempty"`
}

func (GlobalVlanListCommand) isConfig() bool { return true }

func (c GlobalVlanListCommand) render() ([]string, error) {
	if err := checkOneOf("type", c.Type, "ip dhcp snooping vlan", "ip arp inspection vlan"); err != nil {
		return nil, err
	}
	if err := checkVlanList("vlans", c.Vlans); err != nil {
		return nil, err
	}
	return []string{negate(c.Remove, c.Type+" "+c.Vlans)}, nil
}

// MonitorSource is the `source interface <name> [rx | tx | both]` form of
// MonitorSessionCommand.
type MonitorSource struct {
	Interface string `json:"interface"`
	// Direction is "", "rx", "tx", or "both".
	Direction string `json:"direction,omitempty"`
}

// MonitorDestination is the `destination interface <name>` form of
// MonitorSessionCommand.
type MonitorDestination struct {
	Interface string `json:"interface"`
}

// MonitorSessionCommand is `[no] monitor session <id> source interface <name>
// [rx | tx | both]` or `[no] monitor session <id> destination interface
// <name>`. Exactly one of Source and Destination must be set, except that
// with Remove and neither set it is `no monitor session <id>`.
type MonitorSessionCommand struct {
	// Type is always "monitor session".
	Type        string              `json:"type"`
	ID          int                 `json:"id"`
	Source      *MonitorSource      `json:"source,omitempty"`
	Destination *MonitorDestination `json:"destination,omitempty"`
	Remove      bool                `json:"remove,omitempty"`
}

func (MonitorSessionCommand) isConfig() bool { return true }

func (c MonitorSessionCommand) render() ([]string, error) {
	if err := checkMonitorSession("id", c.ID); err != nil {
		return nil, err
	}
	cmd := "monitor session " + strconv.Itoa(c.ID)
	switch {
	case c.Source != nil && c.Destination == nil:
		if err := checkInterfaceName("source interface", c.Source.Interface); err != nil {
			return nil, err
		}
		cmd += " source interface " + c.Source.Interface
		if c.Source.Direction != "" {
			if err := checkOneOf("source direction", c.Source.Direction, "rx", "tx", "both"); err != nil {
				return nil, err
			}
			cmd += " " + c.Source.Direction
		}
	case c.Source == nil && c.Destination != nil:
		if err := checkInterfaceName("destination interface", c.Destination.Interface); err != nil {
			return nil, err
		}
		cmd += " destination interface " + c.Destination.Interface
	case c.Source == nil && c.Destination == nil && c.Remove:
	default:
		return nil, errors.New(`monitor session must set exactly one of "source" and "destination"`)
	}
	return []string{negate(c.Remove, cmd)}, nil
}
