// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build darwin

package packages

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/fleet/installer/db"
	"github.com/DataDog/datadog-agent/pkg/fleet/installer/packages/launchd"
	"github.com/DataDog/datadog-agent/pkg/fleet/installer/units"
	"github.com/DataDog/datadog-agent/pkg/fleet/installer/units/darwinunits"
)

// liveLaunchd is a launchctl stand-in that tracks which labels are loaded: bootout unloads a label,
// bootstrap loads one (a stable job starts at load), kickstart starts one. print reports a running
// label under pids[target], this test's own pid by default, which never exits during the test.
type liveLaunchd struct {
	mu     sync.Mutex
	loaded map[string]bool
	// idle makes print report a loaded target as not running, as launchd leaves a job with no
	// RunAtLoad whose definition it loaded at boot.
	idle map[string]bool
	// exited makes print report a target as not running, with this exit code recorded.
	exited map[string]int
	// exitOnStart makes a kickstart of a target leave it exited with this code, as a job that exits
	// at once.
	exitOnStart map[string]int
	// stuck makes a kickstart of a target leave it not running, as a job that never starts.
	stuck map[string]bool
	// failBootstrap makes the next bootstraps of a target fail, as many as its count.
	failBootstrap map[string]int
	// disabled makes bootstrap refuse a target until it is enabled, as launchd does a job with a
	// disabled override.
	disabled map[string]bool
	pids     map[string]int
	calls    [][]string
}

func stubLiveLaunchd(t *testing.T, loaded ...string) *liveLaunchd {
	t.Helper()

	l := &liveLaunchd{loaded: map[string]bool{}, idle: map[string]bool{}, exited: map[string]int{}, exitOnStart: map[string]int{}, stuck: map[string]bool{}, failBootstrap: map[string]int{}, disabled: map[string]bool{}, pids: map[string]int{}}
	for _, label := range loaded {
		l.loaded["system/"+label] = true
	}
	original := launchdClient
	launchdClient = func() *launchd.Client {
		client := launchd.NewClient(launchd.System)
		client.BootoutSettlePollInterval = time.Millisecond
		client.Runner = func(_ context.Context, _ string, args ...string) ([]byte, error) {
			l.mu.Lock()
			defer l.mu.Unlock()
			l.calls = append(l.calls, args)
			target := args[len(args)-1]
			switch args[0] {
			case "print":
				if !l.loaded[target] {
					return []byte(notLoadedOutput), exitError(113)
				}
				if code, ok := l.exited[target]; ok {
					return fmt.Appendf(nil, "%s = {\n\tstate = not running\n\tlast exit code = %d\n}\n", target, code), nil
				}
				if l.idle[target] {
					return []byte(target + " = {\n\tstate = not running\n}\n"), nil
				}
				pid := os.Getpid()
				if p, ok := l.pids[target]; ok {
					pid = p
				}
				return fmt.Appendf(nil, "%s = {\n\tpid = %d\n}\n", target, pid), nil
			case "bootout":
				l.loaded[target] = false
				delete(l.idle, target)
				delete(l.exited, target)
			case "bootstrap":
				label := "system/" + strings.TrimSuffix(filepath.Base(target), ".plist")
				if l.disabled[label] {
					return []byte("Bootstrap failed: 119: Service is disabled"), exitError(119)
				}
				if l.failBootstrap[label] > 0 {
					l.failBootstrap[label]--
					return []byte("Bootstrap failed: 5: Input/output error"), exitError(5)
				}
				l.loaded[label] = true
				// A job with no RunAtLoad loads without running.
				if strings.HasSuffix(label, "-exp") || label == "system/"+unitSupervisorJob {
					l.idle[label] = true
				}
			case "enable":
				delete(l.disabled, target)
			case "kickstart":
				l.loaded[target] = true
				if !l.stuck[target] {
					delete(l.idle, target)
				}
				if code, ok := l.exitOnStart[target]; ok {
					l.exited[target] = code
				}
			}
			return nil, nil
		}
		return client
	}
	t.Cleanup(func() { launchdClient = original })
	return l
}

func (l *liveLaunchd) isRunning(label string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.loaded["system/"+label] && !l.idle["system/"+label]
}

func (l *liveLaunchd) count(verb, target string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for _, args := range l.calls {
		if args[0] == verb && args[len(args)-1] == target {
			n++
		}
	}
	return n
}

