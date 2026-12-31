// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubelet

package hostinfo

import (
	"context"
	"testing"

	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	model "github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/util/clusteragent"
	k "github.com/DataDog/datadog-agent/pkg/util/kubernetes/kubelet"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

type kubeUtilMock struct {
	k.KubeUtilInterface
	mock.Mock
}

//nolint:revive // TODO(CAPP) Fix revive linter
func (m *kubeUtilMock) GetNodename(ctx context.Context) (string, error) {
	args := m.Called()
	return args.String(0), args.Error(1)
}

func TestNodeInfo_GetNodeClusterNameLabel(t *testing.T) {
	tests := []struct {
		name               string
		ctx                context.Context
		currentClusterName string
		mockClientFunc     func(*kubeUtilMock)
		mockConfFunc       func(conf model.Config)
		nodeLabels         map[string]string
		want               string
		wantErr            bool
	}{
		{
			name: "cluster-name not set",
			mockClientFunc: func(ku *kubeUtilMock) {
				ku.On("GetNodename").Return("node-name", nil)
			},
			nodeLabels: map[string]string{},
			ctx:        t.Context(),
			want:       "",
			wantErr:    false,
		},
		{
			name: "cluster-name label set",
			mockClientFunc: func(ku *kubeUtilMock) {
				ku.On("GetNodename").Return("node-name", nil)
			},
			nodeLabels: map[string]string{
				"ad.datadoghq.com/cluster-name": "foo",
			},
			ctx:     t.Context(),
			want:    "foo",
			wantErr: false,
		},
		{
			name: "clusterName label not set, AKS label unparsed",
			mockClientFunc: func(ku *kubeUtilMock) {
				ku.On("GetNodename").Return("node-name", nil)
			},
			nodeLabels: map[string]string{
				"kubernetes.azure.com/cluster": "foo",
			},
			ctx:     t.Context(),
			want:    "foo",
			wantErr: false,
		},
		{
			name: "clusterName label not set, AKS label parsed",
			mockClientFunc: func(ku *kubeUtilMock) {
				ku.On("GetNodename").Return("node-name", nil)
			},
			nodeLabels: map[string]string{
				"kubernetes.azure.com/cluster": "MC_aks-kenafeh_aks-kenafeh-eu_westeurope",
			},
			ctx:     t.Context(),
			want:    "aks-kenafeh-eu",
			wantErr: false,
		},
		{
			name: "cluster-name custom label set",
			mockClientFunc: func(ku *kubeUtilMock) {
				ku.On("GetNodename").Return("node-name", nil)
			},
			mockConfFunc: func(conf model.Config) {
				conf.SetInTest("kubernetes_node_label_as_cluster_name", "custom-label")
			},
			nodeLabels: map[string]string{
				"custom-label": "bar",
			},
			ctx:     t.Context(),
			want:    "bar",
			wantErr: false,
		},
		{
			name: "cluster-name if custom label set, not look at default labels",
			mockClientFunc: func(ku *kubeUtilMock) {
				ku.On("GetNodename").Return("node-name", nil)
			},
			mockConfFunc: func(conf model.Config) {
				conf.SetInTest("kubernetes_node_label_as_cluster_name", "custom-label")
			},
			nodeLabels: map[string]string{
				"ad.datadoghq.com/cluster-name": "foo",
				"custom-label":                  "bar",
			},
			ctx:     t.Context(),
			want:    "bar",
			wantErr: false,
		},
		{
			name: "a clusterName already discover, EKS label should not override the current clusterName",
			mockClientFunc: func(ku *kubeUtilMock) {
				ku.On("GetNodename").Return("node-name", nil)
			},
			currentClusterName: "bar",
			nodeLabels: map[string]string{
				"alpha.eksctl.io/cluster-name": "foo",
			},
			ctx:     t.Context(),
			want:    "bar",
			wantErr: false,
		},
		{
			name: "a clusterName already discover, AKS label should not override the current clusterName",
			mockClientFunc: func(ku *kubeUtilMock) {
				ku.On("GetNodename").Return("node-name", nil)
			},
			currentClusterName: "bar",
			nodeLabels: map[string]string{
				"kubernetes.azure.com/cluster": "foo",
			},
			ctx:     t.Context(),
			want:    "bar",
			wantErr: false,
		},
		{
			name: "a clusterName already discover, AD label should override the current clusterName",
			mockClientFunc: func(ku *kubeUtilMock) {
				ku.On("GetNodename").Return("node-name", nil)
			},
			currentClusterName: "bar",
			nodeLabels: map[string]string{
				"ad.datadoghq.com/cluster-name": "foo",
			},
			ctx:     t.Context(),
			want:    "foo",
			wantErr: false,
		},
		{
			name: "cluster-name if custom label set, custom label should override the current clusterName",
			mockClientFunc: func(ku *kubeUtilMock) {
				ku.On("GetNodename").Return("node-name", nil)
			},
			mockConfFunc: func(conf model.Config) {
				conf.SetInTest("kubernetes_node_label_as_cluster_name", "custom-label")
			},
			currentClusterName: "bar",
			nodeLabels: map[string]string{
				"custom-label": "foo",
			},
			ctx:     t.Context(),
			want:    "foo",
			wantErr: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ku := &kubeUtilMock{}
			if tt.mockClientFunc != nil {
				tt.mockClientFunc(ku)
			}

			mockConfig := configmock.New(t)
			if tt.mockConfFunc != nil {
				tt.mockConfFunc(mockConfig)
			}

			nodeInfo := &NodeInfo{
				client:              ku,
				getClusterAgentFunc: clusteragent.GetClusterAgentClient,
				apiserverNodeLabelsFunc: func(context.Context, string) (map[string]string, error) {
					return tt.nodeLabels, nil
				},
			}

			got, err := nodeInfo.GetNodeClusterNameLabel(tt.ctx, tt.currentClusterName)
			if (err != nil) != tt.wantErr {
				t.Errorf("NodeInfo.GetNodeClusterNameLabel() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if got != tt.want {
				t.Errorf("NodeInfo.GetNodeClusterNameLabel() = %v, want %v", got, tt.want)
			}

			ku.AssertExpectations(t)
		})
	}
}

func TestNewNodeInfoWithName(t *testing.T) {
	mockConfig := configmock.New(t)
	mockConfig.SetInTest("cluster_agent.enabled", false)

	// There is no kubelet client: using it would panic.
	nodeInfo := NewNodeInfoWithName("known-node")
	var requestedNode string
	nodeInfo.apiserverNodeLabelsFunc = func(_ context.Context, nodeName string) (map[string]string, error) {
		requestedNode = nodeName
		return map[string]string{"ad.datadoghq.com/cluster-name": "foo"}, nil
	}

	nodeName, err := nodeInfo.GetNodeName(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "known-node", nodeName)

	clusterName, err := nodeInfo.GetNodeClusterNameLabel(t.Context(), "")
	require.NoError(t, err)
	assert.Equal(t, "foo", clusterName)
	assert.Equal(t, "known-node", requestedNode)
}
