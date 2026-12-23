// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build test

package scanner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	workloadmeta "github.com/DataDog/datadog-agent/comp/core/workloadmeta/def"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/persistentcache"
	"github.com/DataDog/datadog-agent/pkg/sbom"
	"github.com/DataDog/datadog-agent/pkg/sbom/collectors"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	"github.com/DataDog/datadog-agent/pkg/util/option"
	"github.com/DataDog/datadog-agent/pkg/version"
)

const (
	host  = "host /"
	image = "containerd sha256:1"
)

// setRunPath gives the guards of the test a run path of their own.
func setRunPath(t *testing.T) string {
	dir := t.TempDir()
	configmock.New(t).Set("run_path", dir, model.SourceAgentRuntime)
	return dir
}

// runAgent runs f with the guard of a new Agent, which then ends as in a crash
// unless f stops the guard.
func runAgent(t *testing.T, f func(g *guard)) {
	t.Helper()
	var g guard
	g.start()
	f(&g)
	// The end of the process frees the lock.
	if g.lock != nil {
		require.NoError(t, g.lock.Unlock())
	}
}

// TestGuard checks what a scan of the host may read after what the last Agents
// did.
func TestGuard(t *testing.T) {
	scan := func(g *guard) { g.begin(host) }
	for _, tt := range []struct {
		name  string
		last  []func(g *guard)
		sleep time.Duration // after each
		want  limit
	}{
		{name: "no Agent"},
		{name: "end after the scan", last: []func(*guard){func(g *guard) {
			g.begin(host)
			g.end()
		}}},
		{name: "end during the scan", last: []func(*guard){scan}, want: osLimit},
		{name: "end during two scans", last: []func(*guard){scan, scan}, want: skipLimit},
		{name: "end during a scan and after the next one", last: []func(*guard){scan, func(g *guard) {
			g.begin(host)
			g.end()
		}}, want: osLimit},
		{name: "end after two scans that it ended during", last: []func(*guard){scan, scan, scan}, want: skipLimit},
		{name: "end during a scan of another target", last: []func(*guard){func(g *guard) {
			g.begin(image)
		}}},
		{name: "stop during the scan", last: []func(*guard){func(g *guard) {
			g.begin(host)
			g.stop()
		}}},
		{name: "end during a scan that began after the stop", last: []func(*guard){func(g *guard) {
			g.stop()
			g.begin(host)
		}}},
		{name: "end of another version during the scan", last: []func(*guard){func(g *guard) {
			g.begin(host)
			g.state.Version = "7.0.0"
			g.write()
		}}},
		{name: "end during the scan, within the period", last: []func(*guard){scan}, sleep: 7*24*time.Hour - time.Minute, want: osLimit},
		{name: "end during the scan, before the period", last: []func(*guard){scan}, sleep: 7*24*time.Hour + time.Minute},
		{name: "end during the scan, with the clock a year ahead", last: []func(*guard){func(g *guard) {
			g.begin(host)
			g.state.Current.Start = time.Now().AddDate(1, 0, 0)
			g.write()
		}}},
		{name: "end during the scan, with the clock an hour ahead", last: []func(*guard){func(g *guard) {
			g.begin(host)
			g.state.Current.Start = time.Now().Add(time.Hour)
			g.write()
		}}, want: osLimit},
		{name: "end during two scans, before the period", last: []func(*guard){scan, scan, func(*guard) {}}, sleep: guardPeriod/2 + time.Minute},
		{name: "end during two scans, a period apart", last: []func(*guard){scan, func(*guard) {}, scan}, sleep: guardPeriod/2 + time.Minute, want: osLimit},
		{name: "end during two scans, with the period of the first alone over", last: []func(*guard){scan, scan}, sleep: guardPeriod/2 + time.Minute, want: skipLimit},
	} {
		t.Run(tt.name, func(t *testing.T) {
			setRunPath(t)
			synctest.Test(t, func(t *testing.T) {
				for _, last := range tt.last {
					runAgent(t, last)
					time.Sleep(tt.sleep)
				}
				runAgent(t, func(g *guard) {
					assert.Equal(t, tt.want, g.begin(host))
					assert.Equal(t, tt.want != noLimit, g.holds(host))
				})
			})
		})
	}
}

