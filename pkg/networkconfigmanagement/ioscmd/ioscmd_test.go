// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package ioscmd

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGenerateExample(t *testing.T) {
	doc := `[
		{"type": "show running-config", "pipe": {"type": "section", "section": "system"}},
		{"type": "hostname", "hostname": "mydevice"},
		{
			"type": "interface",
			"name": "GigabitEthernet1/0/1",
			"default_first": true,
			"commands": [
				{"type": "shutdown", "value": true},
				{"type": "description", "value": "Some description"},
				{"type": "switchport", "value": false},
				{"type": "ip address", "addr": "192.0.2.1", "mask": "255.255.255.252"},
				{"type": "shutdown", "value": false}
			]
		}
	]`
	lines, err := Generate([]byte(doc))
	require.NoError(t, err)
	assert.Equal(t, []string{
		"show running-config | section system",
		"configure terminal",
		"hostname mydevice",
		"default interface GigabitEthernet1/0/1",
		"interface GigabitEthernet1/0/1",
		" shutdown",
		" description Some description",
		" no switchport",
		" ip address 192.0.2.1 255.255.255.252",
		" no shutdown",
		"exit",
		"end",
	}, lines)
}

func TestModeSwitching(t *testing.T) {
	doc := `[
		{"type": "hostname", "hostname": "a"},
		{"type": "show version"},
		{"type": "show clock"},
		{"type": "hostname", "hostname": "b"},
		{"type": "interface", "name": "Loopback0", "commands": []}
	]`
	lines, err := Generate([]byte(doc))
	require.NoError(t, err)
	assert.Equal(t, []string{
		"configure terminal",
		"hostname a",
		"end",
		"show version",
		"show clock",
		"configure terminal",
		"hostname b",
		"interface Loopback0",
		"exit",
		"end",
	}, lines)
}

func TestGlobalToggleAndCopy(t *testing.T) {
	doc := `[
		{"type": "cdp run", "value": false},
		{"type": "lldp run", "value": true},
		{"type": "copy running-config startup-config"},
		{"type": "show startup-config"}
	]`
	lines, err := Generate([]byte(doc))
	require.NoError(t, err)
	assert.Equal(t, []string{
		"configure terminal",
		"no cdp run",
		"lldp run",
		"end",
		"copy running-config startup-config",
		"",
		"show startup-config",
	}, lines)
}

func TestExecCommands(t *testing.T) {
	for _, tc := range []struct {
		json     string
		expected string
	}{
		{`{"type":"show startup-config"}`, "show startup-config"},
		{`{"type":"show running-config","interface":"Gi1/0/1"}`, "show running-config interface Gi1/0/1"},
		{`{"type":"show interfaces"}`, "show interfaces"},
		{`{"type":"show interfaces","interface":"Gi1/0/1","detail":"switchport"}`, "show interfaces Gi1/0/1 switchport"},
		{`{"type":"show interfaces counters"}`, "show interfaces counters"},
		{`{"type":"show interfaces counters","interface":"Gi1/0/1","detail":"protocol status"}`, "show interfaces Gi1/0/1 counters protocol status"},
		{`{"type":"show ip arp"}`, "show ip arp"},
		{`{"type":"show ip arp","vrf":"MGMT","addr":"10.0.0.1"}`, "show ip arp vrf MGMT 10.0.0.1"},
		{`{"type":"show ip arp","interface":"Vlan10"}`, "show ip arp Vlan10"},
		{`{"type":"show dhcp lease"}`, "show dhcp lease"},
		{`{"type":"ping","dest":"192.0.2.1"}`, "ping 192.0.2.1"},
		{`{"type":"traceroute","dest":"192.0.2.1"}`, "traceroute 192.0.2.1"},
		{`{"type":"show interfaces","detail":"status","pipe":{"type":"include","pattern":"connected"}}`, "show interfaces status | include connected"},
		{`{"type":"show ip interface","brief":true,"pipe":{"type":"exclude","pattern":"unassigned"}}`, "show ip interface brief | exclude unassigned"},
		{`{"type":"show ip interface","interface":"Vlan10"}`, "show ip interface Vlan10"},
		{`{"type":"show ip route","vrf":"MGMT","prefix":"10.0.0.0"}`, "show ip route vrf MGMT 10.0.0.0"},
		{`{"type":"show vlan","brief":true}`, "show vlan brief"},
		{`{"type":"show vlan","id":20}`, "show vlan id 20"},
		{`{"type":"show cdp neighbors","detail":true}`, "show cdp neighbors detail"},
		{`{"type":"show lldp neighbors","pipe":{"type":"count","pattern":"Gi"}}`, "show lldp neighbors | count Gi"},
		{`{"type":"show mac address-table","vlan":10}`, "show mac address-table vlan 10"},
		{`{"type":"show mac address-table","interface":"Gi1/0/2","pipe":{"type":"begin","pattern":"Vlan"}}`, "show mac address-table interface Gi1/0/2 | begin Vlan"},
		{`{"type":"show inventory"}`, "show inventory"},
		{`{"type":"show interfaces","interface":"Port-channel1"}`, "show interfaces Port-channel1"},
		{`{"type":"show interfaces","interface":"TenGigabitEthernet1/1/1.100"}`, "show interfaces TenGigabitEthernet1/1/1.100"},
		{`{"type":"show running-config","interface":"Serial0/0/0:0"}`, "show running-config interface Serial0/0/0:0"},
		{`{"type":"show ip route","vrf":"Mgmt-intf"}`, "show ip route vrf Mgmt-intf"},
		{`{"type":"show interfaces","pipe":{"type":"include","pattern":"^Gi[0-9/]+ .*[Uu]p$"}}`, "show interfaces | include ^Gi[0-9/]+ .*[Uu]p$"},
	} {
		t.Run(tc.expected, func(t *testing.T) {
			lines, err := Generate([]byte("[" + tc.json + "]"))
			require.NoError(t, err)
			assert.Equal(t, []string{tc.expected}, lines)
		})
	}
}

