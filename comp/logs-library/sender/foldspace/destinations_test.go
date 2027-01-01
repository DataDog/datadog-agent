// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package foldspace

import (
	"bufio"
	"bytes"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	secretsnoopimpl "github.com/DataDog/datadog-agent/comp/core/secrets/noop-impl"
	"github.com/DataDog/datadog-agent/comp/logs/agent/config"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

func TestFactoryOrderMainThenAdditional(t *testing.T) {
	cfg := configmock.New(t)
	cfg.SetInTest("logs_config.foldspace.max_inflight_payloads", 32)
	cfg.SetInTest("logs_config.foldspace.pipeline_depth", 8)

	main := config.NewMockEndpointWithOptions(map[string]interface{}{"host": "main.example", "port": 443, "is_reliable": true})
	extra := config.NewMockEndpointWithOptions(map[string]interface{}{"host": "extra.example", "port": 443, "is_reliable": true})
	endpoints := config.NewMockEndpoints([]config.Endpoint{main, extra})
	endpoints.Main = main

	dest, err := BuildDestinationConfig(cfg, endpoints)
	require.NoError(t, err)
	require.Len(t, dest.Senders, 2)
	assert.Equal(t, SenderID(0), dest.Senders[0].ID)
	assert.Equal(t, "main.example:443", dest.Senders[0].Address)
	assert.Equal(t, SenderID(1), dest.Senders[1].ID)
	assert.Equal(t, "extra.example:443", dest.Senders[1].Address)
	assert.Equal(t, Reliable, dest.Senders[0].Class)
	assert.Equal(t, Reliable, dest.Senders[1].Class)
}

func TestCredentialStateFollowsDelegatedAuth(t *testing.T) {
	cfg := configmock.New(t)
	cfg.SetInTest("logs_config.foldspace.max_inflight_payloads", 32)
	cfg.SetInTest("logs_config.foldspace.pipeline_depth", 8)

	const directive = "DELA[some-org-uuid, aws]"
	main := config.NewEndpoint("0123456789abcdef", "api_key", "main.example", 443, config.EmptyPathPrefix, true)
	pending := config.NewEndpoint(directive, model.DelaLogsEndpointsKey, "awaiting.example", 443, config.EmptyPathPrefix, true)
	stranded := config.NewEndpoint(directive, "logs_config.api_key", "stranded.example", 443, config.EmptyPathPrefix, true)
	endpoints := config.NewMockEndpoints([]config.Endpoint{main, pending, stranded})
	endpoints.Main = main

	dest, err := BuildDestinationConfig(cfg, endpoints)
	require.NoError(t, err)
	transport := NewGRPCTransport(dest, secretsnoopimpl.NewComponent().Comp)

	for sender, want := range []struct{ ready, awaiting bool }{
		{ready: true},
		{awaiting: true},
		{},
	} {
		ready, awaiting := transport.CredentialState(SenderID(sender))
		assert.Equal(t, want.ready, ready, "sender %d ready", sender)
		assert.Equal(t, want.awaiting, awaiting, "sender %d awaiting", sender)
	}
	assert.Empty(t, dest.Senders[1].APIKey(), "a pending directive is never sent as a key")

	var _ CredentialGate = transport
	ready, awaiting := (&GRPCTransport{specs: []SenderSpec{{}}}).CredentialState(0)
	assert.True(t, ready, "a sender with no credential state is always ready")
	assert.False(t, awaiting)
}

func TestUnreliableExtra(t *testing.T) {
	cfg := configmock.New(t)
	cfg.SetInTest("logs_config.foldspace.max_inflight_payloads", 32)
	cfg.SetInTest("logs_config.foldspace.pipeline_depth", 8)

	main := config.NewMockEndpointWithOptions(map[string]interface{}{"host": "main.example", "port": 443, "is_reliable": true})
	extra := config.NewMockEndpointWithOptions(map[string]interface{}{"host": "extra.example", "port": 443, "is_reliable": false})
	endpoints := config.NewMockEndpoints([]config.Endpoint{main, extra})
	endpoints.Main = main

	dest, err := BuildDestinationConfig(cfg, endpoints)
	require.NoError(t, err)
	require.Len(t, dest.Senders, 2)
	assert.Equal(t, Reliable, dest.Senders[0].Class)
	assert.Equal(t, Unreliable, dest.Senders[1].Class)
}

func TestMRFSenderReinstated(t *testing.T) {
	cfg := configmock.New(t)
	cfg.SetInTest("logs_config.foldspace.max_inflight_payloads", 32)
	cfg.SetInTest("logs_config.foldspace.pipeline_depth", 8)

	main := config.NewMockEndpointWithOptions(map[string]interface{}{"host": "main.example", "port": 443, "is_reliable": true})
	mrf := config.NewMockEndpointWithOptions(map[string]interface{}{"host": "mrf.example", "port": 443, "is_reliable": true})
	mrf.IsMRF = true
	endpoints := config.NewMockEndpoints([]config.Endpoint{main, mrf})
	endpoints.Main = main

	dest, err := BuildDestinationConfig(cfg, endpoints)
	require.NoError(t, err)
	require.Len(t, dest.Senders, 2)
	assert.Equal(t, "main.example:443", dest.Senders[0].Address)
	assert.False(t, dest.Senders[0].IsMRF)
	assert.Equal(t, "mrf.example:443", dest.Senders[1].Address)
	assert.True(t, dest.Senders[1].IsMRF)
}

func TestWindowingRejected(t *testing.T) {
	cfg := configmock.New(t)
	cfg.SetInTest("logs_config.foldspace.max_inflight_payloads", 4)
	cfg.SetInTest("logs_config.foldspace.pipeline_depth", 8)

	main := config.NewMockEndpointWithOptions(map[string]interface{}{"host": "main.example", "port": 443})
	extra := config.NewMockEndpointWithOptions(map[string]interface{}{"host": "extra.example", "port": 443})
	endpoints := config.NewMockEndpoints([]config.Endpoint{main, extra})
	endpoints.Main = main

	_, err := BuildDestinationConfig(cfg, endpoints)
	require.Error(t, err)
	var window ErrWindowing
	require.ErrorAs(t, err, &window)
	assert.Equal(t, 2, window.Senders)
	assert.Equal(t, 8, window.PipelineDepth)
	assert.Equal(t, maxOpenBuffers, window.OpenBuffers)
	assert.Equal(t, 4, window.MaxInflight)
}

// TestWindowingCountsOpenBuffers checks that a bound holding every sender's
// window but not the open buffers beside them is refused, since the library
// counts each open buffer against max_inflight_payloads.
func TestWindowingCountsOpenBuffers(t *testing.T) {
	cfg := configmock.New(t)
	cfg.SetInTest("logs_config.foldspace.max_inflight_payloads", 16)
	cfg.SetInTest("logs_config.foldspace.pipeline_depth", 8)

	main := config.NewMockEndpointWithOptions(map[string]interface{}{"host": "main.example", "port": 443})
	extra := config.NewMockEndpointWithOptions(map[string]interface{}{"host": "extra.example", "port": 443})
	endpoints := config.NewMockEndpoints([]config.Endpoint{main, extra})
	endpoints.Main = main

	_, err := BuildDestinationConfig(cfg, endpoints)
	var window ErrWindowing
	require.ErrorAs(t, err, &window)
	assert.Equal(t, 16, window.MaxInflight)
}

// TestInflightSizedFromSenders checks that an unset max_inflight_payloads
// becomes exactly every sender's window plus the open buffers, and that the
// open-buffer pool reaches the core config.
func TestInflightSizedFromSenders(t *testing.T) {
	cfg := configmock.New(t)
	cfg.SetInTest("logs_config.foldspace.pipeline_depth", 8)

	main := config.NewMockEndpointWithOptions(map[string]interface{}{"host": "main.example", "port": 443})
	extra := config.NewMockEndpointWithOptions(map[string]interface{}{"host": "extra.example", "port": 443})
	endpoints := config.NewMockEndpoints([]config.Endpoint{main, extra})
	endpoints.Main = main

	dest, err := BuildDestinationConfig(cfg, endpoints)
	require.NoError(t, err)
	assert.Equal(t, 2*8+maxOpenBuffers, dest.Core.MaxInflightPayloads)
	assert.Equal(t, maxOpenBuffers, dest.Core.MaxOpenBuffers)
}

func TestDDURLOverridesMainOnly(t *testing.T) {
	cfg := configmock.New(t)
	cfg.SetInTest("logs_config.foldspace.max_inflight_payloads", 32)
	cfg.SetInTest("logs_config.foldspace.pipeline_depth", 8)
	cfg.SetInTest("logs_config.foldspace.dd_url", "foldspace.internal:9999")

	main := config.NewMockEndpointWithOptions(map[string]interface{}{"host": "main.example", "port": 443})
	extra := config.NewMockEndpointWithOptions(map[string]interface{}{"host": "extra.example", "port": 443})
	endpoints := config.NewMockEndpoints([]config.Endpoint{main, extra})
	endpoints.Main = main

	dest, err := BuildDestinationConfig(cfg, endpoints)
	require.NoError(t, err)
	assert.Equal(t, "foldspace.internal:9999", dest.Senders[0].Address)
	assert.Equal(t, "extra.example:443", dest.Senders[1].Address)
}

// Intake routing hands the builder endpoints whose hosts it has moved. Foldspace
// dials the routed hosts with the endpoints' own keys, a routed port of 0 is the
// HTTPS default, and foldspace.dd_url still decides the main host.
func TestIntakeRoutingMovesSenders(t *testing.T) {
	cfg := configmock.New(t)
	cfg.SetInTest("logs_config.foldspace.max_inflight_payloads", 32)
	cfg.SetInTest("logs_config.foldspace.pipeline_depth", 8)

	main := config.NewEndpoint("0123456789abcdef", "api_key", "main.example", 443, config.EmptyPathPrefix, true)
	extra := config.NewEndpoint("fedcba9876543210", "api_key", "extra.example", 443, config.EmptyPathPrefix, true)
	endpoints := config.NewMockEndpoints([]config.Endpoint{main, extra})
	endpoints.Main = main
	routed := endpoints.WithHostOverrides(map[int]config.HostOverride{
		0: {Host: "routed-main.example", Port: 8443},
		1: {Host: "routed-extra.example"},
	})

	dest, err := BuildDestinationConfig(cfg, routed)
	require.NoError(t, err)
	require.Len(t, dest.Senders, 2)
	assert.Equal(t, "routed-main.example:8443", dest.Senders[0].Address)
	assert.Equal(t, "routed-extra.example:443", dest.Senders[1].Address)
	assert.Equal(t, "0123456789abcdef", dest.Senders[0].APIKey())
	assert.Equal(t, "fedcba9876543210", dest.Senders[1].APIKey())

	cfg.SetInTest("logs_config.foldspace.dd_url", "foldspace.internal:9999")
	dest, err = BuildDestinationConfig(cfg, routed)
	require.NoError(t, err)
	assert.Equal(t, "foldspace.internal:9999", dest.Senders[0].Address)
	assert.Equal(t, "routed-extra.example:443", dest.Senders[1].Address)
}

func TestGRPCMethod(t *testing.T) {
	build := func(t *testing.T, method *string) (*DestinationConfig, error) {
		cfg := configmock.New(t)
		cfg.SetInTest("logs_config.foldspace.max_inflight_payloads", 32)
		cfg.SetInTest("logs_config.foldspace.pipeline_depth", 8)
		if method != nil {
			cfg.SetInTest("logs_config.foldspace.grpc_method", *method)
		}
		main := config.NewMockEndpointWithOptions(map[string]interface{}{"host": "main.example", "port": 443})
		endpoints := config.NewMockEndpoints([]config.Endpoint{main})
		endpoints.Main = main
		return BuildDestinationConfig(cfg, endpoints)
	}
	ptr := func(s string) *string { return &s }

	t.Run("default", func(t *testing.T) {
		dest, err := build(t, nil)
		require.NoError(t, err)
		assert.Equal(t, statefulStreamFullMethod, dest.StreamMethod)
	})
	t.Run("empty selects the default", func(t *testing.T) {
		dest, err := build(t, ptr("  "))
		require.NoError(t, err)
		assert.Equal(t, statefulStreamFullMethod, dest.StreamMethod)
	})
	t.Run("override", func(t *testing.T) {
		dest, err := build(t, ptr(" /datadog.intake.stateful.StatefulLogsService/LogsStream "))
		require.NoError(t, err)
		assert.Equal(t, "/datadog.intake.stateful.StatefulLogsService/LogsStream", dest.StreamMethod)
	})
	for _, bad := range []string{
		"datadog.intake.stateful.StatefulLogsService/LogsStream",
		"/datadog.intake.stateful.StatefulLogsService",
		"/datadog.intake.stateful.StatefulLogsService/",
		"//LogsStream",
		"/a/b/c",
	} {
		t.Run("rejects "+bad, func(t *testing.T) {
			_, err := build(t, ptr(bad))
			require.Error(t, err)
			assert.Contains(t, err.Error(), "logs_config.foldspace.grpc_method")
		})
	}
}

func TestStreamLifetimeIgnoresConnectionReset(t *testing.T) {
	build := func(t *testing.T, reset time.Duration) time.Duration {
		cfg := configmock.New(t)
		cfg.SetInTest("logs_config.foldspace.max_inflight_payloads", 32)
		cfg.SetInTest("logs_config.foldspace.pipeline_depth", 8)

		main := config.NewMockEndpointWithOptions(map[string]interface{}{
			"host": "main.example", "port": 443, "is_reliable": true,
		})
		main.ConnectionResetInterval = reset
		endpoints := config.NewMockEndpoints([]config.Endpoint{main})
		endpoints.Main = main

		dest, err := BuildDestinationConfig(cfg, endpoints)
		require.NoError(t, err)
		return dest.Core.StreamLifetime
	}

	// connection_reset_interval governs HTTP connection recycling, which shares
	// neither its cost nor its bound with ending an interning epoch. Whatever it
	// is set to, the default stream lifetime is the library's.
	assert.Equal(t, defaultStreamLifetime, build(t, 0))
	assert.Equal(t, defaultStreamLifetime, build(t, 30*time.Second))
	assert.Equal(t, defaultStreamLifetime, build(t, 900*time.Second))
}

func TestStreamLifetimeConfigured(t *testing.T) {
	for _, tc := range []struct {
		value string
		want  time.Duration
	}{
		{"15m", 15 * time.Minute},
		{"90s", 90 * time.Second},
		{"299.7s", 299700 * time.Millisecond},
		{"299700000000ns", 299700 * time.Millisecond},
	} {
		t.Run(tc.value, func(t *testing.T) {
			cfg := configmock.New(t)
			cfg.SetInTest("logs_config.foldspace.stream_lifetime", tc.value)
			main := config.NewMockEndpointWithOptions(map[string]interface{}{"host": "main.example", "port": 443})
			main.ConnectionResetInterval = 30 * time.Second
			endpoints := config.NewMockEndpoints([]config.Endpoint{main})
			endpoints.Main = main
			dest, err := BuildDestinationConfig(cfg, endpoints)
			require.NoError(t, err)
			assert.Equal(t, tc.want, dest.Core.StreamLifetime)
			assert.Equal(t, 30*time.Second, main.ConnectionResetInterval)
		})
	}
}

// Zero must never reach the library, where it means rotate on every open
// rather than the default, so anything but a positive duration with units is
// rejected instead of silently replaced.
func TestStreamLifetimeInvalid(t *testing.T) {
	for _, value := range []string{"", "0", "0s", "-1s", "900", "NaN", "bogus", "999999999999999999h"} {
		t.Run(value, func(t *testing.T) {
			cfg := configmock.New(t)
			cfg.SetInTest("logs_config.foldspace.stream_lifetime", value)
			main := config.NewMockEndpointWithOptions(map[string]interface{}{"host": "main.example", "port": 443})
			endpoints := config.NewMockEndpoints([]config.Endpoint{main})
			endpoints.Main = main
			dest, err := BuildDestinationConfig(cfg, endpoints)
			require.Error(t, err)
			assert.Nil(t, dest)
			assert.Contains(t, err.Error(), "logs_config.foldspace.stream_lifetime")
		})
	}
}

// The library refuses a payload ceiling above the protocol's batch cap, so a
// larger batch_max_content_size is held to the cap rather than failing the
// core's construction.
func TestMaxPayloadHeldToProtocolCap(t *testing.T) {
	for _, tc := range []struct {
		configured, want int
	}{
		{0, 1024 * 1024},
		{5_000_000, 5_000_000},
		{maxProtocolBatchBytes, maxProtocolBatchBytes},
		{10 * 1024 * 1024, maxProtocolBatchBytes},
	} {
		cfg := configmock.New(t)
		main := config.NewMockEndpointWithOptions(map[string]interface{}{"host": "main.example", "port": 443})
		endpoints := config.NewMockEndpoints([]config.Endpoint{main})
		endpoints.Main = main
		endpoints.BatchMaxContentSize = tc.configured
		dest, err := BuildDestinationConfig(cfg, endpoints)
		require.NoError(t, err)
		assert.Equal(t, tc.want, dest.Core.MaxPayloadBytes, "batch_max_content_size %d", tc.configured)
	}
}

// The library is never told the state the intake grants: it sizes its tables
// and retraction budget for the protocol's 10 MiB limit. Unset, the request
// asks for that limit, so an intake that holds a stream to what it asked for
// cannot end streams the library considers within bounds.
func TestStateRequestDefaultsToProtocolLimit(t *testing.T) {
	for _, tc := range []struct {
		name       string
		configured int
		want       int
	}{
		{"schema default", -1, 10 * 1024 * 1024},
		{"zero", 0, 10 * 1024 * 1024},
		{"configured", 4096, 4096},
		{"intake maximum", 20 * 1024 * 1024, 20 * 1024 * 1024},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := configmock.New(t)
			if tc.configured >= 0 {
				cfg.SetInTest("logs_config.foldspace.state_request_bytes", tc.configured)
			}
			main := config.NewMockEndpointWithOptions(map[string]interface{}{"host": "main.example", "port": 443})
			endpoints := config.NewMockEndpoints([]config.Endpoint{main})
			endpoints.Main = main
			dest, err := BuildDestinationConfig(cfg, endpoints)
			require.NoError(t, err)
			assert.Equal(t, tc.want, dest.StateRequestBytes)
			assert.Equal(t, tc.want, NewGRPCTransport(dest, nil).state)
		})
	}
}