// TestGuardPeriod checks that an Agent lifts the limit of a target at the first
// scan after the period ends.
func TestGuardPeriod(t *testing.T) {
	setRunPath(t)
	synctest.Test(t, func(t *testing.T) {
		runAgent(t, func(g *guard) { g.begin(host) })
		runAgent(t, func(g *guard) {
			assert.Equal(t, osLimit, g.begin(host))
			time.Sleep(guardPeriod + time.Minute)
			g.end()
			assert.True(t, g.holds(host))
			assert.Equal(t, noLimit, g.begin(host))
			assert.False(t, g.holds(host))
		})
		runAgent(t, func(g *guard) { g.begin(image) })
		time.Sleep(guardPeriod + time.Minute)
		runAgent(t, func(g *guard) {
			g.begin(image)
			assert.NotContains(t, readState(t).Crashes, host, "the file grows with each target")
		})
	})
}

// TestGuardKeepsTargets checks that the guard holds a target back in each later
// Agent, whatever target the others end during.
func TestGuardKeepsTargets(t *testing.T) {
	setRunPath(t)
	runAgent(t, func(g *guard) {
		assert.Equal(t, noLimit, g.begin(host))
	})
	runAgent(t, func(g *guard) {
		assert.Equal(t, osLimit, g.begin(host))
		g.end()
		assert.Equal(t, noLimit, g.begin(image))
	})
	runAgent(t, func(g *guard) {
		assert.Equal(t, osLimit, g.begin(image))
		g.end()
		assert.Equal(t, osLimit, g.begin(host))
	})
	runAgent(t, func(g *guard) {
		assert.Equal(t, skipLimit, g.begin(host))
		state := readState(t)
		assert.Nil(t, state.Current, "the next Agent would take the scan of the third Agent for one of the fourth")
		assert.EqualValues(t, 2, state.Crashes[host].Count)
		assert.Equal(t, osLimit, g.begin(image))
	})
}

// TestGuardLog checks that the log tells how a limit came, when it ends and how
// to lift it.
func TestGuardLog(t *testing.T) {
	file := filepath.Join(setRunPath(t), "sbom", "scans")
	logs := captureLog(t)

	// until returns the end of the warning about a scan that started at t.
	until := func(t time.Time) string {
		return t.Add(7*24*time.Hour).Format("2006-01-02 15:04 MST") +
			", or until another version of the Agent runs. To lift all limits, remove " + file + " and restart the Agent."
	}
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		for range 3 {
			runAgent(t, func(g *guard) { g.begin(host) })
			time.Sleep(time.Hour)
		}
		assert.Equal(t, `[WARN] The last Agent ended during its SBOM scan of host /
[WARN] The Agent ended during an SBOM scan of host /: reading its OS packages alone until `+until(start)+`
[WARN] The last Agent ended during its SBOM scan of host /
[WARN] The Agent ended during an SBOM scan of the OS packages of host /: skipping it until `+until(start.Add(time.Hour))+"\n", logs.String())
	})
}

// TestGuardLogZone checks that the log tells the end of a limit in local time.
// The file keeps the offset of a time, and can come from another zone.
func TestGuardLogZone(t *testing.T) {
	setRunPath(t)
	logs := captureLog(t)
	start := time.Now()
	runAgent(t, func(g *guard) {
		g.begin(image)
		g.state.Current = nil
		g.state.Crashes[host] = guardCrash{Count: osLimit, Last: start.In(time.FixedZone("", 60))}
		g.write()
	})
	runAgent(t, func(g *guard) { g.begin(host) })
	assert.Contains(t, logs.String(), "until "+start.Add(guardPeriod).Format("2006-01-02 15:04 MST")+",")
}

// captureLog returns the warnings and errors that the test logs from now on.
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var b bytes.Buffer
	l, err := log.LoggerFromWriterWithMinLevelAndLvlMsgFormat(&b, log.WarnLvl)
	require.NoError(t, err)
	log.SetupLogger(l, "warn")
	t.Cleanup(func() { log.SetupLogger(log.Disabled(), "off") })
	b.Reset() // of what the tests before logged
	return &b
}

// readState returns the state in the file of the guard.
func readState(t *testing.T) guardState {
	t.Helper()
	data, err := persistentcache.Read(guardKey)
	require.NoError(t, err)
	var state guardState
	require.NoError(t, json.Unmarshal([]byte(data), &state))
	return state
}