func TestInterfaceSubCommands(t *testing.T) {
	for _, tc := range []struct {
		json     string
		expected string
	}{
		{`{"type":"description","value":null}`, "no description"},
		{`{"type":"ip address","addr":"10.0.0.1","mask":"255.255.255.0","secondary":true}`, "ip address 10.0.0.1 255.255.255.0 secondary"},
		{`{"type":"ip address dhcp"}`, "ip address dhcp"},
		{`{"type":"no ip address"}`, "no ip address"},
		{`{"type":"ipv6 address","prefix":"2001:db8::1/64"}`, "ipv6 address 2001:db8::1/64"},
		{`{"type":"ipv6 address","prefix":"2001:db8::/64","modifier":"eui-64"}`, "ipv6 address 2001:db8::/64 eui-64"},
		{`{"type":"ipv6 address","prefix":"fe80::1","modifier":"link-local","remove":true}`, "no ipv6 address fe80::1 link-local"},
		{`{"type":"ipv6 address","prefix":"2001:DB8:0:0::1/64"}`, "ipv6 address 2001:db8::1/64"},
		{`{"type":"ipv6 address","prefix":"FE80:0::1","modifier":"link-local"}`, "ipv6 address fe80::1 link-local"},
		{`{"type":"ip helper-address","addr":"192.0.2.10"}`, "ip helper-address 192.0.2.10"},
		{`{"type":"ip helper-address","addr":"192.0.2.10","remove":true}`, "no ip helper-address 192.0.2.10"},
		{`{"type":"vrf forwarding","value":"MGMT"}`, "vrf forwarding MGMT"},
		{`{"type":"vrf forwarding","value":null}`, "no vrf forwarding"},
		{`{"type":"switchport mode","mode":"trunk"}`, "switchport mode trunk"},
		{`{"type":"switchport mode","mode":"dynamic desirable"}`, "switchport mode dynamic desirable"},
		{`{"type":"switchport access vlan","value":10}`, "switchport access vlan 10"},
		{`{"type":"switchport access vlan","value":null}`, "no switchport access vlan"},
		{`{"type":"switchport voice vlan","value":100}`, "switchport voice vlan 100"},
		{`{"type":"switchport trunk native vlan","value":99}`, "switchport trunk native vlan 99"},
		{`{"type":"switchport trunk allowed vlan","vlans":"10,20,30-40"}`, "switchport trunk allowed vlan 10,20,30-40"},
		{`{"type":"switchport trunk allowed vlan","action":"add","vlans":"50"}`, "switchport trunk allowed vlan add 50"},
		{`{"type":"switchport trunk allowed vlan","vlans":"none"}`, "switchport trunk allowed vlan none"},
		{`{"type":"speed","value":"1000"}`, "speed 1000"},
		{`{"type":"speed","value":null}`, "no speed"},
		{`{"type":"duplex","value":"full"}`, "duplex full"},
		{`{"type":"mtu","value":9000}`, "mtu 9000"},
		{`{"type":"ip mtu","value":null}`, "no ip mtu"},
		{`{"type":"channel-group","value":{"group":1,"mode":"active"}}`, "channel-group 1 mode active"},
		{`{"type":"channel-group","value":null}`, "no channel-group"},
		{`{"type":"ip access-group","acl":"BLOCK-IN","direction":"in"}`, "ip access-group BLOCK-IN in"},
		{`{"type":"ip access-group","acl":"101","direction":"out"}`, "ip access-group 101 out"},
		{`{"type":"description","value":"Uplink to core-sw1 (port 48) #2, see TICKET-123"}`, "description Uplink to core-sw1 (port 48) #2, see TICKET-123"},
		{`{"type":"spanning-tree portfast","value":true}`, "spanning-tree portfast"},
		{`{"type":"spanning-tree bpduguard enable","value":false}`, "no spanning-tree bpduguard enable"},
		{`{"type":"negotiation auto","value":true}`, "negotiation auto"},
		{`{"type":"ip proxy-arp","value":false}`, "no ip proxy-arp"},
		{`{"type":"ip mtu","value":1500}`, "ip mtu 1500"},
		{`{"type":"service-policy output","policy":"SHAPE-10M"}`, "service-policy output SHAPE-10M"},
		{`{"type":"service-policy output","policy":"SHAPE-10M","remove":true}`, "no service-policy output SHAPE-10M"},
		{`{"type":"switchport trunk encapsulation","value":"dot1q"}`, "switchport trunk encapsulation dot1q"},
		{`{"type":"switchport trunk encapsulation","value":null}`, "no switchport trunk encapsulation"},
		{`{"type":"spanning-tree portfast edge","value":true}`, "spanning-tree portfast edge"},
		{`{"type":"spanning-tree portfast edge","value":false}`, "no spanning-tree portfast edge"},
		{`{"type":"power inline","value":"auto"}`, "power inline auto"},
		{`{"type":"power inline","value":null}`, "no power inline"},
		{`{"type":"switchport port-security","value":true}`, "switchport port-security"},
		{`{"type":"switchport port-security maximum","value":3}`, "switchport port-security maximum 3"},
		{`{"type":"switchport port-security maximum","value":null}`, "no switchport port-security maximum"},
		{`{"type":"ip dhcp snooping trust","value":true}`, "ip dhcp snooping trust"},
		{`{"type":"ip arp inspection trust","value":false}`, "no ip arp inspection trust"},
	} {
		t.Run(tc.expected, func(t *testing.T) {
			doc := `[{"type":"interface","name":"Gi1/0/1","commands":[` + tc.json + `]}]`
			lines, err := Generate([]byte(doc))
			require.NoError(t, err)
			assert.Equal(t, []string{"configure terminal", "interface Gi1/0/1", " " + tc.expected, "exit", "end"}, lines)
		})
	}
}

