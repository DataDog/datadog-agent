// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubelet

package providers

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/integration"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/clusterchecks/types"
	"github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/config/setup/constants" //nolint:depguard // Provider configuration type only.
	"github.com/DataDog/datadog-agent/pkg/util/clusteragent"
)

type fakeEndpointsDCAClient struct {
	clusteragent.DCAClientInterface
	nodeNames []string
}

func (f *fakeEndpointsDCAClient) GetEndpointsCheckConfigs(_ context.Context, nodeName string) (types.ConfigResponse, error) {
	f.nodeNames = append(f.nodeNames, nodeName)
	return types.ConfigResponse{
		Configs: []integration.Config{{Name: "http_check"}},
	}, nil
}

// The node name can't be resolved when the Agent starts (for example, the
// kubelet isn't reachable yet). The provider must still be created, and
// Collect must resolve the node name once it's available.
func TestEndpointsChecksNodeNameRetried(t *testing.T) {
	cfg := mock.New(t)
	cfg.SetInTest("cloud_foundry", true)
	cfg.SetInTest("bosh_id", "")

	provider, err := NewEndpointsChecksConfigProvider(&constants.ConfigurationProviders{}, nil)
	require.NoError(t, err)
	c := provider.(*EndpointsChecksConfigProvider)
	dca := &fakeEndpointsDCAClient{}
	c.dcaClient = dca

	_, err = c.Collect(context.Background())
	assert.Error(t, err)
	assert.Empty(t, dca.nodeNames)

	cfg.SetInTest("bosh_id", "node-1")
	configs, err := c.Collect(context.Background())
	require.NoError(t, err)
	assert.Equal(t, []string{"node-1"}, dca.nodeNames)
	assert.Len(t, configs, 1)
}
