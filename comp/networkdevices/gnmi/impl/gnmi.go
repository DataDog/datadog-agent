// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package gnmiimpl implements the gnmi component interface.
package gnmiimpl

import (
	corestatus "github.com/DataDog/datadog-agent/comp/core/status"
	compdef "github.com/DataDog/datadog-agent/comp/def"
	gnmidef "github.com/DataDog/datadog-agent/comp/networkdevices/gnmi/def"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/network-devices/gnmi/status"
)

// Requires defines the dependencies for the gnmidef component.
type Requires struct {
	compdef.In
}

// Provides defines the output of the gnmidef component.
type Provides struct {
	compdef.Out

	Comp           gnmidef.Component
	StatusProvider corestatus.InformationProvider
}

// NewComponent creates the gNMI status registry component. The registry is
// shared by the Comp and StatusProvider outputs, so devices registered by the
// gNMI check appear in the agent status output.
func NewComponent(_ Requires) Provides {
	registry := status.NewRegistry()
	return Provides{
		Comp:           registry,
		StatusProvider: corestatus.NewInformationProvider(status.NewProvider(registry)),
	}
}