func TestInvalidDocuments(t *testing.T) {
	iface := func(sub string) string {
		return `[{"type":"interface","name":"Gi1/0/1","commands":[` + sub + `]}]`
	}
	for _, tc := range []struct {
		name      string
		json      string
		expectErr string
	}{
		{"not_array", `{"type":"hostname","hostname":"x"}`, "cannot unmarshal object"},
		{"null", `null`, "must be a JSON array"},
		{"missing_type", `[{"hostname":"x"}]`, `missing "type"`},
		{"unknown_type", `[{"type":"reload"}]`, `unknown command type "reload"`},
		{"unknown_show", `[{"type":"show tech-support"}]`, `unknown command type "show tech-support"`},
		{"old_show_format", `[{"type":"show","target":"version"}]`, `unknown command type "show"`},
		{"unknown_field", `[{"type":"hostname","hostname":"x","extra":1}]`, `unknown field "extra"`},
		{"field_for_other_show", `[{"type":"show version","detail":true}]`, `unknown field "detail"`},
		{"empty_hostname", `[{"type":"hostname","hostname":""}]`, "hostname is required"},
		{"hostname_injection", `[{"type":"hostname","hostname":"x\nreload"}]`, "must be a hostname"},
		{"hostname_pipe", `[{"type":"hostname","hostname":"x|y"}]`, "must be a hostname"},
		{"hostname_leading_digit", `[{"type":"hostname","hostname":"1x"}]`, "must be a hostname"},
		{"description_injection", iface(`{"type":"description","value":"x\nreload"}`), "printable ASCII"},
		{"description_pipe", iface(`{"type":"description","value":"x | redirect flash:y"}`), "printable ASCII"},
		{"description_non_ascii", iface(`{"type":"description","value":"x` + "\u2028" + `reload"}`), "printable ASCII"},
		{"description_help", iface(`{"type":"description","value":"why?"}`), "printable ASCII"},
		{"pipe_injection", `[{"type":"show version","pipe":{"type":"include","pattern":"x\nreload"}}]`, "printable ASCII"},
		{"pipe_chain", `[{"type":"show version","pipe":{"type":"include","pattern":"x | tee flash:y"}}]`, "printable ASCII"},
		{"pipe_alternation", `[{"type":"show version","pipe":{"type":"include","pattern":"up|down"}}]`, "printable ASCII"},
		{"pipe_help", `[{"type":"show version","pipe":{"type":"section","section":"x?"}}]`, "printable ASCII"},
		{"show_interface_injection", `[{"type":"show interfaces","interface":"Gi1/0/1|python$IFS-c$IFS'print(\"gotcha\")'","detail":"status"}]`, "interface name"},
		{"show_config_interface_semicolon", `[{"type":"show running-config","interface":"Gi1;reload"}]`, "interface name"},
		{"show_ip_interface_dollar", `[{"type":"show ip interface","interface":"Gi1$IFS"}]`, "interface name"},
		{"show_mac_interface_quote", `[{"type":"show mac address-table","interface":"Gi1'x"}]`, "interface name"},
		{"show_interface_non_ascii", `[{"type":"show interfaces","interface":"Gi1 x"}]`, "interface name"},
		{"show_vrf_pipe", `[{"type":"show ip route","vrf":"A|B"}]`, "must be a name"},
		{"interface_name_space", `[{"type":"interface","name":"Gi 1/0/1","commands":[]}]`, "interface name"},
		{"interface_name_pipe", `[{"type":"interface","name":"Gi1/0/1|x","commands":[]}]`, "interface name"},
		{"interface_name_no_number", `[{"type":"interface","name":"Gi","commands":[]}]`, "interface name"},
		{"vrf_forwarding_dollar", iface(`{"type":"vrf forwarding","value":"A$B"}`), "must be a name"},
		{"acl_semicolon", iface(`{"type":"ip access-group","acl":"A;B","direction":"in"}`), "must be a name"},
		{"acl_quote", iface(`{"type":"ip access-group","acl":"A'B","direction":"in"}`), "must be a name"},
		{"missing_commands", `[{"type":"interface","name":"Gi1/0/1"}]`, `"commands" is required`},
		{"unknown_pipe", `[{"type":"show version","pipe":{"type":"grep","pattern":"x"}}]`, `unknown pipe type "grep"`},
		{"section_pipe_pattern", `[{"type":"show version","pipe":{"type":"section","pattern":"x"}}]`, `uses "section"`},
		{"startup_interface", `[{"type":"show startup-config","interface":"Gi1"}]`, `unknown field "interface"`},
		{"interfaces_detail_counters", `[{"type":"show interfaces","detail":"counters"}]`, "detail must be one of"},
		{"bad_counters_detail", `[{"type":"show interfaces counters","detail":"status"}]`, "detail must be one of"},
		{"arp_addr_and_interface", `[{"type":"show ip arp","addr":"10.0.0.1","interface":"Gi1"}]`, "mutually exclusive"},
		{"ping_hostname", `[{"type":"ping","dest":"example.com"}]`, "IPv4 address"},
		{"traceroute_injection", `[{"type":"traceroute","dest":"10.0.0.1\nreload"}]`, "IPv4 address"},
		{"global_toggle_missing_value", `[{"type":"cdp run"}]`, "value is required"},
		{"brief_and_interface", `[{"type":"show ip interface","brief":true,"interface":"Gi1"}]`, "mutually exclusive"},
		{"bad_vlan_id", `[{"type":"show vlan","id":5000}]`, "between 1 and 4094"},
		{"unknown_subcommand", iface(`{"type":"bogus"}`), `unknown interface command type "bogus"`},
		{"toggle_missing_value", iface(`{"type":"shutdown"}`), "value is required"},
		{"toggle_null_value", iface(`{"type":"shutdown","value":null}`), "value is required"},
		{"nullable_missing", iface(`{"type":"description"}`), "value is required"},
		{"bad_ip", iface(`{"type":"ip address","addr":"300.0.0.1","mask":"255.255.255.0"}`), "IPv4 address"},
		{"ipv6_as_ip", iface(`{"type":"ip address","addr":"2001:db8::1","mask":"255.255.255.0"}`), "IPv4 address"},
		{"bad_mask", iface(`{"type":"ip address","addr":"10.0.0.1","mask":"255.0.255.0"}`), "contiguous"},
		{"ipv6_no_length", iface(`{"type":"ipv6 address","prefix":"2001:db8::1"}`), "CIDR"},
		{"link_local_not_fe80", iface(`{"type":"ipv6 address","prefix":"2001:db8::1","modifier":"link-local"}`), "link-local"},
		{"link_local_zone_injection", iface(`{"type":"ipv6 address","prefix":"fe80::1%x\nreload","modifier":"link-local"}`), "link-local"},
		{"link_local_zone", iface(`{"type":"ipv6 address","prefix":"fe80::1%Gi1","modifier":"link-local"}`), "link-local"},
		{"ipv6_prefix_zone", iface(`{"type":"ipv6 address","prefix":"fe80::1%x\nreload/64"}`), "CIDR"},
		{"bad_switchport_mode", iface(`{"type":"switchport mode","mode":"routed"}`), "mode must be one of"},
		{"bad_access_vlan", iface(`{"type":"switchport access vlan","value":0}`), "between 1 and 4094"},
		{"bad_vlan_list", iface(`{"type":"switchport trunk allowed vlan","vlans":"10;20"}`), "VLAN list"},
		{"add_all", iface(`{"type":"switchport trunk allowed vlan","action":"add","vlans":"all"}`), `only valid with the "set" action`},
		{"bad_speed", iface(`{"type":"speed","value":"fast"}`), "speed must be one of"},
		{"speed_number", iface(`{"type":"speed","value":1000}`), "cannot unmarshal number"},
		{"bad_mtu", iface(`{"type":"mtu","value":-1}`), "between 64 and 9216"},
		{"ip_mtu_too_small", iface(`{"type":"ip mtu","value":64}`), "between 68 and 9216"},
		{"mtu_too_large", iface(`{"type":"mtu","value":9217}`), "between 64 and 9216"},
		{"service_policy_pipe", iface(`{"type":"service-policy output","policy":"A|B"}`), "must be a name"},
		{"channel_group_extra_field", iface(`{"type":"channel-group","value":{"group":1,"mode":"on","x":1}}`), `unknown field "x"`},
		{"bad_direction", iface(`{"type":"ip access-group","acl":"A","direction":"both"}`), "direction must be one of"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Generate([]byte(tc.json))
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.expectErr)
		})
	}
}

