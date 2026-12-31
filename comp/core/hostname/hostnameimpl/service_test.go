// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2023-present Datadog, Inc.

package hostnameimpl

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/DataDog/datadog-agent/comp/core/hostname"
	"github.com/DataDog/datadog-agent/pkg/config/env"
	"github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/util/cache"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
	pkghostname "github.com/DataDog/datadog-agent/pkg/util/hostname"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGet(t *testing.T) {
	cfg := mock.New(t)
	t.Cleanup(func() {
		// erase cache
		cache.Cache.Delete(cache.BuildAgentKey("hostname"))
		cfg.SetInTest("hostname", "")
	})
	cfg.SetInTest("hostname", "test-hostname")
	s := fxutil.Test[hostname.Component](t, Module())
	name, err := s.Get(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "test-hostname", name)
}

func TestGetWithProvider(t *testing.T) {
	cfg := mock.New(t)
	t.Cleanup(func() {
		// erase cache)
		cache.Cache.Delete(cache.BuildAgentKey("hostname"))
		cfg.SetInTest("hostname", "")
	})
	cfg.SetInTest("hostname", "test-hostname2")
	s := fxutil.Test[hostname.Component](t, Module())
	data, err := s.GetWithProvider(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "test-hostname2", data.Hostname)
	assert.Equal(t, "configuration", data.Provider)
	assert.True(t, data.FromConfiguration())
}

func TestKubernetesStartupRetry(t *testing.T) {
	const retryTimeout = 70 * time.Second

	tests := []struct {
		name          string
		features      []env.Feature
		timeout       time.Duration
		kubeletReady  time.Duration
		expectedWait  time.Duration
		expectSuccess bool
	}{
		{"kubelet already answers", []env.Feature{env.Kubernetes}, retryTimeout, 0, 0, true},
		{"kubelet answers later", []env.Feature{env.Kubernetes}, retryTimeout, 25 * time.Second, 25 * time.Second, true},
		{"not enabled", []env.Feature{env.Kubernetes}, 0, 25 * time.Second, 0, false},
		{"not in Kubernetes", nil, retryTimeout, 25 * time.Second, 0, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("DOCKER_DD_AGENT", "true")
			mock.New(t)
			env.SetFeatures(t, tt.features...)

			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				s := &service{startupRetryTimeout: tt.timeout, lookup: lookupReadyAt(start.Add(tt.kubeletReady))}

				name, err := s.Get(t.Context())
				assert.Equal(t, tt.expectedWait, time.Since(start))
				if !tt.expectSuccess {
					require.Error(t, err)
					return
				}
				require.NoError(t, err)
				assert.Equal(t, "my-node", name)
			})
		})
	}
}

func TestKubernetesStartupRetryRunsOnlyOnce(t *testing.T) {
	t.Setenv("DOCKER_DD_AGENT", "true")
	mock.New(t)
	env.SetFeatures(t, env.Kubernetes)

	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		s := &service{startupRetryTimeout: 10 * time.Second, lookup: lookupReadyAt(start.Add(time.Hour))}

		_, err := s.Get(t.Context())
		require.Error(t, err)
		waited := time.Since(start)
		assert.Positive(t, waited)
		assert.LessOrEqual(t, waited, 10*time.Second)

		_, err = s.Get(t.Context())
		require.Error(t, err)
		assert.Equal(t, waited, time.Since(start), "the second lookup must not retry")
	})
}

func lookupReadyAt(ready time.Time) func(context.Context) (pkghostname.Data, error) {
	return func(context.Context) (pkghostname.Data, error) {
		if time.Now().Before(ready) {
			return pkghostname.Data{}, errors.New("kubelet not ready")
		}
		return pkghostname.Data{Hostname: "my-node"}, nil
	}
}
