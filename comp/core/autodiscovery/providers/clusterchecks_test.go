// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package providers

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/clusteragent/clusterchecks/types"
	"github.com/DataDog/datadog-agent/pkg/util/clusteragent"
)

type statusRecordingDCAClient struct {
	clusteragent.DCAClientInterface
	statuses []types.NodeStatus
	reply    types.StatusResponse
}

func (c *statusRecordingDCAClient) PostClusterCheckStatus(_ context.Context, _ string, status types.NodeStatus) (types.StatusResponse, error) {
	c.statuses = append(c.statuses, status)
	return c.reply, nil
}

type recordingExchanger struct {
	report   *types.NamespaceLoadReport
	received []*types.NamespaceLoadReport
}

func (e *recordingExchanger) NamespaceLoadReport() *types.NamespaceLoadReport { return e.report }
func (e *recordingExchanger) SetClusterNamespaceLoad(r *types.NamespaceLoadReport) {
	e.received = append(e.received, r)
}

func newTestClusterChecksProvider(t *testing.T, client *statusRecordingDCAClient, exchanger types.NamespaceLoadExchanger) *ClusterChecksConfigProvider {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	getClient := func() (clusteragent.DCAClientInterface, error) { return client, nil }
	c := newClusterChecksConfigProvider(ctx, "runner", getClient, nil)
	c.getLoadExchanger = func() types.NamespaceLoadExchanger { return exchanger }
	c.lastNamespaceLoadReport = c.lastNamespaceLoadReport.AddDate(-1, 0, 0)
	return c
}

func TestIsUpToDateWithoutExchangerSendsNoNamespaceLoad(t *testing.T) {
	client := &statusRecordingDCAClient{reply: types.StatusResponse{IsUpToDate: true}}
	c := newTestClusterChecksProvider(t, client, nil)
	_, err := c.IsUpToDate(context.Background())
	require.NoError(t, err)
	for _, status := range client.statuses {
		require.Nil(t, status.NamespaceLoad)
	}
}

func TestIsUpToDateExchangesNamespaceLoadOncePerInterval(t *testing.T) {
	local := &types.NamespaceLoadReport{Kinds: map[string][]types.NamespaceLoad{"core/Pod": {{Namespace: "a", Objects: 1}}}}
	merged := &types.NamespaceLoadReport{Kinds: map[string][]types.NamespaceLoad{"core/Pod": {{Namespace: "a", Objects: 5}}}}
	client := &statusRecordingDCAClient{reply: types.StatusResponse{IsUpToDate: true, NamespaceLoad: merged}}
	exchanger := &recordingExchanger{report: local}
	c := newTestClusterChecksProvider(t, client, exchanger)
	client.statuses = nil

	_, err := c.IsUpToDate(context.Background())
	require.NoError(t, err)
	_, err = c.IsUpToDate(context.Background())
	require.NoError(t, err)

	require.Len(t, client.statuses, 2)
	require.Equal(t, local, client.statuses[0].NamespaceLoad)
	require.Nil(t, client.statuses[1].NamespaceLoad, "the load is sent at most once per interval")
	require.Equal(t, []*types.NamespaceLoadReport{merged}, exchanger.received)

	// An older Cluster Agent returns no merged load: the exchanger is told.
	client.reply.NamespaceLoad = nil
	c.lastNamespaceLoadReport = c.lastNamespaceLoadReport.Add(-namespaceLoadReportInterval)
	_, err = c.IsUpToDate(context.Background())
	require.NoError(t, err)
	require.Equal(t, []*types.NamespaceLoadReport{merged, nil}, exchanger.received)
}