func TestRoundTrip(t *testing.T) {
	doc := `[
		{"type":"show interfaces","interface":"Gi1/0/1","pipe":{"type":"include","pattern":"rate"}},
		{"type":"interface","name":"Gi1/0/1","default_first":true,"commands":[
			{"type":"description","value":null},
			{"type":"channel-group","value":{"group":2,"mode":"passive"}},
			{"type":"shutdown","value":false}
		]}
	]`
	block, err := Parse([]byte(doc))
	require.NoError(t, err)
	encoded, err := json.Marshal(block)
	require.NoError(t, err)
	assert.JSONEq(t, doc, string(encoded))

	block2, err := Parse(encoded)
	require.NoError(t, err)
	assert.Equal(t, block, block2)
}

func TestRenderConstructed(t *testing.T) {
	enabled := true
	block := CommandBlock{
		&InterfaceCommand{
			Name: "Vlan10",
			Commands: []InterfaceSubCommand{
				&DescriptionCommand{Value: Some("users")},
				&VlanSettingCommand{Type: "switchport access vlan", Value: Null[int]()},
				&ToggleCommand{Type: "shutdown", Value: &enabled},
			},
		},
		&HostnameCommand{
			Hostname: "device1",
		},
	}
	lines, err := block.Render()
	require.NoError(t, err)
	assert.Equal(t, []string{
		"configure terminal",
		"interface Vlan10",
		" description users",
		" no switchport access vlan",
		" shutdown",
		"exit",
		"hostname device1",
		"end",
	}, lines)
}

