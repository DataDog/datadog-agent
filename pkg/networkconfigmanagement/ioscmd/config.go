// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package ioscmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"strconv"
)

// HostnameCommand is `hostname <name>`.
type HostnameCommand struct {
	// Type is always "hostname".
	Type     string `json:"type"`
	Hostname string `json:"hostname"`
}

func (HostnameCommand) isConfig() bool { return true }

func (c HostnameCommand) render() ([]string, error) {
	if err := checkHostname("hostname", c.Hostname); err != nil {
		return nil, err
	}
	return []string{"hostname " + c.Hostname}, nil
}

// globalToggles is the set of GlobalToggleCommand types.
var globalToggles = map[string]bool{
	"cdp run":                              true,
	"lldp run":                             true,
	"ip ssh version 2":                     true,
	"service timestamps log datetime msec": true,
	"ip dhcp snooping":                     true,
	"dot1x system-auth-control":            true,
	"ipv6 unicast-routing":                 true,
}

// GlobalToggleCommand is a global boolean setting such as `cdp run`:
// `<type>` if Value is true, or `no <type>` if it is false.
type GlobalToggleCommand struct {
	// Type is a key of globalToggles, e.g. "cdp run".
	Type  string `json:"type"`
	Value *bool  `json:"value"`
}

func (GlobalToggleCommand) isConfig() bool { return true }

func (c GlobalToggleCommand) render() ([]string, error) {
	if !globalToggles[c.Type] {
		return nil, fmt.Errorf("unknown global toggle type %q", c.Type)
	}
	if c.Value == nil {
		return nil, fmt.Errorf("%s: value is required", c.Type)
	}
	return []string{negate(!*c.Value, c.Type)}, nil
}

// InterfaceCommand is `interface <name>` followed by indented sub-commands.
type InterfaceCommand struct {
	// Type is always "interface".
	Type string `json:"type"`
	Name string `json:"name"`
	// DefaultFirst issues `default interface <name>` before configuring the
	// interface, resetting it to factory defaults.
	DefaultFirst bool                  `json:"default_first,omitempty"`
	Commands     []InterfaceSubCommand `json:"commands"`
}

func (InterfaceCommand) isConfig() bool { return true }

func (c InterfaceCommand) render() ([]string, error) {
	if err := checkInterfaceName("interface name", c.Name); err != nil {
		return nil, err
	}
	var out []string
	if c.DefaultFirst {
		out = append(out, "default interface "+c.Name)
	}
	lines, err := renderMode("interface "+c.Name, c.Commands)
	if err != nil {
		return nil, err
	}
	return append(out, lines...), nil
}

// UnmarshalJSON implements json.Unmarshaler, dispatching each sub-command on
// its "type" field.
func (c *InterfaceCommand) UnmarshalJSON(data []byte) error {
	var raw struct {
		Type         string            `json:"type"`
		Name         string            `json:"name"`
		DefaultFirst bool              `json:"default_first"`
		Commands     []json.RawMessage `json:"commands"`
	}
	if err := decodeStrict(data, &raw); err != nil {
		return err
	}
	if raw.Commands == nil {
		return errors.New(`"commands" is required`)
	}
	cmds, err := decodeSubCommands(raw.Commands, decodeInterfaceSubCommand)
	if err != nil {
		return err
	}
	*c = InterfaceCommand{
		Type:         raw.Type,
		Name:         raw.Name,
		DefaultFirst: raw.DefaultFirst,
		Commands:     cmds,
	}
	return nil
}

func decodeInterfaceSubCommand(typ string) (SubCommand, error) {
	if toggleTypes[typ] {
		return &ToggleCommand{}, nil
	}
	if newSub, ok := subCommandTypes[typ]; ok {
		return newSub(), nil
	}
	return nil, fmt.Errorf("unknown interface command type %q", typ)
}

// InterfaceSubCommand is a command issued inside an `interface` block.
type InterfaceSubCommand = SubCommand

