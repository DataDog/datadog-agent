// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package winservice

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/rshell/builtins"
)

type fakeGraph struct {
	deps       map[string][]string
	dependents map[string][]string
	active     map[string]bool
	calls      []string
	timeouts   []time.Duration
	onStop     func(string)
	stopErr    func(string) error
	failStart  string
}

func (f *fakeGraph) Config(_ context.Context, name string) (builtins.WindowsServiceConfig, error) {
	deps, ok := f.deps[name]
	if !ok {
		return builtins.WindowsServiceConfig{}, fmt.Errorf("unknown service %q", name)
	}
	return builtins.WindowsServiceConfig{Name: name, Dependencies: deps}, nil
}

func (f *fakeGraph) Status(_ context.Context, name string) (builtins.WindowsServiceStatus, error) {
	if _, ok := f.deps[name]; !ok {
		return builtins.WindowsServiceStatus{}, fmt.Errorf("unknown service %q", name)
	}
	state := "stopped"
	if f.active[name] {
		state = stateRunning
	}
	return builtins.WindowsServiceStatus{Name: name, State: state}, nil
}

func (f *fakeGraph) ActiveDependents(_ context.Context, name string) ([]string, error) {
	deps, ok := f.dependents[name]
	if !ok {
		return nil, nil
	}
	var active []string
	for _, dependent := range deps {
		if f.active[dependent] {
			active = append(active, dependent)
		}
	}
	return active, nil
}

func (f *fakeGraph) StartService(_ context.Context, name string, wait bool, timeout time.Duration) error {
	f.calls = append(f.calls, fmt.Sprintf("start %s wait=%t", name, wait))
	f.timeouts = append(f.timeouts, timeout)
	if f.failStart == name {
		return errors.New("start rejected")
	}
	f.active[name] = true
	return nil
}

func (f *fakeGraph) StopService(_ context.Context, name string, wait bool, timeout time.Duration) error {
	f.calls = append(f.calls, fmt.Sprintf("stop %s wait=%t", name, wait))
	f.timeouts = append(f.timeouts, timeout)
	if f.stopErr != nil {
		if err := f.stopErr(name); err != nil {
			return err
		}
	}
	f.active[name] = false
	if f.onStop != nil {
		f.onStop(name)
	}
	return nil
}

func TestStartPlansPrerequisitesBeforeTarget(t *testing.T) {
	f := &fakeGraph{deps: map[string][]string{"app": {"db", "agent"}, "db": {"disk"}, "agent": nil, "disk": nil}, active: map[string]bool{}}
	plan, err := buildPlan(context.Background(), f, "app", builtins.WindowsServiceStart)
	require.NoError(t, err)
	require.Equal(t, []string{"agent", "disk", "db", "app"}, plan.StartOrder)
	require.Len(t, plan.Affected, 4)
	require.NoError(t, runPlan(context.Background(), f, plan, true, 7*time.Second))
	require.Equal(t, []string{"start agent wait=true", "start disk wait=true", "start db wait=true", "start app wait=false"}, f.calls)
	require.Equal(t, []time.Duration{7 * time.Second, 7 * time.Second, 7 * time.Second, 7 * time.Second}, f.timeouts)
}

func TestStartLeavesRunningPrerequisitesOutOfPlan(t *testing.T) {
	f := &fakeGraph{deps: map[string][]string{"app": {"rpcss", "db"}, "db": {"rpcss"}, "rpcss": nil}, active: map[string]bool{"rpcss": true}}
	plan, err := buildPlan(context.Background(), f, "app", builtins.WindowsServiceStart)
	require.NoError(t, err)
	require.Equal(t, []string{"db", "app"}, plan.StartOrder)
	require.NotContains(t, plan.Affected, "rpcss")
	require.NoError(t, runPlan(context.Background(), f, plan, false, 30*time.Second))
	require.Equal(t, []string{"start db wait=true", "start app wait=true"}, f.calls)

	// With every prerequisite running, only the target is affected.
	f = &fakeGraph{deps: map[string][]string{"app": {"rpcss"}, "rpcss": nil}, active: map[string]bool{"rpcss": true}}
	plan, err = buildPlan(context.Background(), f, "app", builtins.WindowsServiceStart)
	require.NoError(t, err)
	require.Equal(t, []string{"app"}, plan.Affected)
}

