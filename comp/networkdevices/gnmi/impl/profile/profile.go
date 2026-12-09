// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package profile provides the source of gNMI device profiles for the gnmi component.
package profile

import (
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/network-devices/gnmi/config"
)

// Provider returns gNMI profiles by name. Implementations decide where profiles
// come from, so the source can change (for example to Remote Config) without
// touching the consumers.
type Provider interface {
	// Get returns the profile for a name or a path. It returns an error if
	// there is no such profile or if it is invalid.
	Get(name string) (*config.ProfileDefinition, error)
}

// embeddedProvider loads the profiles shipped with the Agent (the gnmi.d/profiles
// folder of the conf.d path) and any user profile referenced by path.
type embeddedProvider struct{}

// NewEmbeddedProvider returns a Provider backed by the profiles on disk.
func NewEmbeddedProvider() Provider {
	return embeddedProvider{}
}

// Get loads and validates a profile from disk.
func (embeddedProvider) Get(name string) (*config.ProfileDefinition, error) {
	return config.LoadProfile(name)
}
