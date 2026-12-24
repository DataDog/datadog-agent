// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build test && !windows

package run

import (
	"context"
	"reflect"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	autodiscovery "github.com/DataDog/datadog-agent/comp/core/autodiscovery/def"
	"github.com/DataDog/datadog-agent/pkg/status/health"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
)

type autodiscoveryStub struct {
	autodiscovery.Component
	loadAndRun func()
}

func (a *autodiscoveryStub) LoadAndRun(context.Context) error {
	a.loadAndRun()
	return nil
}

func TestStartAgentHoldsReadiness(t *testing.T) {
	const readinessName = "agent-startup"
	t.Setenv("DD_AGENT_TELEMETRY_ENABLED", "false")
	t.Setenv("DD_REMOTE_CONFIGURATION_ENABLED", "false")
	t.Setenv("DD_RUN_PATH", t.TempDir())

	startAgentValue := reflect.ValueOf(startAgent)
	var params []reflect.Type
	for i := range startAgentValue.Type().NumIn() {
		params = append(params, startAgentValue.Type().In(i))
	}

	loaded := false
	// Runs during Fx construction, before lifecycle hooks start the health probe.
	verify := reflect.MakeFunc(reflect.FuncOf(params, nil, false), func(args []reflect.Value) []reflect.Value {
		for i, param := range params {
			if param == reflect.TypeFor[autodiscovery.Component]() {
				args[i] = reflect.ValueOf(&autodiscoveryStub{
					Component: args[i].Interface().(autodiscovery.Component),
					loadAndRun: func() {
						loaded = true
						assert.Contains(t, health.GetReady().Unhealthy, readinessName)
						assert.NotContains(t, health.GetLive().Unhealthy, readinessName)
					},
				})
			}
		}

		assert.Contains(t, health.GetReady().Unhealthy, readinessName)
		require.True(t, startAgentValue.Call(args)[0].IsNil())
		assert.NotContains(t, health.GetReady().Unhealthy, readinessName)
		return nil
	})

	fxutil.TestOneShotSubcommand(t, Commands(newGlobalParamsTest(t)), []string{"run"}, run, verify.Interface())
	require.True(t, loaded)
}