func TestRestartLeavesRunningPrerequisitesOutOfPlan(t *testing.T) {
	f := &fakeGraph{
		deps:       map[string][]string{"root": {"rpcss"}, "child": {"root", "rpcss"}, "rpcss": nil},
		dependents: map[string][]string{"root": {"child"}},
		active:     map[string]bool{"root": true, "child": true, "rpcss": true},
	}
	plan, err := buildPlan(context.Background(), f, "root", builtins.WindowsServiceRestart)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"child", "root"}, plan.Affected)
	require.NoError(t, runPlan(context.Background(), f, plan, false, 30*time.Second))
	require.Equal(t, []string{"stop child wait=true", "stop root wait=true", "start root wait=true", "start child wait=true"}, f.calls)
}

func TestStopPlansActiveDependentsBeforeTarget(t *testing.T) {
	f := &fakeGraph{deps: map[string][]string{}, dependents: map[string][]string{"root": {"child"}, "child": {"grandchild"}}, active: map[string]bool{"root": true, "child": true, "grandchild": true}}
	plan, err := buildPlan(context.Background(), f, "root", builtins.WindowsServiceStop)
	require.NoError(t, err)
	require.Equal(t, []string{"grandchild", "child", "root"}, plan.StopOrder)
	require.NoError(t, runPlan(context.Background(), f, plan, true, 30*time.Second))
	require.Equal(t, []string{"stop grandchild wait=true", "stop child wait=true", "stop root wait=false"}, f.calls)
}

func TestRestartRestoresOnlyPreviouslyActiveDependents(t *testing.T) {
	f := &fakeGraph{
		deps:       map[string][]string{"root": nil, "child": {"root"}, "inactive": {"root"}},
		dependents: map[string][]string{"root": {"child", "inactive"}},
		active:     map[string]bool{"root": true, "child": true},
	}
	plan, err := buildPlan(context.Background(), f, "root", builtins.WindowsServiceRestart)
	require.NoError(t, err)
	require.Equal(t, []string{"child", "root"}, plan.StopOrder)
	require.Equal(t, []string{"root", "child"}, plan.StartOrder)
	require.NoError(t, runPlan(context.Background(), f, plan, false, 30*time.Second))
	require.Equal(t, []string{"stop child wait=true", "stop root wait=true", "start root wait=true", "start child wait=true"}, f.calls)
	require.False(t, f.active["inactive"])
}

func TestRestartRestoresEveryActiveDependent(t *testing.T) {
	f := &fakeGraph{
		deps:       map[string][]string{"root": nil, "a": {"root"}, "b": {"root"}},
		dependents: map[string][]string{"root": {"a", "b"}},
		active:     map[string]bool{"root": true, "a": true, "b": true},
	}
	plan, err := buildPlan(context.Background(), f, "root", builtins.WindowsServiceRestart)
	require.NoError(t, err)
	require.NoError(t, runPlan(context.Background(), f, plan, false, 30*time.Second))
	require.Equal(t, []string{
		"stop a wait=true", "stop b wait=true", "stop root wait=true",
		"start root wait=true", "start b wait=true", "start a wait=true",
	}, f.calls)
	require.True(t, f.active["a"])
	require.True(t, f.active["b"])
}

func TestStopStopsDependentAgainWhenItRestarts(t *testing.T) {
	f := &fakeGraph{
		deps:       map[string][]string{},
		dependents: map[string][]string{"root": {"a", "b"}},
		active:     map[string]bool{"root": true, "a": true, "b": true},
	}
	plan, err := buildPlan(context.Background(), f, "root", builtins.WindowsServiceStop)
	require.NoError(t, err)
	f.onStop = func(name string) {
		if name == "b" {
			f.active["a"] = true // something restarted a after it was stopped
		}
	}
	require.NoError(t, runPlan(context.Background(), f, plan, false, 30*time.Second))
	require.Equal(t, []string{"stop a wait=true", "stop b wait=true", "stop a wait=true", "stop root wait=true"}, f.calls)
	require.False(t, f.active["root"])
}

