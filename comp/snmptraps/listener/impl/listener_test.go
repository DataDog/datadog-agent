// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2022-present Datadog, Inc.

package listenerimpl

import (
	"errors"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"go.uber.org/fx"

	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	config "github.com/DataDog/datadog-agent/comp/snmptraps/config/def"
	configfx "github.com/DataDog/datadog-agent/comp/snmptraps/config/fx"
	listener "github.com/DataDog/datadog-agent/comp/snmptraps/listener/def"
	packetModule "github.com/DataDog/datadog-agent/comp/snmptraps/packet"
	"github.com/DataDog/datadog-agent/comp/snmptraps/senderhelper"
	status "github.com/DataDog/datadog-agent/comp/snmptraps/status/def"
	statusfx "github.com/DataDog/datadog-agent/comp/snmptraps/status/fx"
	"github.com/DataDog/datadog-agent/pkg/aggregator/mocksender"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"

	"github.com/gosnmp/gosnmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	ndmtestutils "github.com/DataDog/datadog-agent/pkg/networkdevice/testutils"
)

const defaultTimeout = 1 * time.Second

type services struct {
	fx.In
	Config   config.Component
	Sender   *mocksender.MockSender
	Status   status.Component
	Listener listener.Component
	Logger   log.Component
}

func listenerTestSetup(t *testing.T, conf *config.TrapsConfig) *services {
	conf.Enabled = true
	s := fxutil.Test[services](t,
		configfx.MockModule(),
		statusfx.MockModule(),
		senderhelper.Opts,
		fxutil.ProvideComponentConstructor(NewComponent),
		fx.Replace(conf),
	)
	return &s
}

func TestListenV1GenericTrap(t *testing.T) {
	port := ndmtestutils.UniqueTestPort(t.Name())
	config := &config.TrapsConfig{Port: port, BindHost: "127.0.0.1", CommunityStrings: []string{"public"}, Namespace: "totoro"}
	s := listenerTestSetup(t, config)

	sendTestV1GenericTrap(t, s.Config.Get(), "public")
	packet, err := receivePacket(s, defaultTimeout)
	require.NoError(t, err)
	packet.Content.SnmpTrap.Variables = packet.Content.Variables
	assert.Equal(t, packetModule.LinkDownv1GenericTrap, packet.Content.SnmpTrap)
}

func TestServerV1SpecificTrap(t *testing.T) {
	port := ndmtestutils.UniqueTestPort(t.Name())
	config := &config.TrapsConfig{Port: port, BindHost: "127.0.0.1", CommunityStrings: []string{"public"}}
	s := listenerTestSetup(t, config)

	sendTestV1SpecificTrap(t, config, "public")
	packet, err := receivePacket(s, defaultTimeout)
	require.NoError(t, err)
	packet.Content.SnmpTrap.Variables = packet.Content.Variables
	assert.Equal(t, packetModule.AlarmActiveStatev1SpecificTrap, packet.Content.SnmpTrap)
}

func TestServerV2(t *testing.T) {
	port := ndmtestutils.UniqueTestPort(t.Name())
	config := &config.TrapsConfig{Port: port, BindHost: "127.0.0.1", CommunityStrings: []string{"public"}}
	s := listenerTestSetup(t, config)

	sendTestV2Trap(t, config, "public")
	packet, err := receivePacket(s, defaultTimeout)
	require.NoError(t, err)
	assertIsValidV2Packet(t, packet, config)
	assertVariables(t, packet)
}

func TestServerV2BadCredentials(t *testing.T) {
	port := ndmtestutils.UniqueTestPort(t.Name())
	config := &config.TrapsConfig{Port: port, BindHost: "127.0.0.1", CommunityStrings: []string{"public"}, Namespace: "totoro"}
	s := listenerTestSetup(t, config)

	sendTestV2Trap(t, config, "wrong-community")
	_, err2 := receivePacket(s, defaultTimeout)
	require.EqualError(t, err2, "invalid packet")

	s.Sender.AssertMetric(t, "Count", "datadog.snmp_traps.received", 1, "", []string{"device_namespace:totoro", "snmp_version:2"})
	s.Sender.AssertMetric(t, "Count", "datadog.snmp_traps.invalid_packet", 1, "", []string{"device_namespace:totoro", "snmp_version:2", "reason:unknown_community_string"})
	assertNoDeviceTag(t, s.Sender)
}