var subCommandTypes = map[string]func() InterfaceSubCommand{
	"description":                   func() InterfaceSubCommand { return &DescriptionCommand{} },
	"ip address":                    func() InterfaceSubCommand { return &IPAddressCommand{} },
	"ip address dhcp":               func() InterfaceSubCommand { return &IPAddressDHCPCommand{} },
	"no ip address":                 func() InterfaceSubCommand { return &NoIPAddressCommand{} },
	"ipv6 address":                  func() InterfaceSubCommand { return &IPv6AddressCommand{} },
	"ip helper-address":             func() InterfaceSubCommand { return &IPHelperAddressCommand{} },
	"vrf forwarding":                func() InterfaceSubCommand { return &VrfForwardingCommand{} },
	"switchport mode":               func() InterfaceSubCommand { return &SwitchportModeCommand{} },
	"switchport access vlan":        func() InterfaceSubCommand { return &VlanSettingCommand{} },
	"switchport voice vlan":         func() InterfaceSubCommand { return &VlanSettingCommand{} },
	"switchport trunk native vlan":  func() InterfaceSubCommand { return &VlanSettingCommand{} },
	"switchport trunk allowed vlan": func() InterfaceSubCommand { return &SwitchportTrunkAllowedVlanCommand{} },
	"speed":                         func() InterfaceSubCommand { return &SpeedCommand{} },
	"duplex":                        func() InterfaceSubCommand { return &DuplexCommand{} },
	"mtu":                           func() InterfaceSubCommand { return &MtuCommand{} },
	"ip mtu":                        func() InterfaceSubCommand { return &MtuCommand{} },
	"channel-group":                 func() InterfaceSubCommand { return &ChannelGroupCommand{} },
	"ip access-group":               func() InterfaceSubCommand { return &IPAccessGroupCommand{} },
	"service-policy output":         func() InterfaceSubCommand { return &ServicePolicyOutputCommand{} },

	"switchport trunk encapsulation":   func() InterfaceSubCommand { return &TrunkEncapsulationCommand{} },
	"power inline":                     func() InterfaceSubCommand { return &PowerInlineCommand{} },
	"switchport port-security maximum": func() InterfaceSubCommand { return &PortSecurityMaximumCommand{} },
	"ip ospf":                          func() InterfaceSubCommand { return &IPOSPFAreaCommand{} },
	"standby version":                  func() InterfaceSubCommand { return &StandbyVersionCommand{} },
	"standby":                          func() InterfaceSubCommand { return &StandbyCommand{} },
	"ip nat":                           func() InterfaceSubCommand { return &IPNatCommand{} },
}

// negate prefixes cmd with "no " if remove is true.
func negate(remove bool, cmd string) string {
	if remove {
		return "no " + cmd
	}
	return cmd
}

// toggleTypes is the set of ToggleCommand types.
var toggleTypes = map[string]bool{
	"shutdown":                       true,
	"switchport":                     true,
	"negotiation auto":               true,
	"cdp enable":                     true,
	"lldp transmit":                  true,
	"lldp receive":                   true,
	"spanning-tree portfast":         true,
	"spanning-tree portfast edge":    true,
	"switchport port-security":       true,
	"ip dhcp snooping trust":         true,
	"ip arp inspection trust":        true,
	"spanning-tree bpduguard enable": true,
	"ip redirects":                   true,
	"ip proxy-arp":                   true,
	"ipv6 enable":                    true,
}

// ToggleCommand is a boolean interface setting: `<type>` if Value is true, or
// `no <type>` if it is false.
type ToggleCommand struct {
	Type  string `json:"type"`
	Value *bool  `json:"value"`
}

func (c ToggleCommand) render() (string, error) {
	if !toggleTypes[c.Type] {
		return "", fmt.Errorf("unknown toggle type %q", c.Type)
	}
	if c.Value == nil {
		return "", fmt.Errorf("%s: value is required", c.Type)
	}
	return negate(!*c.Value, c.Type), nil
}

// DescriptionCommand is `description <text>`, or `no description` if Value is null.
type DescriptionCommand struct {
	// Type is always "description".
	Type  string           `json:"type"`
	Value Nullable[string] `json:"value"`
}

func (c DescriptionCommand) render() (string, error) {
	if !c.Value.Set {
		return "", errors.New("description: value is required")
	}
	if c.Value.Value == nil {
		return "no description", nil
	}
	if err := checkText("description", *c.Value.Value); err != nil {
		return "", err
	}
	return "description " + *c.Value.Value, nil
}