func TestShowCommands(t *testing.T) {
	for _, tc := range []struct {
		json     string
		expected string
	}{
		{`{"type":"show interfaces","detail":"status","err_disabled":true}`, "show interfaces status err-disabled"},
		{`{"type":"show access-lists"}`, "show access-lists"},
		{`{"type":"show access-lists","name":"BLOCK-IN"}`, "show access-lists BLOCK-IN"},
		{`{"type":"show policy-map interface","interface":"Gi1/0/1"}`, "show policy-map interface Gi1/0/1"},
		{`{"type":"show vrf"}`, "show vrf"},
		{`{"type":"show vtp status"}`, "show vtp status"},
		{`{"type":"show power inline"}`, "show power inline"},
		{`{"type":"show spanning-tree"}`, "show spanning-tree"},
		{`{"type":"show spanning-tree","vlan":10}`, "show spanning-tree vlan 10"},
		{`{"type":"show spanning-tree","interface":"Gi1/0/1"}`, "show spanning-tree interface Gi1/0/1 detail"},
		{`{"type":"show spanning-tree","inconsistentports":true}`, "show spanning-tree inconsistentports"},
		{`{"type":"show errdisable recovery"}`, "show errdisable recovery"},
		{`{"type":"show port-security interface","interface":"Gi1/0/1"}`, "show port-security interface Gi1/0/1"},
		{`{"type":"show ip dhcp snooping"}`, "show ip dhcp snooping"},
		{`{"type":"show ip arp inspection statistics"}`, "show ip arp inspection statistics"},
		{`{"type":"show access-session interface","interface":"Gi1/0/1"}`, "show access-session interface Gi1/0/1 details"},
		{`{"type":"show etherchannel"}`, "show etherchannel"},
		{`{"type":"show etherchannel","detail":"load-balance"}`, "show etherchannel load-balance"},
		{`{"type":"show lacp neighbor","pipe":{"type":"include","pattern":"Gi1"}}`, "show lacp neighbor | include Gi1"},
		{`{"type":"show clock"}`, "show clock"},
		{`{"type":"show clock","detail":true}`, "show clock detail"},
		{`{"type":"show ip nat","detail":"translations"}`, "show ip nat translations"},
		{`{"type":"show hosts"}`, "show hosts"},
		{`{"type":"show ip ssh"}`, "show ip ssh"},
		{`{"type":"show ntp","detail":"associations"}`, "show ntp associations"},
		{`{"type":"show snmp"}`, "show snmp"},
		{`{"type":"show snmp","detail":"user"}`, "show snmp user"},
		{`{"type":"show authentication sessions interface","interface":"Gi1/0/1"}`, "show authentication sessions interface Gi1/0/1 details"},
		{`{"type":"show monitor session","id":1}`, "show monitor session 1"},
		{`{"type":"show ipv6","detail":"interface brief"}`, "show ipv6 interface brief"},
		{`{"type":"show crypto","detail":"ikev2 sa"}`, "show crypto ikev2 sa"},
		{`{"type":"show processes cpu sorted"}`, "show processes cpu sorted"},
		{`{"type":"show memory statistics"}`, "show memory statistics"},
		{`{"type":"show platform software status control-processor brief"}`, "show platform software status control-processor brief"},
		{`{"type":"show environment all"}`, "show environment all"},
		{`{"type":"show switch"}`, "show switch"},
		{`{"type":"show switch","detail":"stack-ports"}`, "show switch stack-ports"},
		{`{"type":"show redundancy states"}`, "show redundancy states"},
		{`{"type":"show install summary"}`, "show install summary"},
		{`{"type":"show license summary"}`, "show license summary"},
	} {
		t.Run(tc.expected, func(t *testing.T) {
			lines, err := Generate([]byte("[" + tc.json + "]"))
			require.NoError(t, err)
			assert.Equal(t, []string{tc.expected}, lines)
		})
	}
}

func TestInvalidCommands(t *testing.T) {
	for _, doc := range []string{
		`[{"type":"show interfaces","err_disabled":true}]`,
		`[{"type":"show interfaces","detail":"trunk","err_disabled":true}]`,
		`[{"type":"show spanning-tree","vlan":10,"inconsistentports":true}]`,
		`[{"type":"show policy-map interface"}]`,
		`[{"type":"show port-security interface","interface":"Gi1; reload"}]`,
		`[{"type":"show etherchannel","detail":"bogus"}]`,
		`[{"type":"show access-lists","name":"a b"}]`,
		`[{"type":"interface","name":"Gi1/0/1","commands":[{"type":"switchport trunk encapsulation","value":"bogus"}]}]`,
		`[{"type":"interface","name":"Gi1/0/1","commands":[{"type":"power inline","value":"bogus"}]}]`,
		`[{"type":"interface","name":"Gi1/0/1","commands":[{"type":"switchport port-security maximum","value":0}]}]`,
		`[{"type":"interface","name":"Gi1/0/1","commands":[{"type":"switchport port-security maximum"}]}]`,
		`[{"type":"interface","name":"Gi1/0/1","commands":[{"type":"ip dhcp snooping trust"}]}]`,
		`[{"type":"show ntp"}]`,
		`[{"type":"show crypto","detail":"isakmp sa"}]`,
		`[{"type":"show monitor session","id":67}]`,
		`[{"type":"show authentication sessions interface","interface":"Gi1 x"}]`,
		`[{"type":"show version","detail":true}]`,
	} {
		t.Run(doc, func(t *testing.T) {
			_, err := Generate([]byte(doc))
			assert.Error(t, err)
		})
	}
}

