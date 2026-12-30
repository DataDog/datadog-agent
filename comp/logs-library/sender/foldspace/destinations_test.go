// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package foldspace

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	secretsnoopimpl "github.com/DataDog/datadog-agent/comp/core/secrets/noop-impl"
	"github.com/DataDog/datadog-agent/comp/logs/agent/config"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/config/model"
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
	for _, kind := range []string{"zstd", "gzip", "bogus"} {
		t.Run(kind, func(t *testing.T) {
			dest, err := build(t, kind)
			require.ErrorContains(t, err, "logs_config.foldspace.compression_kind")
			assert.Nil(t, dest)
		})
	}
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