// TestGuardRemovedFile checks that the removal of the file lifts the limits,
// between two scans or during one.
func TestGuardRemovedFile(t *testing.T) {
	for name, end := range map[string]func(g *guard){
		"between scans":               func(*guard) {},
		"during a scan":               (*guard).end,
		"during a scan cut at a stop": (*guard).stop,
	} {
		t.Run(name, func(t *testing.T) {
			file := filepath.Join(setRunPath(t), "sbom", "scans")
			runAgent(t, func(g *guard) { g.begin(host) })
			runAgent(t, func(g *guard) {
				assert.Equal(t, osLimit, g.begin(host))
				if name == "between scans" {
					g.end()
				}
				require.NoError(t, os.Remove(file))
				end(g)
				assert.NoFileExists(t, file)
				g.start()
				assert.Equal(t, noLimit, g.begin(host))
				g.end()
			})
			runAgent(t, func(g *guard) { assert.Equal(t, noLimit, g.begin(host)) })
		})
	}
}

// TestGuardLock checks that a second Agent leaves the file to the first, and
// takes it over when the first ends or stops.
func TestGuardLock(t *testing.T) {
	setRunPath(t)
	logs := captureLog(t)
	var second guard
	second.start()
	runAgent(t, func(g *guard) {
		g.begin(host)
		assert.Equal(t, noLimit, second.begin(host))
		second.end()
		assert.Equal(t, noLimit, second.begin(image))
	})
	assert.Equal(t, 1, strings.Count(logs.String(), "another Agent holds"))
	assert.Equal(t, osLimit, second.begin(host))
	defer func(f func(key, value string) error) { writeAtomic = f }(writeAtomic)
	writeAtomic = func(key, value string) error {
		assert.True(t, second.lock.Locked(), "wrote the file without the lock")
		return persistentcache.WriteAtomic(key, value)
	}
	second.stop()
	writeAtomic = persistentcache.WriteAtomic
	runAgent(t, func(g *guard) { assert.Equal(t, osLimit, g.begin(host)) })
}

// TestStartGuard checks that the global scanner has a guard that is active from
// StartGuard to stop, which clears the scan in progress before it returns.
func TestStartGuard(t *testing.T) {
	setRunPath(t)
	agentGuard, globalScanner = new(guard), nil
	t.Cleanup(func() { agentGuard, globalScanner = new(guard), nil })
	s, err := CreateGlobalScanner(configmock.New(t), option.None[workloadmeta.Component]())
	require.NoError(t, err)

	s.guard.begin(host)
	assert.False(t, persistentcache.Exists(guardKey), "a command wrote the file of the Agent")
	assert.False(t, persistentcache.Exists(guardLockKey), "a command took the lock of the Agent")

	stop := StartGuard()
	s.guard.begin(host)
	if runtime.GOOS != "linux" {
		assert.False(t, persistentcache.Exists(guardKey))
		return
	}
	require.NotNil(t, readState(t).Current)
	stop()
	assert.Nil(t, readState(t).Current)
	s.guard.begin(host)
	assert.Nil(t, readState(t).Current)
}

// TestStartGuardSignal checks that a signal that stops the Agent clears the scan
// in progress, then ends an Agent that starts, and reaches the handler of one
// that runs. The guard outlives a signal that the Agent ignores, and the SIGHUP
// that its OTLP receiver handles.
func TestStartGuardSignal(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the guard is on for Linux alone")
	}
	if dir := os.Getenv("TEST_GUARD_RUN_PATH"); dir != "" {
		sig, err := strconv.Atoi(os.Getenv("TEST_GUARD_SIGNAL"))
		require.NoError(t, err)
		signaledAgent(t, dir, os.Getenv("TEST_GUARD_AGENT"), syscall.Signal(sig))
		return
	}
	for _, tt := range []struct {
		agent  string // what it does as the signal comes
		signal syscall.Signal
	}{
		{agent: "starts", signal: syscall.SIGINT},
		{agent: "starts", signal: syscall.SIGTERM},
		{agent: "runs", signal: syscall.SIGTERM},
		{agent: "ignores", signal: syscall.SIGINT},
		{agent: "reloads", signal: syscall.SIGHUP},
	} {
		t.Run(tt.agent+" "+tt.signal.String(), func(t *testing.T) {
			// A child starts with the default action of a signal that its parent
			// handles, even where the shell of the test ignores it.
			c := make(chan os.Signal, 1)
			signal.Notify(c, tt.signal)
			defer signal.Stop(c)
			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestStartGuardSignal$")
			cmd.Env = append(os.Environ(), "TEST_GUARD_RUN_PATH="+setRunPath(t),
				"TEST_GUARD_AGENT="+tt.agent, "TEST_GUARD_SIGNAL="+strconv.Itoa(int(tt.signal)))
			out, err := cmd.CombinedOutput()
			if tt.agent != "starts" {
				assert.NoError(t, err, "%s", out)
			} else if exit, ok := errors.AsType[*exec.ExitError](err); assert.True(t, ok, "%v: %s", err, out) {
				assert.Equal(t, tt.signal, exit.Sys().(syscall.WaitStatus).Signal(), "%s", out)
			}
			assert.Equal(t, tt.agent == "ignores" || tt.agent == "reloads", readState(t).Current != nil)
		})
	}
}

