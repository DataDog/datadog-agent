// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build test

package run

import (
	"os"
	"path"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/cmd/agent/command"
	"github.com/DataDog/datadog-agent/comp/core"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	pidimpl "github.com/DataDog/datadog-agent/comp/core/pid/impl"
	"github.com/DataDog/datadog-agent/pkg/collector/corechecks/gpu"
	"github.com/DataDog/datadog-agent/pkg/util/fxutil"
)

func TestCommand(t *testing.T) {
	fxutil.TestOneShotSubcommand(t,
		Commands(newGlobalParamsTest(t)),
		[]string{"run"},
		run,
		func(_ pidimpl.Params, _ core.BundleParams, readiness *gpu.Readiness) {
			require.Nil(t, readiness, "GPU readiness should be disabled by default")
		})
}

func TestCommandPidfile(t *testing.T) {
	fxutil.TestOneShotSubcommand(t,
		Commands(newGlobalParamsTest(t)),
		[]string{"run", "--pidfile", "/pid/file"},
		run,
		func(pidParams pidimpl.Params, _ core.BundleParams) {
			require.Equal(t, "/pid/file", pidParams.PIDfilePath)
		})
}

func newGlobalParamsTest(t *testing.T) *command.GlobalParams {
	// Because getSharedFxOption uses fx.Invoke, demultiplexer component is built
	// which lead to build:
	//   - config.Component which requires a valid datadog.yaml
	//   - hostname.Component which requires a valid hostname
	configPath := path.Join(t.TempDir(), "datadog.yaml")
	err := os.WriteFile(configPath, []byte("hostname: test"), 0644)
	require.NoError(t, err)

	return &command.GlobalParams{
		ConfFilePath: configPath,
	}
}

func TestRemoveStalePreflightDir(t *testing.T) {
	runPath := t.TempDir()
	stale := filepath.Join(runPath, "adp-preflight")
	require.NoError(t, os.MkdirAll(stale, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(stale, "datadog.yaml"), []byte("api_key: secret\n"), 0o600))
	other := filepath.Join(runPath, "other")
	require.NoError(t, os.WriteFile(other, nil, 0o600))

	removeStalePreflightDir(logmock.New(t), runPath)

	require.NoDirExists(t, stale)
	require.FileExists(t, other, "only the preflight directory is removed")

	// Nothing to remove, or no run_path at all, is not an error.
	removeStalePreflightDir(logmock.New(t), runPath)
	removeStalePreflightDir(logmock.New(t), "")
}