func TestStreamTimeouts(t *testing.T) {
	build := func(t *testing.T, settings map[string]interface{}) *DestinationConfig {
		t.Helper()
		cfg := configmock.New(t)
		cfg.SetInTest("logs_config.foldspace.max_inflight_payloads", 32)
		cfg.SetInTest("logs_config.foldspace.pipeline_depth", 8)
		for k, v := range settings {
			cfg.SetInTest(k, v)
		}
		main := config.NewMockEndpointWithOptions(map[string]interface{}{"host": "main.example", "port": 443})
		endpoints := config.NewMockEndpoints([]config.Endpoint{main})
		endpoints.Main = main
		dest, err := BuildDestinationConfig(cfg, endpoints)
		require.NoError(t, err)
		return dest
	}

	t.Run("defaults", func(t *testing.T) {
		dest := build(t, nil)
		assert.Equal(t, defaultKeepaliveTime, dest.KeepaliveTime)
		assert.Equal(t, defaultKeepaliveTimeout, dest.KeepaliveTimeout)
		assert.Equal(t, defaultAckTimeout, dest.AckTimeout)
	})

	t.Run("configured", func(t *testing.T) {
		dest := build(t, map[string]interface{}{
			"logs_config.http_timeout":                30,
			"logs_config.foldspace.keepalive_time":    "10m",
			"logs_config.foldspace.keepalive_timeout": "45s",
			"logs_config.foldspace.ack_timeout":       "2m",
		})
		assert.Equal(t, 30*time.Second, dest.ConnectTimeout)
		assert.Equal(t, 30*time.Second, dest.SendTimeout)
		assert.Equal(t, 10*time.Minute, dest.KeepaliveTime)
		assert.Equal(t, 45*time.Second, dest.KeepaliveTimeout)
		assert.Equal(t, 2*time.Minute, dest.AckTimeout)
	})
}