func TestGlobalCommands(t *testing.T) {
	for _, tc := range []struct {
		json     string
		expected string
	}{
		{`{"type":"ip route","network":"10.1.0.0","mask":"255.255.0.0","next_hop":"192.0.2.1"}`, "ip route 10.1.0.0 255.255.0.0 192.0.2.1"},
		{`{"type":"ip route","network":"0.0.0.0","mask":"0.0.0.0","next_hop":"192.0.2.1","remove":true}`, "no ip route 0.0.0.0 0.0.0.0 192.0.2.1"},
		{`{"type":"ipv6 route","prefix":"2001:DB8:1::/48","next_hop":"2001:db8::1"}`, "ipv6 route 2001:db8:1::/48 2001:db8::1"},
		{`{"type":"ip default-gateway","addr":"192.0.2.1"}`, "ip default-gateway 192.0.2.1"},
		{`{"type":"ip name-server","addr":"192.0.2.53","remove":true}`, "no ip name-server 192.0.2.53"},
		{`{"type":"ntp server","addr":"time.example.com"}`, "ntp server time.example.com"},
		{`{"type":"ntp server","addr":"192.0.2.123"}`, "ntp server 192.0.2.123"},
		{`{"type":"logging host","addr":"192.0.2.10"}`, "logging host 192.0.2.10"},
		{`{"type":"logging trap","value":"informational"}`, "logging trap informational"},
		{`{"type":"logging trap","value":null}`, "no logging trap"},
		{`{"type":"track","id":1,"sla":10}`, "track 1 ip sla 10 reachability"},
		{`{"type":"track","id":1,"remove":true}`, "no track 1"},
		{`{"type":"ip dhcp excluded-address","first":"10.0.0.1","last":"10.0.0.10"}`, "ip dhcp excluded-address 10.0.0.1 10.0.0.10"},
		{`{"type":"ip dhcp excluded-address","first":"10.0.0.1"}`, "ip dhcp excluded-address 10.0.0.1"},
		{`{"type":"ip nat inside source","list":{"acl":"NAT","interface":"Gi0/0"}}`, "ip nat inside source list NAT interface Gi0/0 overload"},
		{`{"type":"ip nat inside source","static":{"inside":"10.0.0.5","outside":"203.0.113.5"},"remove":true}`, "no ip nat inside source static 10.0.0.5 203.0.113.5"},
		{`{"type":"snmp-server group","name":"OPS","security":"priv"}`, "snmp-server group OPS v3 priv"},
		{`{"type":"ip dhcp snooping vlan","vlans":"10,20-30"}`, "ip dhcp snooping vlan 10,20-30"},
		{`{"type":"ip arp inspection vlan","vlans":"10","remove":true}`, "no ip arp inspection vlan 10"},
		{`{"type":"monitor session","id":1,"source":{"interface":"Gi1/0/1","direction":"both"}}`, "monitor session 1 source interface Gi1/0/1 both"},
		{`{"type":"monitor session","id":1,"destination":{"interface":"Gi1/0/48"}}`, "monitor session 1 destination interface Gi1/0/48"},
		{`{"type":"monitor session","id":1,"remove":true}`, "no monitor session 1"},
		{`{"type":"ip ssh version 2","value":true}`, "ip ssh version 2"},
		{`{"type":"service timestamps log datetime msec","value":true}`, "service timestamps log datetime msec"},
		{`{"type":"ip dhcp snooping","value":true}`, "ip dhcp snooping"},
		{`{"type":"dot1x system-auth-control","value":false}`, "no dot1x system-auth-control"},
		{`{"type":"ipv6 unicast-routing","value":true}`, "ipv6 unicast-routing"},
	} {
		t.Run(tc.expected, func(t *testing.T) {
			lines, err := Generate([]byte("[" + tc.json + "]"))
			require.NoError(t, err)
			assert.Equal(t, []string{"configure terminal", tc.expected, "end"}, lines)
		})
	}
}

