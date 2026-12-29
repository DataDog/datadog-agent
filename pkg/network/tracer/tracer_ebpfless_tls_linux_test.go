// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && bpf

package tracer

import (
	"crypto/tls"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	telemetryimpl "github.com/DataDog/datadog-agent/comp/core/telemetry/impl"
	"github.com/DataDog/datadog-agent/pkg/config/env"
	"github.com/DataDog/datadog-agent/pkg/ebpf/ebpftest"
	"github.com/DataDog/datadog-agent/pkg/network/protocols"
	ddtls "github.com/DataDog/datadog-agent/pkg/network/protocols/tls"
	tracertestutil "github.com/DataDog/datadog-agent/pkg/network/tracer/testutil"
)

// TestEbpflessTLSTags checks that the eBPF-less tracer reports the TLS tags it parses from the handshake packets.
func TestEbpflessTLSTags(t *testing.T) {
	ebpftest.TestBuildMode(t, ebpftest.Ebpfless, "", func(t *testing.T) {
		env.SetFeatures(t, env.ECSFargate)
		cfg := testConfig()
		cfg.ProtocolClassificationEnabled = true
		tr, err := NewTracer(cfg, telemetryimpl.NewMock(t), nil)
		require.NoError(t, err)
		t.Cleanup(tr.Stop)
		initTracerState(t, tr)

		version := func(v uint16) string { return ddtls.VersionTags[v] }
		offered := func(v uint16) string { return ddtls.ClientVersionTags[v] }
		group := func(g tls.CurveID) string { return fmt.Sprintf("%s0x%04X", ddtls.TagTLSKeyExchangeGroup, uint16(g)) }
		alert := func(description uint8) string { return fmt.Sprintf("%s0x%02X", ddtls.TagTLSAlert, description) }
		offeredGroup := func(g tls.CurveID) string {
			return fmt.Sprintf("%s0x%04X", ddtls.TagTLSClientOfferedGroup, uint16(g))
		}

		tests := []struct {
			name      string
			serverCfg func(*tls.Config)
			clientCfg *tls.Config
			// rejected is set when the server must refuse the handshake
			rejected bool
			// group is the key exchange group the handshake must negotiate, if set
			group tls.CurveID
			// mlkem enables the ML-KEM hybrids, which the module's godebug settings turn off
			mlkem   bool
			present []string
			// absentPrefixes are tag prefixes that must not appear
			absentPrefixes []string
			cipher         bool
		}{
			{
				name:           "TLS-1.2",
				serverCfg:      func(c *tls.Config) { c.MinVersion, c.MaxVersion = tls.VersionTLS12, tls.VersionTLS12 },
				clientCfg:      &tls.Config{},
				present:        []string{version(tls.VersionTLS12), offered(tls.VersionTLS12), offered(tls.VersionTLS13)},
				absentPrefixes: []string{ddtls.TagTLSKeyExchangeGroup, ddtls.TagTLSAlert},
				cipher:         true,
			},
			{
				name:           "TLS-1.3-X25519",
				serverCfg:      func(c *tls.Config) { c.MinVersion, c.MaxVersion = tls.VersionTLS13, tls.VersionTLS13 },
				clientCfg:      &tls.Config{CurvePreferences: []tls.CurveID{tls.X25519}},
				group:          tls.X25519,
				present:        []string{version(tls.VersionTLS13), offered(tls.VersionTLS12), offered(tls.VersionTLS13), group(tls.X25519)},
				absentPrefixes: []string{ddtls.TagTLSAlert, ddtls.TagTLSClientOfferedGroup},
				cipher:         true,
			},
			{
				name:           "TLS-1.3-X25519MLKEM768",
				serverCfg:      func(c *tls.Config) { c.MinVersion, c.MaxVersion = tls.VersionTLS13, tls.VersionTLS13 },
				clientCfg:      &tls.Config{CurvePreferences: []tls.CurveID{tls.X25519MLKEM768}},
				group:          tls.X25519MLKEM768,
				mlkem:          true,
				present:        []string{version(tls.VersionTLS13), offered(tls.VersionTLS12), offered(tls.VersionTLS13), group(tls.X25519MLKEM768), offeredGroup(tls.X25519MLKEM768)},
				absentPrefixes: []string{ddtls.TagTLSAlert},
				cipher:         true,
			},
			{
				// a client that offers a hybrid but lands on a classical group
				name: "TLS-1.3-X25519MLKEM768-offered-X25519-chosen",
				serverCfg: func(c *tls.Config) {
					c.MinVersion, c.MaxVersion = tls.VersionTLS13, tls.VersionTLS13
					c.CurvePreferences = []tls.CurveID{tls.X25519}
				},
				clientCfg:      &tls.Config{CurvePreferences: []tls.CurveID{tls.X25519MLKEM768, tls.X25519}},
				group:          tls.X25519,
				mlkem:          true,
				present:        []string{version(tls.VersionTLS13), group(tls.X25519), offeredGroup(tls.X25519MLKEM768)},
				absentPrefixes: []string{ddtls.TagTLSAlert},
				cipher:         true,
			},
			{
				name:           "Protocol-Version-Alert",
				serverCfg:      func(c *tls.Config) { c.MinVersion, c.MaxVersion = tls.VersionTLS13, tls.VersionTLS13 },
				clientCfg:      &tls.Config{MinVersion: tls.VersionTLS12, MaxVersion: tls.VersionTLS12},
				rejected:       true,
				present:        []string{offered(tls.VersionTLS12), alert(tlsAlertProtocolVersion)},
				absentPrefixes: []string{ddtls.TagTLSVersion, ddtls.TagTLSCipherSuiteID},
			},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				if tt.mlkem {
					t.Setenv("GODEBUG", "tlsmlkem=1")
				}
				// every case has its own server, so it can't pass on another case's connection
				addr := startTLSServerWithConfig(t, 0, tt.serverCfg, nil)
				port := portOf(t, addr)

				conn, err := tracertestutil.DialTCP("tcp", addr)
				require.NoError(t, err)
				tracertestutil.SetTestDeadline(conn)
				tt.clientCfg.InsecureSkipVerify = true
				client := tls.Client(conn, tt.clientCfg)
				if tt.rejected {
					require.Error(t, client.Handshake(), "handshake should be rejected")
				} else {
					require.NoError(t, client.Handshake())
					if tt.group != 0 {
						require.Equal(t, tt.group, client.ConnectionState().CurveID, "negotiated group")
					}
					_, err = client.Write([]byte("ping"))
					require.NoError(t, err)
					_, err = io.ReadFull(client, make([]byte, 4))
					require.NoError(t, err)
				}
				conn.Close()

				// Over loopback the tracer sees both sides, and each must hold the tags of the whole handshake.
				var sides map[string]map[string]struct{}
				require.EventuallyWithT(t, func(ct *assert.CollectT) {
					sides = tlsTagsBySide(ct, tr, port)
					for _, side := range []string{"client", "server"} {
						tags, ok := sides[side]
						require.True(ct, ok, "couldn't find the %s side of the TLS connection on port %v", side, port)
						for _, tag := range tt.present {
							require.Contains(ct, tags, tag, "%s side", side)
						}
						require.Equal(ct, tt.cipher, hasCipherSuiteTag(tags), "%s side cipher suite tag presence, tags %v", side, tags)
					}
				}, 5*time.Second, 100*time.Millisecond)
				for side, tags := range sides {
					t.Logf("%s TLS tags: %v", side, slices.Sorted(maps.Keys(tags)))
					for tag := range tags {
						for _, prefix := range tt.absentPrefixes {
							require.False(t, strings.HasPrefix(tag, prefix), "unexpected tag %s on the %s side", tag, side)
						}
					}
				}
			})
		}
	})
}

// tlsTagsBySide returns the TLS tags of the client and server sides of the loopback connections to port
func tlsTagsBySide(ct *assert.CollectT, tr *Tracer, port uint16) map[string]map[string]struct{} {
	payload, cleanup := getConnections(ct, tr)
	defer cleanup()
	sides := make(map[string]map[string]struct{})
	for _, c := range payload.Conns {
		if !c.ProtocolStack.Contains(protocols.TLS) {
			continue
		}
		side := ""
		switch {
		case c.DPort == port:
			side = "client"
		case c.SPort == port:
			side = "server"
		default:
			continue
		}
		if sides[side] == nil {
			sides[side] = make(map[string]struct{})
		}
		maps.Copy(sides[side], c.TLSTags.GetDynamicTags())
	}
	return sides
}