func TestCompressionKind(t *testing.T) {
	build := func(t *testing.T, kind string) (*DestinationConfig, error) {
		cfg := configmock.New(t)
		if kind != "" {
			cfg.SetInTest("logs_config.foldspace.compression_kind", kind)
		}
		main := config.NewMockEndpointWithOptions(map[string]interface{}{"host": "main.example", "port": 443})
		main.UseCompression = true
		main.CompressionKind = "zstd"
		main.CompressionLevel = 3
		endpoints := config.NewMockEndpoints([]config.Endpoint{main})
		endpoints.Main = main
		return BuildDestinationConfig(cfg, endpoints)
	}

	t.Run("empty follows logs_config compression", func(t *testing.T) {
		dest, err := build(t, "")
		require.NoError(t, err)
		assert.Equal(t, Zstd, dest.Core.Compression)
		assert.Equal(t, 3, dest.Core.ZstdLevel)
	})
	for _, kind := range []string{"jsplit", " JSplit "} {
		t.Run(kind, func(t *testing.T) {
			dest, err := build(t, kind)
			require.NoError(t, err)
			assert.Equal(t, JSplit, dest.Core.Compression)
			assert.Zero(t, dest.Core.ZstdLevel)
		})
	}
	for _, kind := range []string{"jsplit-stream", " JSplit-Stream "} {
		t.Run(kind, func(t *testing.T) {
			dest, err := build(t, kind)
			require.NoError(t, err)
			assert.Equal(t, JSplitStream, dest.Core.Compression)
			assert.Zero(t, dest.Core.ZstdLevel)
			assert.Equal(t, "fs-jsplit-stream;w=20;u=92682", NewGRPCTransport(dest, nil).enc)
		})
	}
	for _, kind := range []string{"zstd", "gzip", "bogus", "jsplit_stream", "fs-jsplit-stream"} {
		t.Run(kind, func(t *testing.T) {
			dest, err := build(t, kind)
			require.ErrorContains(t, err, `logs_config.foldspace.compression_kind must be empty, "jsplit" or "jsplit-stream"`)
			assert.Nil(t, dest)
		})
	}
}

