// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2023-present Datadog, Inc.

package defaultforwarder

import "github.com/DataDog/datadog-agent/pkg/util/option"

// Params contains the parameters to create a forwarder.
type Params struct {
	withResolver bool

	// Use optional to override Options.DisableAPIKeyChecking only if WithFeatures was called
	disableAPIKeyCheckingOverride option.Option[bool]
	features                      []Features
	persistStopStats              bool
}

type optionParams = func(*Params)

// NewParams initializes a new Params struct
func NewParams(options ...optionParams) Params {
	p := Params{}
	for _, option := range options {
		option(&p)
	}
	return p
}

// WithResolvers enables the forwarder to use resolvers
//
//nolint:revive // Returning unexported type is intentional for functional options pattern
func WithResolvers() optionParams {
	return func(p *Params) {
		p.withResolver = true
	}
}

// WithDisableAPIKeyChecking disables the API key checking
//
//nolint:revive // Returning unexported type is intentional for functional options pattern
func WithDisableAPIKeyChecking() optionParams {
	return func(p *Params) {
		p.disableAPIKeyCheckingOverride.Set(true)
	}
}

// WithFeatures sets a features to the forwarder
//
//nolint:revive // Returning unexported type is intentional for functional options pattern
func WithFeatures(features ...Features) optionParams {
	return func(p *Params) {
		p.features = features
	}
}

// WithPersistStopStats saves the forwarder stop telemetry to run_path at stop and
// reports it through agent telemetry at the next start. Only the core Agent sets it.
//
//nolint:revive // Returning unexported type is intentional for functional options pattern
func WithPersistStopStats() optionParams {
	return func(p *Params) {
		p.persistStopStats = true
	}
}

// Resolver returns whether the forwarder should use resolvers
func (p Params) Resolver() bool { return p.withResolver }

// APIKeyCheckingDisabledOverride returns the override for DisableAPIKeyChecking
func (p Params) APIKeyCheckingDisabledOverride() option.Option[bool] {
	return p.disableAPIKeyCheckingOverride
}

// EnabledFeatures returns the features to enable on the forwarder
func (p Params) EnabledFeatures() []Features { return p.features }

// PersistStopStats returns whether the forwarder stop telemetry is persisted across restarts
func (p Params) PersistStopStats() bool { return p.persistStopStats }
