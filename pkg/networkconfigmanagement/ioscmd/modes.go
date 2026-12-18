// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package ioscmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
)

// SubCommand is a command issued inside a configuration sub-mode, such as an
// `interface` or `router ospf` block.
type SubCommand interface {
	// render returns the CLI line for the command (without indentation).
	render() (string, error)
}

// nestedMode is a SubCommand that enters a nested sub-mode, which must be
// left with a closing line before the next sub-command (e.g.
// `address-family ipv4` and `exit-address-family`).
type nestedMode interface {
	// closing returns the line that leaves the nested mode, or "" if the
	// command did not enter one.
	closing() string
}

// renderMode renders a sub-mode: the header, each sub-command indented by one
// space, and `exit`.
func renderMode(header string, subs []SubCommand) ([]string, error) {
	out := []string{header}
	for i, sub := range subs {
		if sub == nil {
			return nil, fmt.Errorf("%s: command %d: nil command", header, i)
		}
		line, err := sub.render()
		if err != nil {
			return nil, fmt.Errorf("%s: command %d: %w", header, i, err)
		}
		out = append(out, " "+line)
		if n, ok := sub.(nestedMode); ok {
			if c := n.closing(); c != "" {
				out = append(out, " "+c)
			}
		}
	}
	return append(out, "exit"), nil
}

// decodeSubCommands decodes each raw sub-command, using newSub to pick its
// concrete type from its "type" field.
func decodeSubCommands(raws []json.RawMessage, newSub func(typ string) (SubCommand, error)) ([]SubCommand, error) {
	cmds := make([]SubCommand, 0, len(raws))
	for i, raw := range raws {
		d, err := peek(raw)
		if err != nil {
			return nil, fmt.Errorf("command %d: %w", i, err)
		}
		sub, err := newSub(d.Type)
		if err != nil {
			return nil, fmt.Errorf("command %d: %w", i, err)
		}
		if err := decodeStrict(raw, sub); err != nil {
			return nil, fmt.Errorf("command %d: %s: %w", i, d.Type, err)
		}
		cmds = append(cmds, sub)
	}
	return cmds, nil
}

// modeSpec describes a ModeCommand type.
type modeSpec struct {
	// arg is "id" if the header takes a number, "name" if it takes a name,
	// or "" if it takes nothing.
	arg string
	// maxID is the largest allowed ID; IDs start at 1.
	maxID int
	// subs maps each sub-command type to a constructor for it.
	subs map[string]func() SubCommand
}

// modeTypes maps each ModeCommand type to its spec.
var modeTypes = map[string]modeSpec{
	"router ospf": {arg: "id", maxID: 65535, subs: map[string]func() SubCommand{
		"router-id": func() SubCommand { return &RouterIDCommand{} },
	}},
	"router eigrp": {arg: "id", maxID: 65535, subs: map[string]func() SubCommand{
		"network": func() SubCommand { return &EIGRPNetworkCommand{} },
	}},
	"ip sla": {arg: "id", maxID: 2147483647, subs: map[string]func() SubCommand{
		"icmp-echo": func() SubCommand { return &ICMPEchoCommand{} },
	}},
	"ip dhcp pool": {arg: "name", subs: map[string]func() SubCommand{
		"network":        func() SubCommand { return &DHCPNetworkCommand{} },
		"default-router": func() SubCommand { return &DHCPPoolAddrCommand{} },
		"dns-server":     func() SubCommand { return &DHCPPoolAddrCommand{} },
	}},
	"ip access-list extended": {arg: "name", subs: map[string]func() SubCommand{
		"permit": func() SubCommand { return &ACLEntryCommand{} },
		"deny":   func() SubCommand { return &ACLEntryCommand{} },
	}},
	"vrf definition": {arg: "name", subs: map[string]func() SubCommand{
		"address-family ipv4": func() SubCommand { return &AddressFamilyCommand{} },
	}},
	"crypto ikev2 proposal": {arg: "name"},
	"crypto ikev2 profile":  {arg: "name"},
	"archive":               {},
}

// ModeCommand is a global configuration sub-mode such as `router ospf <id>`
// or `ip dhcp pool <name>`, followed by indented sub-commands. If Remove is
// true, it is `no <header>` instead, and must have no sub-commands.
type ModeCommand struct {
	// Type is a key of modeTypes, e.g. "router ospf".
	Type     string       `json:"type"`
	ID       int          `json:"id,omitempty"`
	Name     string       `json:"name,omitempty"`
	Remove   bool         `json:"remove,omitempty"`
	Commands []SubCommand `json:"commands,omitempty"`
}

func (ModeCommand) isConfig() bool { return true }