// Under jsplit-stream, the state keys left unset take the settings
// foldspace-internal#232 measured it at: 3 MiB of stream state with 256 KiB
// and 768 KiB table budgets, on 15-minute streams. No other kind changes its
// defaults.
func TestJSplitStreamStateDefaults(t *testing.T) {
	for _, tc := range []struct {
		name     string
		kind     string
		state    int
		core     [2]int
		reported [2]int
	}{
		{"empty", "", 10 * 1024 * 1024, [2]int{0, 0}, [2]int{libraryDictionaryBudget, libraryPatternBudget}},
		{"jsplit", "jsplit", 10 * 1024 * 1024, [2]int{0, 0}, [2]int{libraryDictionaryBudget, libraryPatternBudget}},
		{"jsplit-stream", "jsplit-stream", 3145728, [2]int{262144, 786432}, [2]int{262144, 786432}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := configmock.New(t)
			if tc.kind != "" {
				cfg.SetInTest(compressionKindKey, tc.kind)
			}
			dest, logs := buildLogged(t, cfg, singleEndpoint())
			assert.Equal(t, tc.state, dest.StateRequestBytes)
			assert.Equal(t, tc.state, NewGRPCTransport(dest, nil).state)
			assert.Equal(t, tc.core[0], dest.Core.DictionaryBudgetBytes)
			assert.Equal(t, tc.core[1], dest.Core.PatternBudgetBytes)
			assert.Equal(t, tc.reported[0], dest.Budgets.DictionaryBytes)
			assert.Equal(t, tc.reported[1], dest.Budgets.PatternBytes)
			assert.Equal(t, tc.state, dest.Budgets.StateRequestBytes)
			assert.Equal(t, 15*time.Minute, dest.Core.StreamLifetime)
			assert.NotContains(t, logs, "[WARN]", "a kind's own defaults are not warned about")
		})
	}
}