func TestInvalidPacketsFromManySourcesUseFixedTags(t *testing.T) {
	port := ndmtestutils.UniqueTestPort(t.Name())
	cfg := &config.TrapsConfig{Port: port, BindHost: "127.0.0.1", CommunityStrings: []string{"public"}, Namespace: "totoro"}
	s := listenerTestSetup(t, cfg)
	l := s.Listener.(*trapListener)

	const sources = 50
	for i := 1; i <= sources; i++ {
		l.receiveTrap(&gosnmp.SnmpPacket{Version: gosnmp.Version2c, Community: "wrong-community"}, &net.UDPAddr{IP: net.IPv4(127, 0, 1, byte(i)), Port: 162})
	}

	tagSets := map[string]struct{}{}
	for _, call := range s.Sender.Calls {
		if call.Method != "Count" {
			continue
		}
		tags := slices.Sorted(slices.Values(call.Arguments.Get(3).([]string)))
		tagSets[call.Arguments.String(0)+"|"+strings.Join(tags, ",")] = struct{}{}
	}
	assert.Len(t, tagSets, 2, "expected one tag set each for received and invalid_packet")
	assertNoDeviceTag(t, s.Sender)
	assert.Equal(t, int64(sources), s.Status.GetTrapsPacketsUnknownCommunityString())
	assertNoPacketReceived(t, s.Listener)
}

func TestValidPacketKeepsDeviceTag(t *testing.T) {
	port := ndmtestutils.UniqueTestPort(t.Name())
	cfg := &config.TrapsConfig{Port: port, BindHost: "127.0.0.1", CommunityStrings: []string{"public"}, Namespace: "totoro"}
	s := listenerTestSetup(t, cfg)
	l := s.Listener.(*trapListener)

	l.receiveTrap(&gosnmp.SnmpPacket{Version: gosnmp.Version2c, Community: "public"}, &net.UDPAddr{IP: net.IPv4(127, 0, 1, 7), Port: 162})

	s.Sender.AssertMetric(t, "Count", "datadog.snmp_traps.received", 1, "", []string{"snmp_device:127.0.1.7", "device_namespace:totoro", "snmp_version:2"})
	packet, err := receivePacket(s, defaultTimeout)
	require.NoError(t, err)
	assert.Equal(t, "127.0.1.7", packet.Addr.IP.String())
}

func TestServerV3(t *testing.T) {
	port := ndmtestutils.UniqueTestPort(t.Name())
	userV3 := config.UserV3{Username: "user", AuthKey: "password", AuthProtocol: "sha", PrivKey: "password", PrivProtocol: "aes"}
	config := &config.TrapsConfig{Port: port, BindHost: "127.0.0.1", Users: []config.UserV3{userV3}}
	s := listenerTestSetup(t, config)

	sendTestV3Trap(t, config, gosnmp.AuthPriv, &gosnmp.UsmSecurityParameters{
		UserName:                 "user",
		AuthoritativeEngineID:    "foobarbaz",
		AuthenticationPassphrase: "password",
		AuthenticationProtocol:   gosnmp.SHA,
		PrivacyPassphrase:        "password",
		PrivacyProtocol:          gosnmp.AES,
	})
	packet, err := receivePacket(s, defaultTimeout)
	require.NoError(t, err)
	assertVariables(t, packet)
}

