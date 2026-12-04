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
)

// JobSet is a group of launchd jobs that are loaded and unloaded together, as their stable or
// experiment variant.
//
// The two variants are two separate job sets, not one job restarted with different arguments.
// Everything that distinguishes an experiment (which configuration directory it reads, and above
// all that launchd does not respawn it) is baked into the job definition, so an experiment that exits is terminal rather than one iteration of a respawn
// loop, and the stable definition stays untouched on disk the whole time an experiment runs.
type JobSet struct {
	// Jobs are the jobs, in the order they are loaded. Their definitions are written and removed
	// through the units package.
	Jobs []units.Unit
	// Dir is the directory job definitions are bootstrapped from. Empty means the system domain's
	// directory.
	Dir string
	// Client runs launchctl for this set.
	Client *Client
}

func (s JobSet) job(u units.Unit, exp bool) Job {
	return Job{Label: u.ServiceName(exp), Dir: s.Dir}
}

// Start loads and starts every job in the set, in the given variant, in order.
//
// Enable is a separate step from Bootstrap because launchd's disabled override survives both a
// bootout and a rewritten definition. A disabled job cannot be bootstrapped, so Enable must
// precede Bootstrap.
func (s JobSet) Start(ctx context.Context, exp bool) error {
	for _, u := range s.Jobs {
		if err := s.start(ctx, s.job(u, exp), exp); err != nil {
			return err
		}
	}
	return nil
}

// Swap hands one job over to the given variant: it unloads the job in the other variant, then
// loads and starts it in the given one. The new job is only started once the other one has left
// the domain, so the two never run at once.
//
// The new definition must already be on disk: a configuration experiment only unloads the stable
// jobs, which the install wrote, and writes the experiment ones when it starts.
func (s JobSet) Swap(ctx context.Context, u units.Unit, exp bool) error {
	if err := s.Client.Bootout(ctx, u.ServiceName(!exp)); err != nil {
		return err
	}
	return s.start(ctx, s.job(u, exp), exp)
}

// start loads and starts one job whose definition is on disk.
//
// A stable job starts at load (RunAtLoad), so it is not kickstarted: kickstarting a job launchd
// cannot spawn blocks. An experiment job does not start at load, so it is kickstarted.
func (s JobSet) start(ctx context.Context, job Job, exp bool) error {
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
	if !exp {
		return nil
	}
	return s.Client.Kickstart(ctx, job.Label, false)
}

// Stop unloads every job in the set, in the given variant, in reverse order.
//
// The jobs are unloaded in reverse so a job is never left running against a dependency that has
// already gone away. A job that cannot be unloaded does not stop the others from being unloaded.
func (s JobSet) Stop(ctx context.Context, exp bool) error {
	var errs []error
	for i := len(s.Jobs) - 1; i >= 0; i-- {
		if err := s.Client.Bootout(ctx, s.Jobs[i].ServiceName(exp)); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// Statuses returns launchd's current status for every job in the set, in the given variant, in
// order. A job that is loaded but not running is kept rather than dropped: a
// sibling that has already exited carries a recorded LastExitStatus/HasExited that a caller
// watching for that exact condition needs, not just silence.
func (s JobSet) Statuses(ctx context.Context, exp bool) ([]JobStatus, error) {
	statuses := make([]JobStatus, 0, len(s.Jobs))
	for _, u := range s.Jobs {
		status, err := s.Client.Print(ctx, u.ServiceName(exp))
		if err != nil {
			return nil, fmt.Errorf("could not get status for %s: %w", u.ServiceName(exp), err)
		}
		statuses = append(statuses, status)
	}
	return statuses, nil
}
