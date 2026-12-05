// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build !cgo || goexperiment.systemcrypto || goexperiment.boringcrypto || requirefips || !((linux && (amd64 || arm64)) || (darwin && (amd64 || arm64)) || (windows && amd64))

// Package fx provides the Fx module for the Remote Config x509 client.
package fx

import "github.com/DataDog/datadog-agent/pkg/util/fxutil"

// Module is empty in builds without the libdd-rc native client: without cgo,
// on platforms it does not support, or in FIPS builds.
func Module() fxutil.Module {
	return fxutil.Component()
}