func TestStopAlsoStopsDependentThatBecomesActiveAfterPlanning(t *testing.T) {
	f := &fakeGraph{
		deps: map[string][]string{}, dependents: map[string][]string{"root": {"child", "late"}},
		active: map[string]bool{"root": true, "child": true},
	}
	plan, err := buildPlan(context.Background(), f, "root", builtins.WindowsServiceStop)
	require.NoError(t, err)
	require.Equal(t, []string{"child", "root"}, plan.StopOrder)
	f.onStop = func(name string) {
		if name == "child" {
			f.active["late"] = true
		}
	}
	require.NoError(t, runPlan(context.Background(), f, plan, true, 30*time.Second))
	require.Equal(t, []string{"stop child wait=true", "stop late wait=true", "stop root wait=false"}, f.calls)
}

func TestStopRetriesWhenWindowsReportsRunningDependents(t *testing.T) {
	f := &fakeGraph{deps: map[string][]string{}, dependents: map[string][]string{"root": {"a"}}, active: map[string]bool{"root": true}}
	plan, err := buildPlan(context.Background(), f, "root", builtins.WindowsServiceStop)
	require.NoError(t, err)
	refused := false
	f.stopErr = func(name string) error {
		if name == "root" && !refused {
			refused = true
			f.active["a"] = true // a started between our check and the stop request
			return errDependentsRunning
		}
		return nil
	}
	require.NoError(t, runPlan(context.Background(), f, plan, false, 30*time.Second))
	require.Equal(t, []string{"stop root wait=true", "stop a wait=true", "stop root wait=true"}, f.calls)
	require.False(t, f.active["root"])
}

func TestStopRetriesWhenDependentStopIsRefused(t *testing.T) {
	// root <- b <- a: a restarts after it is stopped, so Windows refuses b's
	// stop until a is stopped again.
	f := &fakeGraph{
		deps:       map[string][]string{},
		dependents: map[string][]string{"root": {"b"}, "b": {"a"}},
		active:     map[string]bool{"root": true, "b": true, "a": true},
	}
	plan, err := buildPlan(context.Background(), f, "root", builtins.WindowsServiceStop)
	require.NoError(t, err)
	require.Equal(t, []string{"a", "b", "root"}, plan.StopOrder)
	restarted := false
	f.onStop = func(name string) {
		if name == "a" && !restarted {
			restarted = true
			f.active["a"] = true
		}
	}
	f.stopErr = func(name string) error {
		if name == "b" && f.active["a"] {
			return errDependentsRunning
		}
		return nil
	}
	require.NoError(t, runPlan(context.Background(), f, plan, false, 30*time.Second))
	require.Equal(t, []string{"stop a wait=true", "stop b wait=true", "stop a wait=true", "stop b wait=true", "stop root wait=true"}, f.calls)
	require.False(t, f.active["root"])
}

func TestStopGivesUpWhenDependentKeepsRestarting(t *testing.T) {
	f := &fakeGraph{
		deps: map[string][]string{}, dependents: map[string][]string{"root": {"a"}},
		active: map[string]bool{"root": true, "a": true},
	}
	plan, err := buildPlan(context.Background(), f, "root", builtins.WindowsServiceStop)
	require.NoError(t, err)
	f.onStop = func(name string) {
		if name == "a" {
			f.active["a"] = true
		}
	}
	err = runPlan(context.Background(), f, plan, false, 30*time.Second)
	require.ErrorContains(t, err, fmt.Sprintf("gave up after %d rounds", maxStopRounds))
	require.Len(t, f.calls, maxStopRounds)
	require.True(t, f.active["root"])
}

func TestStopEndsWhenContextIsCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	f := &fakeGraph{
		deps: map[string][]string{}, dependents: map[string][]string{"root": {"a"}},
		active: map[string]bool{"root": true, "a": true},
	}
	plan, err := buildPlan(ctx, f, "root", builtins.WindowsServiceStop)
	require.NoError(t, err)
	f.onStop = func(string) {
		f.active["a"] = true
		cancel()
	}
	err = runPlan(ctx, f, plan, false, 30*time.Second)
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, []string{"stop a wait=true"}, f.calls)
	require.True(t, f.active["root"])
}