// signaledAgent is an Agent that gets sig during a scan: as it starts, once it
// runs and handles sig, while it ignores sig, or while it reloads at sig.
func signaledAgent(t *testing.T, runPath, agent string, sig syscall.Signal) {
	switch agent {
	case "starts":
		signal.Reset(sig) // the Bazel test runner handles SIGTERM
	case "runs":
		signal.Ignore(os.Interrupt) // as a script does for its background jobs
	case "ignores":
		signal.Ignore(sig)
	}
	configmock.New(t).Set("run_path", runPath, model.SourceAgentRuntime)
	self, err := os.FindProcess(os.Getpid())
	require.NoError(t, err)
	var signaled atomic.Bool
	writeAtomic = func(key, value string) error {
		if signaled.Load() {
			_ = self.Signal(sig) // again, which must not cut this write
			// ast-grep-ignore: no-test-time-sleep (the kernel delivers the signal)
			time.Sleep(100 * time.Millisecond)
		}
		return persistentcache.WriteAtomic(key, value)
	}
	StartGuard()
	agentGuard.begin(host)
	require.NotNil(t, readState(t).Current)

	c := make(chan os.Signal, 3)
	if agent == "runs" || agent == "reloads" {
		signal.Notify(c, sig)
	}
	signaled.Store(true)
	require.NoError(t, self.Signal(sig))
	switch agent {
	case "ignores":
		assert.True(t, signal.Ignored(sig), "the guard handles the signal")
		return
	case "reloads":
		<-c
		select {
		case <-c:
			t.Error("the guard handles the signal")
		case <-time.After(200 * time.Millisecond):
		}
		return
	}
	for range 3 { // sig, the one during the write, and the one that the guard sends again
		select {
		case <-c:
		case <-time.After(10 * time.Second):
			t.Fatal("the signal is lost")
		}
	}
	agentGuard.begin(host) // leaves no record once the Agent stops
}

// TestGuardAfterStop checks that an Agent that stops still holds back the targets
// that it held back, and leaves the file to the next Agent.
func TestGuardAfterStop(t *testing.T) {
	setRunPath(t)
	runAgent(t, func(g *guard) { g.begin(host) })
	runAgent(t, func(g *guard) {
		g.begin(image)
		g.stop()
		state := readState(t)
		assert.Equal(t, osLimit, g.begin(host))
		g.end()
		assert.Equal(t, noLimit, g.begin(image))
		assert.Equal(t, state, readState(t))
	})
}

// TestGuardFailedClear checks that the next write clears the scan that the file
// kept because no write succeeded when the scan returned, unless the Agent
// stopped.
func TestGuardFailedClear(t *testing.T) {
	for _, tt := range []struct {
		name      string
		end, next func(g *guard)
		cleared   bool
	}{
		{name: "end then stop", end: (*guard).end, next: (*guard).stop, cleared: true},
		{name: "stop then end", end: (*guard).stop, next: (*guard).end},
		{name: "stop twice", end: (*guard).stop, next: (*guard).stop},
	} {
		t.Run(tt.name, func(t *testing.T) {
			file := filepath.Join(setRunPath(t), "sbom", "scans")
			runAgent(t, func(g *guard) {
				g.begin(host)
				data, err := os.ReadFile(file)
				require.NoError(t, err)
				// A directory in place of the file makes the writes fail, for root too.
				require.NoError(t, os.Remove(file))
				require.NoError(t, os.Mkdir(file, 0o700))
				tt.end(g)
				require.NoError(t, os.Remove(file))
				require.NoError(t, os.WriteFile(file, data, 0o600))
				tt.next(g)
				assert.Equal(t, tt.cleared, readState(t).Current == nil)
			})
		})
	}
}

