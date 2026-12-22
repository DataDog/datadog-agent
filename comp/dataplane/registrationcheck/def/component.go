// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package registrationcheck warns when the core Agent hands DogStatsD to the
// Agent Data Plane (ADP) but ADP does not register with it.
//
// With data_plane.enabled (and data_plane.dogstatsd.enabled) the core Agent
// does not listen for DogStatsD, expecting ADP to. When nothing starts ADP,
// DogStatsD would otherwise disappear silently. This component logs a warning
// and reports an Agent Health issue after a grace period without an ADP
// registration in the Remote Agent Registry, and resolves the issue once ADP
// registers.
package registrationcheck

// team: agent-data-plane

// Component has no methods: the check is driven entirely from fx.Lifecycle hooks.
type Component interface {
}
