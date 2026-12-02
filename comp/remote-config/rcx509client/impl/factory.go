// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build rc_x509

package rcx509clientimpl

import (
	"fmt"
	"sync"

	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	rcx509client "github.com/DataDog/datadog-agent/comp/remote-config/rcx509client/def"
	"github.com/DataDog/libdd-rc/ffi-hosts/go/rcx509"
)

const debugServicePingURI = "rc.x509.magic_tunnel.remote_config.v1.DebugService/Ping"

// NewClientFactory returns the production adapter for the public libdd-rc Go
// client. Keeping this boundary injectable lets the component test lifecycle
// behavior without initializing the native x509 subsystem.
func NewClientFactory(logger log.Component) rcx509client.ClientFactory {
	// libdd-rc's handler registry is shared by every client in the process, so
	// the Debug Ping handler is registered once, by the first client, and
	// serves every client created after it (e.g. when the org status turns the
	// client off and on again).
	var registerPing sync.Once
	var registerPingErr error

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
				registerPingErr = client.RegisterHandler(debugServicePingURI, newDebugPingHandler(logger))
				if registerPingErr == nil {
					logger.Info("remote config x509 debug ping handler enabled for manual staging validation")
				}
			})
			if registerPingErr != nil {
				_ = client.Close()
				return nil, fmt.Errorf("register x509 debug ping handler: %w", registerPingErr)
			}
		}

		return client, nil
	}
}