// countBootstraps reports how many times label's job definition was bootstrapped.
func (l *liveLaunchd) countBootstraps(label string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for _, args := range l.calls {
		if args[0] == "bootstrap" && filepath.Base(args[len(args)-1]) == label+".plist" {
			n++
		}
	}
	return n
}

// stubSupervisorWaits shortens the supervisor's and the hooks' waits.
func stubSupervisorWaits(t *testing.T) {
	t.Helper()

	tick, grace, start, stop, poll := unitsTickInterval, unitsStartGrace, unitsStartTimeout, unitsStopTimeout, unitsPollInterval
	unitsTickInterval, unitsStartGrace, unitsStartTimeout, unitsStopTimeout, unitsPollInterval = 5*time.Millisecond, time.Hour, 5*time.Second, 5*time.Second, time.Millisecond
	t.Cleanup(func() {
		unitsTickInterval, unitsStartGrace, unitsStartTimeout, unitsStopTimeout, unitsPollInterval = tick, grace, start, stop, poll
	})
}

// supervisedHost lays out a host for the supervisor: the stable jobs running, the deadline,
// configuration and lock stubbed, and an experiment configuration deployed, as the installer leaves
// it before the post-start hook.
func supervisedHost(t *testing.T) *liveLaunchd {
	t.Helper()

	l := stubLiveLaunchd(t, append([]string{procmgrJob}, jobLabels(configExperimentJobs)...)...)
	stubJobDir(t)
	stubDeadlinePath(t)
	stubConfigExperimentLock(t)
	shortRestoreBackoff(t)
	stubSupervisorWaits(t)
	dirs := stubConfigExperimentDirs(t)
	deployExperimentConfig(t, dirs)
	return l
}

// startedExperiment runs the post-start hook on a supervised host, then the supervisor's step that
// hands the installer daemon over once the hook's command has exited.
func startedExperiment(t *testing.T) *liveLaunchd {
	t.Helper()

	l := supervisedHost(t)
	stubEnsureUnitSupervisor(t)
	require.NoError(t, postStartConfigExperimentDatadogAgent(testHookContext(t)))
	require.False(t, step(t))
	require.True(t, l.isRunning(installerJob+"-exp"))
	return l
}

// step runs one supervisor step, which must not fail, and reports whether the supervisor is done.
func step(t *testing.T) bool {
	t.Helper()

	var pendingSince time.Time
	done, err := superviseUnitsStep(context.Background(), &pendingSince)
	require.NoError(t, err)
	return done
}

// holdInstallerLock opens the installer's database, as a running installer command does, and
// returns what closes it.
func holdInstallerLock(t *testing.T) func() {
	t.Helper()

	command, err := db.New(context.Background(), configExperimentLockPath)
	require.NoError(t, err)
	var once sync.Once
	release := func() { once.Do(func() { require.NoError(t, command.Close()) }) }
	t.Cleanup(release)
	return release
}

// runSupervisor runs the supervisor, and returns what reports its exit.
func runSupervisor(t *testing.T) <-chan error {
	t.Helper()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- superviseUnits(ctx) }()
	t.Cleanup(cancel)
	return done
}

func waitForSupervisor(t *testing.T, done <-chan error) {
	t.Helper()

	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("the supervisor should exit once the host is back on its stable jobs")
	}
}

// assertBackOnStable checks that every job runs its stable variant and nothing of the experiment is
// left: no experiment job, no deadline, no experiment definition.
func assertBackOnStable(t *testing.T, l *liveLaunchd) {
	t.Helper()

	for _, label := range jobLabels(configExperimentJobs) {
		assert.True(t, l.isRunning(label), "%s should run", label)
		assert.False(t, l.isRunning(label+"-exp"), "%s should not run", label+"-exp")
		assert.NoFileExists(t, filepath.Join(launchdJobDir, label+"-exp.plist"))
	}
	assert.NoFileExists(t, configExperimentDeadlinePath)
}

// TestSupervisorKeepAliveMatchesTheExperimentFiles pins the paths launchd keeps the supervisor
// running on to the files the hooks and the supervisor write: a mismatch would let a supervisor
// killed mid-experiment stay down.
func TestSupervisorKeepAliveMatchesTheExperimentFiles(t *testing.T) {
	content, err := darwinunits.Launchd.Supervisor.Content(units.PackageTypeDMG, false)
	require.NoError(t, err)
	definition := string(content)
	assert.Contains(t, definition, "<key>"+configExperimentDeadlinePath+"</key>")
	installerExp, err := darwinunits.Launchd.Installer.Path(units.PackageTypeDMG, true)
	require.NoError(t, err)
	assert.Contains(t, definition, "<key>"+installerExp+"</key>")
}