func TestServerV3KeepsListeningAfterMalformedHeader(t *testing.T) {
	port := ndmtestutils.UniqueTestPort(t.Name())
	userV3 := config.UserV3{Username: "user", AuthKey: "password", AuthProtocol: "sha", PrivKey: "password", PrivProtocol: "aes"}
	cfg := &config.TrapsConfig{Port: port, BindHost: "127.0.0.1", Users: []config.UserV3{userV3}}
	s := listenerTestSetup(t, cfg)
	secParams := &gosnmp.UsmSecurityParameters{
		UserName:                 "user",
		AuthoritativeEngineID:    "foobarbaz",
		AuthenticationPassphrase: "password",
		AuthenticationProtocol:   gosnmp.SHA,
		PrivacyPassphrase:        "password",
		PrivacyProtocol:          gosnmp.AES,
	}
	conn, err := net.Dial("udp", cfg.Addr())
	require.NoError(t, err)
	defer conn.Close()

	// A second round checks the listener survives more than one restart.
	for round := 1; round <= 2; round++ {
		_, err = conn.Write(malformedV3Header)
		require.NoError(t, err)

		// Traps sent while the listener restarts can be dropped, so resend until one arrives.
		var packet *packetModule.SnmpPacket
		for attempt := 0; attempt < 10 && packet == nil; attempt++ {
			sendTestV3Trap(t, cfg, gosnmp.AuthPriv, secParams)
			packet, _ = receivePacket(s, 200*time.Millisecond)
		}
		require.NotNil(t, packet, "no trap received after malformed packet in round %d", round)
		assertVariables(t, packet)

		for drained := false; !drained; {
			select {
			case <-s.Listener.Packets():
			case <-time.After(100 * time.Millisecond):
				drained = true
			}
		}
	}

	start := time.Now()
	require.NoError(t, s.Listener.(*trapListener).stop())
	assert.Less(t, time.Since(start), time.Second)
	released, err := net.ListenPacket("udp", cfg.Addr())
	require.NoError(t, err)
	released.Close()
}

func TestStopAfterRestartFailsToBind(t *testing.T) {
	port := ndmtestutils.UniqueTestPort(t.Name())
	userV3 := config.UserV3{Username: "user", AuthKey: "password", AuthProtocol: "sha", PrivKey: "password", PrivProtocol: "aes"}
	cfg := &config.TrapsConfig{Port: port, BindHost: "127.0.0.1", Users: []config.UserV3{userV3}}
	s := listenerTestSetup(t, cfg)
	l := s.Listener.(*trapListener)

	conn, err := net.Dial("udp", cfg.Addr())
	require.NoError(t, err)
	defer conn.Close()

	// Hold the restart until the port is taken, so the restarted Listen fails to bind.
	taken := func() net.PacketConn {
		l.mu.Lock()
		defer l.mu.Unlock()
		_, err := conn.Write(malformedV3Header)
		require.NoError(t, err)
		bound := make(chan net.PacketConn, 1)
		require.Eventually(t, func() bool {
			c, err := net.ListenPacket("udp", cfg.Addr())
			if err != nil {
				return false
			}
			bound <- c
			return true
		}, 2*time.Second, 10*time.Millisecond)
		return <-bound
	}()
	defer taken.Close()

	select {
	case <-l.runDone:
	case <-time.After(2 * time.Second):
		require.Fail(t, "listener still running after failing to bind")
	}
	start := time.Now()
	require.NoError(t, l.stop())
	assert.Less(t, time.Since(start), time.Second)
}

// SNMPv3 message whose element after the version is not a SEQUENCE.
var malformedV3Header = []byte{0x30, 0x05, 0x02, 0x01, 0x03, 0x04, 0x00}

var users = []config.UserV3{
	{Username: "user", AuthKey: "password", AuthProtocol: "sha", PrivKey: "password", PrivProtocol: "aes"},
	{Username: "user2", AuthKey: "password2", AuthProtocol: "md5", PrivKey: "password", PrivProtocol: "des"},
	{Username: "user2", AuthKey: "password2", AuthProtocol: "sha", PrivKey: "password", PrivProtocol: "aes"},
	{Username: "user3", AuthKey: "password", AuthProtocol: "sha"},
}

