// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package ioscmd

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// ShowCommand is any show command.
type ShowCommand interface {
	Command
	isShow()
}

// OutputPipe is an output filter, rendered as `| <type> <regex>`.
type OutputPipe struct {
	// Type is one of "section", "include", "exclude", "begin", "count".
	Type string `json:"type"`
	// Section is the regex for "section" pipes.
	Section string `json:"section,omitempty"`
	// Pattern is the regex for all other pipes.
	Pattern string `json:"pattern,omitempty"`
}

func (p OutputPipe) render() (string, error) {
	switch p.Type {
	case "section":
		if p.Pattern != "" {
			return "", errors.New(`section pipe uses "section", not "pattern"`)
		}
		if err := checkText("pipe section", p.Section); err != nil {
			return "", err
		}
		return "section " + p.Section, nil
	case "include", "exclude", "begin", "count":
		if p.Section != "" {
			return "", fmt.Errorf(`%s pipe uses "pattern", not "section"`, p.Type)
		}
		if err := checkText("pipe pattern", p.Pattern); err != nil {
			return "", err
		}
		return p.Type + " " + p.Pattern, nil
	default:
		return "", fmt.Errorf("unknown pipe type %q", p.Type)
	}
}

// ShowBase holds the fields common to all show commands.
type ShowBase struct {
	// Type is the show command, e.g. "show version".
	Type string      `json:"type"`
	Pipe *OutputPipe `json:"pipe,omitempty"`
}

func (ShowBase) isConfig() bool { return false }
func (ShowBase) isShow()        {}

// finish joins parts and appends the pipe (if any).
func (s ShowBase) finish(parts ...string) ([]string, error) {
	cmd := strings.Join(parts, " ")
	if s.Pipe != nil {
		p, err := s.Pipe.render()
		if err != nil {
			return nil, err
		}
		cmd += " | " + p
	}
	return []string{cmd}, nil
}

// ShowRunningConfig is `show running-config [interface <name>]`.
type ShowRunningConfig struct {
	ShowBase
	Interface string `json:"interface,omitempty"`
}

func (s ShowRunningConfig) render() ([]string, error) {
	parts := []string{"show", "running-config"}
	if s.Interface != "" {
		if err := checkInterfaceName("interface", s.Interface); err != nil {
			return nil, err
		}
		parts = append(parts, "interface", s.Interface)
	}
	return s.finish(parts...)
}

// ShowInterfaces is `show interfaces [<name>] [<detail>]`.
type ShowInterfaces struct {
	ShowBase
	Interface string `json:"interface,omitempty"`
	// Detail is one of "status", "description", "switchport", "trunk".
	Detail string `json:"detail,omitempty"`
	// ErrDisabled limits `status` output to err-disabled ports. It requires
	// Detail "status".
	ErrDisabled bool `json:"err_disabled,omitempty"`
}

func (s ShowInterfaces) render() ([]string, error) {
	parts := []string{"show", "interfaces"}
	if s.Interface != "" {
		if err := checkInterfaceName("interface", s.Interface); err != nil {
			return nil, err
		}
		parts = append(parts, s.Interface)
	}
	if s.Detail != "" {
		if err := checkOneOf("detail", s.Detail, "status", "description", "switchport", "trunk"); err != nil {
			return nil, err
		}
		parts = append(parts, s.Detail)
	}
	if s.ErrDisabled {
		if s.Detail != "status" {
			return nil, errors.New(`err_disabled requires detail "status"`)
		}
		parts = append(parts, "err-disabled")
	}
	return s.finish(parts...)
}

// ShowInterfacesCounters is `show interfaces [<name>] counters [<detail>]`.
type ShowInterfacesCounters struct {
	ShowBase
	Interface string `json:"interface,omitempty"`
	// Detail is one of "errors", "etherchannel", "protocol status", "trunk".
	Detail string `json:"detail,omitempty"`
}

func (s ShowInterfacesCounters) render() ([]string, error) {
	parts := []string{"show", "interfaces"}
	if s.Interface != "" {
		if err := checkInterfaceName("interface", s.Interface); err != nil {
			return nil, err
		}
		parts = append(parts, s.Interface)
	}
	parts = append(parts, "counters")
	if s.Detail != "" {
		if err := checkOneOf("detail", s.Detail, "errors", "etherchannel", "protocol status", "trunk"); err != nil {
			return nil, err
		}
		parts = append(parts, s.Detail)
	}
	return s.finish(parts...)
}

// ShowIPInterface is `show ip interface [brief | <name>]`.
type ShowIPInterface struct {
	ShowBase
	Brief     bool   `json:"brief,omitempty"`
	Interface string `json:"interface,omitempty"`
}

func (s ShowIPInterface) render() ([]string, error) {
	parts := []string{"show", "ip", "interface"}
	switch {
	case s.Brief && s.Interface != "":
		return nil, errors.New("brief and interface are mutually exclusive")
	case s.Brief:
		parts = append(parts, "brief")
	case s.Interface != "":
		if err := checkInterfaceName("interface", s.Interface); err != nil {
			return nil, err
		}
		parts = append(parts, s.Interface)
	}
	return s.finish(parts...)
}

