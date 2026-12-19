// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package winservice

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/DataDog/datadog-agent/pkg/rshell/builtins"
)

// lifecycleBackend keeps the planner and transition ordering testable without
// mutating installed Windows services in CI.
type lifecycleBackend interface {
	serviceGraph
	StartService(context.Context, string, bool, time.Duration) error
	StopService(context.Context, string, bool, time.Duration) error
}

// errDependentsRunning marks a stop request that Windows refused because a
// dependent service is active. The stop phase treats it as one more round.
var errDependentsRunning = errors.New("a dependent service is running")

// maxStopRounds bounds how often the stop phase re-plans after dependents
// become active again, in addition to the run's deadline. A normal stop with
// dependents takes two rounds: one to stop them, one to stop the service.
const maxStopRounds = 10

// runPlan executes a lifecycle action. The stop phase re-plans every round:
// it stops whichever dependents are active, including ones that restarted or
// became active after planning, until the named service stops, the run's
// context ends, or maxStopRounds is reached. A restart then starts the named
// service and every dependent the stop phase stopped. Start plans are built
// once, after the stop phase; a Windows error during a start is returned as
// is. A failure after accepted transitions reports partial progress; no
// rollback is attempted.
func runPlan(ctx context.Context, backend lifecycleBackend, plan builtins.WindowsServicePlan, noWait bool, timeout time.Duration) error {
	if timeout <= 0 || timeout > 5*time.Minute {
		return fmt.Errorf("Windows service %q: invalid per-service timeout %s", plan.Service, timeout)
	}
	if len(plan.Affected) == 0 || len(plan.Affected) > builtins.MaxWindowsServiceNames || !containsKey(plan.Affected, plan.Service) {
		return fmt.Errorf("Windows service %q: invalid lifecycle plan", plan.Service)
	}
	r := &lifecycleRun{ctx: ctx, backend: backend, plan: plan, noWait: noWait, timeout: timeout}
	switch plan.Action {
	case builtins.WindowsServiceStop:
		return r.stopPhase(true)
	case builtins.WindowsServiceRestart:
		if err := r.stopPhase(false); err != nil {
			return err
		}
		// Restored dependents come back running, including any that were
		// paused: Windows counts paused services as active dependents, and
		// sc has no pause control. This is documented in SHELL_FEATURES.md.
		restore := slices.Clone(r.stoppedDependents)
		slices.Reverse(restore) // the last dependents stopped are the closest to the service
		return r.startPhase(append([]string{plan.Service}, restore...))
	case builtins.WindowsServiceStart:
		return r.startPhase([]string{plan.Service})
	}
	return fmt.Errorf("Windows service %q: unsupported lifecycle action %q", plan.Service, plan.Action)
}

type lifecycleRun struct {
	ctx     context.Context
	backend lifecycleBackend
	plan    builtins.WindowsServicePlan
	noWait  bool
	timeout time.Duration

	completed         int
	affected          []string
	stoppedDependents []string
}

func (r *lifecycleRun) fail(format string, args ...any) error {
	return fmt.Errorf("Windows service %q: "+format+" after %d accepted transitions", append(append([]any{r.plan.Service}, args...), r.completed)...)
}

// track enforces the service limit across every service the run touches.
func (r *lifecycleRun) track(key string) error {
	if !containsKey(r.affected, key) {
		if len(r.affected) == builtins.MaxWindowsServiceNames {
			return r.fail("more than %d services affected", builtins.MaxWindowsServiceNames)
		}
		r.affected = append(r.affected, key)
	}
	return nil
}

// stopPhase stops the named service. final is true when the service's stop is
// the run's last transition, so --no-wait may return as soon as Windows
// accepts it.
func (r *lifecycleRun) stopPhase(final bool) error {
	for round := 1; round <= maxStopRounds; round++ {
		if err := r.ctx.Err(); err != nil {
			return r.fail("cancelled: %w", err)
		}
		current, err := buildPlan(r.ctx, r.backend, r.plan.Service, builtins.WindowsServiceStop)
		if err != nil {
			return r.fail("replan: %w", err)
		}
		dependents := current.StopOrder[:len(current.StopOrder)-1] // the named service is last
		if len(dependents) > 0 {
			if r.plan.TargetOnly {
				return r.fail("--target-only refuses active dependent %q", dependents[0])
			}
			for _, key := range dependents {
				if err := r.track(key); err != nil {
					return err
				}
				err := r.backend.StopService(r.ctx, key, true, r.timeout)
				if errors.Is(err, errDependentsRunning) {
					break // one of key's own dependents restarted: re-plan
				}
				if err != nil {
					return r.fail("transition %q failed: %w", key, err)
				}
				r.completed++
				if !containsKey(r.stoppedDependents, key) {
					r.stoppedDependents = append(r.stoppedDependents, key)
				}
			}
			continue // re-plan: a dependent may have become active again
		}
		if err := r.track(r.plan.Service); err != nil {
			return err
		}
		err = r.backend.StopService(r.ctx, r.plan.Service, !(final && r.noWait), r.timeout)
		if errors.Is(err, errDependentsRunning) {
			continue
		}
		if err != nil {
			return r.fail("transition %q failed: %w", r.plan.Service, err)
		}
		r.completed++
		return nil
	}
	return r.fail("dependents kept becoming active; gave up after %d rounds", maxStopRounds)
}

// startPhase starts keys in order, each after its prerequisites that are not
// running. Only the last transition may return early with --no-wait.
func (r *lifecycleRun) startPhase(keys []string) error {
	if err := r.ctx.Err(); err != nil {
		return r.fail("cancelled: %w", err)
	}
	startPlan, err := buildStartPlan(r.ctx, r.backend, r.plan.Service, keys)
	if err != nil {
		return r.fail("plan start: %w", err)
	}
	for _, key := range startPlan.StartOrder {
		if r.plan.TargetOnly && !strings.EqualFold(key, r.plan.Service) {
			return r.fail("--target-only refuses stopped prerequisite %q", key)
		}
		if err := r.track(key); err != nil {
			return err
		}
	}
	for i, key := range startPlan.StartOrder {
		wait := !r.noWait || i+1 < len(startPlan.StartOrder)
		if err := r.backend.StartService(r.ctx, key, wait, r.timeout); err != nil {
			return r.fail("transition %q failed: %w", key, err)
		}
		r.completed++
	}
	return nil
}
