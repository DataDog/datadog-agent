// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build darwin

package packages

import (
	"context"
	"errors"

	"github.com/DataDog/datadog-agent/pkg/fleet/installer/packages/launchd"
	"github.com/DataDog/datadog-agent/pkg/fleet/installer/units"
)

// unitPath is indirected with writeUnit and removeUnit so the hook tests never touch
// /Library/LaunchDaemons.
var unitPath = units.Unit.Path

// The stable and experiment variants of a job are two separate jobs, not one job restarted with
// different arguments. Everything that distinguishes an experiment (which configuration directory
// it reads, and above all that launchd does not respawn it) is baked into the job definition, so
// an experiment that exits is terminal rather than one iteration of a respawn loop, and the stable
// definition stays untouched on disk the whole time an experiment runs.

// writeJobs writes the definitions of jobs in the given variant. It does not load them.
func writeJobs(jobs []units.Unit, exp bool) error {
	for _, job := range jobs {
		if err := writeUnit(job, units.PackageTypeDMG, exp); err != nil {
			return err
		}
	}
	return nil
}

// removeJobs removes the definitions of jobs in the given variant. A definition that cannot be
// removed does not stop the others from being removed.
func removeJobs(jobs []units.Unit, exp bool) error {
	var errs []error
	for _, job := range jobs {
		errs = append(errs, removeUnit(job, units.PackageTypeDMG, exp))
	}
	return errors.Join(errs...)
}

// startJobs loads and starts every job, in the given variant, in order.
func startJobs(ctx context.Context, client *launchd.Client, jobs []units.Unit, exp bool) error {
	for _, job := range jobs {
		if err := startJob(ctx, client, job, exp); err != nil {
			return err
		}
	}
	return nil
}

// startJob loads and starts one job whose definition is on disk.
//
// A stable job starts at load (RunAtLoad), so it is not kickstarted: kickstarting a job launchd
// cannot spawn blocks. An experiment job does not start at load, so it is kickstarted.
func startJob(ctx context.Context, client *launchd.Client, job units.Unit, exp bool) error {
	path, err := unitPath(job, units.PackageTypeDMG, exp)
	if err != nil {
		return err
	}
	label := job.ServiceName(exp)
	if err := client.Load(ctx, label, path); err != nil {
		return err
	}
	if !exp {
		return nil
	}
	return client.Kickstart(ctx, label, false)
}

// swapJob hands one job over to the given variant: it unloads the job in the other variant, then
// loads and starts it in the given one. The new job is only started once the other one has left
// the domain, so the two never run at once.
//
// The new definition must already be on disk: a configuration experiment only unloads the stable
// jobs, which the install wrote, and writes the experiment ones when it starts.
func swapJob(ctx context.Context, client *launchd.Client, job units.Unit, exp bool) error {
	if err := client.Bootout(ctx, job.ServiceName(!exp)); err != nil {
		return err
	}
	return startJob(ctx, client, job, exp)
}

// stopJobs unloads every job, in the given variant, in reverse order.
//
// The jobs are unloaded in reverse so a job is never left running against a dependency that has
// already gone away. A job that cannot be unloaded does not stop the others from being unloaded.
func stopJobs(ctx context.Context, client *launchd.Client, jobs []units.Unit, exp bool) error {
	var errs []error
	for i := len(jobs) - 1; i >= 0; i-- {
		if err := client.Bootout(ctx, jobs[i].ServiceName(exp)); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
