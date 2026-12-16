// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package kubeutils

import (
	"fmt"

	corev1 "github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes/core/v1"
	metav1 "github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes/meta/v1"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"

	"github.com/DataDog/datadog-agent/test/e2e-framework/common/config"
	"github.com/DataDog/datadog-agent/test/e2e-framework/common/utils"
)

// NewImagePullSecret creates an image pull secret based on environment
func NewImagePullSecret(e config.Env, namespace string, opts ...pulumi.ResourceOption) (*corev1.Secret, error) {
	return NewImagePullSecretWithName(e, namespace, utils.DefaultImagePullSecretName, opts...)
}

// NewImagePullSecretWithName creates a named image pull secret based on environment.
func NewImagePullSecretWithName(e config.Env, namespace, name string, opts ...pulumi.ResourceOption) (*corev1.Secret, error) {
	registry := e.ImagePullRegistry()
	username := e.ImagePullUsername()

	dockerConfigJSON := e.ImagePullPassword().ApplyT(func(password string) (string, error) {
		return utils.DockerConfigJSON(registry, username, password)
	}).(pulumi.StringOutput)

	// Pulumi resource name must be unique per namespace to avoid duplicate URNs.
	pulumiName := fmt.Sprintf("%s-%s", name, namespace)
	return corev1.NewSecret(
		e.Ctx(),
		pulumiName,
		&corev1.SecretArgs{
			Metadata: metav1.ObjectMetaArgs{
				Namespace: pulumi.StringPtr(namespace),
				Name:      pulumi.StringPtr(name),
			},
			StringData: pulumi.StringMap{
				".dockerconfigjson": dockerConfigJSON,
			},
			Type: pulumi.StringPtr("kubernetes.io/dockerconfigjson"),
		},
		opts...,
	)
}