// ShowIPRoute is `show ip route [vrf <vrf>] [<prefix>]`.
type ShowIPRoute struct {
	ShowBase
	Vrf    string `json:"vrf,omitempty"`
	Prefix string `json:"prefix,omitempty"`
}

func (s ShowIPRoute) render() ([]string, error) {
	parts := []string{"show", "ip", "route"}
	if s.Vrf != "" {
		if err := checkName("vrf", s.Vrf); err != nil {
			return nil, err
		}
		parts = append(parts, "vrf", s.Vrf)
	}
	if s.Prefix != "" {
		if err := checkIPv4("prefix", s.Prefix); err != nil {
			return nil, err
		}
		parts = append(parts, s.Prefix)
	}
	return s.finish(parts...)
}

// ShowIPArp is `show ip arp [vrf <vrf>] [<addr> | <interface>]`.
type ShowIPArp struct {
	ShowBase
	Vrf       string `json:"vrf,omitempty"`
	Addr      string `json:"addr,omitempty"`
	Interface string `json:"interface,omitempty"`
}

func (s ShowIPArp) render() ([]string, error) {
	parts := []string{"show", "ip", "arp"}
	if s.Vrf != "" {
		if err := checkName("vrf", s.Vrf); err != nil {
			return nil, err
		}
		parts = append(parts, "vrf", s.Vrf)
	}
	switch {
	case s.Addr != "" && s.Interface != "":
		return nil, errors.New("addr and interface are mutually exclusive")
	case s.Addr != "":
		if err := checkIPv4("addr", s.Addr); err != nil {
			return nil, err
		}
		parts = append(parts, s.Addr)
	case s.Interface != "":
		if err := checkInterfaceName("interface", s.Interface); err != nil {
			return nil, err
		}
		parts = append(parts, s.Interface)
	}
	return s.finish(parts...)
}

// ShowVlan is `show vlan [brief | id <vlan>]`.
type ShowVlan struct {
	ShowBase
	Brief bool `json:"brief,omitempty"`
	ID    int  `json:"id,omitempty"`
}

func (s ShowVlan) render() ([]string, error) {
	parts := []string{"show", "vlan"}
	switch {
	case s.Brief && s.ID != 0:
		return nil, errors.New("brief and id are mutually exclusive")
	case s.Brief:
		parts = append(parts, "brief")
	case s.ID != 0:
		if err := checkVlan("id", s.ID); err != nil {
			return nil, err
		}
		parts = append(parts, "id", strconv.Itoa(s.ID))
	}
	return s.finish(parts...)
}

// ShowNeighbors is `show cdp neighbors [detail]` or `show lldp neighbors [detail]`.
type ShowNeighbors struct {
	ShowBase
	Detail bool `json:"detail,omitempty"`
}

func (s ShowNeighbors) render() ([]string, error) {
	if err := checkOneOf("type", s.Type, "show cdp neighbors", "show lldp neighbors"); err != nil {
		return nil, err
	}
	parts := []string{s.Type}
	if s.Detail {
		parts = append(parts, "detail")
	}
	return s.finish(parts...)
}

// ShowMacAddressTable is `show mac address-table [interface <name> | vlan <id>]`.
type ShowMacAddressTable struct {
	ShowBase
	Interface string `json:"interface,omitempty"`
	Vlan      int    `json:"vlan,omitempty"`
}

func (s ShowMacAddressTable) render() ([]string, error) {
	parts := []string{"show", "mac", "address-table"}
	switch {
	case s.Interface != "" && s.Vlan != 0:
		return nil, errors.New("interface and vlan are mutually exclusive")
	case s.Interface != "":
		if err := checkInterfaceName("interface", s.Interface); err != nil {
			return nil, err
		}
		parts = append(parts, "interface", s.Interface)
	case s.Vlan != 0:
		if err := checkVlan("vlan", s.Vlan); err != nil {
			return nil, err
		}
		parts = append(parts, "vlan", strconv.Itoa(s.Vlan))
	}
	return s.finish(parts...)
}

// simpleShows is the set of ShowSimple types.
var simpleShows = []string{
	"show startup-config", "show version", "show inventory", "show logging", "show users", "show boot",
	"show dhcp lease", "show vrf", "show vtp status", "show power inline", "show errdisable recovery",
	"show ip dhcp snooping", "show ip arp inspection statistics", "show lacp neighbor", "show hosts",
	"show ip ssh", "show processes cpu sorted", "show memory statistics",
	"show platform software status control-processor brief", "show environment all",
	"show redundancy states", "show install summary", "show license summary",
}

// ShowSimple is a show command that takes no arguments, e.g. `show version`.
type ShowSimple struct {
	ShowBase
}

func (s ShowSimple) render() ([]string, error) {
	if err := checkOneOf("type", s.Type, simpleShows...); err != nil {
		return nil, err
	}
	return s.finish(s.Type)
}