// IPAddressCommand is `ip address <addr> <mask> [secondary]`.
type IPAddressCommand struct {
	// Type is always "ip address".
	Type      string `json:"type"`
	Addr      string `json:"addr"`
	Mask      string `json:"mask"`
	Secondary bool   `json:"secondary,omitempty"`
}

func (c IPAddressCommand) render() (string, error) {
	if err := checkIPv4("addr", c.Addr); err != nil {
		return "", err
	}
	if err := checkIPv4Mask("mask", c.Mask); err != nil {
		return "", err
	}
	cmd := "ip address " + c.Addr + " " + c.Mask
	if c.Secondary {
		cmd += " secondary"
	}
	return cmd, nil
}

// IPAddressDHCPCommand is `ip address dhcp`.
type IPAddressDHCPCommand struct {
	// Type is always "ip address dhcp".
	Type string `json:"type"`
}

func (IPAddressDHCPCommand) render() (string, error) { return "ip address dhcp", nil }

// NoIPAddressCommand is `no ip address`, which removes all IPv4 addresses.
type NoIPAddressCommand struct {
	// Type is always "no ip address".
	Type string `json:"type"`
}

func (NoIPAddressCommand) render() (string, error) { return "no ip address", nil }

// IPv6AddressCommand is `ipv6 address <prefix> [eui-64]` or
// `ipv6 address <addr> link-local`.
type IPv6AddressCommand struct {
	// Type is always "ipv6 address".
	Type string `json:"type"`
	// Prefix is in CIDR notation, except with the "link-local" modifier, where
	// it is a bare fe80::/10 address.
	Prefix string `json:"prefix"`
	// Modifier is "", "eui-64", or "link-local".
	Modifier string `json:"modifier,omitempty"`
	Remove   bool   `json:"remove,omitempty"`
}

func (c IPv6AddressCommand) render() (string, error) {
	// Render the parsed form rather than c.Prefix, so only characters
	// produced by netip reach the device.
	var prefix string
	switch c.Modifier {
	case "", "eui-64":
		var err error
		if prefix, err = parseIPv6Prefix("prefix", c.Prefix); err != nil {
			return "", err
		}
	case "link-local":
		// ParseAddr accepts a zone suffix ("fe80::1%<zone>") containing
		// arbitrary characters, including newlines, so reject zones.
		a, err := netip.ParseAddr(c.Prefix)
		if err != nil || !a.Is6() || !a.IsLinkLocalUnicast() || a.Zone() != "" {
			return "", fmt.Errorf("prefix must be a bare link-local IPv6 address, got %q", c.Prefix)
		}
		prefix = a.String()
	default:
		return "", fmt.Errorf("modifier must be \"eui-64\" or \"link-local\", got %q", c.Modifier)
	}
	cmd := "ipv6 address " + prefix
	if c.Modifier != "" {
		cmd += " " + c.Modifier
	}
	return negate(c.Remove, cmd), nil
}

// IPHelperAddressCommand is `[no] ip helper-address <addr>`.
type IPHelperAddressCommand struct {
	// Type is always "ip helper-address".
	Type   string `json:"type"`
	Addr   string `json:"addr"`
	Remove bool   `json:"remove,omitempty"`
}

func (c IPHelperAddressCommand) render() (string, error) {
	if err := checkIPv4("addr", c.Addr); err != nil {
		return "", err
	}
	return negate(c.Remove, "ip helper-address "+c.Addr), nil
}

// VrfForwardingCommand is `vrf forwarding <name>`, or `no vrf forwarding`
// if Value is null.
type VrfForwardingCommand struct {
	// Type is always "vrf forwarding".
	Type  string           `json:"type"`
	Value Nullable[string] `json:"value"`
}

func (c VrfForwardingCommand) render() (string, error) {
	if !c.Value.Set {
		return "", errors.New("vrf forwarding: value is required")
	}
	if c.Value.Value == nil {
		return "no vrf forwarding", nil
	}
	if err := checkName("vrf", *c.Value.Value); err != nil {
		return "", err
	}
	return "vrf forwarding " + *c.Value.Value, nil
}

// SwitchportModeCommand is `switchport mode <mode>`.
type SwitchportModeCommand struct {
	// Type is always "switchport mode".
	Type string `json:"type"`
	// Mode is one of "access", "trunk", "dynamic auto", "dynamic desirable".
	Mode string `json:"mode"`
}

