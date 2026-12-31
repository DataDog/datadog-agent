// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build kubelet

package hostinfo

import (
	"context"

	pkgconfigsetup "github.com/DataDog/datadog-agent/pkg/config/setup"
	"github.com/DataDog/datadog-agent/pkg/util/clusteragent"
	"github.com/DataDog/datadog-agent/pkg/util/kubernetes/kubelet"
)

// NodeInfo is used to get Kubernetes Node metadata information
type NodeInfo struct {
	// nodeName is the node name, when it is known without the kubelet. When empty, client provides it.
	nodeName string
	// client use to get NodeName from the "/pods" kubelet api. It is nil when nodeName is set.
	client kubelet.KubeUtilInterface
	// getClusterAgentFunc get Cluster-Agent client to get Node Labels with the Cluster-Agent api.
	getClusterAgentFunc func() (*clusteragent.DCAClient, error)
	// apiserverNodeLabelsFunc get Node Labels from the API server directly
	apiserverNodeLabelsFunc func(ctx context.Context, nodeName string) (map[string]string, error)
}

// NewNodeInfo return a new NodeInfo instance
// return an error if it fails to access the kubelet client.
func NewNodeInfo() (*NodeInfo, error) {
	ku, err := kubelet.GetKubeUtil()
	if err != nil {
		return nil, err
	}

	nodeInfo := &NodeInfo{
		client:                  ku,
		getClusterAgentFunc:     clusteragent.GetClusterAgentClient,
		apiserverNodeLabelsFunc: apiserverNodeLabels,
	}

	return nodeInfo, nil
}

// NewNodeInfoWithName returns a NodeInfo for the node called nodeName, which
// doesn't query the kubelet. Without a Cluster Agent, GetNodeLabels waits for
// the API server until its context is done: give it a deadline.
func NewNodeInfoWithName(nodeName string) *NodeInfo {
	return &NodeInfo{
		nodeName:                nodeName,
		getClusterAgentFunc:     clusteragent.GetClusterAgentClient,
		apiserverNodeLabelsFunc: apiserverNodeLabels,
	}
}

// GetNodeLabels returns node labels for this host
func (n *NodeInfo) GetNodeLabels(ctx context.Context) (map[string]string, error) {
	nodeName, err := n.GetNodeName(ctx)
	if err != nil {
		return nil, err
	}

	if pkgconfigsetup.Datadog().GetBool("cluster_agent.enabled") {
		cl, err := n.getClusterAgentFunc()
		if err != nil {
			return nil, err
		}
		// GetNodeLabels doesn't take a context: don't start it for a caller that gave up.
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return cl.GetNodeLabels(nodeName)
	}
	return n.apiserverNodeLabelsFunc(ctx, nodeName)
}

// GetNodeName returns the node name for this host
func (n *NodeInfo) GetNodeName(ctx context.Context) (string, error) {
	if n.nodeName != "" {
		return n.nodeName, nil
	}
	return n.client.GetNodename(ctx)
}