// TestStartHandsTheAgentJobsOverAndTheSupervisorTheDaemon pins Conflicts: the start hook swaps the
// Agent jobs itself, and the supervisor swaps the installer daemon only once the command running
// the hook, inside that daemon, has exited.
func TestStartHandsTheAgentJobsOverAndTheSupervisorTheDaemon(t *testing.T) {
	l := supervisedHost(t)
	started := stubEnsureUnitSupervisor(t)
	release := holdInstallerLock(t)

	require.NoError(t, postStartConfigExperimentDatadogAgent(testHookContext(t)))
	assert.Equal(t, 1, *started)
	assert.FileExists(t, configExperimentDeadlinePath)
	for _, label := range jobLabels(agentJobs) {
		assert.False(t, l.isRunning(label), "%s should be stopped", label)
		assert.True(t, l.isRunning(label+"-exp"), "%s should run", label+"-exp")
	}
	for _, label := range jobLabels(configExperimentJobs) {
		assert.FileExists(t, filepath.Join(launchdJobDir, label+"-exp.plist"))
	}

	assert.False(t, step(t))
	assert.True(t, l.isRunning(installerJob), "the daemon running the command must not be stopped")
	release()
	assert.False(t, step(t))
	assert.False(t, l.isRunning(installerJob))
	assert.True(t, l.isRunning(installerJob+"-exp"))
	assert.False(t, step(t), "a running experiment is left alone")
}

// TestStopBringsEveryJobBack pins OnFailure and BindsTo for a stop: once the hook removes the
// deadline, the supervisor starts the stable jobs, hands the installer daemon back, clears what is
// left of the experiment and exits; the hook waits for the stable Agent.
func TestStopBringsEveryJobBack(t *testing.T) {
	l := startedExperiment(t)
	done := runSupervisor(t)

	require.NoError(t, preStopConfigExperimentDatadogAgent(testHookContext(t)))
	assert.True(t, l.isRunning(agentJob), "the hook should return once the stable Agent runs")
	waitForSupervisor(t, done)
	assertBackOnStable(t, l)
}

// TestPromoteStartsTheStableJobsOnThePromotedConfiguration pins that a promote needs no restart of
// its own: the stable Agent jobs were stopped when the experiment started, so they start again on
// the promoted configuration. The process manager, which runs throughout, is restarted.
func TestPromoteStartsTheStableJobsOnThePromotedConfiguration(t *testing.T) {
	l := startedExperiment(t)
	bootstraps := l.countBootstraps(agentJob)
	done := runSupervisor(t)

	require.NoError(t, postPromoteConfigExperimentDatadogAgent(testHookContext(t)))
	waitForSupervisor(t, done)
	assertBackOnStable(t, l)
	assert.Equal(t, bootstraps+1, l.countBootstraps(agentJob), "the stable Agent should start once, fresh")
	assert.Equal(t, 1, l.count("kickstart", "system/"+procmgrJob), "the process manager should be restarted")
}

// TestPromoteAfterTheExperimentEndedRestartsTheStableJobs pins the promote of an experiment that
// already ended on the host: its stable Agent jobs run the configuration from before the promote,
// and are restarted.
func TestPromoteAfterTheExperimentEndedRestartsTheStableJobs(t *testing.T) {
	l := supervisedHost(t)

	require.NoError(t, postPromoteConfigExperimentDatadogAgent(testHookContext(t)))
	for _, label := range append([]string{procmgrJob}, jobLabels(agentJobs)...) {
		assert.Equal(t, 1, l.count("kickstart", "system/"+label), "%s should be restarted", label)
	}
	assert.Zero(t, l.count("kickstart", "system/"+installerJob), "the daemon running the hook is left alone")
}

