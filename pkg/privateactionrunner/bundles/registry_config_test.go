// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package privatebundles

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	par "github.com/DataDog/datadog-agent/pkg/privateactionrunner"
	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/adapters/config"
	parconfigmock "github.com/DataDog/datadog-agent/pkg/privateactionrunner/adapters/config/mock"
	remoteaction "github.com/DataDog/datadog-agent/pkg/privateactionrunner/bundles/remoteaction"
	"github.com/DataDog/datadog-agent/pkg/remoteconfig/state"
)

type testRCClient struct {
	handler func(map[string]state.RawConfig, func(string, state.ApplyStatus))
}

func (c *testRCClient) Subscribe(_ string, handler func(map[string]state.RawConfig, func(string, state.ApplyStatus))) {
	c.handler = handler
}

func (*testRCClient) GetConfigTUFProof(string) (state.ConfigTUFProof, bool) {
	return state.ConfigTUFProof{}, false
}

// This test runs against both registry implementations.
func TestRegistryConnectionUsesRunnerID(t *testing.T) {
	cfg := config.New(parconfigmock.New(map[string]any{
		par.URN: "urn:dd:apps:on-prem-runner:us1:42:runner",
	}))
	registry, err := NewRegistry(cfg, RegistryDeps{
		HTTPClient: http.DefaultClient,
		RCClient:   &testRCClient{},
	})
	require.NoError(t, err)
	bundle := registry.GetBundle("com.datadoghq.remoteaction")
	require.NotNil(t, bundle)
	action := bundle.GetAction("testConnection")
	require.NotNil(t, action)
	output, err := action.Run(context.Background(), nil, nil)
	require.NoError(t, err)
	result, ok := output.(*remoteaction.TestConnectionOutputs)
	require.True(t, ok)
	assert.True(t, result.Success)
	assert.Equal(t, "runner", result.AgentInfo.RunnerID)
}