// TestGuardStopDuringScans checks that the Agent can stop while its scans start
// and return. The race detector sees a missing lock in each run of ten guards, and
// in some runs of one.
func TestGuardStopDuringScans(t *testing.T) {
	setRunPath(t)
	for range 10 {
		runAgent(t, func(g *guard) {
			g.begin(host)
			var wg sync.WaitGroup
			wg.Go(func() {
				for range 20 {
					g.end()
					g.begin(host)
				}
			})
			wg.Go(g.stop)
			wg.Wait()
			assert.Nil(t, readState(t).Current)
		})
	}
}

// TestGuardFile checks that the guard lets every scan run when its file cannot
// be read or written, and warns of it once.
func TestGuardFile(t *testing.T) {
	const warning = "cannot use its record of scans"
	t.Run("malformed", func(t *testing.T) {
		setRunPath(t)
		require.NoError(t, persistentcache.Write(guardKey, `{"version":`))
		logs := captureLog(t)
		runAgent(t, func(g *guard) { assert.Equal(t, noLimit, g.begin(host)) })
		assert.Equal(t, 1, strings.Count(logs.String(), warning))
		runAgent(t, func(g *guard) { assert.Equal(t, osLimit, g.begin(host)) })
	})
	t.Run("unreadable", func(t *testing.T) {
		require.NoError(t, os.MkdirAll(filepath.Join(setRunPath(t), "sbom", "scans"), 0o700))
		logs := captureLog(t)
		runAgent(t, func(g *guard) { assert.Equal(t, noLimit, g.begin(host)) })
		assert.Equal(t, 1, strings.Count(logs.String(), warning))
		assert.Contains(t, logs.String(), "can run again: read ")
	})
	t.Run("emptied", func(t *testing.T) {
		file := filepath.Join(setRunPath(t), "sbom", "scans")
		runAgent(t, func(g *guard) { g.begin(host) })
		runAgent(t, func(g *guard) {
			assert.Equal(t, osLimit, g.begin(host))
			g.end()
			require.NoError(t, os.Truncate(file, 0))
			assert.Equal(t, osLimit, g.begin(host))
		})
	})
	for name, block := range map[string]func(dir string) error{
		"no directory": func(dir string) error { return os.WriteFile(dir, nil, 0o600) },
		"no lock": func(dir string) error {
			lock := filepath.Join(dir, "scans_lock")
			if runtime.GOOS == "windows" { // where a link takes a privilege
				return os.MkdirAll(lock, 0o700)
			}
			// macOS opens a directory with O_CREAT, and no Unix a link to itself.
			return errors.Join(os.Mkdir(dir, 0o700), os.Symlink(lock, lock))
		},
	} {
		t.Run(name, func(t *testing.T) {
			require.NoError(t, block(filepath.Join(setRunPath(t), "sbom")))
			logs := captureLog(t)
			runAgent(t, func(g *guard) {
				for range 2 {
					assert.Equal(t, noLimit, g.begin(host))
					g.end()
				}
				assert.False(t, g.holds(host))
			})
			assert.False(t, persistentcache.Exists(guardKey), "wrote the file without the lock")
			assert.Equal(t, 1, strings.Count(logs.String(), warning))
		})
	}
	t.Run("full disk", func(t *testing.T) {
		setRunPath(t)
		runAgent(t, func(g *guard) { g.begin(host) })
		logs := captureLog(t)
		runAgent(t, func(g *guard) {
			g.begin(image)
			defer func(f func(key, value string) error) { writeAtomic = f }(writeAtomic)
			writeAtomic = func(string, string) error { return errors.New("no space left on device") }
			g.end()
			state := readState(t)
			assert.Nil(t, state.Current)
			assert.Contains(t, state.Crashes, host)
			assert.Equal(t, noLimit, g.begin(image))
			assert.Equal(t, state, readState(t))
		})
		assert.Equal(t, 1, strings.Count(logs.String(), warning))
	})
}

