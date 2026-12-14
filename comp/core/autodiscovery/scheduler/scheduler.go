// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package scheduler provides the `Scheduler` interface that should be
// implemented for any scheduler that wants to plug in `autodiscovery`. It also
// defines the `Controller` which dispatches all instructions from
// `autodiscovery` to all the registered schedulers.
package scheduler

import (
	"github.com/DataDog/datadog-agent/comp/core/autodiscovery/integration"
	workloadfilter "github.com/DataDog/datadog-agent/comp/core/workloadfilter/def"
)

// Scheduler is the interface that should be implemented if you want to schedule and
// unschedule integrations.  Values implementing this interface can be passed to the
// Controller's Register method (or AutoConf.AddScheduler).
type Scheduler interface {
	// Schedule zero or more new configurations.
	Schedule([]integration.Config)

	// Unschedule zero or more configurations that were previously scheduled.
	Unschedule([]integration.Config)

	// Stop the scheduler.  This method is called from the Controller's Stop
	// method.  Note that currently-scheduled configs are _not_ unscheduled when
	// the Controller stops.
	Stop()

	// ExclusionScopes returns the scopes the Controller applies before
	// scheduling a config. An exclusion in any of these scopes prevents
	// scheduling and unschedules a config that was previously included.
	ExclusionScopes() []workloadfilter.Scope
}

// UnscheduleRetrier retries cleanup by Config.Digest when a config is removed
// after it was excluded. Only work left over from a failed stop is retried.
type UnscheduleRetrier interface {
	RetryUnschedule(digest string)
}

// ExclusionChangeObserver is implemented by schedulers that forward configs and
// need to preserve exclusion changes for their consumers.
type ExclusionChangeObserver interface {
	OnExclusionChange(previous, current integration.Config)
}
