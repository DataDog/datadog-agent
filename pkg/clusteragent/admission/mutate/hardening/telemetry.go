// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build kubeapiserver

package hardening

import (
	telemetry "github.com/DataDog/datadog-agent/comp/core/telemetry/def"
	telemetryimpl "github.com/DataDog/datadog-agent/comp/core/telemetry/impl"
	"github.com/DataDog/datadog-agent/pkg/clusteragent/hardening"
)

// The outcome tag of the webhook's results.
const (
	outcomeApplied        = "applied"
	outcomeUnknownPolicy  = "unknown_policy"
	outcomeInactivePolicy = "inactive_policy"
	outcomeDeclined       = "declined"
)

// unknownControl tags the results for a policy this replica has not loaded.
const unknownControl = "unknown"

var defaultOutcomes = newOutcomes(telemetryimpl.GetCompatComponent())

func newOutcomes(t telemetry.Component) telemetry.Counter {
	return t.NewCounterWithOpts(hardening.TelemetrySubsystem, "webhook_outcomes", []string{"control", "outcome"},
		"What this replica's webhook did for each marked container: applied the control, skipped a policy it has not loaded or holds as inactive, or declined.",
		telemetry.DefaultOptions)
}

// outcome returns the outcome tag of an AppliedAnnotation result.
func outcome(result string) string {
	switch result {
	case hardening.AppliedOK:
		return outcomeApplied
	case hardening.AppliedUnknown:
		return outcomeUnknownPolicy
	case hardening.AppliedInactive:
		return outcomeInactivePolicy
	}
	return outcomeDeclined
}
