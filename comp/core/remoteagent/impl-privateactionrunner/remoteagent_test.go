// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package privateactionrunnerimpl

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	configmock "github.com/DataDog/datadog-agent/comp/core/config"
	ipcmock "github.com/DataDog/datadog-agent/comp/core/ipc/mock"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	"github.com/DataDog/datadog-agent/comp/core/remoteagent/helper"
	telemetrymock "github.com/DataDog/datadog-agent/comp/core/telemetry/mock"
	compdef "github.com/DataDog/datadog-agent/comp/def"
)

func TestNewComponentWithoutTheRegistry(t *testing.T) {
	cfg := configmock.NewMock(t)
	cfg.SetInTest("remote_agent.registry.enabled", false)

	provides, err := NewComponent(Requires{
		Lifecycle: compdef.NewTestLifecycle(t),
		Log:       logmock.New(t),
		IPC:       ipcmock.New(t),
		Config:    cfg,
		Telemetry: telemetrymock.New(t),
	})
	require.NoError(t, err)
	require.Nil(t, provides.Comp)
}

func TestNewComponentWithTheRegistry(t *testing.T) {
	cfg := configmock.NewMock(t)
	cfg.SetInTest("remote_agent.registry.enabled", true)
	// No core Agent listens here; registration keeps retrying in the background.
	cfg.SetInTest("cmd_host", "127.0.0.1")
	cfg.SetInTest("cmd_port", 59999)

	lc := compdef.NewTestLifecycle(t)
	provides, err := NewComponent(Requires{
		Lifecycle: lc,
		Log:       logmock.New(t),
		IPC:       ipcmock.New(t),
		Config:    cfg,
		Telemetry: telemetrymock.New(t),
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, lc.Stop(context.Background())) })
	require.NotNil(t, provides.Comp)

	// Shadow mode reuses this registration's session.
	_, ok := helper.ProcessSessionID()
	require.True(t, ok)
}