func TestModeBlocks(t *testing.T) {
	for _, tc := range []struct {
		name     string
		json     string
		expected []string
	}{
		{"ospf", `{"type":"router ospf","id":1,"commands":[{"type":"router-id","value":"1.1.1.1"}]}`,
			[]string{"router ospf 1", " router-id 1.1.1.1", "exit"}},
		{"ospf_no_router_id", `{"type":"router ospf","id":1,"commands":[{"type":"router-id","value":null}]}`,
			[]string{"router ospf 1", " no router-id", "exit"}},
		{"eigrp", `{"type":"router eigrp","id":100,"commands":[
			{"type":"network","addr":"10.0.0.0","wildcard":"0.0.255.255"},
			{"type":"network","addr":"192.0.2.0","remove":true}]}`,
			[]string{"router eigrp 100", " network 10.0.0.0 0.0.255.255", " no network 192.0.2.0", "exit"}},
		{"ip_sla", `{"type":"ip sla","id":10,"commands":[{"type":"icmp-echo","dest":"192.0.2.1"}]}`,
			[]string{"ip sla 10", " icmp-echo 192.0.2.1", "exit"}},
		{"dhcp_pool", `{"type":"ip dhcp pool","name":"USERS","commands":[
			{"type":"network","addr":"10.0.10.0","mask":"255.255.255.0"},
			{"type":"default-router","addr":"10.0.10.1"},
			{"type":"dns-server","addr":"192.0.2.53"}]}`,
			[]string{"ip dhcp pool USERS", " network 10.0.10.0 255.255.255.0", " default-router 10.0.10.1", " dns-server 192.0.2.53", "exit"}},
		{"acl", `{"type":"ip access-list extended","name":"WEB","commands":[
			{"type":"permit","protocol":"tcp","src":{"net":"10.0.0.0","wildcard":"0.0.0.255"},"dst":{"host":"192.0.2.10"},"eq":443},
			{"type":"deny","seq":20,"protocol":"ip","src":{"any":true},"dst":{"any":true}},
			{"type":"permit","seq":30,"remove":true}]}`,
			[]string{"ip access-list extended WEB",
				" permit tcp 10.0.0.0 0.0.0.255 host 192.0.2.10 eq 443",
				" 20 deny ip any any",
				" no 30",
				"exit"}},
		{"vrf", `{"type":"vrf definition","name":"MGMT","commands":[{"type":"address-family ipv4"}]}`,
			[]string{"vrf definition MGMT", " address-family ipv4", " exit-address-family", "exit"}},
		{"ikev2_proposal", `{"type":"crypto ikev2 proposal","name":"P1","commands":[]}`,
			[]string{"crypto ikev2 proposal P1", "exit"}},
		{"ikev2_profile_remove", `{"type":"crypto ikev2 profile","name":"PROF","remove":true}`,
			[]string{"no crypto ikev2 profile PROF"}},
		{"archive", `{"type":"archive"}`, []string{"archive", "exit"}},
		{"ospf_remove", `{"type":"router ospf","id":1,"remove":true}`, []string{"no router ospf 1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lines, err := Generate([]byte("[" + tc.json + "]"))
			require.NoError(t, err)
			expected := append(append([]string{"configure terminal"}, tc.expected...), "end")
			assert.Equal(t, expected, lines)
		})
	}
}

func TestMoreInterfaceSubCommands(t *testing.T) {
	for _, tc := range []struct {
		json     string
		expected string
	}{
		{`{"type":"ip ospf","process":1,"area":"0"}`, "ip ospf 1 area 0"},
		{`{"type":"ip ospf","process":1,"area":"0.0.0.1","remove":true}`, "no ip ospf 1 area 0.0.0.1"},
		{`{"type":"standby version","value":2}`, "standby version 2"},
		{`{"type":"standby version","value":null}`, "no standby version"},
		{`{"type":"standby","group":10,"ip":"10.0.0.1"}`, "standby 10 ip 10.0.0.1"},
		{`{"type":"standby","group":10,"priority":110}`, "standby 10 priority 110"},
		{`{"type":"standby","group":0,"preempt":true,"remove":true}`, "no standby 0 preempt"},
		{`{"type":"ip nat","direction":"inside"}`, "ip nat inside"},
		{`{"type":"ip nat","direction":"outside","remove":true}`, "no ip nat outside"},
	} {
		t.Run(tc.expected, func(t *testing.T) {
			doc := `[{"type":"interface","name":"Gi1/0/1","commands":[` + tc.json + `]}]`
			lines, err := Generate([]byte(doc))
			require.NoError(t, err)
			assert.Equal(t, []string{"configure terminal", "interface Gi1/0/1", " " + tc.expected, "exit", "end"}, lines)
		})
	}
}