// ShowClock is `show clock [detail]`.
type ShowClock struct {
	ShowBase
	Detail bool `json:"detail,omitempty"`
}

func (s ShowClock) render() ([]string, error) {
	parts := []string{"show", "clock"}
	if s.Detail {
		parts = append(parts, "detail")
	}
	return s.finish(parts...)
}

// ShowAccessLists is `show access-lists [<name>]`.
type ShowAccessLists struct {
	ShowBase
	Name string `json:"name,omitempty"`
}

func (s ShowAccessLists) render() ([]string, error) {
	parts := []string{"show", "access-lists"}
	if s.Name != "" {
		if err := checkName("name", s.Name); err != nil {
			return nil, err
		}
		parts = append(parts, s.Name)
	}
	return s.finish(parts...)
}

// ShowSpanningTree is `show spanning-tree [vlan <id> | interface <name> detail | inconsistentports]`.
type ShowSpanningTree struct {
	ShowBase
	Vlan              int    `json:"vlan,omitempty"`
	Interface         string `json:"interface,omitempty"`
	InconsistentPorts bool   `json:"inconsistentports,omitempty"`
}

func (s ShowSpanningTree) render() ([]string, error) {
	parts := []string{"show", "spanning-tree"}
	n := 0
	if s.Vlan != 0 {
		n++
	}
	if s.Interface != "" {
		n++
	}
	if s.InconsistentPorts {
		n++
	}
	if n > 1 {
		return nil, errors.New("vlan, interface and inconsistentports are mutually exclusive")
	}
	switch {
	case s.Vlan != 0:
		if err := checkVlan("vlan", s.Vlan); err != nil {
			return nil, err
		}
		parts = append(parts, "vlan", strconv.Itoa(s.Vlan))
	case s.Interface != "":
		if err := checkInterfaceName("interface", s.Interface); err != nil {
			return nil, err
		}
		parts = append(parts, "interface", s.Interface, "detail")
	case s.InconsistentPorts:
		parts = append(parts, "inconsistentports")
	}
	return s.finish(parts...)
}

// interfaceShows maps each ShowForInterface type to the keyword, if any,
// that follows the interface name.
var interfaceShows = map[string]string{
	"show policy-map interface":              "",
	"show port-security interface":           "",
	"show access-session interface":          "details",
	"show authentication sessions interface": "details",
}

// ShowForInterface is a show command about one interface, such as
// `show policy-map interface <name>` or
// `show access-session interface <name> details`.
type ShowForInterface struct {
	ShowBase
	Interface string `json:"interface"`
}

func (s ShowForInterface) render() ([]string, error) {
	suffix, ok := interfaceShows[s.Type]
	if !ok {
		return nil, fmt.Errorf("unknown interface show type %q", s.Type)
	}
	if err := checkInterfaceName("interface", s.Interface); err != nil {
		return nil, err
	}
	parts := []string{s.Type, s.Interface}
	if suffix != "" {
		parts = append(parts, suffix)
	}
	return s.finish(parts...)
}

// detailShow lists the details a ShowDetail type accepts, and whether one is
// required.
type detailShow struct {
	details  []string
	required bool
}

// detailShows maps each ShowDetail type to the details it accepts.
var detailShows = map[string]detailShow{
	"show etherchannel": {details: []string{"summary", "load-balance"}},
	"show ip nat":       {details: []string{"translations", "statistics"}, required: true},
	"show ntp":          {details: []string{"status", "associations"}, required: true},
	"show snmp":         {details: []string{"user", "group"}},
	"show ipv6":         {details: []string{"interface brief", "route", "neighbors"}, required: true},
	"show crypto":       {details: []string{"ikev2 sa", "ipsec sa"}, required: true},
	"show switch":       {details: []string{"stack-ports"}},
}

// ShowDetail is a show command followed by one keyword from a fixed set, such
// as `show etherchannel [summary | load-balance]` or
// `show ntp {status | associations}`.
type ShowDetail struct {
	ShowBase
	Detail string `json:"detail,omitempty"`
}

func (s ShowDetail) render() ([]string, error) {
	spec, ok := detailShows[s.Type]
	if !ok {
		return nil, fmt.Errorf("unknown detail show type %q", s.Type)
	}
	parts := []string{s.Type}
	if s.Detail == "" {
		if spec.required {
			return nil, fmt.Errorf("%s: detail is required", s.Type)
		}
	} else {
		if err := checkOneOf("detail", s.Detail, spec.details...); err != nil {
			return nil, err
		}
		parts = append(parts, s.Detail)
	}
	return s.finish(parts...)
}

// ShowMonitorSession is `show monitor session <id>`.
type ShowMonitorSession struct {
	ShowBase
	ID int `json:"id"`
}

func (s ShowMonitorSession) render() ([]string, error) {
	if err := checkMonitorSession("id", s.ID); err != nil {
		return nil, err
	}
	return s.finish("show", "monitor", "session", strconv.Itoa(s.ID))
}