// The benchmark sets the kind through the environment, as the Agent image
// reads it.
func TestJSplitStreamFromEnv(t *testing.T) {
	t.Setenv("DD_LOGS_CONFIG_FOLDSPACE_COMPRESSION_KIND", "jsplit-stream")
	dest, err := BuildDestinationConfig(configmock.New(t), singleEndpoint())
	require.NoError(t, err)
	assert.Equal(t, JSplitStream, dest.Core.Compression)
	assert.Equal(t, 3145728, dest.StateRequestBytes)
	assert.Equal(t, 262144, dest.Core.DictionaryBudgetBytes)
	assert.Equal(t, 786432, dest.Core.PatternBudgetBytes)
}

// A state key that is set wins over jsplit-stream's default, and a budget set
// to zero still means the library's own.
func TestJSplitStreamConfiguredStateWins(t *testing.T) {
	cfg := configmock.New(t)
	cfg.SetInTest(compressionKindKey, "jsplit-stream")
	cfg.SetInTest(stateRequestKey, 10*1024*1024)
	cfg.SetInTest(dictionaryBudgetKey, 0)
	cfg.SetInTest(patternBudgetKey, 2*1024*1024)
	dest, _ := buildLogged(t, cfg, singleEndpoint())
	assert.Equal(t, 10*1024*1024, dest.StateRequestBytes)
	assert.Zero(t, dest.Core.DictionaryBudgetBytes)
	assert.Equal(t, libraryDictionaryBudget, dest.Budgets.DictionaryBytes)
	assert.Equal(t, 2*1024*1024, dest.Core.PatternBudgetBytes)
}

