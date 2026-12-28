// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build !kubelet

// Package cilium implements the workloadmeta collector for the Cilium
// identities of pods. It is empty without the kubelet build tag.
package cilium

import "go.uber.org/fx"

// GetFxOptions returns no collector without the kubelet build tag.
func GetFxOptions() fx.Option {
	return nil
}
