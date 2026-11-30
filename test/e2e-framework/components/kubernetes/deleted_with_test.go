// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package kubernetes

import (
	"strings"
	"sync"
	"testing"

	"github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes"
	corev1 "github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes/core/v1"
	metav1 "github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes/meta/v1"
	"github.com/pulumi/pulumi/sdk/v3/go/common/resource"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type deletedWithMocks struct {
	mu          sync.Mutex
	deletedWith map[string]string // resource name -> name of the resource it is deleted with
}

func (m *deletedWithMocks) Call(args pulumi.MockCallArgs) (resource.PropertyMap, error) {
	return args.Args, nil
}

func (m *deletedWithMocks) NewResource(args pulumi.MockResourceArgs) (string, resource.PropertyMap, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if args.RegisterRPC != nil {
		// The resource name is the last part of the URN.
		urn := args.RegisterRPC.GetDeletedWith()
		if i := strings.LastIndex(urn, "::"); i >= 0 {
			urn = urn[i+len("::"):]
		}
		m.deletedWith[args.Name] = urn
	}
	return args.Name + "-id", args.Inputs, nil
}

type testComponent struct {
	pulumi.ResourceState
}

func newConfigMap(ctx *pulumi.Context, name string, opts ...pulumi.ResourceOption) error {
	_, err := corev1.NewConfigMap(ctx, name, &corev1.ConfigMapArgs{
		Metadata: &metav1.ObjectMetaArgs{Name: pulumi.String(name)},
	}, opts...)
	return err
}

func TestDeletedWithTransformation(t *testing.T) {
	mocks := &deletedWithMocks{deletedWith: map[string]string{}}

	err := pulumi.RunErr(func(ctx *pulumi.Context) error {
		var vm pulumi.Resource
		if err := ctx.RegisterStackTransformation(DeletedWithTransformation(func() pulumi.Resource { return vm })); err != nil {
			return err
		}

		if err := newConfigMap(ctx, "before-vm"); err != nil {
			return err
		}

		host := &testComponent{}
		if err := ctx.RegisterComponentResource("test:index:Host", "vm", host); err != nil {
			return err
		}
		vm = host

		provider, err := kubernetes.NewProvider(ctx, "provider", &kubernetes.ProviderArgs{}, pulumi.DeletedWith(host))
		if err != nil {
			return err
		}
		if err := newConfigMap(ctx, "with-provider", pulumi.Provider(provider)); err != nil {
			return err
		}
		// The pattern of most workloads: a child of the provider, deleted with it.
		if err := newConfigMap(ctx, "child-of-provider", pulumi.Provider(provider), pulumi.Parent(provider), pulumi.DeletedWith(provider)); err != nil {
			return err
		}

		workload := &testComponent{}
		if err := ctx.RegisterComponentResource("test:index:Workload", "workload", workload, pulumi.Providers(provider)); err != nil {
			return err
		}
		if err := newConfigMap(ctx, "child-of-component", pulumi.Parent(workload)); err != nil {
			return err
		}

		// Not a Kubernetes resource.
		other := &testComponent{}
		return ctx.RegisterComponentResource("test:index:Other", "other", other)
	}, pulumi.WithMocks("project", "stack", mocks))
	require.NoError(t, err)

	assert.Equal(t, map[string]string{
		"before-vm":          "",
		"vm":                 "",
		"provider":           "vm",
		"with-provider":      "vm",
		"child-of-provider":  "vm",
		"workload":           "",
		"child-of-component": "vm",
		"other":              "",
	}, mocks.deletedWith)
}
