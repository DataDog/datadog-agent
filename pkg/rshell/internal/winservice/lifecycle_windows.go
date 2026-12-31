// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build windows

package winservice

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/DataDog/datadog-agent/pkg/rshell/builtins"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
)

func (c Client) Plan(ctx context.Context, name string, action builtins.WindowsServiceAction) (builtins.WindowsServicePlan, error) {
	return buildPlan(ctx, c, name, action)
}

func (c Client) Run(ctx context.Context, plan builtins.WindowsServicePlan, noWait bool, timeout time.Duration) error {
	return runPlan(ctx, c, plan, noWait, timeout)
}

func (Client) StartService(ctx context.Context, name string, shouldWait bool, timeout time.Duration) error {
	return transition(ctx, name, svc.Running, shouldWait, timeout)
}

func (Client) StopService(ctx context.Context, name string, shouldWait bool, timeout time.Duration) error {
	return transition(ctx, name, svc.Stopped, shouldWait, timeout)
}

// checkTransition decides, from the current state, whether a request is
// needed. done is true when the service is already in the target state. A
// stop is accepted from running or paused, because Windows counts a paused
// service as active and lists it among the dependents a stop must stop first.
// A start is accepted only from stopped. Pending states are refused.
func checkTransition(name string, current, target svc.State) (done bool, err error) {
	if current == target {
		return true, nil
	}
	if target == svc.Stopped && (current == svc.Running || current == svc.Paused) {
		return false, nil
	}
	if target == svc.Running && current == svc.Stopped {
		return false, nil
	}
	state := stateName(uint32(current))
	hint := ""
	if strings.HasSuffix(state, "-pending") {
		hint = "; wait for the pending transition to finish"
	}
	return false, fmt.Errorf("Windows service %q: cannot change state from %s%s", name, state, hint)
}

func transition(ctx context.Context, name string, target svc.State, shouldWait bool, timeout time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	access := uint32(windows.SERVICE_QUERY_STATUS)
	if target == svc.Running {
		access |= windows.SERVICE_START
	} else {
		access |= windows.SERVICE_STOP
	}
	s, err := open(name, access)
	if err != nil {
		return err
	}
	defer s.Close()
	status, err := s.Query()
	if err != nil {
		return fmt.Errorf("Windows service %q: query state: %w", name, err)
	}
	if done, err := checkTransition(name, status.State, target); done || err != nil {
		return err
	}
	// The deadline may have passed while opening and querying the service;
	// never send the request after cancellation.
	if err := ctx.Err(); err != nil {
		return err
	}
	if target == svc.Running {
		err = s.Start()
	} else {
		_, err = s.Control(svc.Stop)
	}
	if errors.Is(err, windows.ERROR_DEPENDENT_SERVICES_RUNNING) {
		return fmt.Errorf("Windows service %q: %w: %w", name, errDependentsRunning, err)
	}
	if err != nil {
		return fmt.Errorf("Windows service %q: transition request: %w", name, err)
	}
	if shouldWait {
		if err := wait(ctx, s, target, timeout); err != nil {
			return fmt.Errorf("Windows service %q: transition accepted but completion uncertain: %w", name, err)
		}
	}
	return nil
}