// TestGuardAtomic checks that the guard replaces its file, since a kill can cut
// a write short.
func TestGuardAtomic(t *testing.T) {
	file := filepath.Join(setRunPath(t), "sbom", "scans")
	runAgent(t, func(g *guard) {
		g.begin(host)
		before, err := os.Stat(file)
		require.NoError(t, err)
		require.True(t, os.SameFile(before, before)) // Windows reads the identity of a file here
		g.end()
		after, err := os.Stat(file)
		require.NoError(t, err)
		assert.False(t, os.SameFile(before, after), "written in place")
	})
}

// TestScanRecord checks that the file of the guard holds a scan while it runs.
func TestScanRecord(t *testing.T) {
	for name, result := range map[string]sbom.ScanResult{
		"report": {Report: mockReport{id: "/"}},
		"error":  {Error: errors.New("scan error")},
	} {
		t.Run(name, func(t *testing.T) {
			setRunPath(t)
			collector := collectors.NewMockCollector()
			collector.On("Options").Return(sbom.ScanOptions{})
			collector.On("Type").Return(collectors.HostScanType)
			collector.On("Scan", mock.Anything, mock.Anything, mock.Anything).Run(func(mock.Arguments) {
				state := readState(t)
				assert.Equal(t, version.AgentVersion, state.Version)
				if assert.NotNil(t, state.Current) {
					assert.Equal(t, host, state.Current.Target)
				}
			}).Return(result)
			runAgent(t, func(g *guard) {
				s := Scanner{guard: g}
				s.performScan(t.Context(), &scanRequest{collectorName: "host", id: "/"}, collector)
				assert.Nil(t, readState(t).Current)
			})
		})
	}
}

// TestScanMemory checks that the memory of a scan is back with the system when
// the guard clears its record.
func TestScanMemory(t *testing.T) {
	const size = 256 << 20
	for _, tt := range []struct {
		name     string
		scanType collectors.ScanType
		result   sbom.ScanResult
	}{
		{name: "report of the host", scanType: collectors.HostScanType, result: sbom.ScanResult{Report: mockReport{id: "/"}}},
		{name: "error of an image", scanType: collectors.ContainerImageScanType, result: sbom.ScanResult{Error: errors.New("scan error")}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			setRunPath(t)
			collector := collectors.NewMockCollector()
			collector.On("Options").Return(sbom.ScanOptions{})
			collector.On("Type").Return(tt.scanType)
			collector.On("Scan", mock.Anything, mock.Anything, mock.Anything).Run(func(mock.Arguments) {
				runtime.KeepAlive(make([]byte, size))
			}).Return(tt.result)
			var held uint64 // at the last write
			defer func(f func(key, value string) error) { writeAtomic = f }(writeAtomic)
			writeAtomic = func(key, value string) error {
				var m runtime.MemStats
				runtime.ReadMemStats(&m)
				held = m.HeapSys - m.HeapReleased
				return persistentcache.WriteAtomic(key, value)
			}
			runAgent(t, func(g *guard) {
				s := Scanner{guard: g}
				s.performScan(t.Context(), &scanRequest{collectorName: "mock", id: "/"}, collector)
			})
			assert.Less(t, held, uint64(size/2))
		})
	}
}

// TestScanTimes checks that the result of a scan carries its start and its duration.
func TestScanTimes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		collector := collectors.NewMockCollector()
		collector.On("Options").Return(sbom.ScanOptions{})
		collector.On("Type").Return(collectors.HostScanType)
		collector.On("Scan", mock.Anything, mock.Anything, mock.Anything).Run(func(mock.Arguments) {
			time.Sleep(time.Minute)
		}).Return(sbom.ScanResult{Report: mockReport{id: "/"}})
		s := Scanner{guard: new(guard)}
		start := time.Now()
		result := s.performScan(t.Context(), &scanRequest{collectorName: "host", id: "/"}, collector)
		assert.Equal(t, start, result.CreatedAt)
		assert.Equal(t, time.Minute, result.Duration)
	})
}

