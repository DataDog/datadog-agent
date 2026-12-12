// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build windows

// Package fx wires the VDI session event component (AWS WorkSpaces Personal only).
package fx

import (
	"go.uber.org/fx"

	vdisessions "github.com/DataDog/datadog-agent/comp/vdisessions/def"
	vdisessionsimpl "github.com/DataDog/datadog-agent/comp/vdisessions/impl"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
)

// Module defines the component and starts it through lifecycle hooks.
func Module() fxutil.Module {
	return fxutil.Component(
		fxutil.ProvideComponentConstructor(vdisessionsimpl.NewComponent),
		fx.Invoke(func(_ vdisessions.Component) {}),
	)
}