func (c SwitchportModeCommand) render() (string, error) {
	if err := checkOneOf("mode", c.Mode, "access", "trunk", "dynamic auto", "dynamic desirable"); err != nil {
		return "", err
	}
	return "switchport mode " + c.Mode, nil
}

// VlanSettingCommand is a single-VLAN setting such as
// `switchport access vlan <id>`, or its `no` form if Value is null.
type VlanSettingCommand struct {
	// Type is "switchport access vlan", "switchport voice vlan", or
	// "switchport trunk native vlan".
	Type  string        `json:"type"`
	Value Nullable[int] `json:"value"`
}

func (c VlanSettingCommand) render() (string, error) {
	if err := checkOneOf("type", c.Type, "switchport access vlan", "switchport voice vlan", "switchport trunk native vlan"); err != nil {
		return "", err
	}
	if !c.Value.Set {
		return "", fmt.Errorf("%s: value is required", c.Type)
	}
	if c.Value.Value == nil {
		return "no " + c.Type, nil
	}
	if err := checkVlan("value", *c.Value.Value); err != nil {
		return "", err
	}
	return c.Type + " " + strconv.Itoa(*c.Value.Value), nil
}

// SwitchportTrunkAllowedVlanCommand is
// `switchport trunk allowed vlan [add | remove | except] <vlans>`.
type SwitchportTrunkAllowedVlanCommand struct {
	// Type is always "switchport trunk allowed vlan".
	Type string `json:"type"`
	// Action is "set" (the default), "add", "remove", or "except".
	Action string `json:"action,omitempty"`
	// Vlans is a VLAN list like "10,20,30-40", or "all" or "none" (only
	// with the "set" action).
	Vlans string `json:"vlans"`
}

func (c SwitchportTrunkAllowedVlanCommand) render() (string, error) {
	action := c.Action
	if action == "" {
		action = "set"
	}
	if err := checkOneOf("action", action, "set", "add", "remove", "except"); err != nil {
		return "", err
	}
	if c.Vlans == "all" || c.Vlans == "none" {
		if action != "set" {
			return "", fmt.Errorf("vlans %q is only valid with the \"set\" action", c.Vlans)
		}
	} else if err := checkVlanList("vlans", c.Vlans); err != nil {
		return "", err
	}
	cmd := "switchport trunk allowed vlan "
	if action != "set" {
		cmd += action + " "
	}
	return cmd + c.Vlans, nil
}

// SpeedCommand is `speed <value>`, or `no speed` if Value is null.
type SpeedCommand struct {
	// Type is always "speed".
	Type  string           `json:"type"`
	Value Nullable[string] `json:"value"`
}

func (c SpeedCommand) render() (string, error) {
	if !c.Value.Set {
		return "", errors.New("speed: value is required")
	}
	if c.Value.Value == nil {
		return "no speed", nil
	}
	if err := checkOneOf("speed", *c.Value.Value, "auto", "10", "100", "1000", "2500", "5000", "10000", "25000", "40000", "100000"); err != nil {
		return "", err
	}
	return "speed " + *c.Value.Value, nil
}

// DuplexCommand is `duplex <value>`, or `no duplex` if Value is null.
type DuplexCommand struct {
	// Type is always "duplex".
	Type  string           `json:"type"`
	Value Nullable[string] `json:"value"`
}

func (c DuplexCommand) render() (string, error) {
	if !c.Value.Set {
		return "", errors.New("duplex: value is required")
	}
	if c.Value.Value == nil {
		return "no duplex", nil
	}
	if err := checkOneOf("duplex", *c.Value.Value, "auto", "full", "half"); err != nil {
		return "", err
	}
	return "duplex " + *c.Value.Value, nil
}

// MtuCommand is `mtu <bytes>` or `ip mtu <bytes>`, or the `no` form if Value is null.
type MtuCommand struct {
	// Type is "mtu" or "ip mtu".
	Type  string        `json:"type"`
	Value Nullable[int] `json:"value"`
}

