// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2024-present Datadog, Inc.

package common

import "testing"

// Context defines an interface that allows to get information about current test context
type Context interface {
	T() *testing.T
	Logf(format string, args ...any)
	FailNow(format string, args ...any)
	SessionOutputDir() string
}

// Initializable defines the interface for an object that needs to be initialized
type Initializable interface {
	Init(Context) error
}

// Diagnosable defines the interface for an object that can dump diagnostic information
// and store files in an output directory
type Diagnosable interface {
	Diagnose(outputDir string) (string, error)
}

// FinalDiagnosable is implemented by environments whose diagnostics can disrupt the tests that follow
// them. For example, generating an agent flare raises the memory usage of the agent container, which
// can then exceed its limit and be OOM killed. BaseSuite calls FinalDiagnose once, at the end of a
// suite in which a test failed, before the stack is destroyed, while Diagnose runs after each failure
// and should then only collect what cannot disrupt the next tests. FinalDiagnose must report errors
// rather than call require or FailNow: the runtime.Goexit they trigger cannot be recovered and would
// skip the stack destroy.
type FinalDiagnosable interface {
	FinalDiagnose(outputDir string) (string, error)
}

// Coverageable defines the interface for an environment that can generage coverage information about the agent under test
// and store files in an output directory
type Coverageable interface {
	Coverage(outputDir string) (string, error)
}

// CoverageRequiredOverrideable defines an optional interface for environments that support overriding
// the default coverage required setting per agent. Each key in the map must match a CoverageTargetSpec.AgentName.
type CoverageRequiredOverrideable interface {
	SetCoverageRequiredOverride(overrides map[string]bool)
}