// Under jsplit-stream a negative budget falls back to the kind's default, not
// the library's, and a state request of zero to its 3 MiB.
func TestJSplitStreamOutOfRangeFallsBackToItsDefaults(t *testing.T) {
	cfg := configmock.New(t)
	cfg.SetInTest(compressionKindKey, "jsplit-stream")
	cfg.SetInTest(stateRequestKey, 0)
	cfg.SetInTest(dictionaryBudgetKey, -1)
	cfg.SetInTest(patternBudgetKey, -1)
	dest, logs := buildLogged(t, cfg, singleEndpoint())
	assert.Equal(t, 3145728, dest.StateRequestBytes)
	assert.Equal(t, 262144, dest.Core.DictionaryBudgetBytes)
	assert.Equal(t, 786432, dest.Core.PatternBudgetBytes)
	assert.Contains(t, logs, "[WARN] "+dictionaryBudgetKey+" is -1; a budget cannot be negative, so the 262144 byte default for "+compressionKindKey+" applies")
	assert.Contains(t, logs, "[WARN] "+patternBudgetKey+" is -1; a budget cannot be negative, so the 786432 byte default for "+compressionKindKey+" applies")
}

func TestCompressionKindEnvOverride(t *testing.T) {
	t.Setenv("DD_LOGS_CONFIG_FOLDSPACE_COMPRESSION_KIND", "jsplit")
	cfg := configmock.New(t)
	main := config.NewMockEndpointWithOptions(map[string]interface{}{"host": "main.example", "port": 443})
	endpoints := config.NewMockEndpoints([]config.Endpoint{main})
	endpoints.Main = main
	dest, err := BuildDestinationConfig(cfg, endpoints)
	require.NoError(t, err)
	assert.Equal(t, JSplit, dest.Core.Compression)
}

func TestStreamLifetimeEnvOverride(t *testing.T) {
	t.Setenv("DD_LOGS_CONFIG_FOLDSPACE_STREAM_LIFETIME", "90s")
	cfg := configmock.New(t)
	main := config.NewMockEndpointWithOptions(map[string]interface{}{"host": "main.example", "port": 443})
	endpoints := config.NewMockEndpoints([]config.Endpoint{main})
	endpoints.Main = main
	dest, err := BuildDestinationConfig(cfg, endpoints)
	require.NoError(t, err)
	assert.Equal(t, 90*time.Second, dest.Core.StreamLifetime)
}

func singleEndpoint() *config.Endpoints {
	main := config.NewMockEndpointWithOptions(map[string]interface{}{"host": "main.example", "port": 443})
	endpoints := config.NewMockEndpoints([]config.Endpoint{main})
	endpoints.Main = main
	return endpoints
}

func TestExtraHeadersDefaultEmpty(t *testing.T) {
	dest, err := BuildDestinationConfig(configmock.New(t), singleEndpoint())
	require.NoError(t, err)
	assert.Empty(t, dest.ExtraHeaders)
}

func TestExtraHeadersConfigured(t *testing.T) {
	cfg := configmock.New(t)
	cfg.SetInTest("logs_config.foldspace.extra_headers", map[string]string{"X-DD-Logs-Shadow": "true", "x-dd-run": "a b.c"})
	dest, err := BuildDestinationConfig(cfg, singleEndpoint())
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"x-dd-logs-shadow": "true", "x-dd-run": "a b.c"}, dest.ExtraHeaders)
}

