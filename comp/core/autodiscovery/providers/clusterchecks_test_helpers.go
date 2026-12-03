// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build test

package providers

import (
	"context"

	"github.com/DataDog/datadog-agent/pkg/util/clusteragent"
)

// NewClusterChecksConfigProviderForTest returns a cluster checks provider for the node agent nodeName, which gets its
// Cluster Agent client from getClient and sends its extra heartbeats until heartbeatCtx is done
func NewClusterChecksConfigProviderForTest(heartbeatCtx context.Context, nodeName string, getClient func() (clusteragent.DCAClientInterface, error)) *ClusterChecksConfigProvider {
	return newClusterChecksConfigProvider(heartbeatCtx, nodeName, getClient, nil)
}