func (c MtuCommand) render() (string, error) {
	var lo int
	switch c.Type {
	case "mtu":
		lo = 64
	case "ip mtu":
		lo = 68
	default:
		return "", fmt.Errorf("unknown MTU type %q", c.Type)
	}
	if !c.Value.Set {
		return "", fmt.Errorf("%s: value is required", c.Type)
	}
	if c.Value.Value == nil {
		return "no " + c.Type, nil
	}
	if v := *c.Value.Value; v < lo || v > 9216 {
		return "", fmt.Errorf("%s must be between %d and 9216, got %d", c.Type, lo, v)
	}
	return c.Type + " " + strconv.Itoa(*c.Value.Value), nil
}

// ChannelGroup is the value of a ChannelGroupCommand.
type ChannelGroup struct {
	Group int `json:"group"`
	// Mode is one of "active", "passive", "on", "auto", "desirable".
	Mode string `json:"mode"`
}

// ChannelGroupCommand is `channel-group <group> mode <mode>`, or
// `no channel-group` if Value is null.
type ChannelGroupCommand struct {
	// Type is always "channel-group".
	Type  string                 `json:"type"`
	Value Nullable[ChannelGroup] `json:"value"`
}

func (c ChannelGroupCommand) render() (string, error) {
	if !c.Value.Set {
		return "", errors.New("channel-group: value is required")
	}
	if c.Value.Value == nil {
		return "no channel-group", nil
	}
	v := *c.Value.Value
	if v.Group <= 0 {
		return "", fmt.Errorf("group must be positive, got %d", v.Group)
	}
	if err := checkOneOf("mode", v.Mode, "active", "passive", "on", "auto", "desirable"); err != nil {
		return "", err
	}
	return fmt.Sprintf("channel-group %d mode %s", v.Group, v.Mode), nil
}

// IPAccessGroupCommand is `[no] ip access-group <acl> {in | out}`.
type IPAccessGroupCommand struct {
	// Type is always "ip access-group".
	Type      string `json:"type"`
	ACL       string `json:"acl"`
	Direction string `json:"direction"`
	Remove    bool   `json:"remove,omitempty"`
}

func (c IPAccessGroupCommand) render() (string, error) {
	if err := checkName("acl", c.ACL); err != nil {
		return "", err
	}
	if err := checkOneOf("direction", c.Direction, "in", "out"); err != nil {
		return "", err
	}
	return negate(c.Remove, "ip access-group "+c.ACL+" "+c.Direction), nil
}

// ServicePolicyOutputCommand is `[no] service-policy output <policy>`.
type ServicePolicyOutputCommand struct {
	// Type is always "service-policy output".
	Type   string `json:"type"`
	Policy string `json:"policy"`
	Remove bool   `json:"remove,omitempty"`
}

func (c ServicePolicyOutputCommand) render() (string, error) {
	if err := checkName("policy", c.Policy); err != nil {
		return "", err
	}
	return negate(c.Remove, "service-policy output "+c.Policy), nil
}

// TrunkEncapsulationCommand is `switchport trunk encapsulation <mode>`, or
// the `no` form if Value is null.
type TrunkEncapsulationCommand struct {
	// Type is always "switchport trunk encapsulation".
	Type string `json:"type"`
	// Value is one of "dot1q", "isl", "negotiate".
	Value Nullable[string] `json:"value"`
}

func (c TrunkEncapsulationCommand) render() (string, error) {
	if !c.Value.Set {
		return "", fmt.Errorf("%s: value is required", c.Type)
	}
	if c.Value.Value == nil {
		return "no switchport trunk encapsulation", nil
	}
	if err := checkOneOf("value", *c.Value.Value, "dot1q", "isl", "negotiate"); err != nil {
		return "", err
	}
	return "switchport trunk encapsulation " + *c.Value.Value, nil
}

// PowerInlineCommand is `power inline <mode>`, or `no power inline` if Value is null.
type PowerInlineCommand struct {
	// Type is always "power inline".
	Type string `json:"type"`
	// Value is one of "auto", "never", "static".
	Value Nullable[string] `json:"value"`
}

func (c PowerInlineCommand) render() (string, error) {
	if !c.Value.Set {
		return "", fmt.Errorf("%s: value is required", c.Type)
	}
	if c.Value.Value == nil {
		return "no power inline", nil
	}
	if err := checkOneOf("value", *c.Value.Value, "auto", "never", "static"); err != nil {
		return "", err
	}
	return "power inline " + *c.Value.Value, nil
}

