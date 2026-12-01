// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package kubernetes

import (
	"slices"
	"strings"

	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
)

// DeletedWithTransformation returns a stack transformation (see pulumi.Context.RegisterStackTransformation) that
// marks every Kubernetes resource deleted with the resource returned by target, so that the stack destroy doesn't
// delete them one by one through the API. Use it when deleting target deletes the cluster, such as the VM of a
// kind or kubeadm cluster. Kubernetes resources registered while target returns nil are left as they are.
//
// A resource inherits the stack transformations registered before its parent: register it before the Kubernetes
// provider, which is the parent of many workloads. target replaces the DeletedWith the resources set themselves, for
// example the Kubernetes provider: a destroy of target skips them all, but a resource whose previous DeletedWith
// target is replaced while target stays is now deleted through the API.
//
// It is a legacy transformation on purpose: the transforms of pulumi.Context.RegisterResourceTransform go through
// the engine, and the Go SDK doesn't pass DeletedWith back and forth, which would clear it. As the SDK runs it, it
// doesn't reach the children of multi-language components, which the Kubernetes provider registers itself, such as
// those of helm/v4.Chart, kustomize/v2.Directory and yaml/v2.ConfigGroup.
func DeletedWithTransformation(target func() pulumi.Resource) pulumi.ResourceTransformation {
	return func(args *pulumi.ResourceTransformationArgs) *pulumi.ResourceTransformationResult {
		// Provider resources are of type pulumi:providers:kubernetes.
		if !strings.HasPrefix(args.Type, "kubernetes:") {
			return nil
		}
		deletedWith := target()
		if deletedWith == nil {
			return nil
		}
		return &pulumi.ResourceTransformationResult{
			Props: args.Props,
			// Last, to take precedence over a DeletedWith set by the resource, for example on the Kubernetes provider.
			Opts: append(slices.Clip(args.Opts), pulumi.DeletedWith(deletedWith)),
		}
	}
}
