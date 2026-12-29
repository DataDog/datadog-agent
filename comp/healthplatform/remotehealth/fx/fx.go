// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package fx provides the remote health component.
package fx

import (
	remotehealthimpl "github.com/DataDog/datadog-agent/comp/healthplatform/remotehealth/impl"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
)

// Module defines the Fx options for remote health polling.
func Module() fxutil.Module {
	return fxutil.Component(fxutil.ProvideComponentConstructor(remotehealthimpl.NewComponent))
}