// TestSupervisorEndsAnExperimentWhoseAgentStops pins OnFailure for the experiment Agent: whether
// launchd recorded an exit code or only killed it (jetsam), the stable jobs start at once.
func TestSupervisorEndsAnExperimentWhoseAgentStops(t *testing.T) {
	for name, stop := range map[string]func(l *liveLaunchd){
		"crashed":                 func(l *liveLaunchd) { l.exited["system/"+agentJob+"-exp"] = 1 },
		"killed without any code": func(l *liveLaunchd) { l.idle["system/"+agentJob+"-exp"] = true },
		"exited cleanly":          func(l *liveLaunchd) { l.exited["system/"+agentJob+"-exp"] = 0 },
	} {
		t.Run(name, func(t *testing.T) {
			l := startedExperiment(t)
			l.mu.Lock()
			stop(l)
			l.mu.Unlock()

			assert.True(t, step(t))
			assertBackOnStable(t, l)
		})
	}
}

// TestSupervisorEndsAnExperimentWhoseDaemonStops pins that the experiment installer daemon, the only
// process that can stop or promote the experiment, must keep running.
func TestSupervisorEndsAnExperimentWhoseDaemonStops(t *testing.T) {
	l := startedExperiment(t)
	l.mu.Lock()
	l.exited["system/"+installerJob+"-exp"] = 0
	l.mu.Unlock()

	assert.True(t, step(t))
	assertBackOnStable(t, l)
}

// TestSupervisorLeavesACleanChildExitAlone pins that a child job that exits cleanly, as one whose
// feature is off does, leaves the experiment running, and one that fails ends it.
func TestSupervisorLeavesACleanChildExitAlone(t *testing.T) {
	l := startedExperiment(t)
	child := "system/com.datadoghq.sysprobe-exp"
	l.mu.Lock()
	l.exited[child] = 0
	l.mu.Unlock()
	assert.False(t, step(t))
	assert.True(t, l.isRunning(agentJob+"-exp"))

	l.mu.Lock()
	l.exited[child] = 1
	l.mu.Unlock()
	assert.True(t, step(t))
	assertBackOnStable(t, l)
}

// TestSupervisorEndsATimedOutExperiment pins EXPERIMENT_TIMEOUT, and that a clock step of a few
// minutes does not count as one.
func TestSupervisorEndsATimedOutExperiment(t *testing.T) {
	l := startedExperiment(t)
	require.NoError(t, experimentDeadline().Write(configExperimentDeadlineWindow+configExperimentDeadlineSkew/2))
	assert.False(t, step(t), "a deadline a few minutes past its window is a clock step, not a timeout")

	require.NoError(t, experimentDeadline().Write(-time.Minute))
	assert.True(t, step(t))
	assertBackOnStable(t, l)
}

// TestSupervisorWaitsForAStartingExperiment pins that an experiment Agent that is not running yet,
// while an installer command runs, is the start in progress: the supervisor waits for it, up to
// unitsStartGrace. With no command running, it ends the experiment at once.
func TestSupervisorWaitsForAStartingExperiment(t *testing.T) {
	l := supervisedHost(t)
	require.NoError(t, experimentDeadline().Write(configExperimentDeadlineWindow))
	release := holdInstallerLock(t)

	var pendingSince time.Time
	done, err := superviseUnitsStep(context.Background(), &pendingSince)
	require.NoError(t, err)
	assert.False(t, done)
	assert.FileExists(t, configExperimentDeadlinePath, "a start in progress must not be ended")

	unitsStartGrace = 0
	done, err = superviseUnitsStep(context.Background(), &pendingSince)
	require.NoError(t, err)
	assert.False(t, done, "the experiment is ended, but the daemon waits for the command")
	release()
	assert.True(t, step(t))
	assertBackOnStable(t, l)
}

// TestSupervisorHandsTheAgentBackBeforeWaitingForACommand pins that a failed experiment gets its
// stable Agent back at once, even while an installer command runs: only the installer daemon waits
// for the command. Retried steps restart nothing that already came back.
func TestSupervisorHandsTheAgentBackBeforeWaitingForACommand(t *testing.T) {
	l := startedExperiment(t)
	release := holdInstallerLock(t)
	l.mu.Lock()
	l.exited["system/"+agentJob+"-exp"] = 1
	l.mu.Unlock()
	bootstraps := l.countBootstraps(agentJob)

	for range 3 {
		assert.False(t, step(t))
	}
	assert.True(t, l.isRunning(agentJob))
	assert.Equal(t, bootstraps+1, l.countBootstraps(agentJob), "a retried step must not restart the stable Agent")
	assert.True(t, l.isRunning(installerJob+"-exp"), "the daemon waits for the command it may be running")

	release()
	assert.True(t, step(t))
	assertBackOnStable(t, l)
}