// TestWaitAfterScan checks that the pause between two scans follows a scan that
// returned, and that a scan that panics ends the Agent at once, with its record.
func TestWaitAfterScan(t *testing.T) {
	const wait = time.Minute
	request := &scanRequest{collectorName: "host", id: "/"}
	for _, tt := range []struct {
		name   string
		panics bool
		want   time.Duration
	}{
		{name: "error", want: wait},
		{name: "panic", panics: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				setRunPath(t)
				collector := collectors.NewMockCollector()
				collector.On("Options").Return(sbom.ScanOptions{WaitAfter: wait})
				collector.On("Type").Return(collectors.HostScanType)
				collector.On("Channel").Return(make(chan sbom.ScanResult, 1))
				scan := collector.On("Scan", mock.Anything, mock.Anything, mock.Anything)
				if tt.panics {
					scan.Panic("scan")
				} else {
					scan.Return(sbom.ScanResult{Error: sbom.ErrScanNotSupported})
				}
				s := NewScanner(configmock.New(t), map[string]collectors.Collector{"host": collector}, option.None[workloadmeta.Component]())
				defer s.scanQueue.ShutDown()
				runAgent(t, func(g *guard) {
					s.guard = g
					start := time.Now()
					handle := func() { s.handleScanRequest(t.Context(), request) }
					if tt.panics {
						assert.Panics(t, handle)
					} else {
						handle()
					}
					assert.Equal(t, tt.want, time.Since(start))
					assert.Equal(t, tt.panics, readState(t).Current != nil)
				})
			})
		})
	}
}

// TestNoRecordWithoutScan checks that a scan for which the disk has no room
// leaves no record.
func TestNoRecordWithoutScan(t *testing.T) {
	setRunPath(t)
	collector := collectors.NewMockCollector()
	collector.On("Options").Return(sbom.ScanOptions{CheckDiskUsage: true, MinAvailableDisk: math.MaxUint64})
	collector.On("Type").Return(collectors.HostScanType)
	collector.On("Channel").Return(make(chan sbom.ScanResult, 1))
	s := NewScanner(configmock.New(t), nil, option.None[workloadmeta.Component]())
	defer s.scanQueue.ShutDown()
	runAgent(t, func(g *guard) {
		s.guard = g
		s.processScan(t.Context(), &scanRequest{collectorName: "host", id: "/"}, nil, collector)
	})
	assert.False(t, persistentcache.Exists(guardKey))
}

// TestScanAfterCrash checks that the scans of a target read its OS packages
// alone once a scan of all its packages ended the Agent, then nothing once a
// scan of its OS packages did.
func TestScanAfterCrash(t *testing.T) {
	all := sbom.ScanOptions{Analyzers: []string{"os", "languages"}, OverlayFsScan: true}
	osOnly := all
	osOnly.AfterTimeout = true
	for _, scanType := range []collectors.ScanType{collectors.HostScanType, collectors.ContainerImageScanType, collectors.ProcfsScanType} {
		t.Run(string(scanType), func(t *testing.T) {
			setRunPath(t)
			request := &scanRequest{collectorName: "mock", id: "/", scanRequestType: sbom.ScanFilesystemType}
			collector := collectors.NewMockCollector()
			collector.On("Options").Return(all)
			collector.On("Type").Return(scanType)
			var scans []sbom.ScanOptions
			collector.On("Scan", mock.Anything, mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
				scans = append(scans, args.Get(2).(sbom.ScanOptions))
				runtime.Goexit() // as the end of the Agent, stops within the scan
			})
			for range 2 {
				runAgent(t, func(g *guard) {
					s := Scanner{guard: g}
					var wg sync.WaitGroup
					wg.Go(func() { s.performScan(t.Context(), request, collector) })
					wg.Wait()
				})
			}
			runAgent(t, func(g *guard) {
				s := Scanner{guard: g}
				result := s.performScan(t.Context(), request, collector)
				assert.ErrorIs(t, result.Error, sbom.ErrScanNotSupported)
				assert.ErrorContains(t, result.Error, "the Agent ended during a scan of the OS packages of /")
				assert.Equal(t, request.ID(), result.RequestID)
				assert.False(t, result.CreatedAt.IsZero())
			})
			assert.Equal(t, []sbom.ScanOptions{all, osOnly}, scans)
		})
	}
}

