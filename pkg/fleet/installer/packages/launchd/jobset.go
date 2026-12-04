// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build darwin

package launchd

import (
	"context"
	"errors"
	"fmt"

	"github.com/DataDog/datadog-agent/pkg/fleet/installer/units"
	"github.com/DataDog/datadog-agent/pkg/fleet/installer/units/darwinunits"
)

// Variant selects one of the two job sets a label is defined for, by the suffix of its label.
type Variant string

const (
	// Stable is the job set that runs normally: supervised by launchd, reading the stable
	// configuration directory.
	Stable Variant = ""
	// Experiment is the job set a configuration experiment runs under: not respawned by launchd,
	// reading the experiment configuration directory.
	Experiment Variant = "-exp"
)

// Definition returns the job definition of label in the given variant.
func Definition(label string, variant Variant) ([]byte, error) {
	for _, job := range units.Fields(darwinunits.Launchd) {
		if job.ServiceName(false) == label {
			return job.Content(units.PackageTypeDMG, variant == Experiment)
		}
	}
	return nil, fmt.Errorf("no job definition for %s", label)
}

// JobSet is a group of launchd jobs that are loaded and unloaded together, in either variant.
//
// The two variants are two separate job sets, not one job restarted with different arguments.
// Everything that distinguishes an experiment (which configuration directory it reads, and above
// all that launchd does not respawn it) is baked into the job definition, so an experiment that exits is terminal rather than one iteration of a respawn
// loop, and the stable definition stays untouched on disk the whole time an experiment runs.
type JobSet struct {
	// Labels are the job labels without their variant suffix, in the order they are loaded.
	Labels []string
	// Dir is the directory job definitions are written to. Empty means the system domain's
	// directory.
	Dir string
	// Client runs launchctl for this set.
	Client *Client
}

// Job returns the job record for one label in the given variant.
func (s JobSet) Job(label string, variant Variant) Job {
	return Job{Label: label + string(variant), Dir: s.Dir}
}

// Write writes every job definition in the set, in the given variant, to disk. It does not load
// them.
func (s JobSet) Write(variant Variant) error {
	for _, label := range s.Labels {
		definition, err := Definition(label, variant)
		if err != nil {
			return fmt.Errorf("could not read the job definition for %s: %w", label+string(variant), err)
		}
		if err := s.Job(label, variant).Write(definition); err != nil {
			return err
		}
	}
	return nil
}

// Remove removes every job definition in the set, in the given variant, from disk. It succeeds
// when a definition is already absent. A definition that cannot be removed does not stop the
// others from being removed.
func (s JobSet) Remove(variant Variant) error {
	var errs []error
	for _, label := range s.Labels {
		if err := s.Job(label, variant).Remove(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// Start loads and starts every job in the set, in the given variant, in order.
//
// Enable is a separate step from Bootstrap because launchd's disabled override survives both a
// bootout and a rewritten definition. A disabled job cannot be bootstrapped, so Enable must
// precede Bootstrap.
func (s JobSet) Start(ctx context.Context, variant Variant) error {
	for _, label := range s.Labels {
		if err := s.start(ctx, s.Job(label, variant), variant); err != nil {
			return err
		}
	}
	return nil
}

// Swap hands one label over from one variant to the other: it unloads the label's job in the from
// variant, then loads and starts it in the to variant. The to job is only started once the from job
// has left the domain, so the two never run at once.
//
// The to definition must already be on disk: a configuration experiment only unloads the stable
// jobs, which the install wrote, and writes the experiment ones when it starts.
func (s JobSet) Swap(ctx context.Context, label string, from, to Variant) error {
	if err := s.Client.Bootout(ctx, label+string(from)); err != nil {
		return err
	}
	return s.start(ctx, s.Job(label, to), to)
}

// start loads and starts one job whose definition is on disk.
//
// A stable job starts at load (RunAtLoad), so it is not kickstarted: kickstarting a job launchd
// cannot spawn blocks. An experiment job does not start at load, so it is kickstarted.
func (s JobSet) start(ctx context.Context, job Job, variant Variant) error {
	// Bootout first so the definition on disk is the one launchd runs: launchd caches the
	// definition it loaded, and bootstrapping over a loaded job is a no-op.
	if err := s.Client.Bootout(ctx, job.Label); err != nil {
		return err
	}
	if err := s.Client.Enable(ctx, job.Label); err != nil {
		return err
	}
	if err := s.Client.Bootstrap(ctx, job); err != nil {
		return err
	}
	if variant == Stable {
		return nil
	}
	return s.Client.Kickstart(ctx, job.Label, false)
}

// Stop unloads every job in the set, in the given variant, in reverse order.
//
// The jobs are unloaded in reverse so a job is never left running against a dependency that has
// already gone away. A job that cannot be unloaded does not stop the others from being unloaded.
func (s JobSet) Stop(ctx context.Context, variant Variant) error {
	var errs []error
	for i := len(s.Labels) - 1; i >= 0; i-- {
		if err := s.Client.Bootout(ctx, s.Labels[i]+string(variant)); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// Statuses returns launchd's current status for every job in the set, in the given variant, in
// order. A job that is loaded but not running is kept rather than dropped: a
// sibling that has already exited carries a recorded LastExitStatus/HasExited that a caller
// watching for that exact condition needs, not just silence.
func (s JobSet) Statuses(ctx context.Context, variant Variant) ([]JobStatus, error) {
	statuses := make([]JobStatus, 0, len(s.Labels))
	for _, label := range s.Labels {
		status, err := s.Client.Print(ctx, label+string(variant))
		if err != nil {
			return nil, fmt.Errorf("could not get status for %s: %w", label+string(variant), err)
		}
		statuses = append(statuses, status)
	}
	return statuses, nil
}