func (c ModeCommand) header() (string, error) {
	spec, ok := modeTypes[c.Type]
	if !ok {
		return "", fmt.Errorf("unknown mode type %q", c.Type)
	}
	switch spec.arg {
	case "id":
		if c.Name != "" {
			return "", fmt.Errorf("%s takes an id, not a name", c.Type)
		}
		if err := checkRange("id", c.ID, 1, spec.maxID); err != nil {
			return "", err
		}
		return c.Type + " " + strconv.Itoa(c.ID), nil
	case "name":
		if c.ID != 0 {
			return "", fmt.Errorf("%s takes a name, not an id", c.Type)
		}
		if err := checkName("name", c.Name); err != nil {
			return "", err
		}
		return c.Type + " " + c.Name, nil
	default:
		if c.ID != 0 || c.Name != "" {
			return "", fmt.Errorf("%s takes no id or name", c.Type)
		}
		return c.Type, nil
	}
}

func (c ModeCommand) render() ([]string, error) {
	header, err := c.header()
	if err != nil {
		return nil, err
	}
	if c.Remove {
		if len(c.Commands) > 0 {
			return nil, fmt.Errorf("%s: remove cannot have commands", c.Type)
		}
		return []string{"no " + header}, nil
	}
	return renderMode(header, c.Commands)
}

// UnmarshalJSON implements json.Unmarshaler, dispatching each sub-command on
// its "type" field.
func (c *ModeCommand) UnmarshalJSON(data []byte) error {
	var raw struct {
		Type     string            `json:"type"`
		ID       int               `json:"id"`
		Name     string            `json:"name"`
		Remove   bool              `json:"remove"`
		Commands []json.RawMessage `json:"commands"`
	}
	if err := decodeStrict(data, &raw); err != nil {
		return err
	}
	spec, ok := modeTypes[raw.Type]
	if !ok {
		return fmt.Errorf("unknown mode type %q", raw.Type)
	}
	cmds, err := decodeSubCommands(raw.Commands, func(typ string) (SubCommand, error) {
		newSub, ok := spec.subs[typ]
		if !ok {
			return nil, fmt.Errorf("unknown %s command type %q", raw.Type, typ)
		}
		return newSub(), nil
	})
	if err != nil {
		return err
	}
	if len(cmds) == 0 {
		cmds = nil
	}
	*c = ModeCommand{Type: raw.Type, ID: raw.ID, Name: raw.Name, Remove: raw.Remove, Commands: cmds}
	return nil
}

// RouterIDCommand is `router-id <addr>`, or `no router-id` if Value is null.
type RouterIDCommand struct {
	// Type is always "router-id".
	Type  string           `json:"type"`
	Value Nullable[string] `json:"value"`
}

func (c RouterIDCommand) render() (string, error) {
	if !c.Value.Set {
		return "", errors.New("router-id: value is required")
	}
	if c.Value.Value == nil {
		return "no router-id", nil
	}
	if err := checkIPv4("value", *c.Value.Value); err != nil {
		return "", err
	}
	return "router-id " + *c.Value.Value, nil
}

// EIGRPNetworkCommand is `[no] network <addr> [<wildcard>]` in a
// `router eigrp` block.
type EIGRPNetworkCommand struct {
	// Type is always "network".
	Type     string `json:"type"`
	Addr     string `json:"addr"`
	Wildcard string `json:"wildcard,omitempty"`
	Remove   bool   `json:"remove,omitempty"`
}

func (c EIGRPNetworkCommand) render() (string, error) {
	if err := checkIPv4("addr", c.Addr); err != nil {
		return "", err
	}
	cmd := "network " + c.Addr
	if c.Wildcard != "" {
		if err := checkWildcard("wildcard", c.Wildcard); err != nil {
			return "", err
		}
		cmd += " " + c.Wildcard
	}
	return negate(c.Remove, cmd), nil
}

// ICMPEchoCommand is `icmp-echo <dest>` in an `ip sla` block.
type ICMPEchoCommand struct {
	// Type is always "icmp-echo".
	Type string `json:"type"`
	Dest string `json:"dest"`
}

func (c ICMPEchoCommand) render() (string, error) {
	if err := checkIPv4("dest", c.Dest); err != nil {
		return "", err
	}
	return "icmp-echo " + c.Dest, nil
}

// DHCPNetworkCommand is `[no] network <addr> <mask>` in an `ip dhcp pool`
// block.
type DHCPNetworkCommand struct {
	// Type is always "network".
	Type   string `json:"type"`
	Addr   string `json:"addr"`
	Mask   string `json:"mask"`
	Remove bool   `json:"remove,omitempty"`
}

func (c DHCPNetworkCommand) render() (string, error) {
	if err := checkIPv4("addr", c.Addr); err != nil {
		return "", err
	}
	if err := checkIPv4Mask("mask", c.Mask); err != nil {
		return "", err
	}
	return negate(c.Remove, "network "+c.Addr+" "+c.Mask), nil
}

