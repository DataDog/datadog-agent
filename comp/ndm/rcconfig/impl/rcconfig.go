// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package rcconfigimpl registers the NDM Remote Configuration provider with autodiscovery.
package rcconfigimpl

import (
	"context"
	"time"

	autodiscovery "github.com/DataDog/datadog-agent/comp/core/autodiscovery/def"
	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/providers/ndm"
	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/providers/ndm/credentials"
	ndmdisco "github.com/DataDog/datadog-agent/comp/core/autodiscovery/providers/ndm/discovery"
	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/providers/ndm/handler"
	ndmsnmp "github.com/DataDog/datadog-agent/comp/core/autodiscovery/providers/ndm/snmp"
	providertypes "github.com/DataDog/datadog-agent/comp/core/autodiscovery/providers/types"
	"github.com/DataDog/datadog-agent/comp/core/config"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	compdef "github.com/DataDog/datadog-agent/comp/def"
	rcconfig "github.com/DataDog/datadog-agent/comp/ndm/rcconfig/def"
	ndmdiscovery "github.com/DataDog/datadog-agent/comp/ndmdiscovery/def"
	rctypes "github.com/DataDog/datadog-agent/comp/remote-config/rcclient/types"
	rcx509client "github.com/DataDog/datadog-agent/comp/remote-config/rcx509client/def"
	"github.com/DataDog/datadog-agent/pkg/config/remote/data"
	configutils "github.com/DataDog/datadog-agent/pkg/config/utils"
	"github.com/DataDog/datadog-agent/pkg/util/option"
)

const enabledConfigKey = "network_devices.remote_config.enabled"

// Requires declares the dependencies of the NDM Remote Configuration component.
type Requires struct {
	compdef.In

	Lifecycle     compdef.Lifecycle
	Config        config.Component
	Log           log.Component
	Autodiscovery autodiscovery.Component
	// Discovery is required so its lifecycle hook runs before the first Update.
	Discovery ndmdiscovery.Component
}

// Provides declares what the NDM Remote Configuration component provides.
type Provides struct {
	compdef.Out

	Listener rctypes.ListenerProvider
	Devices  option.Option[rcconfig.Component]
	// SecretsHandler receives the SNMP credentials delivered through RC secrets.
	SecretsHandler rcx509client.SecretsHandler `group:"rcx509SecretsHandler"`
}

// NewComponent registers the provider and returns its Remote Configuration listener.
func NewComponent(reqs Requires) (Provides, error) {
	return newListener(reqs.Lifecycle, reqs.Config, reqs.Log, reqs.Autodiscovery, reqs.Discovery)
}

// configProviderAdder is the one autodiscovery method this package needs.
type configProviderAdder interface {
	AddConfigProvider(providertypes.ConfigProvider, bool, time.Duration)
}

func newListener(lc compdef.Lifecycle, cfg config.Component, logComp log.Component, ad configProviderAdder, disco ndmdiscovery.Component) (Provides, error) {
	var out Provides
	if !configutils.IsRemoteConfigEnabled(cfg) || !cfg.GetBool(enabledConfigKey) {
		// A zero ListenerProvider subscribes to nothing.
		return out, nil
	}

	provider, err := ndm.NewProvider(logComp, []handler.Handler{
		ndmsnmp.NewHandler(cfg, logComp),
		ndmdisco.NewHandler(disco, logComp),
	})
	if err != nil {
		return out, err
	}

	// false, 0: the provider streams its changes rather than being polled.
	ad.AddConfigProvider(provider, false, 0)

	// On start, so the features the document drives are already running.
	if path := cfg.GetString(devConfigKey); path != "" {
		lc.Append(compdef.Hook{OnStart: func(context.Context) error {
			if err := applyDevConfig(path, provider, logComp); err != nil {
				logComp.Errorf("ndm: %v", err)
			}
			return nil
		}})
	}

	out.Listener.ListenerProvider = rctypes.RCListener{
		data.ProductNDMConfig: provider.Update,
	}
	out.Devices = option.New[rcconfig.Component](provider)
	out.SecretsHandler = newSecretsHandler(credentials.NewStore(cfg), provider, logComp)
	return out, nil
}