func TestServerV3MultipleCredentials(t *testing.T) {
	tests := []struct {
		name      string
		msgFlags  gosnmp.SnmpV3MsgFlags
		secParams *gosnmp.UsmSecurityParameters
	}{
		{"user AuthPriv SHA/AES succeeds",
			gosnmp.AuthPriv,
			&gosnmp.UsmSecurityParameters{
				UserName:                 "user",
				AuthoritativeEngineID:    "foobarbaz",
				AuthenticationPassphrase: "password",
				AuthenticationProtocol:   gosnmp.SHA,
				PrivacyPassphrase:        "password",
				PrivacyProtocol:          gosnmp.AES,
			},
		},
		{"user2 (multiple entries) AuthPriv MD5/DES succeeds",
			gosnmp.AuthPriv,
			&gosnmp.UsmSecurityParameters{
				UserName:                 "user",
				AuthoritativeEngineID:    "foobarbaz",
				AuthenticationPassphrase: "password",
				AuthenticationProtocol:   gosnmp.SHA,
				PrivacyPassphrase:        "password",
				PrivacyProtocol:          gosnmp.AES,
			},
		},
		{"user2 (multiple entries) AuthPriv SHA/AES succeeds",
			gosnmp.AuthPriv,
			&gosnmp.UsmSecurityParameters{
				UserName:                 "user",
				AuthoritativeEngineID:    "foobarbaz",
				AuthenticationPassphrase: "password",
				AuthenticationProtocol:   gosnmp.SHA,
				PrivacyPassphrase:        "password",
				PrivacyProtocol:          gosnmp.AES,
			},
		},
		{"user3 AuthNoPriv SHA succeeds",
			gosnmp.AuthNoPriv,
			&gosnmp.UsmSecurityParameters{
				UserName:                 "user",
				AuthoritativeEngineID:    "foobarbaz",
				AuthenticationPassphrase: "password",
				AuthenticationProtocol:   gosnmp.SHA,
				PrivacyPassphrase:        "password",
				PrivacyProtocol:          gosnmp.AES,
			},
		},
	}
	port := ndmtestutils.UniqueTestPort(t.Name())

	config := &config.TrapsConfig{Port: port, BindHost: "127.0.0.1", Users: users}
	s := listenerTestSetup(t, config)

	for _, test := range tests {
		sendTestV3Trap(t, config, test.msgFlags, test.secParams)
		packet, err := receivePacket(s, defaultTimeout)
		require.NoError(t, err)
		assertVariables(t, packet)
	}
}

func TestServerV3BadCredentialsWithMultipleUsers(t *testing.T) {
	port := ndmtestutils.UniqueTestPort(t.Name())
	config := &config.TrapsConfig{Port: port, BindHost: "127.0.0.1", Users: users}
	s := listenerTestSetup(t, config)

	sendTestV3Trap(t, config, gosnmp.AuthPriv, &gosnmp.UsmSecurityParameters{
		UserName:                 "user2",
		AuthoritativeEngineID:    "foobarbaz",
		AuthenticationPassphrase: "password2",
		AuthenticationProtocol:   gosnmp.SHA,
		PrivacyPassphrase:        "wrong_password",
		PrivacyProtocol:          gosnmp.AES,
	})
	assertNoPacketReceived(t, s.Listener)
}

func TestServerV3BadCredentials(t *testing.T) {
	port := ndmtestutils.UniqueTestPort(t.Name())
	userV3 := config.UserV3{Username: "user", AuthKey: "password", AuthProtocol: "sha", PrivKey: "password", PrivProtocol: "aes"}
	config := &config.TrapsConfig{Port: port, BindHost: "127.0.0.1", Users: []config.UserV3{userV3}}
	s := listenerTestSetup(t, config)

	sendTestV3Trap(t, config, gosnmp.AuthPriv, &gosnmp.UsmSecurityParameters{
		UserName:                 "user",
		AuthoritativeEngineID:    "foobarbaz",
		AuthenticationPassphrase: "password",
		AuthenticationProtocol:   gosnmp.SHA,
		PrivacyPassphrase:        "wrong_password",
		PrivacyProtocol:          gosnmp.AES,
	})
	assertNoPacketReceived(t, s.Listener)
}

