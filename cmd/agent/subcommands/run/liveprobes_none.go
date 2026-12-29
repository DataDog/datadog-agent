// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build !(linux && bpf)

package run

import "go.uber.org/fx"

// liveProbesModules is empty: the live probes proof of concept needs dyninst,
// which builds only on Linux with the bpf tag.
func liveProbesModules() fx.Option {
	return fx.Options()
}
