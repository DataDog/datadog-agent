// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package fxutil

import (
	"go.uber.org/fx"
	"go.uber.org/fx/fxevent"
)

// NewApp is like fx.New, but lets the dependency graph (constructors, options and
// dig container) be garbage collected once every component is built.
//
// An fx.App stays reachable from its lifecycle, shutdowner and signal relay for as
// long as the process runs. NewApp therefore gives the components the lifecycle and
// shutdowner of a second, empty fx.App and returns that app, so nothing refers to the
// one that holds the graph.
//
// The options must provide an fxevent.Logger, as FxAgentBase does. The timeouts are
// always those of TemporaryAppTimeouts: fx.StartTimeout and fx.StopTimeout in opts
// have no effect.
func NewApp(opts ...fx.Option) *fx.App {
	var (
		lifecycle  fx.Lifecycle
		shutdowner fx.Shutdowner
	)
	// Temporarily increase the timeouts until we can better characterize our start
	// time requirements.
	timeouts := TemporaryAppTimeouts()
	logger := &forwardingLogger{fxevent.NopLogger}
	host := fx.New(
		timeouts,
		fx.WithLogger(func() fxevent.Logger { return logger }),
		fx.Populate(&lifecycle, &shutdowner),
	)

	graph := fx.New(
		fx.Options(opts...),
		timeouts,
		fx.Decorate(func() (fx.Lifecycle, fx.Shutdowner) { return lifecycle, shutdowner }),
		fx.Populate(&logger.Logger),
	)
	if graph.Err() != nil {
		// Nothing will run: let the graph's app report the error as fx.New would.
		return graph
	}
	return host
}

// forwardingLogger lets the host app log to the logger built by the graph.
type forwardingLogger struct{ fxevent.Logger }