func TestExtraHeadersEnvOverride(t *testing.T) {
	t.Setenv("DD_LOGS_CONFIG_FOLDSPACE_EXTRA_HEADERS", `{"x-dd-logs-shadow":"true"}`)
	dest, err := BuildDestinationConfig(configmock.New(t), singleEndpoint())
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"x-dd-logs-shadow": "true"}, dest.ExtraHeaders)
}

func TestExtraHeadersInvalid(t *testing.T) {
	for name, headers := range map[string]map[string]string{
		"empty name":       {" ": "v"},
		"illegal char":     {"x dd": "v"},
		"pseudo header":    {":authority": "v"},
		"grpc prefix":      {"grpc-timeout": "1S"},
		"binary suffix":    {"x-trace-bin": "v"},
		"agent header":     {"DD-API-Key": "k"},
		"routing header":   {"x-dd-logs-routing": "http"},
		"http2 header":     {"connection": "close"},
		"case duplicate":   {"x-a": "1", "X-A": "2"},
		"non-ascii value":  {"x-a": "é"},
		"control in value": {"x-a": "a\nb"},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := configmock.New(t)
			cfg.SetInTest("logs_config.foldspace.extra_headers", headers)
			_, err := BuildDestinationConfig(cfg, singleEndpoint())
			require.Error(t, err)
			assert.Contains(t, err.Error(), "logs_config.foldspace.extra_headers")
		})
	}
}

// captureLogs returns what the Agent logger emitted at info and above while fn
// ran, one "[LEVEL] message" line per entry.
func captureLogs(t *testing.T, fn func()) string {
	t.Helper()
	var buf bytes.Buffer
	w := bufio.NewWriter(&buf)
	logger, err := log.LoggerFromWriterWithMinLevelAndLvlMsgFormat(w, log.InfoLvl)
	require.NoError(t, err)
	previous := log.Default()
	t.Cleanup(func() { log.SetupLogger(previous, "debug") })
	log.SetupLogger(logger, "info")
	fn()
	require.NoError(t, w.Flush())
	return buf.String()
}

// buildLogged builds the destination config and returns what it logged.
func buildLogged(t *testing.T, cfg model.Reader, endpoints *config.Endpoints) (*DestinationConfig, string) {
	t.Helper()
	var dest *DestinationConfig
	logs := captureLogs(t, func() {
		var err error
		dest, err = BuildDestinationConfig(cfg, endpoints)
		require.NoError(t, err)
	})
	return dest, logs
}

// Unset, the budgets are the library's own: the core is told nothing, and the
// expvar reports the defaults it keeps.
func TestStateBudgetsDefaultToLibrary(t *testing.T) {
	dest, logs := buildLogged(t, configmock.New(t), singleEndpoint())
	assert.Zero(t, dest.Core.DictionaryBudgetBytes)
	assert.Zero(t, dest.Core.PatternBudgetBytes)
	assert.Equal(t, StateBudgets{
		DictionaryBytes:   1280 * 1024,
		PatternBytes:      4352 * 1024,
		RetractionBytes:   2 * 1024 * 1024,
		MaxPayloadBytes:   1000000,
		StateRequestBytes: 10 * 1024 * 1024,
		PeakStateBytes:    (1280+4352)*1024 + 1000000,
	}, dest.Budgets)
	assert.NotContains(t, logs, "[WARN]")
}

func TestStateBudgetsConfigured(t *testing.T) {
	cfg := configmock.New(t)
	cfg.SetInTest(dictionaryBudgetKey, 4*1024*1024)
	cfg.SetInTest(patternBudgetKey, 8*1024*1024)
	cfg.SetInTest(stateRequestKey, 20*1024*1024)
	dest, logs := buildLogged(t, cfg, singleEndpoint())
	assert.Equal(t, 4*1024*1024, dest.Core.DictionaryBudgetBytes)
	assert.Equal(t, 8*1024*1024, dest.Core.PatternBudgetBytes)
	assert.Equal(t, 20*1024*1024, dest.StateRequestBytes)
	assert.Equal(t, StateBudgets{
		DictionaryBytes:   4 * 1024 * 1024,
		PatternBytes:      8 * 1024 * 1024,
		RetractionBytes:   2 * 1024 * 1024,
		MaxPayloadBytes:   1000000,
		StateRequestBytes: 20 * 1024 * 1024,
		PeakStateBytes:    12*1024*1024 + 1000000,
	}, dest.Budgets)
	assert.NotContains(t, logs, "[WARN]", "the peak fits the request")
}

func TestStateBudgetsFromEnv(t *testing.T) {
	t.Setenv("DD_LOGS_CONFIG_FOLDSPACE_DICTIONARY_BUDGET_BYTES", "2097152")
	t.Setenv("DD_LOGS_CONFIG_FOLDSPACE_PATTERN_BUDGET_BYTES", "6291456")
	t.Setenv("DD_LOGS_CONFIG_FOLDSPACE_STATE_REQUEST_BYTES", "16777216")
	dest, logs := buildLogged(t, configmock.New(t), singleEndpoint())
	assert.Equal(t, 2*1024*1024, dest.Core.DictionaryBudgetBytes)
	assert.Equal(t, 6*1024*1024, dest.Core.PatternBudgetBytes)
	assert.Equal(t, 16*1024*1024, dest.StateRequestBytes)
	assert.Equal(t, 2*1024*1024, dest.Budgets.DictionaryBytes)
	assert.Equal(t, 6*1024*1024, dest.Budgets.PatternBytes)
	assert.NotContains(t, logs, "[WARN]")
}

