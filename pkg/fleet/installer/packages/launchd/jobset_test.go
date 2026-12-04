// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build darwin

package launchd

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/fleet/installer/units"
)

// testJobs are the jobs the tests here swap as a set.
var testJobs = []units.Unit{
	units.New(nil, units.Launchd, "com.example.first", ""),
	units.New(nil, units.Launchd, "com.example.second", ""),
	units.New(nil, units.Launchd, "com.example.third", ""),
}

// testJobSet returns a JobSet backed by a recording stub. Every launchctl call succeeds except
// print, which reports the label as not loaded -- Bootout's settle loop (waitUntilUnloaded) polls
// print after every bootout, and a stub that reported "loaded" forever would make every JobSet
// test spin for the full BootoutSettleTimeout instead of finishing immediately.
func testJobSet(t *testing.T) (JobSet, *[][]string) {
	t.Helper()

	var calls [][]string
	client := NewClient(System)
	client.BootoutSettlePollInterval = time.Millisecond
	client.Runner = func(_ context.Context, _ string, args ...string) ([]byte, error) {
		calls = append(calls, args)
		if len(args) > 0 && args[0] == "print" {
			return []byte(notLoadedOutput), exitError(113)
		}
		return nil, nil
	}
	return JobSet{Jobs: testJobs, Dir: t.TempDir(), Client: client}, &calls
}

func TestJobSetStartLoadsEnablesAndStartsEveryJob(t *testing.T) {
	jobs, calls := testJobSet(t)

	require.NoError(t, jobs.Start(context.Background(), true))

	for _, job := range jobs.Jobs {
		label := job.ServiceName(true)
		assert.Contains(t, *calls, []string{"bootstrap", "system", filepath.Join(jobs.Dir, label+".plist")})
		assert.Contains(t, *calls, []string{"enable", "system/" + label})
		assert.Contains(t, *calls, []string{"kickstart", "system/" + label})
	}
}

func TestJobSetStartEnablesDisabledJobsBeforeBootstrap(t *testing.T) {
	for _, exp := range []bool{false, true} {
		jobs, _ := testJobSet(t)
		enabled := make(map[string]bool)
		jobs.Client.Runner = func(_ context.Context, _ string, args ...string) ([]byte, error) {
			switch args[0] {
			case "print":
				return []byte(notLoadedOutput), exitError(113)
			case "enable":
				enabled[strings.TrimPrefix(args[1], "system/")] = true
			case "bootstrap":
				label := strings.TrimSuffix(filepath.Base(args[2]), ".plist")
				if !enabled[label] {
					return nil, errors.New("service is disabled")
				}
			}
			return nil, nil
		}

		require.NoError(t, jobs.Start(context.Background(), exp))
		assert.Len(t, enabled, len(jobs.Jobs))
	}
}

// TestJobSetStartDoesNotKickstartTheStableSet pins that the stable jobs are started by RunAtLoad
// alone: kickstarting a job launchd cannot spawn blocks.
func TestJobSetStartDoesNotKickstartTheStableSet(t *testing.T) {
	jobs, calls := testJobSet(t)

	require.NoError(t, jobs.Start(context.Background(), false))
	require.NoError(t, jobs.Swap(context.Background(), jobs.Jobs[0], false))

	for _, args := range *calls {
		assert.NotEqual(t, "kickstart", args[0], "unexpected %v", args)
	}
}

// TestJobSetStopUnloadsInReverse pins the teardown order: a job must not be left running against a
// dependency that has already gone away.
func TestJobSetStopUnloadsInReverse(t *testing.T) {
	jobs, calls := testJobSet(t)

	require.NoError(t, jobs.Stop(context.Background(), false))

	var bootedOut []string
	for _, args := range *calls {
		if len(args) == 2 && args[0] == "bootout" {
			bootedOut = append(bootedOut, args[1])
		}
	}
	require.Len(t, bootedOut, len(jobs.Jobs))
	for i, job := range jobs.Jobs {
		assert.Equal(t, "system/"+job.ServiceName(false), bootedOut[len(jobs.Jobs)-1-i])
	}
}

// TestJobSetSwapLoadsTheStableDefinitionOnDisk pins that handing a job back to stable loads the
// definition the install wrote, without rewriting it: a configuration experiment only unloads the
// stable jobs, so their definitions are still there, and bringing them back must not depend on a
// write that a full disk would refuse.
func TestJobSetSwapLoadsTheStableDefinitionOnDisk(t *testing.T) {
	jobs, calls := testJobSet(t)
	job := jobs.Jobs[0]
	stable := filepath.Join(jobs.Dir, job.ServiceName(false)+".plist")
	require.NoError(t, os.WriteFile(stable, []byte("installed"), 0644))
	past := time.Now().Add(-time.Hour).Truncate(time.Second)
	require.NoError(t, os.Chtimes(stable, past, past))

	require.NoError(t, jobs.Swap(context.Background(), job, false))

	content, err := os.ReadFile(stable)
	require.NoError(t, err)
	assert.Equal(t, "installed", string(content), "the stable definition was rewritten")
	info, err := os.Stat(stable)
	require.NoError(t, err)
	assert.True(t, info.ModTime().Equal(past), "the stable definition was touched")
	assert.Contains(t, *calls, []string{"bootout", "system/" + job.ServiceName(true)})
	assert.Contains(t, *calls, []string{"bootstrap", "system", stable})
}
