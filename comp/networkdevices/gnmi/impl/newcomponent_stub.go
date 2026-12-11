// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build !gnmi

// Package gnmiimpl implements the gnmi component interface. Without the gnmi
// build tag it is a stub that registers no devices, so the gRPC client and the
// OpenConfig protobuf types stay out of the binary.
package gnmiimpl

import (
	"context"
	"errors"

	compdef "github.com/DataDog/datadog-agent/comp/def"
	gnmidef "github.com/DataDog/datadog-agent/comp/networkdevices/gnmi/def"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/network-devices/gnmi/config"
)

var errDisabled = errors.New("gNMI is not available in this build")

// Requires defines the dependencies of the gnmi component.
type Requires struct {
	compdef.In
}

// Provides defines the output of the gnmi component.
type Provides struct {
	compdef.Out

	Comp gnmidef.Component
}

// NewComponent creates the stub gnmi component.
func NewComponent(Requires) Provides {
	return Provides{Comp: stubComponent{}}
}

type stubComponent struct{}

var _ gnmidef.Component = stubComponent{}

func (stubComponent) Register(context.Context, gnmidef.DeviceConfig) (gnmidef.Device, error) {
	return nil, errDisabled
}

func (stubComponent) Devices() []gnmidef.DeviceStatus { return nil }

func (stubComponent) Device(string, int) (gnmidef.Device, bool) { return nil, false }

func (stubComponent) Unregister(gnmidef.Device) {}

func (stubComponent) Connection(string, int) (gnmidef.ConnectionConfig, bool) {
	return gnmidef.ConnectionConfig{}, false
}

func (stubComponent) Profile(string) (*config.ProfileDefinition, error) {
	return nil, errDisabled
}
