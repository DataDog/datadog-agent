// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver && test

package apiserver

import (
	"sync"
	"testing"

	"k8s.io/client-go/rest"
)

// SetBaseClientConfig makes all clients of the shared APIClient connect with the configuration that f returns,
// instead of the configured kubeconfig or the service account.
// GetClientConfig still applies the timeout, QPS, burst and the other settings on top of it.
// It changes the configuration, so each call of GetClientConfig gets a copy of what f returns.
//
// The test must stop everything that uses the shared APIClient before it ends.
// Call SetBaseClientConfig before the test starts these components: the cleanups run in reverse order,
// so the components stop before the shared APIClient is dropped.
// The test cannot run in parallel with another one that uses it.
// A subtest can call it again: its cleanup restores the configuration of its parent.
//
// The shared APIClient is dropped now and when the test completes, so that each test gets clients of its own:
// the clients, informers and timers of a test that runs in a synctest bubble must not outlive it.
func SetBaseClientConfig(t testing.TB, f func() (*rest.Config, error)) {
	t.Helper()

	previous := baseClientConfig
	baseClientConfig = func() (*rest.Config, error) {
		config, err := f()
		if err != nil {
			return nil, err
		}
		return rest.CopyConfig(config), nil
	}
	resetAPIClient()
	t.Cleanup(func() {
		baseClientConfig = previous
		resetAPIClient()
	})
}

func resetAPIClient() {
	globalAPIClient = nil
	globalAPIClientOnce = sync.Once{}
}
