// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package fxutil

import (
	"time"

	"go.uber.org/fx"
	"go.uber.org/fx/fxevent"
)

// App is an fx.App that does not retain the dependency graph it was built from.
type App struct {
	*fx.App
	startTimeout time.Duration
	stopTimeout  time.Duration
}

// StartTimeout returns the start timeout configured by the options given to NewApp.
func (a *App) StartTimeout() time.Duration { return a.startTimeout }

// StopTimeout returns the stop timeout configured by the options given to NewApp.
func (a *App) StopTimeout() time.Duration { return a.stopTimeout }

// NewApp is like fx.New, but lets the dependency graph (constructors, options and
// dig container) be garbage collected once every component is built. The options
// must provide an fxevent.Logger, as FxAgentBase does.
//
// An fx.App stays reachable from its lifecycle, shutdowner and signal relay for as
// long as the process runs. NewApp therefore takes those three from a second, empty
// fx.App and hands them to the components, so nothing refers to the graph's own app.
func NewApp(opts ...fx.Option) *App {
	var (
		lifecycle  fx.Lifecycle
		shutdowner fx.Shutdowner
	)
	logger := &forwardingLogger{fxevent.NopLogger}
	host := fx.New(
		fx.WithLogger(func() fxevent.Logger { return logger }),
		fx.Populate(&lifecycle, &shutdowner),
	)

	graph := fx.New(
		fx.Options(opts...),
		fx.Decorate(func() (fx.Lifecycle, fx.Shutdowner) { return lifecycle, shutdowner }),
		fx.Populate(&logger.Logger),
	)
	app := &App{App: host, startTimeout: graph.StartTimeout(), stopTimeout: graph.StopTimeout()}
	if graph.Err() != nil {
		// Nothing will run: let the graph's app report the error as fx.New would.
		app.App = graph
	}
	return app
}

// forwardingLogger lets the host app log to the logger built by the graph.
type forwardingLogger struct{ fxevent.Logger }
