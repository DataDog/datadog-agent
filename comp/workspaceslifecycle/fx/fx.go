// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build windows

// Package fx wires the WorkSpaces Personal session event component.
package fx

import (
	"go.uber.org/fx"

	workspaceslifecycle "github.com/DataDog/datadog-agent/comp/workspaceslifecycle/def"
	workspaceslifecycleimpl "github.com/DataDog/datadog-agent/comp/workspaceslifecycle/impl"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
)

// Module defines the component and starts it through lifecycle hooks.
func Module() fxutil.Module {
	return fxutil.Component(
		fxutil.ProvideComponentConstructor(workspaceslifecycleimpl.NewComponent),
		fx.Invoke(func(_ workspaceslifecycle.Component) {}),
	)
}