// PortSecurityMaximumCommand is `switchport port-security maximum <n>`, or the
// `no` form if Value is null.
type PortSecurityMaximumCommand struct {
	// Type is always "switchport port-security maximum".
	Type  string        `json:"type"`
	Value Nullable[int] `json:"value"`
}

func (c PortSecurityMaximumCommand) render() (string, error) {
	if !c.Value.Set {
		return "", fmt.Errorf("%s: value is required", c.Type)
	}
	if c.Value.Value == nil {
		return "no switchport port-security maximum", nil
	}
	if v := *c.Value.Value; v < 1 || v > 8192 {
		return "", fmt.Errorf("port-security maximum must be between 1 and 8192, got %d", v)
	}
	return "switchport port-security maximum " + strconv.Itoa(*c.Value.Value), nil
}

// IPOSPFAreaCommand is `[no] ip ospf <process> area <area>`.
type IPOSPFAreaCommand struct {
	// Type is always "ip ospf".
	Type    string `json:"type"`
	Process int    `json:"process"`
	// Area is a number like "0" or a dotted quad like "0.0.0.0".
	Area   string `json:"area"`
	Remove bool   `json:"remove,omitempty"`
}

func (c IPOSPFAreaCommand) render() (string, error) {
	if err := checkRange("process", c.Process, 1, 65535); err != nil {
		return "", err
	}
	if err := checkOSPFArea("area", c.Area); err != nil {
		return "", err
	}
	return negate(c.Remove, fmt.Sprintf("ip ospf %d area %s", c.Process, c.Area)), nil
}

// StandbyVersionCommand is `standby version <1|2>`, or `no standby version`
// if Value is null.
type StandbyVersionCommand struct {
	// Type is always "standby version".
	Type  string        `json:"type"`
	Value Nullable[int] `json:"value"`
}

func (c StandbyVersionCommand) render() (string, error) {
	if !c.Value.Set {
		return "", errors.New("standby version: value is required")
	}
	if c.Value.Value == nil {
		return "no standby version", nil
	}
	if err := checkRange("value", *c.Value.Value, 1, 2); err != nil {
		return "", err
	}
	return "standby version " + strconv.Itoa(*c.Value.Value), nil
}

// StandbyCommand is an HSRP group setting: `[no] standby <group> ip <vip>`,
// `[no] standby <group> priority <n>`, or `[no] standby <group> preempt`.
// Exactly one of IP, Priority, and Preempt must be set.
type StandbyCommand struct {
	// Type is always "standby".
	Type     string `json:"type"`
	Group    int    `json:"group"`
	IP       string `json:"ip,omitempty"`
	Priority *int   `json:"priority,omitempty"`
	Preempt  bool   `json:"preempt,omitempty"`
	Remove   bool   `json:"remove,omitempty"`
}

func (c StandbyCommand) render() (string, error) {
	if err := checkRange("group", c.Group, 0, 4095); err != nil {
		return "", err
	}
	prefix := "standby " + strconv.Itoa(c.Group) + " "
	var cmd string
	switch {
	case c.IP != "" && c.Priority == nil && !c.Preempt:
		if err := checkIPv4("ip", c.IP); err != nil {
			return "", err
		}
		cmd = prefix + "ip " + c.IP
	case c.IP == "" && c.Priority != nil && !c.Preempt:
		if err := checkRange("priority", *c.Priority, 0, 255); err != nil {
			return "", err
		}
		cmd = prefix + "priority " + strconv.Itoa(*c.Priority)
	case c.IP == "" && c.Priority == nil && c.Preempt:
		cmd = prefix + "preempt"
	default:
		return "", errors.New(`standby must set exactly one of "ip", "priority", and "preempt"`)
	}
	return negate(c.Remove, cmd), nil
}

// IPNatCommand is `[no] ip nat {inside | outside}`.
type IPNatCommand struct {
	// Type is always "ip nat".
	Type      string `json:"type"`
	Direction string `json:"direction"`
	Remove    bool   `json:"remove,omitempty"`
}

func (c IPNatCommand) render() (string, error) {
	if err := checkOneOf("direction", c.Direction, "inside", "outside"); err != nil {
		return "", err
	}
	return negate(c.Remove, "ip nat "+c.Direction), nil
}
