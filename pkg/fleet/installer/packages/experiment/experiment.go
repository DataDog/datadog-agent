// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package experiment holds the platform-independent pieces of the installer's
// configuration experiment lifecycle: the experiment deadline and the installer
// lock the unit supervisor takes before it replaces the installer daemon.
package experiment

// Variant selects one of the two unit sets a configuration experiment swaps
// between.
type Variant int

const (
	// Stable is the unit set that runs normally.
	Stable Variant = iota
	// Experiment is the unit set a configuration experiment runs under. Its
	// units are never restarted on exit.
	Experiment
)