// A nonsensical budget is a warning rather than a reason to turn foldspace
// off: a negative one falls back to the library's default, and one past 64 MiB
// is held to 64 MiB.
func TestStateBudgetsOutOfRange(t *testing.T) {
	for _, tc := range []struct {
		name       string
		configured int
		core       int
		reported   func(defaultBudget int) int
		warning    string
	}{
		{"negative", -1, 0, func(d int) int { return d }, "a budget cannot be negative"},
		{"past the maximum", 128 * 1024 * 1024, 64 * 1024 * 1024, func(int) int { return 64 * 1024 * 1024 }, "held to the maximum"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := configmock.New(t)
			cfg.SetInTest(dictionaryBudgetKey, tc.configured)
			cfg.SetInTest(patternBudgetKey, tc.configured)
			cfg.SetInTest(stateRequestKey, 20*1024*1024)
			dest, logs := buildLogged(t, cfg, singleEndpoint())
			assert.Equal(t, tc.core, dest.Core.DictionaryBudgetBytes)
			assert.Equal(t, tc.core, dest.Core.PatternBudgetBytes)
			assert.Equal(t, tc.reported(libraryDictionaryBudget), dest.Budgets.DictionaryBytes)
			assert.Equal(t, tc.reported(libraryPatternBudget), dest.Budgets.PatternBytes)
			assert.Contains(t, logs, "[WARN] "+dictionaryBudgetKey)
			assert.Contains(t, logs, "[WARN] "+patternBudgetKey)
			assert.Contains(t, logs, tc.warning)
		})
	}
}

// The intake ends a stream whose state outgrows its grant, so a configuration
// whose peak state can pass state_request_bytes is warned about.
func TestStateBudgetsWarnWhenPeakPassesRequest(t *testing.T) {
	const mib = 1024 * 1024
	for _, tc := range []struct {
		name       string
		dictionary int
		pattern    int
		state      int
		payload    int
		warn       bool
	}{
		{name: "raised budgets at the default request", dictionary: 6 * mib, pattern: 4 * mib, warn: true},
		{name: "raised budgets and request", dictionary: 6 * mib, pattern: 4 * mib, state: 20 * mib},
		{name: "lowered request at the default budgets", state: 6 * mib, warn: true},
		// The retraction budget, not the tables, sets this peak: 2 MiB plus
		// the payload passes 2.5 MiB.
		{name: "small budgets under the retraction budget", dictionary: mib / 4, pattern: mib / 4, state: 5 * mib / 2, warn: true},
		// The library's defaults are sized in the intake's own measure, so a
		// default configuration is not warned about even where its upper bound,
		// with a 5 MB payload, passes 10 MiB.
		{name: "defaults with the largest payload", payload: 5000000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := configmock.New(t)
			if tc.dictionary > 0 {
				cfg.SetInTest(dictionaryBudgetKey, tc.dictionary)
			}
			if tc.pattern > 0 {
				cfg.SetInTest(patternBudgetKey, tc.pattern)
			}
			if tc.state > 0 {
				cfg.SetInTest(stateRequestKey, tc.state)
			}
			endpoints := singleEndpoint()
			if tc.payload > 0 {
				endpoints.BatchMaxContentSize = tc.payload
			}
			dest, logs := buildLogged(t, cfg, endpoints)
			if tc.payload > 0 {
				require.Greater(t, dest.Budgets.PeakStateBytes, dest.Budgets.StateRequestBytes)
			}
			if tc.warn {
				assert.Contains(t, logs, "[WARN] foldspace: a stream's intake state can reach")
				assert.Contains(t, logs, "STATE_TOO_LARGE")
			} else {
				assert.NotContains(t, logs, "[WARN]")
			}
			assert.Contains(t, logs, "[INFO] foldspace state budgets:")
		})
	}
}

// The intake grants up to 20 MiB. A larger request is still sent as
// configured, so an intake with a higher limit receives it, with a warning.
func TestStateRequestAboveIntakeMaximum(t *testing.T) {
	cfg := configmock.New(t)
	cfg.SetInTest(stateRequestKey, 32*1024*1024)
	dest, logs := buildLogged(t, cfg, singleEndpoint())
	assert.Equal(t, 32*1024*1024, dest.StateRequestBytes)
	assert.Equal(t, 32*1024*1024, NewGRPCTransport(dest, nil).state)
	assert.Contains(t, logs, "[WARN] "+stateRequestKey+" is 33554432 bytes, above the 20971520 the intake grants a stream")
}
