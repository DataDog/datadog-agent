// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2024-present Datadog, Inc.

package configsyncimpl

import (
	"net"
	"testing"
	"time"

	configsync "github.com/DataDog/datadog-agent/comp/core/configsync/def"
	pkgconfigmodel "github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewConfigSync(t *testing.T) {
	t.Run("enabled", func(t *testing.T) {
		deps := makeDeps(t)
		deps.Config.Set("agent_ipc.port", 1234, pkgconfigmodel.SourceFile)
		deps.Config.Set("agent_ipc.config_refresh_interval", 30, pkgconfigmodel.SourceFile)
		comp, err := NewComponent(deps)
		require.NoError(t, err)
		assert.True(t, comp.(configSync).enabled)
	})

	t.Run("disabled ipc port zero", func(t *testing.T) {
		deps := makeDeps(t)
		deps.Config.Set("agent_ipc.port", 0, pkgconfigmodel.SourceFile)
		comp, err := NewComponent(deps)
		require.NoError(t, err)
		assert.False(t, comp.(configSync).enabled)
	})

	t.Run("disabled config refresh interval zero", func(t *testing.T) {
		deps := makeDeps(t)
		deps.Config.Set("agent_ipc.config_refresh_interval", 0, pkgconfigmodel.SourceFile)
		comp, err := NewComponent(deps)
		require.NoError(t, err)
		assert.False(t, comp.(configSync).enabled)
	})
}

func TestNewConfigSyncOnInitSync(t *testing.T) {
	// A port where nothing listens: the core agent is not there yet.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := ln.Addr().(*net.TCPAddr).Port
	require.NoError(t, ln.Close())

	newDeps := func(nonFatal bool) Requires {
		deps := makeDeps(t)
		deps.Config.Set("agent_ipc.port", port, pkgconfigmodel.SourceFile)
		deps.Config.Set("agent_ipc.config_refresh_interval", 60, pkgconfigmodel.SourceFile)
		// A zero init timeout gives up after the first failed attempt.
		deps.SyncParams = configsync.Params{Timeout: time.Second, OnInitSync: true, OnInitSyncNonFatal: nonFatal}
		return deps
	}

	t.Run("fatal by default", func(t *testing.T) {
		_, err := NewComponent(newDeps(false))
		require.Error(t, err)
	})

	t.Run("non fatal keeps the component enabled", func(t *testing.T) {
		comp, err := NewComponent(newDeps(true))
		require.NoError(t, err)
		cs := comp.(configSync)
		assert.True(t, cs.enabled, "the periodic sync must still run")
		assert.False(t, cs.connected)
	})
}