// DHCPPoolAddrCommand is `[no] default-router <addr>` or
// `[no] dns-server <addr>` in an `ip dhcp pool` block.
type DHCPPoolAddrCommand struct {
	// Type is "default-router" or "dns-server".
	Type   string `json:"type"`
	Addr   string `json:"addr"`
	Remove bool   `json:"remove,omitempty"`
}

func (c DHCPPoolAddrCommand) render() (string, error) {
	if err := checkOneOf("type", c.Type, "default-router", "dns-server"); err != nil {
		return "", err
	}
	if err := checkIPv4("addr", c.Addr); err != nil {
		return "", err
	}
	return negate(c.Remove, c.Type+" "+c.Addr), nil
}

// ACLAddress is the source or destination of an ACLEntryCommand: exactly one
// of `any`, `host <addr>`, or `<net> <wildcard>`.
type ACLAddress struct {
	Any      bool   `json:"any,omitempty"`
	Host     string `json:"host,omitempty"`
	Net      string `json:"net,omitempty"`
	Wildcard string `json:"wildcard,omitempty"`
}

func (a ACLAddress) render(field string) (string, error) {
	switch {
	case a.Any && a.Host == "" && a.Net == "" && a.Wildcard == "":
		return "any", nil
	case !a.Any && a.Host != "" && a.Net == "" && a.Wildcard == "":
		if err := checkIPv4(field+" host", a.Host); err != nil {
			return "", err
		}
		return "host " + a.Host, nil
	case !a.Any && a.Host == "" && a.Net != "":
		if err := checkIPv4(field+" net", a.Net); err != nil {
			return "", err
		}
		if err := checkWildcard(field+" wildcard", a.Wildcard); err != nil {
			return "", err
		}
		return a.Net + " " + a.Wildcard, nil
	default:
		return "", fmt.Errorf(`%s must set exactly one of "any", "host", or "net" (with "wildcard")`, field)
	}
}

// ACLEntryCommand is an extended ACL entry:
// `[<seq>] {permit | deny} <protocol> <src> <dst> [eq <port>]`. If Remove is
// true, it is `no <seq>` if Seq is set, or `no <entry>` otherwise.
type ACLEntryCommand struct {
	// Type is "permit" or "deny".
	Type string `json:"type"`
	Seq  int    `json:"seq,omitempty"`
	// Protocol is one of "ip", "tcp", "udp", "icmp".
	Protocol string     `json:"protocol"`
	Src      ACLAddress `json:"src"`
	Dst      ACLAddress `json:"dst"`
	// Eq is a destination port, only for "tcp" and "udp".
	Eq     int  `json:"eq,omitempty"`
	Remove bool `json:"remove,omitempty"`
}

func (c ACLEntryCommand) render() (string, error) {
	if err := checkOneOf("type", c.Type, "permit", "deny"); err != nil {
		return "", err
	}
	var seq string
	if c.Seq != 0 {
		if err := checkRange("seq", c.Seq, 1, 2147483647); err != nil {
			return "", err
		}
		seq = strconv.Itoa(c.Seq) + " "
	}
	if c.Remove && seq != "" {
		return "no " + strconv.Itoa(c.Seq), nil
	}
	if err := checkOneOf("protocol", c.Protocol, "ip", "tcp", "udp", "icmp"); err != nil {
		return "", err
	}
	src, err := c.Src.render("src")
	if err != nil {
		return "", err
	}
	dst, err := c.Dst.render("dst")
	if err != nil {
		return "", err
	}
	cmd := seq + c.Type + " " + c.Protocol + " " + src + " " + dst
	if c.Eq != 0 {
		if c.Protocol != "tcp" && c.Protocol != "udp" {
			return "", fmt.Errorf("eq is only valid for tcp and udp, not %q", c.Protocol)
		}
		if err := checkRange("eq", c.Eq, 1, 65535); err != nil {
			return "", err
		}
		cmd += " eq " + strconv.Itoa(c.Eq)
	}
	return negate(c.Remove, cmd), nil
}

// AddressFamilyCommand is `address-family ipv4` (followed by
// `exit-address-family`) in a `vrf definition` block, or
// `no address-family ipv4` if Remove is true.
type AddressFamilyCommand struct {
	// Type is always "address-family ipv4".
	Type   string `json:"type"`
	Remove bool   `json:"remove,omitempty"`
}

func (c AddressFamilyCommand) render() (string, error) {
	return negate(c.Remove, "address-family ipv4"), nil
}

func (c AddressFamilyCommand) closing() string {
	if c.Remove {
		return ""
	}
	return "exit-address-family"
}
