// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package sysprobedata registers the GPU system-probe data issue template with the health platform.
package sysprobedata

import (
	compdef "github.com/DataDog/datadog-agent/comp/def"
	"github.com/DataDog/datadog-agent/comp/healthplatform/issues"
	"github.com/DataDog/datadog-agent/comp/healthplatform/issues/gpuenvironment"
	runnerdef "github.com/DataDog/datadog-agent/comp/healthplatform/runner/def"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
)

var _ issues.Template = (*gpuenvironment.SystemProbeDataIssue)(nil)

// Provides defines the issue module contributed to the registry.
type Provides struct {
	compdef.Out
	Module issues.Module `group:"healthplatform_issue"`
}

// Module registers the system-probe data issue template for external reporters.
func Module() fxutil.Module {
	return fxutil.Component(fxutil.ProvideComponentConstructor(newModule))
}

type systemProbeDataModule struct {
	*gpuenvironment.SystemProbeDataIssue
}

func newModule() Provides {
	return Provides{Module: &systemProbeDataModule{SystemProbeDataIssue: gpuenvironment.NewSystemProbeDataIssue()}}
}

// BuiltInPeriodicHealthCheck returns nil because GPU components detect failures.
func (m *systemProbeDataModule) BuiltInPeriodicHealthCheck() *runnerdef.BuiltInPeriodicHealthCheck {
	return nil
}

// BuiltInStartupHealthCheck returns nil because GPU components detect failures.
func (m *systemProbeDataModule) BuiltInStartupHealthCheck() *runnerdef.BuiltInHealthCheck {
	return nil
}