// TestHostScanAfterPeriod checks that the scans of the host read all of its
// packages again once the limit that a crash set on it ends.
func TestHostScanAfterPeriod(t *testing.T) {
	setRunPath(t)
	synctest.Test(t, func(t *testing.T) {
		runAgent(t, func(g *guard) { g.begin(host) })
		runAgent(t, func(g *guard) {
			var osOnly []bool
			record := func(args mock.Arguments) {
				osOnly = append(osOnly, args.Get(2).(sbom.ScanOptions).AfterTimeout)
			}
			osReport := mockReport{id: "/", osFallback: true, osFallbackTimeout: true}
			collector := collectors.NewMockCollector()
			collector.On("Options").Return(sbom.ScanOptions{})
			collector.On("Type").Return(collectors.HostScanType)
			collector.On("Channel").Return(make(chan sbom.ScanResult, 2))
			collector.On("Scan", mock.Anything, mock.Anything, mock.Anything).Run(record).Return(sbom.ScanResult{Report: osReport}).Once()
			collector.On("Scan", mock.Anything, mock.Anything, mock.Anything).Run(record).Return(sbom.ScanResult{Report: mockReport{id: "/"}})
			s := NewScanner(configmock.New(t), nil, option.None[workloadmeta.Component]())
			defer s.scanQueue.ShutDown()
			s.guard = g

			request := &scanRequest{collectorName: "host", id: "/"}
			before := osFallbacks(t, "host", "crash")
			s.processScan(t.Context(), request, nil, collector)
			assert.Equal(t, before+1, osFallbacks(t, "host", "crash"))
			g.state.Crashes[host] = guardCrash{Count: osLimit, Last: time.Now().Add(-guardPeriod - time.Minute)}
			s.processScan(t.Context(), request, nil, collector)
			assert.Equal(t, []bool{true, false}, osOnly)
		})
	})
}

// TestScanAfterStop checks that the scan in progress when the Agent stops
// leaves its target to the next Agent.
func TestScanAfterStop(t *testing.T) {
	setRunPath(t)
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		collector := collectors.NewMockCollector()
		collector.On("Options").Return(sbom.ScanOptions{})
		collector.On("Type").Return(collectors.HostScanType)
		collector.On("Channel").Return(make(chan sbom.ScanResult, 1))
		collector.On("Scan", mock.Anything, mock.Anything, mock.Anything).Run(func(mock.Arguments) {
			<-release
		}).Return(sbom.ScanResult{Error: context.Canceled})
		collector.On("Shutdown")
		s := NewScanner(configmock.New(t), map[string]collectors.Collector{"mock": collector}, option.None[workloadmeta.Component]())
		s.guard.start()
		ctx, cancel := context.WithCancel(t.Context())
		s.Start(ctx)
		request := &scanRequest{collectorName: "mock", id: "/", scanRequestType: sbom.ScanFilesystemType}
		require.NoError(t, s.Scan(request))
		synctest.Wait()
		require.NotNil(t, readState(t).Current)
		cancel()
		synctest.Wait()
		assert.Nil(t, readState(t).Current)
		close(release)
	})
}

// TestScanAtStop checks that a scan that starts as the Agent stops leaves no
// record, and that the stop cuts the pause after it.
func TestScanAtStop(t *testing.T) {
	setRunPath(t)
	synctest.Test(t, func(t *testing.T) {
		stopped := make(chan struct{})
		collector := collectors.NewMockCollector()
		collector.On("Options").Run(func(mock.Arguments) { <-stopped }).Return(sbom.ScanOptions{WaitAfter: time.Hour})
		collector.On("Type").Return(collectors.HostScanType)
		collector.On("Channel").Return(make(chan sbom.ScanResult, 1))
		collector.On("Scan", mock.Anything, mock.Anything, mock.Anything).Run(func(mock.Arguments) {
			assert.False(t, persistentcache.Exists(guardKey), "the next Agent would take this scan for a crash")
		}).Return(sbom.ScanResult{Error: context.Canceled})
		start := time.Now()
		collector.On("Shutdown").Run(func(mock.Arguments) {
			assert.Zero(t, time.Since(start), "the stop waited for the pause")
		})
		s := NewScanner(configmock.New(t), map[string]collectors.Collector{"mock": collector}, option.None[workloadmeta.Component]())
		s.guard.start()
		ctx, cancel := context.WithCancel(t.Context())
		s.Start(ctx)
		require.NoError(t, s.Scan(&scanRequest{collectorName: "mock", id: "/", scanRequestType: sbom.ScanFilesystemType}))
		synctest.Wait() // for the options, which the scanner reads before the scan
		cancel()
		synctest.Wait()
		close(stopped)
		synctest.Wait()
		collector.AssertNumberOfCalls(t, "Scan", 1)
		collector.AssertNumberOfCalls(t, "Shutdown", 1)
	})
}
