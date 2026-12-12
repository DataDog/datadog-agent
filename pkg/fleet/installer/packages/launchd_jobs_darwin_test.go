// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build darwin

package packages

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStartJobsKickstartsOnlyTheExperimentJobs(t *testing.T) {
	calls := stubLaunchd(t)
	dir := stubJobDir(t)

	require.NoError(t, startJobs(context.Background(), launchdClient(), agentJobs, true))
	for _, label := range jobLabels(agentJobs) {
		assert.Contains(t, *calls, []string{"bootstrap", "system", filepath.Join(dir, label+"-exp.plist")})
		assert.Contains(t, *calls, []string{"kickstart", "system/" + label + "-exp"})
	}

	*calls = nil
	require.NoError(t, startJobs(context.Background(), launchdClient(), agentJobs, false))
	require.NoError(t, swapJob(context.Background(), launchdClient(), agentJobs[0], false))
	for _, args := range *calls {
		assert.NotEqual(t, "kickstart", args[0], "a stable job is started by RunAtLoad alone: %v", args)
	}
}

func TestStopJobsUnloadsInReverse(t *testing.T) {
	calls := stubLaunchd(t)

	require.NoError(t, stopJobs(context.Background(), launchdClient(), agentJobs, false))

	var bootedOut []string
	for _, args := range *calls {
		if len(args) == 2 && args[0] == "bootout" {
			bootedOut = append(bootedOut, args[1])
		}
	}
	labels := jobLabels(agentJobs)
	require.Len(t, bootedOut, len(labels))
	for i, label := range labels {
		assert.Equal(t, "system/"+label, bootedOut[len(labels)-1-i])
	}
}

// TestSwapJobLoadsTheStableDefinitionOnDisk pins that handing a job back to stable loads the
// definition the install wrote, without rewriting it, so a full disk cannot break a rollback.
func TestSwapJobLoadsTheStableDefinitionOnDisk(t *testing.T) {
	calls := stubLaunchd(t)
	dir := stubJobDir(t)
	label := agentJobs[0].ServiceName(false)
	stable := filepath.Join(dir, label+".plist")
	require.NoError(t, os.WriteFile(stable, []byte("installed"), 0o644))
	past := time.Now().Add(-time.Hour).Truncate(time.Second)
	require.NoError(t, os.Chtimes(stable, past, past))

	require.NoError(t, swapJob(context.Background(), launchdClient(), agentJobs[0], false))

	content, err := os.ReadFile(stable)
	require.NoError(t, err)
	assert.Equal(t, "installed", string(content), "the stable definition was rewritten")
	info, err := os.Stat(stable)
	require.NoError(t, err)
	assert.True(t, info.ModTime().Equal(past), "the stable definition was touched")
	assert.Contains(t, *calls, []string{"bootout", "system/" + label + "-exp"})
	assert.Contains(t, *calls, []string{"bootstrap", "system", stable})
}