// TestSupervisorFinishesAfterARebootMidExperiment pins the reboot: launchd started the stable jobs
// at load and loaded the experiment daemon without starting it. The supervisor, started for the
// deadline, restarts none of the stable jobs and clears the rest.
func TestSupervisorFinishesAfterARebootMidExperiment(t *testing.T) {
	l := supervisedHost(t)
	require.NoError(t, experimentDeadline().Write(configExperimentDeadlineWindow))
	require.NoError(t, writeJobs(configExperimentJobs, true))
	l.mu.Lock()
	l.loaded["system/"+installerJob+"-exp"] = true
	l.idle["system/"+installerJob+"-exp"] = true
	l.mu.Unlock()

	assert.True(t, step(t))
	assertBackOnStable(t, l)
	for _, label := range jobLabels(configExperimentJobs) {
		assert.Zero(t, l.countBootstraps(label), "%s already runs since boot", label)
	}
}

// TestSupervisorRemovesTheDaemonDefinitionLast pins what keeps the supervisor alive: the experiment
// installer daemon's definition stays until everything else is cleared, so a supervisor that cannot
// finish is started again.
func TestSupervisorRemovesTheDaemonDefinitionLast(t *testing.T) {
	startedExperiment(t)
	require.NoError(t, experimentDeadline().Clear())
	stuck := filepath.Join(launchdJobDir, agentJob+"-exp.plist")
	require.NoError(t, os.Remove(stuck))
	require.NoError(t, os.MkdirAll(filepath.Join(stuck, "keep"), 0o755))

	var pendingSince time.Time
	done, err := superviseUnitsStep(context.Background(), &pendingSince)
	assert.Error(t, err)
	assert.False(t, done)
	assert.FileExists(t, filepath.Join(launchdJobDir, installerJob+"-exp.plist"))
}

// TestFailedStartEndsTheExperiment pins that a start whose experiment Agent does not run discards
// the configuration the installer published and removes the deadline, so the supervisor brings the
// stable jobs back.
func TestFailedStartEndsTheExperiment(t *testing.T) {
	l := supervisedHost(t)
	started := stubEnsureUnitSupervisor(t)
	l.stuck["system/"+agentJob+"-exp"] = true
	unitsStartTimeout = 20 * time.Millisecond

	require.Error(t, postStartConfigExperimentDatadogAgent(testHookContext(t)))
	assert.NoFileExists(t, configExperimentDeadlinePath)
	assert.Empty(t, experimentDeploymentID(t, configExperimentDirs))
	assert.Equal(t, 2, *started, "the supervisor is started again to bring the stable jobs back")

	assert.True(t, step(t))
	assertBackOnStable(t, l)
}

// TestStartSecuresTheExperimentBeforeItsJobs pins that the start secures the experiment
// configuration before it writes the experiment jobs, so no experiment job ever reads a copy that
// lost the Agent's access.
func TestStartSecuresTheExperimentBeforeItsJobs(t *testing.T) {
	supervisedHost(t)
	stubEnsureUnitSupervisor(t)
	secured := 0
	secureExperimentConfig = func(context.Context) error {
		secured++
		assert.NoFileExists(t, filepath.Join(launchdJobDir, agentJob+"-exp.plist"))
		return nil
	}

	require.NoError(t, postStartConfigExperimentDatadogAgent(testHookContext(t)))
	assert.Equal(t, 1, secured)
	assert.FileExists(t, filepath.Join(launchdJobDir, agentJob+"-exp.plist"))
}

// TestFailedSecureEndsTheExperiment pins that a start that cannot secure the experiment
// configuration discards it without writing the experiment jobs.
func TestFailedSecureEndsTheExperiment(t *testing.T) {
	supervisedHost(t)
	stubEnsureUnitSupervisor(t)
	secureExperimentConfig = func(context.Context) error { return errors.New("injected failure") }

	err := postStartConfigExperimentDatadogAgent(testHookContext(t))
	require.ErrorContains(t, err, "could not secure the experiment configuration")
	assert.Empty(t, experimentDeploymentID(t, configExperimentDirs))
	assert.NoFileExists(t, filepath.Join(launchdJobDir, agentJob+"-exp.plist"))
}