func TestListenerTrapsReceivedTelemetry(t *testing.T) {
	port := ndmtestutils.UniqueTestPort(t.Name())
	config := &config.TrapsConfig{Port: port, BindHost: "127.0.0.1", CommunityStrings: []string{"public"}, Namespace: "totoro"}
	s := listenerTestSetup(t, config)

	sendTestV1GenericTrap(t, config, "public")
	_, err2 := receivePacket(s, defaultTimeout) // Wait fot
	require.NoError(t, err2)
	s.Sender.AssertMetric(t, "Count", "datadog.snmp_traps.received", 1, "", []string{"snmp_device:127.0.0.1", "device_namespace:totoro", "snmp_version:1"})
}

func TestListenerCustomTagsOnReceivedMetric(t *testing.T) {
	port := ndmtestutils.UniqueTestPort(t.Name())
	cfg := &config.TrapsConfig{
		Port:             port,
		BindHost:         "127.0.0.1",
		CommunityStrings: []string{"public"},
		Namespace:        "totoro",
		Tags:             []string{"application:my-app", "team:netops"},
	}
	s := listenerTestSetup(t, cfg)

	sendTestV1GenericTrap(t, cfg, "public")
	_, err := receivePacket(s, defaultTimeout)
	require.NoError(t, err)
	s.Sender.AssertMetric(t, "Count", "datadog.snmp_traps.received", 1, "", []string{
		"snmp_version:1",
		"device_namespace:totoro",
		"snmp_device:127.0.0.1",
		"application:my-app",
		"team:netops",
	})
}

func TestListenerCustomTagsOnInvalidPacketMetric(t *testing.T) {
	port := ndmtestutils.UniqueTestPort(t.Name())
	cfg := &config.TrapsConfig{
		Port:             port,
		BindHost:         "127.0.0.1",
		CommunityStrings: []string{"public"},
		Namespace:        "totoro",
		Tags:             []string{"application:my-app"},
	}
	s := listenerTestSetup(t, cfg)

	sendTestV2Trap(t, cfg, "wrong-community")
	_, err := receivePacket(s, defaultTimeout)
	require.EqualError(t, err, "invalid packet")
	s.Sender.AssertMetric(t, "Count", "datadog.snmp_traps.invalid_packet", 1, "", []string{
		"snmp_version:2",
		"device_namespace:totoro",
		"application:my-app",
		"reason:unknown_community_string",
	})
	assertNoDeviceTag(t, s.Sender)
}

func receivePacket(s *services, timeoutDuration time.Duration) (*packetModule.SnmpPacket, error) {
	timeout := time.After(timeoutDuration)
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-timeout:
			return nil, errors.New("timeout waiting for trap")
		case packet := <-s.Listener.Packets():
			return packet, nil
		case <-ticker.C:
			if s.Status.GetTrapsPacketsUnknownCommunityString() > 0 {
				// invalid packet/bad credentials
				return nil, errors.New("invalid packet")
			}
		}
	}
}

func assertNoDeviceTag(t *testing.T, sender *mocksender.MockSender) {
	t.Helper()
	for _, call := range sender.Calls {
		if call.Method != "Count" {
			continue
		}
		for _, tag := range call.Arguments.Get(3).([]string) {
			assert.False(t, strings.HasPrefix(tag, "snmp_device:"), "metric %s has tag %s", call.Arguments.String(0), tag)
		}
	}
}

func assertNoPacketReceived(t *testing.T, listener listener.Component) {
	select {
	case <-listener.Packets():
		t.Error("Unexpectedly received an unauthorized packet")
	case <-time.After(100 * time.Millisecond):
		break
	}
}
