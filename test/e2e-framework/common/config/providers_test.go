// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

package config

import (
	"errors"
	"testing"

	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	"github.com/stretchr/testify/require"
)

type stubProviderResource struct {
	pulumi.ProviderResourceState
}

func TestProviderRegistryRegisteredFactory(t *testing.T) {
	const testID ProviderID = "test-registered-provider"
	t.Cleanup(func() {
		providerFactoriesMu.Lock()
		delete(providerFactories, testID)
		providerFactoriesMu.Unlock()
	})

	stub := &stubProviderResource{}
	calls := 0
	RegisterProviderFactory(testID, func(_ *pulumi.Context, name string) (pulumi.ProviderResource, error) {
		calls++
		require.Equal(t, string(testID), name)
		return stub, nil
	})

	reg := newProviderRegistry(nil)
	got1 := reg.GetProvider(testID)
	got2 := reg.GetProvider(testID)

	require.Same(t, stub, got1)
	require.Same(t, stub, got2)
	require.Equal(t, 1, calls)
}

func TestProviderRegistryFactoryErrorPanics(t *testing.T) {
	const testID ProviderID = "test-error-provider"
	t.Cleanup(func() {
		providerFactoriesMu.Lock()
		delete(providerFactories, testID)
		providerFactoriesMu.Unlock()
	})

	RegisterProviderFactory(testID, func(_ *pulumi.Context, _ string) (pulumi.ProviderResource, error) {
		return nil, errors.New("boom")
	})

	reg := newProviderRegistry(nil)
	require.PanicsWithError(t, "provider test-error-provider creation failed, err: boom", func() {
		reg.GetProvider(testID)
	})
}

func TestProviderRegistryUnknownProviderPanics(t *testing.T) {
	reg := newProviderRegistry(nil)
	require.PanicsWithValue(t, "provider test-unknown-provider not registered", func() {
		reg.GetProvider("test-unknown-provider")
	})
}