func TestInvalidGlobalAndModeCommands(t *testing.T) {
	iface := func(sub string) string {
		return `[{"type":"interface","name":"Gi1/0/1","commands":[` + sub + `]}]`
	}
	for _, tc := range []struct {
		name      string
		json      string
		expectErr string
	}{
		{"route_bad_mask", `[{"type":"ip route","network":"10.0.0.0","mask":"255.0.255.0","next_hop":"192.0.2.1"}]`, "contiguous"},
		{"route_hostname_next_hop", `[{"type":"ip route","network":"10.0.0.0","mask":"255.0.0.0","next_hop":"gw"}]`, "IPv4 address"},
		{"ipv6_route_zone", `[{"type":"ipv6 route","prefix":"2001:db8::/32","next_hop":"fe80::1%x\nreload"}]`, "bare IPv6"},
		{"ipv6_route_v4", `[{"type":"ipv6 route","prefix":"10.0.0.0/8","next_hop":"2001:db8::1"}]`, "IPv6 prefix"},
		{"name_server_hostname", `[{"type":"ip name-server","addr":"dns.example.com"}]`, "IPv4 address"},
		{"ntp_injection", `[{"type":"ntp server","addr":"time.example.com\nreload"}]`, "IPv4 address or hostname"},
		{"ntp_pipe", `[{"type":"ntp server","addr":"a|b"}]`, "IPv4 address or hostname"},
		{"track_no_sla", `[{"type":"track","id":1}]`, "sla must be between"},
		{"track_remove_with_sla", `[{"type":"track","id":1,"sla":2,"remove":true}]`, "remove takes no sla"},
		{"track_bad_id", `[{"type":"track","id":0,"sla":1}]`, "id must be between"},
		{"nat_both", `[{"type":"ip nat inside source","list":{"acl":"A","interface":"Gi0/0"},"static":{"inside":"10.0.0.1","outside":"192.0.2.1"}}]`, "exactly one"},
		{"nat_neither", `[{"type":"ip nat inside source"}]`, "exactly one"},
		{"nat_acl_injection", `[{"type":"ip nat inside source","list":{"acl":"A B","interface":"Gi0/0"}}]`, "must be a name"},
		{"logging_trap_bad", `[{"type":"logging trap","value":"verbose"}]`, "value must be one of"},
		{"logging_trap_missing", `[{"type":"logging trap"}]`, "value is required"},
		{"snmp_bad_security", `[{"type":"snmp-server group","name":"OPS","security":"v2c"}]`, "security must be one of"},
		{"vlan_list_bad", `[{"type":"ip dhcp snooping vlan","vlans":"10;20"}]`, "VLAN list"},
		{"monitor_both", `[{"type":"monitor session","id":1,"source":{"interface":"Gi1"},"destination":{"interface":"Gi2"}}]`, "exactly one"},
		{"monitor_neither", `[{"type":"monitor session","id":1}]`, "exactly one"},
		{"monitor_bad_direction", `[{"type":"monitor session","id":1,"source":{"interface":"Gi1","direction":"up"}}]`, "direction must be one of"},
		{"mode_unknown_sub", `[{"type":"router ospf","id":1,"commands":[{"type":"network","addr":"10.0.0.0"}]}]`, `unknown router ospf command type "network"`},
		{"mode_id_range", `[{"type":"router ospf","id":70000}]`, "id must be between"},
		{"mode_name_for_id", `[{"type":"router ospf","name":"x"}]`, "takes an id"},
		{"mode_id_for_name", `[{"type":"ip dhcp pool","id":1}]`, "takes a name"},
		{"mode_name_injection", `[{"type":"ip dhcp pool","name":"A\nreload"}]`, "must be a name"},
		{"archive_name", `[{"type":"archive","name":"x"}]`, "takes no id or name"},
		{"remove_with_commands", `[{"type":"router ospf","id":1,"remove":true,"commands":[{"type":"router-id","value":null}]}]`, "remove cannot have commands"},
		{"header_only_sub", `[{"type":"archive","commands":[{"type":"path","value":"x"}]}]`, `unknown archive command type "path"`},
		{"mode_unknown_field", `[{"type":"router ospf","id":1,"x":1}]`, `unknown field "x"`},
		{"acl_eq_icmp", `[{"type":"ip access-list extended","name":"A","commands":[{"type":"permit","protocol":"icmp","src":{"any":true},"dst":{"any":true},"eq":1}]}]`, "only valid for tcp and udp"},
		{"acl_two_addrs", `[{"type":"ip access-list extended","name":"A","commands":[{"type":"permit","protocol":"ip","src":{"any":true,"host":"10.0.0.1"},"dst":{"any":true}}]}]`, "exactly one"},
		{"acl_net_no_wildcard", `[{"type":"ip access-list extended","name":"A","commands":[{"type":"permit","protocol":"ip","src":{"net":"10.0.0.0"},"dst":{"any":true}}]}]`, "wildcard mask"},
		{"acl_bad_port", `[{"type":"ip access-list extended","name":"A","commands":[{"type":"permit","protocol":"tcp","src":{"any":true},"dst":{"any":true},"eq":70000}]}]`, "eq must be between"},
		{"acl_bad_protocol", `[{"type":"ip access-list extended","name":"A","commands":[{"type":"permit","protocol":"gre","src":{"any":true},"dst":{"any":true}}]}]`, "protocol must be one of"},
		{"ospf_area_bad", iface(`{"type":"ip ospf","process":1,"area":"x"}`), "number or dotted quad"},
		{"ospf_area_overflow", iface(`{"type":"ip ospf","process":1,"area":"4294967296"}`), "number or dotted quad"},
		{"standby_two", iface(`{"type":"standby","group":1,"ip":"10.0.0.1","preempt":true}`), "exactly one"},
		{"standby_priority_range", iface(`{"type":"standby","group":1,"priority":256}`), "priority must be between"},
		{"standby_version_3", iface(`{"type":"standby version","value":3}`), "value must be between"},
		{"ip_nat_bad", iface(`{"type":"ip nat","direction":"both"}`), "direction must be one of"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Generate([]byte(tc.json))
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.expectErr)
		})
	}
}

// TestSkippedCommands checks that commands which could lock the agent out of
// the device, or that are destructive or very slow, are not accepted.
func TestSkippedCommands(t *testing.T) {
	for _, typ := range []string{
		"aaa new-model", "aaa authentication login", "line vty", "configure replace", "show tech-support",
	} {
		t.Run(typ, func(t *testing.T) {
			_, err := Generate([]byte(`[{"type":"` + typ + `"}]`))
			require.Error(t, err)
			assert.Contains(t, err.Error(), "unknown command type")
		})
	}
}

func TestModeRoundTrip(t *testing.T) {
	doc := `[
		{"type":"ip access-list extended","name":"WEB","commands":[
			{"type":"permit","seq":10,"protocol":"tcp","src":{"any":true},"dst":{"host":"192.0.2.10"},"eq":443}
		]},
		{"type":"vrf definition","name":"MGMT","commands":[{"type":"address-family ipv4"}]},
		{"type":"archive"},
		{"type":"ip nat inside source","static":{"inside":"10.0.0.5","outside":"203.0.113.5"}}
	]`
	block, err := Parse([]byte(doc))
	require.NoError(t, err)
	encoded, err := json.Marshal(block)
	require.NoError(t, err)
	assert.JSONEq(t, doc, string(encoded))
}
