// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package winservice

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/DataDog/datadog-agent/pkg/rshell/builtins"
)

// serviceGraph is deliberately narrower than the native SCM client. A graph
// snapshot is advisory: Run plans the stop phase again in every round and
// plans the start phase after the stop phase has finished.
type serviceGraph interface {
	Status(context.Context, string) (builtins.WindowsServiceStatus, error)
	Config(context.Context, string) (builtins.WindowsServiceConfig, error)
	ActiveDependents(context.Context, string) ([]string, error)
}

// stateRunning is the State reported by Status for SERVICE_RUNNING.
const stateRunning = "running"

func containsKey(names []string, name string) bool {
	for _, candidate := range names {
		if strings.EqualFold(candidate, name) {
			return true
		}
	}
	return false
}

func validKey(key string) bool {
	return key != "" && len(key) <= 256 && !strings.ContainsAny(key, "/\\:*?\r\n")
}

// planner accumulates one plan. Names join the affected set before traversal
// continues, so a cycle or a graph larger than the fixed limit fails before
// any effect.
type planner struct {
	ctx   context.Context
	graph serviceGraph
	name  string
	plan  builtins.WindowsServicePlan

	visitingStop, visitedStop   []string
	visitingStart, visitedStart []string
}

func newPlanner(ctx context.Context, graph serviceGraph, name string, action builtins.WindowsServiceAction) (*planner, error) {
	if !validKey(name) {
		return nil, fmt.Errorf("invalid local Windows service key %q", name)
	}
	return &planner{ctx: ctx, graph: graph, name: name, plan: builtins.WindowsServicePlan{Service: name, Action: action}}, nil
}

func (p *planner) addAffected(key string) error {
	if !validKey(key) {
		return fmt.Errorf("Windows service %q: invalid dependency key %q", p.name, key)
	}
	if !containsKey(p.plan.Affected, key) {
		if len(p.plan.Affected) == builtins.MaxWindowsServiceNames {
			return fmt.Errorf("Windows service %q: dependency graph exceeds %d services", p.name, builtins.MaxWindowsServiceNames)
		}
		p.plan.Affected = append(p.plan.Affected, key)
	}
	return nil
}

// stop adds key's active dependents, leaves first, then key itself.
func (p *planner) stop(key string) error {
	if err := p.ctx.Err(); err != nil {
		return err
	}
	if containsKey(p.visitingStop, key) {
		return fmt.Errorf("Windows service %q: dependent-service cycle at %q", p.name, key)
	}
	if containsKey(p.visitedStop, key) {
		return nil
	}
	if err := p.addAffected(key); err != nil {
		return err
	}
	p.visitingStop = append(p.visitingStop, key)
	dependents, err := p.graph.ActiveDependents(p.ctx, key)
	if err != nil {
		return fmt.Errorf("Windows service %q: list dependents of %q: %w", p.name, key, err)
	}
	if len(dependents) > builtins.MaxWindowsServiceNames {
		return fmt.Errorf("Windows service %q: too many dependents of %q", p.name, key)
	}
	dependents = slices.Clone(dependents)
	slices.Sort(dependents)
	for _, dependent := range dependents {
		if err := p.stop(dependent); err != nil {
			return err
		}
	}
	p.visitingStop = p.visitingStop[:len(p.visitingStop)-1]
	p.visitedStop = append(p.visitedStop, key)
	p.plan.StopOrder = append(p.plan.StopOrder, key)
	return nil
}

// start adds key's prerequisites that are not running, then key itself.
// Dependencies point from a service to its prerequisites, so starting a
// service leaves an already-running prerequisite untouched. A prerequisite
// this plan stops first (restart) is treated as not running.
func (p *planner) start(key string) error {
	if err := p.ctx.Err(); err != nil {
		return err
	}
	if containsKey(p.visitingStart, key) {
		return fmt.Errorf("Windows service %q: prerequisite cycle at %q", p.name, key)
	}
	if containsKey(p.visitedStart, key) {
		return nil
	}
	if err := p.addAffected(key); err != nil {
		return err
	}
	p.visitingStart = append(p.visitingStart, key)
	config, err := p.graph.Config(p.ctx, key)
	if err != nil {
		return fmt.Errorf("Windows service %q: read prerequisites of %q: %w", p.name, key, err)
	}
	if !strings.EqualFold(config.Name, key) {
		return fmt.Errorf("Windows service %q: mismatched configuration for %q", p.name, key)
	}
	if len(config.Dependencies) > builtins.MaxWindowsServiceNames {
		return fmt.Errorf("Windows service %q: too many prerequisites of %q", p.name, key)
	}
	dependencies := slices.Clone(config.Dependencies)
	slices.Sort(dependencies)
	for _, dependency := range dependencies {
		if strings.HasPrefix(dependency, "+") {
			return fmt.Errorf("Windows service %q: load-order group %q of %q cannot be resolved without host-wide enumeration", p.name, dependency, key)
		}
		if !containsKey(p.plan.StopOrder, dependency) {
			status, err := p.graph.Status(p.ctx, dependency)
			if err != nil {
				return fmt.Errorf("Windows service %q: read state of prerequisite %q: %w", p.name, dependency, err)
			}
			if status.State == stateRunning {
				continue
			}
		}
		if err := p.start(dependency); err != nil {
			return err
		}
	}
	p.visitingStart = p.visitingStart[:len(p.visitingStart)-1]
	p.visitedStart = append(p.visitedStart, key)
	p.plan.StartOrder = append(p.plan.StartOrder, key)
	return nil
}

// buildPlan builds the preview plan that the command shows and checks before
// Run: the services a lifecycle action would change, given the current state.
func buildPlan(ctx context.Context, graph serviceGraph, name string, action builtins.WindowsServiceAction) (builtins.WindowsServicePlan, error) {
	if action != builtins.WindowsServiceStart && action != builtins.WindowsServiceStop && action != builtins.WindowsServiceRestart {
		return builtins.WindowsServicePlan{}, fmt.Errorf("Windows service %q: unsupported lifecycle action %q", name, action)
	}
	p, err := newPlanner(ctx, graph, name, action)
	if err != nil {
		return builtins.WindowsServicePlan{}, err
	}
	switch action {
	case builtins.WindowsServiceStart:
		err = p.start(name)
	case builtins.WindowsServiceStop:
		err = p.stop(name)
	case builtins.WindowsServiceRestart:
		if err = p.stop(name); err != nil {
			break
		}
		if err = p.start(name); err != nil {
			break
		}
		// StopOrder is leaf-to-root. Restart the root, then restore the
		// dependents that are active now.
		for i := len(p.plan.StopOrder) - 2; i >= 0 && err == nil; i-- {
			err = p.start(p.plan.StopOrder[i])
		}
	}
	if err != nil {
		return builtins.WindowsServicePlan{}, err
	}
	return p.plan, nil
}

// buildStartPlan plans starting each key in order, together with the
// prerequisites of each that are not running.
func buildStartPlan(ctx context.Context, graph serviceGraph, name string, keys []string) (builtins.WindowsServicePlan, error) {
	p, err := newPlanner(ctx, graph, name, builtins.WindowsServiceStart)
	if err != nil {
		return builtins.WindowsServicePlan{}, err
	}
	for _, key := range keys {
		if err := p.start(key); err != nil {
			return builtins.WindowsServicePlan{}, err
		}
	}
	return p.plan, nil
}
