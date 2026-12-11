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
				absentPrefixes: []string{ddtls.TagTLSAlert},
				cipher:         true,
			},
			{
				name:           "TLS-1.3-X25519MLKEM768",
				serverCfg:      func(c *tls.Config) { c.MinVersion, c.MaxVersion = tls.VersionTLS13, tls.VersionTLS13 },
				clientCfg:      &tls.Config{CurvePreferences: []tls.CurveID{tls.X25519MLKEM768}},
				group:          tls.X25519MLKEM768,
				mlkem:          true,
				present:        []string{version(tls.VersionTLS13), offered(tls.VersionTLS12), offered(tls.VersionTLS13), group(tls.X25519MLKEM768)},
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

				// Over loopback the tracer sees both sides: the tags of both are checked, as each side's view holds them.
				found := false
				tags := make(map[string]struct{})
				require.EventuallyWithT(t, func(ct *assert.CollectT) {
					if connTags, ok := tlsLoopbackTags(ct, tr, port); ok {
						found = true
						maps.Copy(tags, connTags)
					}
					require.True(ct, found, "couldn't find TLS connection matching: port %v", port)
					for _, tag := range tt.present {
						require.Contains(ct, tags, tag)
					}
					require.Equal(ct, tt.cipher, hasCipherSuiteTag(tags), "cipher suite tag presence, tags %v", tags)
				}, 5*time.Second, 100*time.Millisecond)
				t.Logf("TLS tags: %v", slices.Sorted(maps.Keys(tags)))
				for tag := range tags {
					for _, prefix := range tt.absentPrefixes {
						require.False(t, strings.HasPrefix(tag, prefix), "unexpected tag %s", tag)
					}
				}
			})
		}
	})
}
