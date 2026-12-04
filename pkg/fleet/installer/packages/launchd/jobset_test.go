// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build darwin

package launchd

import (
	"context"
	"encoding/xml"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/DataDog/datadog-agent/pkg/fleet/installer/units"
	"github.com/DataDog/datadog-agent/pkg/fleet/installer/units/darwinunits"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// swappableJobs are the agent jobs, which the tests here swap as a set. The installer daemon is
// left out: the package swaps it on its own (see TestTheInstallerHasAnExperimentVariant).
var swappableJobs = []string{
	"com.datadoghq.agent",
	"com.datadoghq.sysprobe",
	"com.datadoghq.data-plane",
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
	return JobSet{Labels: swappableJobs, Dir: t.TempDir(), Client: client}, &calls
}

// plist is the subset of a launchd job definition these tests assert on.
type plist struct {
	label            string
	userName         string
	groupName        string
	programArguments []string
	keys             map[string]bool
}

// parsePlist reads the top-level dictionary of a property list.
//
// The definitions are asserted against a parse rather than against their text, so a test cannot be
// satisfied by a string appearing in a comment and cannot be broken by reformatting.
func parsePlist(t *testing.T, content []byte) plist {
	t.Helper()

	parsed := plist{keys: map[string]bool{}}
	decoder := xml.NewDecoder(strings.NewReader(string(content)))
	decoder.Strict = false
	depth := 0
	var key string
	var collecting bool
	for {
		token, err := decoder.Token()
		if err == io.EOF {
			break
		}
		require.NoError(t, err)
		switch element := token.(type) {
		case xml.StartElement:
			switch element.Name.Local {
			case "dict", "array":
				depth++
				if depth == 2 && key == "ProgramArguments" {
					collecting = true
				}
			case "key":
				if depth == 1 {
					var name string
					require.NoError(t, decoder.DecodeElement(&name, &element))
					key = name
					parsed.keys[name] = true
				}
			case "string":
				var value string
				require.NoError(t, decoder.DecodeElement(&value, &element))
				switch {
				case collecting:
					parsed.programArguments = append(parsed.programArguments, value)
				case depth == 1 && key == "Label":
					parsed.label = value
				case depth == 1 && key == "UserName":
					parsed.userName = value
				case depth == 1 && key == "GroupName":
					parsed.groupName = value
				}
			}
		case xml.EndElement:
			if element.Name.Local == "dict" || element.Name.Local == "array" {
				if collecting && depth == 2 {
					collecting = false
				}
				depth--
			}
		}
	}
	return parsed
}

const (
	stableConfigDir     = "/opt/datadog-agent/etc"
	experimentConfigDir = "/opt/datadog-agent/etc-exp"
)

// TestTheTwoVariantsDifferInExactlyFourWays is the reason there are two job sets rather than one
// job restarted with different arguments. Each difference is what makes an experiment an
// experiment, so each is asserted against the definitions that actually ship.
func TestTheTwoVariantsDifferInExactlyFourWays(t *testing.T) {
	for _, label := range swappableJobs {
		t.Run(label, func(t *testing.T) {
			stableContent, err := Definition(label, Stable)
			require.NoError(t, err)
			experimentContent, err := Definition(label, Experiment)
			require.NoError(t, err)
			stable := parsePlist(t, stableContent)
			experiment := parsePlist(t, experimentContent)

			// 1. The label carries the suffix, so the two are distinct jobs to launchd and can
			//    never be loaded over one another.
			assert.Equal(t, label, stable.label)
			assert.Equal(t, label+"-exp", experiment.label)

			// 2. Each reads its own configuration directory. The jobs name it differently --
			//    the Agent takes -c and a directory, the data plane --config and a file -- so the
			//    assertion is that every argument naming etc names etc-exp in the experiment, and
			//    nothing else about the arguments changes.
			expected := make([]string, 0, len(stable.programArguments))
			var redirected int
			for _, argument := range stable.programArguments[1:] {
				// A path is either an argument of its own or the value of a --flag=value one.
				flag, value, hasFlag := strings.Cut(argument, "=")
				if !hasFlag {
					value = argument
				}
				if after, found := strings.CutPrefix(value, stableConfigDir); found {
					value = experimentConfigDir + after
					redirected++
				}
				if hasFlag {
					argument = flag + "=" + value
				} else {
					argument = value
				}
				expected = append(expected, argument)
			}
			assert.Positive(t, redirected, "no argument names the configuration directory")
			assert.Equal(t, expected, experiment.programArguments[1:])
			for _, argument := range stable.programArguments {
				assert.NotContains(t, argument, experimentConfigDir, "the stable job reads the experiment configuration")
			}

			// 3. Both jobs run the very same program. A configuration experiment swaps what the
			//    Agent reads, never which binary runs, so a mismatch here would mean the
			//    experiment is quietly testing something other than the configuration.
			require.NotEmpty(t, stable.programArguments)
			require.NotEmpty(t, experiment.programArguments)
			assert.True(t, strings.HasPrefix(stable.programArguments[0], "/opt/datadog-agent/"),
				"the stable job must name the install root, got %s", stable.programArguments[0])
			assert.Equal(t, stable.programArguments[0], experiment.programArguments[0],
				"the experiment job must run the same program as stable")

			// 4. The experiment has no KeepAlive and does not start at load. This is the
			//    difference that makes an experiment that exits terminal rather than one
			//    iteration of a respawn loop, which is what lets a failing experiment be observed
			//    and reverted instead of flapping forever.
			assert.True(t, stable.keys["KeepAlive"], "the stable job must be supervised")
			assert.False(t, experiment.keys["KeepAlive"], "the experiment job must not be respawned")
			assert.Regexp(t, `<key>RunAtLoad</key>\s*<true/>`, string(stableContent))
			assert.Regexp(t, `<key>RunAtLoad</key>\s*<false/>`, string(experimentContent))
		})
	}
}

// TestDataPlaneJobRunsWithMacOSConfig pins the exact invocation postinst used to ship as static
// plist XML for the data-plane LaunchDaemon (packages/macos/app/launchd.data-plane.plist.example.in,
// removed once postinst started installing this job from the same embedded copy Fleet uses). Any
// change to how the data plane is invoked or which account it runs as must be deliberate.
func TestDataPlaneJobRunsWithMacOSConfig(t *testing.T) {
	content, err := Definition("com.datadoghq.data-plane", Stable)
	require.NoError(t, err)
	stable := parsePlist(t, content)

	assert.Equal(t, "com.datadoghq.data-plane", stable.label)
	assert.Equal(t, []string{
		"/opt/datadog-agent/embedded/bin/agent-data-plane",
		"--config",
		"/opt/datadog-agent/etc/datadog.yaml",
		"run",
		"--pidfile",
		"/opt/datadog-agent/run/agent-data-plane.pid",
	}, stable.programArguments)
	assert.Equal(t, "_dd-agent", stable.userName)
	assert.Equal(t, "daemon", stable.groupName)
}

// TestTheInstallerHasAnExperimentVariant pins that the daemon driving an experiment is swapped
// with the rest of the set, so it runs under the experiment configuration too.
func TestTheInstallerHasAnExperimentVariant(t *testing.T) {
	_, err := Definition("com.datadoghq.installer", Stable)
	require.NoError(t, err)
	_, err = Definition("com.datadoghq.installer", Experiment)
	require.NoError(t, err)

	var labels []string
	for _, job := range units.Fields(darwinunits.Launchd) {
		if _, err := Definition(job.ServiceName(false), Experiment); err == nil {
			labels = append(labels, job.ServiceName(false))
		}
	}
	assert.ElementsMatch(t, append(append([]string{}, swappableJobs...), "com.datadoghq.installer"), labels)
}

func TestJobSetWritesAndRemovesTheVariantDefinitions(t *testing.T) {
	jobs, _ := testJobSet(t)

	require.NoError(t, jobs.Write(Experiment))
	for _, label := range jobs.Labels {
		path := filepath.Join(jobs.Dir, label+"-exp.plist")
		content, err := os.ReadFile(path)
		require.NoError(t, err, "%s was not written", path)
		assert.Equal(t, label+"-exp", parsePlist(t, content).label)
		assert.NoFileExists(t, filepath.Join(jobs.Dir, label+".plist"), "writing one variant must not touch the other")
	}

	require.NoError(t, jobs.Remove(Experiment))
	for _, label := range jobs.Labels {
		assert.NoFileExists(t, filepath.Join(jobs.Dir, label+"-exp.plist"))
	}
	// Removing an absent definition succeeds: the hooks run on hosts that are already in the
	// desired state.
	require.NoError(t, jobs.Remove(Experiment))
}

func TestJobSetStartLoadsEnablesAndStartsEveryJob(t *testing.T) {
	jobs, calls := testJobSet(t)
	require.NoError(t, jobs.Write(Experiment))

	require.NoError(t, jobs.Start(context.Background(), Experiment))

	for _, label := range jobs.Labels {
		target := "system/" + label + "-exp"
		assert.Contains(t, *calls, []string{"bootstrap", "system", filepath.Join(jobs.Dir, label+"-exp.plist")})
		assert.Contains(t, *calls, []string{"enable", target})
		assert.Contains(t, *calls, []string{"kickstart", target})
	}
}

func TestJobSetStartEnablesDisabledJobsBeforeBootstrap(t *testing.T) {
	for _, variant := range []Variant{Stable, Experiment} {
		t.Run(string(variant), func(t *testing.T) {
			jobs, _ := testJobSet(t)
			require.NoError(t, jobs.Write(variant))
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

			require.NoError(t, jobs.Start(context.Background(), variant))
			assert.Len(t, enabled, len(jobs.Labels))
		})
	}
}

// TestJobSetStartDoesNotKickstartTheStableSet pins that the stable jobs are started by RunAtLoad
// alone: kickstarting a job launchd cannot spawn blocks.
func TestJobSetStartDoesNotKickstartTheStableSet(t *testing.T) {
	jobs, calls := testJobSet(t)
	require.NoError(t, jobs.Write(Stable))

	require.NoError(t, jobs.Start(context.Background(), Stable))
	require.NoError(t, jobs.Swap(context.Background(), jobs.Labels[0], Experiment, Stable))

	for _, args := range *calls {
		assert.NotEqual(t, "kickstart", args[0], "unexpected %v", args)
	}
}

// TestJobSetStopUnloadsInReverse pins the teardown order: a job must not be left running against a
// dependency that has already gone away.
func TestJobSetStopUnloadsInReverse(t *testing.T) {
	jobs, calls := testJobSet(t)

	require.NoError(t, jobs.Stop(context.Background(), Stable))

	var bootedOut []string
	for _, args := range *calls {
		if len(args) == 2 && args[0] == "bootout" {
			bootedOut = append(bootedOut, args[1])
		}
	}
	require.Len(t, bootedOut, len(jobs.Labels))
	for i, label := range jobs.Labels {
		assert.Equal(t, "system/"+label, bootedOut[len(jobs.Labels)-1-i])
	}
}

// TestJobSetSwapLoadsTheStableDefinitionOnDisk pins that handing a job back to stable loads the
// definition the install wrote, without rewriting it: a configuration experiment only unloads the
// stable jobs, so their definitions are still there, and bringing them back must not depend on a
// write that a full disk would refuse.
func TestJobSetSwapLoadsTheStableDefinitionOnDisk(t *testing.T) {
	jobs, calls := testJobSet(t)
	label := jobs.Labels[0]
	stable := filepath.Join(jobs.Dir, label+".plist")
	require.NoError(t, os.WriteFile(stable, []byte("installed"), 0644))
	past := time.Now().Add(-time.Hour).Truncate(time.Second)
	require.NoError(t, os.Chtimes(stable, past, past))

	require.NoError(t, jobs.Swap(context.Background(), label, Experiment, Stable))

	content, err := os.ReadFile(stable)
	require.NoError(t, err)
	assert.Equal(t, "installed", string(content), "the stable definition was rewritten")
	info, err := os.Stat(stable)
	require.NoError(t, err)
	assert.True(t, info.ModTime().Equal(past), "the stable definition was touched")
	assert.Contains(t, *calls, []string{"bootout", "system/" + label + "-exp"})
	assert.Contains(t, *calls, []string{"bootstrap", "system", stable})
}