// TestSecureExperimentConfigRefusesTheRestingLink pins that securing the experiment configuration
// never follows the resting link to the stable tree.
func TestSecureExperimentConfigRefusesTheRestingLink(t *testing.T) {
	secure := secureExperimentConfig
	stubConfigExperimentDirs(t)

	assert.ErrorContains(t, secure(t.Context()), "no configuration experiment is deployed")
}

// TestSuperviseUnitsSurvivesAPanic pins that a panic in a step is retried rather than ending the
// supervisor.
func TestSuperviseUnitsSurvivesAPanic(t *testing.T) {
	stubDeadlinePath(t)
	require.NoError(t, experimentDeadline().Write(configExperimentDeadlineWindow))
	original := launchdClient
	launchdClient = func() *launchd.Client { panic("injected panic") }
	t.Cleanup(func() { launchdClient = original })

	var pendingSince time.Time
	done, err := superviseUnitsStep(context.Background(), &pendingSince)
	assert.False(t, done)
	assert.ErrorContains(t, err, "injected panic")
}

// TestEnsureUnitSupervisorWritesTheEmbeddedDefinition pins that the supervisor job runs the
// definition rendered from its template, and is started every time a hook asks for it.
func TestEnsureUnitSupervisorWritesTheEmbeddedDefinition(t *testing.T) {
	l := stubLiveLaunchd(t)
	dir := stubJobDir(t)

	require.NoError(t, ensureUnitSupervisor(context.Background()))
	written, err := os.ReadFile(filepath.Join(dir, unitSupervisorJob+".plist"))
	require.NoError(t, err)
	definition, err := darwinunits.Launchd.Supervisor.Content(units.PackageTypeDMG, false)
	require.NoError(t, err)
	assert.Equal(t, definition, written)
	assert.Contains(t, string(written), "<string>"+superviseUnitsCommand+"</string>")
	assert.Equal(t, 1, l.count("bootstrap", filepath.Join(dir, unitSupervisorJob+".plist")))
	assert.Equal(t, 1, l.count("kickstart", "system/"+unitSupervisorJob))

	require.NoError(t, ensureUnitSupervisor(context.Background()))
	assert.Equal(t, 1, l.count("bootstrap", filepath.Join(dir, unitSupervisorJob+".plist")), "a loaded supervisor is not reloaded")
	assert.Equal(t, 2, l.count("kickstart", "system/"+unitSupervisorJob))
	assert.Equal(t, 1, l.count("enable", "system/"+unitSupervisorJob), "a loaded supervisor is not enabled again")
}

// TestEnsureUnitSupervisorClearsADisabledOverride pins that a supervisor someone disabled is still
// loaded: launchd keeps the override across a bootout and refuses to bootstrap a disabled job.
func TestEnsureUnitSupervisorClearsADisabledOverride(t *testing.T) {
	l := stubLiveLaunchd(t)
	stubJobDir(t)
	l.disabled["system/"+unitSupervisorJob] = true

	require.NoError(t, ensureUnitSupervisor(context.Background()))
	assert.Equal(t, 1, l.count("kickstart", "system/"+unitSupervisorJob))
}

// stubEnsureUnitSupervisor counts the times the supervisor is started.
func stubEnsureUnitSupervisor(t *testing.T) *int {
	t.Helper()

	var started int
	original := ensureUnitSupervisor
	ensureUnitSupervisor = func(context.Context) error {
		started++
		return nil
	}
	t.Cleanup(func() { ensureUnitSupervisor = original })
	return &started
}

// TestPromoteRestartsStableJobsTheSupervisorAlreadyBroughtBack pins the promote of an experiment
// that failed while the promote waited for the installer lock: the supervisor already started the
// stable Agent jobs, on the configuration from before the promote, so the promote restarts them.
func TestPromoteRestartsStableJobsTheSupervisorAlreadyBroughtBack(t *testing.T) {
	l := startedExperiment(t)
	release := holdInstallerLock(t)
	l.mu.Lock()
	l.exited["system/"+agentJob+"-exp"] = 1
	l.mu.Unlock()
	unitsTickInterval = 10 * time.Millisecond
	require.False(t, step(t))
	require.True(t, l.isRunning(agentJob), "the supervisor brings the stable Agent back while the command runs")
	release()

	require.NoError(t, postPromoteConfigExperimentDatadogAgent(testHookContext(t)))
	for _, label := range jobLabels(agentJobs) {
		assert.Equal(t, 1, l.count("kickstart", "system/"+label), "%s should be restarted on the promoted configuration", label)
	}
}

