// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package remotehealth reconciles health reports from registered remote agents.
package remotehealth

import (
	"context"

	"github.com/DataDog/datadog-agent/pkg/proto/pbgo/healthprovider"
)

// team: fleet-remediation

// Component polls remote health providers and reports their issues to the health store.
type Component interface{}

// Snapshot is one remote source's health pull: its reports, or that the pull failed.
type Snapshot struct {
	Owner   string // stable source key (the agent flavor), used for ownership and remote issue IDs
	Reports []*healthprovider.HealthIssueReport
	Failed  bool
}

// Provider contributes remote health snapshots to remotehealth.
type Provider struct {
	Collect func(ctx context.Context) []Snapshot
}

// ProviderGroup is the fx value group remotehealth collects providers from.
const ProviderGroup = "healthplatform_remote_provider"
