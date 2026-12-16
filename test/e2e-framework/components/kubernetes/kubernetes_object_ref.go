// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package kubernetes

import (
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"

	"github.com/DataDog/datadog-agent/test/e2e-framework/common/config"
	"github.com/DataDog/datadog-agent/test/e2e-framework/components/kubernetes/kubecomp"
)

type KubernetesObjRefOutput = kubecomp.KubernetesObjRefOutput

type KubernetesObjectRef = kubecomp.KubernetesObjectRef

func NewKubernetesObjRef(e config.Env, name string, namespace string, kind string, appVersion pulumi.StringOutput, version pulumi.StringOutput, labelSelectors map[string]string) (*KubernetesObjectRef, error) {
	return kubecomp.NewKubernetesObjRef(e, name, namespace, kind, appVersion, version, labelSelectors)
}
