// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package agent

import (
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"

	"github.com/DataDog/datadog-agent/test/e2e-framework/components"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/kubernetes/kubecomp"
)

type KubernetesAgentOutput struct {
	components.JSONImporter

	LinuxNodeAgent     kubecomp.KubernetesObjRefOutput `json:"linuxNodeAgent"`
	LinuxClusterAgent  kubecomp.KubernetesObjRefOutput `json:"linuxClusterAgent"`
	LinuxClusterChecks kubecomp.KubernetesObjRefOutput `json:"linuxClusterChecks"`

	WindowsNodeAgent     kubecomp.KubernetesObjRefOutput `json:"windowsNodeAgent"`
	WindowsClusterAgent  kubecomp.KubernetesObjRefOutput `json:"windowsClusterAgent"`
	WindowsClusterChecks kubecomp.KubernetesObjRefOutput `json:"windowsClusterChecks"`

	FIPSEnabled bool `json:"fipsEnabled"`
}

// KubernetesAgent is an installer to install the Datadog Agent on a Kubernetes cluster.
type KubernetesAgent struct {
	pulumi.ResourceState
	components.Component

	LinuxNodeAgent     *kubecomp.KubernetesObjectRef `pulumi:"linuxNodeAgent"`
	LinuxClusterAgent  *kubecomp.KubernetesObjectRef `pulumi:"linuxClusterAgent"`
	LinuxClusterChecks *kubecomp.KubernetesObjectRef `pulumi:"linuxClusterChecks"`

	WindowsNodeAgent     *kubecomp.KubernetesObjectRef `pulumi:"windowsNodeAgent"`
	WindowsClusterAgent  *kubecomp.KubernetesObjectRef `pulumi:"windowsClusterAgent"`
	WindowsClusterChecks *kubecomp.KubernetesObjectRef `pulumi:"windowsClusterChecks"`

	ClusterAgentToken pulumi.StringOutput
	FIPSEnabled       pulumi.BoolOutput `pulumi:"fipsEnabled"`
}

func (h *KubernetesAgent) Export(ctx *pulumi.Context, out *KubernetesAgentOutput) error {
	return components.Export(ctx, h, out)
}