// TestSupervisorHandsTheDaemonOverAsSoonAsTheCommandExits pins that the installer daemon is swapped
// within a lock retry of the installer command exiting, not on the supervisor's next tick.
func TestSupervisorHandsTheDaemonOverAsSoonAsTheCommandExits(t *testing.T) {
	l := supervisedHost(t)
	stubEnsureUnitSupervisor(t)
	release := holdInstallerLock(t)
	require.NoError(t, postStartConfigExperimentDatadogAgent(testHookContext(t)))
	unitsTickInterval = 10 * time.Second

	done := make(chan bool, 1)
	go func() {
		var pendingSince time.Time
		finished, _ := superviseUnitsStep(context.Background(), &pendingSince)
		done <- finished
	}()
	// The step retries the lock every installerLockRetry; for a few of them, the daemon running the
	// command must keep running. (Not a synctest bubble: its clock starts in 2000, so the deadline
	// written on the real clock would read as too far ahead and end the experiment.)
	assert.Never(t, func() bool { return !l.isRunning(installerJob) }, 200*time.Millisecond, 10*time.Millisecond,
		"the daemon running the command must not be stopped")
	released := time.Now()
	release()
	select {
	case finished := <-done:
		assert.False(t, finished, "a running experiment is not done")
	case <-time.After(5 * time.Second):
		t.Fatal("the step should hand the daemon over once the command exits")
	}
	assert.Less(t, time.Since(released), time.Second, "the daemon should be handed over once the command exits")
	assert.True(t, l.isRunning(installerJob+"-exp"))
}

// TestSupervisorDoesNotHoldTheLockAcrossADaemonSwap pins that the supervisor releases the installer's
// lock before it boots out an installer daemon: the outgoing daemon may be finishing a request that
// needs the lock, and would otherwise only exit when launchd kills it.
func TestSupervisorDoesNotHoldTheLockAcrossADaemonSwap(t *testing.T) {
	l := supervisedHost(t)
	stubEnsureUnitSupervisor(t)
	live := launchdClient
	var heldDuringBootout []string
	launchdClient = func() *launchd.Client {
		client := live()
		run := client.Runner
		client.Runner = func(ctx context.Context, name string, args ...string) ([]byte, error) {
			if target := args[len(args)-1]; args[0] == "bootout" && strings.HasPrefix(target, "system/"+installerJob) {
				if lock, _ := tryInstallerLock(); lock == nil {
					heldDuringBootout = append(heldDuringBootout, target)
				} else {
					releaseInstallerLock(lock)
				}
			}
			return run(ctx, name, args...)
		}
		return client
	}
	t.Cleanup(func() { launchdClient = live })

	require.NoError(t, postStartConfigExperimentDatadogAgent(testHookContext(t)))
	require.False(t, step(t))
	require.True(t, l.isRunning(installerJob+"-exp"))
	require.NoError(t, experimentDeadline().Clear())
	require.True(t, step(t))
	assertBackOnStable(t, l)
	assert.Empty(t, heldDuringBootout, "the installer lock was held while an installer daemon was booted out")
}

// TestSupervisorLeavesAStartThatCameInDuringTheSwap pins that the experiment's files are not
// cleared when a start wrote its own deadline while the daemon was handed back.
func TestSupervisorLeavesAStartThatCameInDuringTheSwap(t *testing.T) {
	startedExperiment(t)
	require.NoError(t, experimentDeadline().Clear())
	live := launchdClient
	launchdClient = func() *launchd.Client {
		client := live()
		run := client.Runner
		client.Runner = func(ctx context.Context, name string, args ...string) ([]byte, error) {
			if args[0] == "bootout" && args[len(args)-1] == "system/"+installerJob+"-exp" {
				// A start comes in while the experiment daemon is being booted out.
				require.NoError(t, experimentDeadline().Write(configExperimentDeadlineWindow))
			}
			return run(ctx, name, args...)
		}
		return client
	}
	t.Cleanup(func() { launchdClient = live })

	assert.False(t, step(t))
	assert.FileExists(t, configExperimentDeadlinePath, "the new start's deadline must be kept")
	assert.FileExists(t, filepath.Join(launchdJobDir, installerJob+"-exp.plist"), "the new start's definitions must be kept")
}
