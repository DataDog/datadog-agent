// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build cgo && !goexperiment.systemcrypto && !goexperiment.boringcrypto && !requirefips && ((linux && (amd64 || arm64)) || darwin || (windows && amd64))

// Package fx provides the Fx module for the Remote Config x509 client.
//
// The module links libdd-rc's native client, so it is only built with cgo, for
// the platforms libdd-rc supports, and outside FIPS builds (mirroring
// pkg/fips). The libdd-rc Go module ships libdd_rc.h, so type-checking this
// package needs no extra CGO_CFLAGS; linking needs the static library that
// `dda inv agent.build` stages (see get_build_flags in
// tasks/libs/common/utils.py).
package fx

import (
	"fmt"
	"sync"

	uberfx "go.uber.org/fx"

	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	rcx509client "github.com/DataDog/datadog-agent/comp/remote-config/rcx509client/def"
	rcx509clientimpl "github.com/DataDog/datadog-agent/comp/remote-config/rcx509client/impl"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
	"github.com/DataDog/libdd-rc/ffi-hosts/go/rcx509"
)

// Module defines the Fx options for this component.
func Module() fxutil.Module {
	return fxutil.Component(
		uberfx.Provide(newClientFactory),
		fxutil.ProvideComponentConstructor(rcx509clientimpl.New),
		uberfx.Invoke(func(_ rcx509client.Component) {}),
	)
}

const (
	debugServicePingURI      = "rc.x509.magic_tunnel.remote_config.v1.DebugService/Ping"
	prepareSecretDeliveryURI = "rc.x509.magic_tunnel.remote_config.rc_secrets.v1.SecretsService/PrepareSecretDelivery"
)

// newClientFactory returns the adapter for the public libdd-rc Go client. It
// lives here, in the module, so that the component's implementation and its
// tests never import the native client; the tests inject a fake factory.
func newClientFactory(logger log.Component) rcx509client.ClientFactory {
	// libdd-rc's handler registry is shared by every client in the process, so
	// each handler is registered once, by the first client, and serves every
	// client created after it (e.g. when the org status turns the client off
	// and on again).
	var registerPing, registerPrepare, registerSecretsHandlers sync.Once
	var registerPingErr, registerPrepareErr, registerSecretsHandlersErr error

	return func(config rcx509client.ClientConfig) (rcx509client.Client, error) {
		client, err := rcx509.NewClient(
			config.URL,
			config.AppName,
			config.Version,
			rcx509.WithAPIKey(config.APIKey),
			rcx509.WithHTTPClient(config.HTTPClient),
		)
		if err != nil {
			return nil, err
		}

		if config.DebugPingEnabled {
			registerPing.Do(func() {
				registerPingErr = client.RegisterHandler(debugServicePingURI, rcx509clientimpl.NewDebugPingHandler(logger))
				if registerPingErr == nil {
					logger.Info("remote config x509 debug ping handler enabled for manual staging validation")
				}
			})
			if registerPingErr != nil {
				_ = client.Close()
				return nil, fmt.Errorf("register x509 debug ping handler: %w", registerPingErr)
			}
		}

		if config.PrepareSecretDelivery != nil {
			registerPrepare.Do(func() {
				registerPrepareErr = client.RegisterHandler(prepareSecretDeliveryURI, config.PrepareSecretDelivery)
				if registerPrepareErr == nil {
					logger.Info("remote config x509 secret preparation handler enabled")
				}
			})
			if registerPrepareErr != nil {
				_ = client.Close()
				return nil, fmt.Errorf("register x509 secret preparation handler: %w", registerPrepareErr)
			}

			registerSecretsHandlers.Do(func() {
				for _, handler := range config.SecretsHandlers {
					if registerSecretsHandlersErr = client.RegisterHandler(handler.URI, handler.Handle); registerSecretsHandlersErr != nil {
						registerSecretsHandlersErr = fmt.Errorf("%s: %w", handler.URI, registerSecretsHandlersErr)
						return
					}
					logger.Infof("remote config x509 secrets handler enabled for %s", handler.URI)
				}
			})
			if registerSecretsHandlersErr != nil {
				_ = client.Close()
				return nil, fmt.Errorf("register x509 secrets handler: %w", registerSecretsHandlersErr)
			}
		}

		return client, nil
	}
}
