// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build test

package privateactionrunnerimpl

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"testing"

	coreconfig "github.com/DataDog/datadog-agent/comp/core/config"
	par "github.com/DataDog/datadog-agent/pkg/privateactionrunner"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/util"
	"github.com/DataDog/datadog-go/v5/statsd"
	"github.com/stretchr/testify/require"
)

func TestReadRunnerIdentity(t *testing.T) {
	private, public, err := util.GenerateKeys()
	require.NoError(t, err)
	encoded, err := json.Marshal(private)
	require.NoError(t, err)
	privateKey := base64.RawURLEncoding.EncodeToString(encoded)
	encoded, err = json.Marshal(public)
	require.NoError(t, err)
	publicKey := base64.RawURLEncoding.EncodeToString(encoded)
	urn := util.MakeRunnerURN("us1", 42, "runner-id")

	for _, tt := range []struct {
		name, urn, key, wantError string
		incomplete                bool
	}{
		{name: "missing identity", incomplete: true},
		{name: "missing key", urn: urn, incomplete: true},
		{name: "missing URN", key: privateKey, incomplete: true},
		{name: "complete", urn: urn, key: privateKey},
		{name: "malformed URN", urn: "invalid", wantError: "failed to parse URN"},
		{name: "malformed key", key: "invalid", wantError: "failed to decode"},
		{name: "public key", key: publicKey, wantError: "must contain an ECDSA private key"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := coreconfig.NewMockWithOverrides(t, map[string]any{par.URN: tt.urn, par.PrivateKey: tt.key})
			identity, err := readRunnerIdentity(cfg)
			if tt.wantError != "" {
				require.ErrorContains(t, err, tt.wantError)
				require.Nil(t, identity)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.incomplete, identity.incomplete())
			require.Equal(t, tt.urn, identity.urn)
			if tt.urn != "" {
				require.EqualValues(t, 42, identity.orgID)
				require.Equal(t, "runner-id", identity.runnerID)
			}
			if tt.key != "" {
				require.True(t, identity.privateKey.Equal(private.Key))
			}
		})
	}
}

func TestRunnerMetricsClient(t *testing.T) {
	provided := &statsd.NoOpClient{}
	for _, client := range []statsd.ClientInterface{nil, provided} {
		runner, err := NewPrivateActionRunner(context.Background(), coreconfig.NewMock(t), nil, nil, nil, nil, nil, nil, nil, nil, nil, client, nil, nil, nil)
		require.NoError(t, err)
		if client == nil {
			require.IsType(t, &statsd.NoOpClient{}, runner.metricsClient)
		} else {
			require.Same(t, provided, runner.metricsClient)
		}
	}
}
