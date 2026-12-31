// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package fxutil

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"syscall"
	"testing"
	"time"
	"weak"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/fx"
	"go.uber.org/fx/fxevent"
)

type eventRecorder struct{ events []string }

func (r *eventRecorder) LogEvent(event fxevent.Event) {
	switch e := event.(type) {
	case *fxevent.OnStartExecuted:
		r.events = append(r.events, fmt.Sprintf("OnStart caller=%s err=%v", e.CallerName, e.Err))
	case *fxevent.OnStopExecuted:
		r.events = append(r.events, fmt.Sprintf("OnStop caller=%s err=%v", e.CallerName, e.Err))
	case *fxevent.RollingBack:
		r.events = append(r.events, fmt.Sprintf("RollingBack err=%v", e.StartErr))
	case *fxevent.Started:
		r.events = append(r.events, fmt.Sprintf("Started err=%v", e.Err))
	case *fxevent.Stopped:
		r.events = append(r.events, fmt.Sprintf("Stopped err=%v", e.Err))
	}
}

// TestNewAppMatchesFx runs the same options through fx.New and NewApp and requires
// identical hook order, errors and lifecycle events.
func TestNewAppMatchesFx(t *testing.T) {
	for name, failing := range map[string]string{
		"success":           "",
		"constructor error": "constructor",
		"start error":       "child start",
		"stop error":        "root stop",
	} {
		t.Run(name, func(t *testing.T) {
			run := func(newApp func(...fx.Option) *fx.App) []string {
				recorder := &eventRecorder{}
				errStep := errors.New("step failed")
				step := func(step string) error {
					recorder.events = append(recorder.events, step)
					if step == failing {
						return fmt.Errorf("%s: %w", step, errStep)
					}
					return nil
				}
				hook := func(name string) fx.Hook {
					return fx.Hook{
						OnStart: func(context.Context) error { return step(name + " start") },
						OnStop:  func(context.Context) error { return step(name + " stop") },
					}
				}
				app := newApp(
					fx.WithLogger(func() fxevent.Logger { return recorder }),
					fx.Provide(func(lc fx.Lifecycle) (int, error) {
						lc.Append(hook("root"))
						return 1, step("constructor")
					}),
					fx.Module("child", fx.Invoke(func(lc fx.Lifecycle, _ int) { lc.Append(hook("child")) })),
				)
				ctx := context.Background()
				initErr, startErr, stopErr := app.Err(), app.Start(ctx), app.Stop(ctx)
				return append(recorder.events,
					fmt.Sprint(errors.Is(initErr, errStep), errors.Is(startErr, errStep), errors.Is(stopErr, errStep)))
			}

			assert.Equal(t, run(fx.New), run(NewApp))
		})
	}
}

func TestNewAppTimeoutsAndShutdowner(t *testing.T) {
	t.Setenv(envFxStartTimeoutOverride, "12")
	t.Setenv(envFxStopTimeoutOverride, "34")
	var shutdowner fx.Shutdowner
	app := NewApp(FxAgentBase(), fx.Populate(&shutdowner))
	for _, a := range []*fx.App{app, NewApp(FxAgentBase(), fx.Error(errors.New("failed")))} {
		assert.Equal(t, 12*time.Second, a.StartTimeout())
		assert.Equal(t, 34*time.Second, a.StopTimeout())
	}
	require.NoError(t, app.Start(context.Background()))
	require.NoError(t, shutdowner.Shutdown()) // before Done, which must still see it
	select {
	case sig := <-app.Done():
		assert.Equal(t, syscall.SIGTERM, sig)
	default:
		t.Error("shutdown signal was not delivered")
	}
	require.NoError(t, app.Stop(context.Background()))
}

// TestGraphIsReleased checks that the constructors are collected while the app runs,
// even though a component holds on to its fx.Lifecycle and fx.Shutdowner.
func TestGraphIsReleased(t *testing.T) {
	type component struct {
		lc fx.Lifecycle
		sh fx.Shutdowner
	}
	newOptions := func() (fx.Option, weak.Pointer[[64]byte]) {
		captured := new([64]byte)
		return fx.Provide(func(lc fx.Lifecycle, sh fx.Shutdowner) *component {
			runtime.KeepAlive(captured)
			return &component{lc, sh}
		}), weak.Make(captured)
	}
	isReleased := func(constructor weak.Pointer[[64]byte]) bool {
		return slices.ContainsFunc(make([]struct{}, 10), func(struct{}) bool {
			runtime.GC()
			return constructor.Value() == nil
		})
	}

	t.Run("OneShot", func(t *testing.T) {
		option, constructor := newOptions()
		require.NoError(t, OneShot(func(c *component) {
			assert.True(t, isReleased(constructor))
			runtime.KeepAlive(c)
		}, option))
	})

	t.Run("Run", func(t *testing.T) {
		option, constructor := newOptions()
		require.NoError(t, Run(option, fx.Invoke(func(c *component) {
			c.lc.Append(fx.StartHook(func() {
				go func() {
					assert.True(t, isReleased(constructor))
					_ = c.sh.Shutdown() // lets Run return
				}()
			}))
		})))
	})
}
