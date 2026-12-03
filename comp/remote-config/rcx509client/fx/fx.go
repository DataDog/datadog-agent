// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build cgo && !goexperiment.systemcrypto && !goexperiment.boringcrypto && !requirefips && ((linux && (amd64 || arm64)) || (darwin && (amd64 || arm64)) || (windows && amd64))

// Package fx provides the Fx module for the Remote Config x509 client.
//
// The module links libdd-rc's native client, so it is only built with cgo, for
// the platforms libdd-rc supports, and outside FIPS builds (mirroring
// pkg/fips). Like rtloader's headers, libdd_rc.h reaches cgo through
// get_build_flags in tasks/libs/common/utils.py; editors type-checking this
// package need it on CGO_CFLAGS, e.g. after `dda inv agent.build`.
package fx

import (
	uberfx "go.uber.org/fx"

	rcx509client "github.com/DataDog/datadog-agent/comp/remote-config/rcx509client/def"
	rcx509clientimpl "github.com/DataDog/datadog-agent/comp/remote-config/rcx509client/impl"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
)

// Module defines the Fx options for this component.
func Module() fxutil.Module {
	return fxutil.Component(
		uberfx.Provide(newClientFactory),
		fxutil.ProvideComponentConstructor(rcx509clientimpl.New),
		uberfx.Invoke(func(_ rcx509client.Component) {}),
	)
}
