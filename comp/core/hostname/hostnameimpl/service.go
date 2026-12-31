// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2023-present Datadog, Inc.

// Package hostnameimpl implements the component hostname
package hostnameimpl

import (
	"context"
	"sync"
	"time"

	"github.com/cenkalti/backoff/v7"
	"go.uber.org/fx"

	"github.com/DataDog/datadog-agent/comp/core/hostname"
	"github.com/DataDog/datadog-agent/pkg/config/env"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
	pkghostname "github.com/DataDog/datadog-agent/pkg/util/hostname"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

const startupRetryInterval = 1 * time.Second

// Option configures the hostname component.
type Option func(*service)

// WithKubernetesStartupRetry makes the first hostname lookup retry for up to
// timeout when running in a Kubernetes pod. On a new node, the Agent can start
// before the kubelet has a serving certificate, and so before it can be queried.
func WithKubernetesStartupRetry(timeout time.Duration) Option {
	return func(s *service) { s.startupRetryTimeout = timeout }
}

// Module defines the fx options for this component.
func Module(opts ...Option) fxutil.Module {
	return fxutil.Component(
		fx.Provide(func() hostname.Component {
			s := &service{lookup: pkghostname.GetWithProvider}
			for _, o := range opts {
				o(s)
			}
			return s
		}))
}

type service struct {
	lookup              func(context.Context) (pkghostname.Data, error)
	startupRetryTimeout time.Duration
	startupRetry        sync.Once
}

var _ hostname.Component = (*service)(nil)

// Get returns the hostname.
func (hs *service) Get(ctx context.Context) (string, error) {
	data, err := hs.GetWithProvider(ctx)
	return data.Hostname, err
}

// GetSafe returns the hostname, or 'unknown host' if anything goes wrong.
func (hs *service) GetSafe(ctx context.Context) string {
	name, err := hs.Get(ctx)
	if err != nil {
		return "unknown host"
	}
	return name
}

// GetWithProvider returns the hostname for the Agent and the provider that was use to retrieve it.
func (hs *service) GetWithProvider(ctx context.Context) (pkghostname.Data, error) {
	data, err := hs.lookup(ctx)
	if err == nil || hs.startupRetryTimeout <= 0 || !env.IsContainerized() || !env.IsFeaturePresent(env.Kubernetes) {
		return data, err
	}

	hs.startupRetry.Do(func() {
		log.Warnf("Could not determine the hostname, retrying for up to %s: %v", hs.startupRetryTimeout, err)
		_, _ = backoff.Retry(ctx, func() (pkghostname.Data, error) { return hs.lookup(ctx) },
			backoff.WithBackOff(backoff.NewConstantBackOff(startupRetryInterval)),
			backoff.WithMaxElapsedTime(hs.startupRetryTimeout),
		)
	})
	return hs.lookup(ctx)
}

// NewHostnameService creates a new instance of the component hostname
func NewHostnameService() hostname.Component {
	return &service{lookup: pkghostname.GetWithProvider}
}
