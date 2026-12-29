// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && functionaltests

// Package tests holds tests related files
package tests

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"

	"github.com/DataDog/datadog-agent/pkg/config/env"
	"github.com/DataDog/datadog-agent/pkg/security/secl/model"
	"github.com/DataDog/datadog-agent/pkg/security/secl/rules"
	"github.com/DataDog/datadog-agent/pkg/security/tests/testutils"
)

// l3DeviceTestCase describes a device without link layer header: the packets seen by the TC classifiers attached to it
// start directly with the IP header.
type l3DeviceTestCase struct {
	kind    string
	ifName  string
	localIP string
	destIP  string
	link    netlink.Link
	// set when the kernel doesn't support this kind of device
	unsupported error
}

func (tc *l3DeviceTestCase) dnsDomain() string {
	return tc.kind + ".l3-device.test"
}

var _ = declare(TestNetworkL3Device, testOpts{networkRawPacketEnabled: true})

func TestNetworkL3Device(t *testing.T) {
	SkipIfNotAvailable(t)

	checkNetworkCompatibility(t)
	checkKernelCompatibility(t, "network feature", isRawPacketNotSupported)

	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	const testUDPDestPort = 12346

	testCases := []*l3DeviceTestCase{
		{
			kind:    "tun",
			ifName:  "csm_tun",
			localIP: "192.168.174.1",
			destIP:  "192.168.174.2",
		},
		{
			kind:    "wireguard",
			ifName:  "csm_wg",
			localIP: "192.168.175.1",
			destIP:  "192.168.175.2",
		},
	}

	// the devices are created before the test module so that the TC classifiers are attached by the initial snapshot
	for _, tc := range testCases {
		cidr := tc.localIP + "/24"
		switch tc.kind {
		case "tun":
			tun, err := testutils.CreateTunInterface(tc.ifName, cidr)
			if err != nil {
				t.Fatalf("couldn't create tun interface: %v", err)
			}
			tc.link = tun
			defer func() {
				if err := testutils.RemoveTunInterface(tun); err != nil {
					t.Error(err)
				}
			}()
		case "wireguard":
			if testEnvironment != DockerEnvironment && !env.IsContainerized() {
				// the module is built in, or missing, on some kernels: the interface creation tells
				_, _ = loadModule("wireguard")
			}
			wg, err := testutils.CreateWireguardInterface(tc.ifName, cidr)
			if errors.Is(err, unix.EOPNOTSUPP) {
				// WireGuard was merged in Linux 5.6, older kernels only have it when it was backported
				tc.unsupported = err
				continue
			} else if err != nil {
				t.Fatalf("couldn't create wireguard interface: %v", err)
			}
			tc.link = wg
			defer func() {
				if err := testutils.RemoveInterface(wg); err != nil {
					t.Error(err)
				}
			}()
		}
	}

	var ruleDefs []*rules.RuleDefinition
	for _, tc := range testCases {
		ruleDefs = append(ruleDefs,
			&rules.RuleDefinition{
				ID:         "test_rule_l3_device_dns_" + tc.kind,
				Expression: fmt.Sprintf(`dns.question.type == A && dns.question.name == "%s" && network.device.ifname == "%s" && process.file.name == "%s"`, tc.dnsDomain(), tc.ifName, filepath.Base(executable)),
			},
			&rules.RuleDefinition{
				ID:         "test_rule_l3_device_raw_packet_" + tc.kind,
				Expression: fmt.Sprintf(`packet.filter == "ip dst %s and udp dst port %d" && network.device.ifname == "%s" && process.file.name == "%s"`, tc.destIP, testUDPDestPort, tc.ifName, filepath.Base(executable)),
			},
		)
	}

	// force a new test module, so that its initial snapshot attaches the TC classifiers to the devices, even when a
	// module from a previous test could be reused
	test, err := newTestModule(t, nil, ruleDefs, withForceReload())
	if err != nil {
		t.Fatal(err)
	}
	defer test.CloseTest()

	for _, tc := range testCases {
		t.Run(tc.kind+"-dns", func(t *testing.T) {
			if tc.unsupported != nil {
				t.Skipf("%s interfaces aren't supported by this kernel: %v", tc.kind, tc.unsupported)
			}

			test.WaitSignalFromRule(t, func() error {
				// send the DNS query through the L3 device. Nobody answers it, so the lookup error is ignored.
				resolver := &net.Resolver{
					PreferGo: true,
					Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
						var d net.Dialer
						return d.DialContext(ctx, "udp4", net.JoinHostPort(tc.destIP, "53"))
					},
				}
				ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
				defer cancel()
				_, _ = resolver.LookupIP(ctx, "ip4", tc.dnsDomain())
				return nil
			}, func(event *model.Event, _ *rules.Rule) {
				assert.Equal(t, "dns", event.GetType(), "wrong event type")
				assert.Equal(t, tc.dnsDomain(), event.DNS.Question.Name, "wrong domain name")
				assertFieldEqual(t, event, "network.device.ifname", tc.ifName)
				assertFieldEqual(t, event, "network.destination.ip", *mustParseCIDR(t, tc.destIP+"/32"))
				assertFieldEqual(t, event, "network.destination.port", 53)

				test.validateDNSSchema(t, event)
			}, "test_rule_l3_device_dns_"+tc.kind)
		})

		t.Run(tc.kind+"-raw-packet", func(t *testing.T) {
			if tc.unsupported != nil {
				t.Skipf("%s interfaces aren't supported by this kernel: %v", tc.kind, tc.unsupported)
			}

			test.WaitSignalFromRule(t, func() error {
				conn, err := net.Dial("udp4", net.JoinHostPort(tc.destIP, strconv.Itoa(testUDPDestPort)))
				if err != nil {
					return err
				}
				defer conn.Close()

				// the packet goes through the egress TC classifier before the device drops it (no reader on the tun
				// device, no peer on the wireguard device), so the write error is ignored
				_, _ = conn.Write([]byte("hello"))
				return nil
			}, func(event *model.Event, _ *rules.Rule) {
				assert.Equal(t, "packet", event.GetType(), "wrong event type")
				assertFieldEqual(t, event, "network.device.ifname", tc.ifName)
				assertFieldEqual(t, event, "packet.l3_protocol", int(model.EthPIP))
				assertFieldEqual(t, event, "packet.destination.ip", *mustParseCIDR(t, tc.destIP+"/32"))
				assertFieldEqual(t, event, "packet.l4_protocol", int(model.IPProtoUDP))
				assertFieldEqual(t, event, "packet.destination.port", testUDPDestPort)
			}, "test_rule_l3_device_raw_packet_"+tc.kind)
		})
	}
}

func mustParseCIDR(t *testing.T, cidr string) *net.IPNet {
	t.Helper()
	_, ipNet, err := net.ParseCIDR(cidr)
	if err != nil {
		t.Fatal(err)
	}
	return ipNet
}
