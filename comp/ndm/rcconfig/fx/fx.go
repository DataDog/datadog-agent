// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package fx wires the NDM Remote Configuration provider into autodiscovery.
package fx

import (
	rcconfigimpl "github.com/DataDog/datadog-agent/comp/ndm/rcconfig/impl"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
)

// Module registers the NDM Remote Configuration provider and listener.
func Module() fxutil.Module {
	return fxutil.Component(
		fxutil.ProvideComponentConstructor(rcconfigimpl.NewComponent),
	)
}