func TestTargetOnlyRefusesDependentThatBecomesActive(t *testing.T) {
	f := &fakeGraph{deps: map[string][]string{}, dependents: map[string][]string{"root": {"late"}}, active: map[string]bool{"root": true}}
	plan, err := buildPlan(context.Background(), f, "root", builtins.WindowsServiceStop)
	require.NoError(t, err)
	plan.TargetOnly = true
	f.active["late"] = true
	err = runPlan(context.Background(), f, plan, false, 30*time.Second)
	require.ErrorContains(t, err, `--target-only refuses active dependent "late"`)
	require.Empty(t, f.calls)
}

func TestRestartRestoresDependentStoppedInLaterRound(t *testing.T) {
	f := &fakeGraph{
		deps:       map[string][]string{"root": nil, "a": {"root"}, "late": {"root"}},
		dependents: map[string][]string{"root": {"a", "late"}},
		active:     map[string]bool{"root": true, "a": true},
	}
	plan, err := buildPlan(context.Background(), f, "root", builtins.WindowsServiceRestart)
	require.NoError(t, err)
	f.onStop = func(name string) {
		if name == "a" {
			f.active["late"] = true
		}
	}
	require.NoError(t, runPlan(context.Background(), f, plan, false, 30*time.Second))
	require.Equal(t, []string{
		"stop a wait=true", "stop late wait=true", "stop root wait=true",
		"start root wait=true", "start late wait=true", "start a wait=true",
	}, f.calls)
	require.True(t, f.active["a"])
	require.True(t, f.active["late"])
}

func TestRestartFailureReportsPartialProgress(t *testing.T) {
	f := &fakeGraph{deps: map[string][]string{"root": nil}, active: map[string]bool{"root": true}, failStart: "root"}
	plan, err := buildPlan(context.Background(), f, "root", builtins.WindowsServiceRestart)
	require.NoError(t, err)
	err = runPlan(context.Background(), f, plan, false, 30*time.Second)
	require.ErrorContains(t, err, "after 1 accepted transitions")
	require.False(t, f.active["root"])
}

func TestTimeoutValidationBeforeTransitions(t *testing.T) {
	f := &fakeGraph{deps: map[string][]string{"root": nil}, active: map[string]bool{}}
	plan, err := buildPlan(context.Background(), f, "root", builtins.WindowsServiceStart)
	require.NoError(t, err)
	require.ErrorContains(t, runPlan(context.Background(), f, plan, false, 0), "invalid per-service timeout")
	require.Empty(t, f.calls)
}

func TestPlanRejectsUnboundedGroupCyclesAndMissingServices(t *testing.T) {
	for _, tc := range []struct {
		name string
		deps map[string][]string
		want string
	}{
		{name: "group", deps: map[string][]string{"root": {"+drivers"}}, want: "load-order group"},
		{name: "cycle", deps: map[string][]string{"root": {"db"}, "db": {"root"}}, want: "cycle"},
		{name: "missing", deps: map[string][]string{"root": {"unknown"}}, want: "unknown service"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeGraph{deps: tc.deps}
			_, err := buildPlan(context.Background(), f, "root", builtins.WindowsServiceStart)
			require.ErrorContains(t, err, tc.want)
		})
	}
	deps := make(map[string][]string)
	rootDeps := make([]string, 33)
	for i := range rootDeps {
		rootDeps[i] = fmt.Sprintf("svc%d", i)
		deps[rootDeps[i]] = nil
	}
	deps["root"] = rootDeps
	_, err := buildPlan(context.Background(), &fakeGraph{deps: deps}, "root", builtins.WindowsServiceStart)
	require.ErrorContains(t, err, "too many prerequisites")

	// A chain trips the total graph limit even when each node has one edge.
	for i := range rootDeps {
		if i+1 < len(rootDeps) {
			deps[rootDeps[i]] = []string{rootDeps[i+1]}
		} else {
			deps[rootDeps[i]] = nil
		}
	}
	deps["root"] = []string{rootDeps[0]}
	_, err = buildPlan(context.Background(), &fakeGraph{deps: deps}, "root", builtins.WindowsServiceStart)
	require.True(t, strings.Contains(err.Error(), "exceeds 32 services"), err)
}
