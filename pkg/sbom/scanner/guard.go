// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package scanner

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/signal"
	"runtime"
	"sync"
	"syscall"
	"time"

	"github.com/gofrs/flock"

	"github.com/DataDog/datadog-agent/pkg/persistentcache"
	"github.com/DataDog/datadog-agent/pkg/sbom"
	"github.com/DataDog/datadog-agent/pkg/util/log"
	"github.com/DataDog/datadog-agent/pkg/version"
)

const (
	// guardKey and guardLockKey name the files of the guard in the run path.
	guardKey     = "sbom:scans"
	guardLockKey = "sbom:scans_lock"

	// guardPeriod is how long the guard holds a target back.
	guardPeriod = 7 * 24 * time.Hour
)

// writeAtomic is a variable for tests.
var writeAtomic = persistentcache.WriteAtomic

// A limit is what a scan may read of its target. It follows the number of
// scans of the target that the Agent ended during.
type limit int

const (
	noLimit   limit = iota
	osLimit         // the OS packages
	skipLimit       // nothing
)

// A guard holds back the targets whose scan the Agent ended during, such as
// one that takes all of its memory, so that the next Agent outlives them. It
// keeps the scan in progress in a file, which a stop clears, so the next Agent
// finds there the scan that this one ended during. The lock leaves the file to
// one Agent, since a second one can start beside it, and stop as its ports are
// taken.
type guard struct {
	mu     sync.Mutex
	active bool         // from start to stop
	lock   *flock.Flock // held from the first scan on
	state  guardState
	dirty  bool // the file may hold a scan in progress
	warn   sync.Once
}

// guardState is what the file of a guard holds.
type guardState struct {
	Version string                `json:"version"` // of the Agent
	Current *guardScan            `json:"current,omitempty"`
	Crashes map[string]guardCrash `json:"crashes,omitempty"` // by target
}

type guardScan struct {
	Target string    `json:"target"`
	Start  time.Time `json:"start"`
}

type guardCrash struct {
	Count limit     `json:"count"` // of the scans that the Agent ended during
	Last  time.Time `json:"last"`  // start of the last of them
}

// expired reports whether the limit that c sets is over, or starts more than
// guardPeriod ahead, as after the clock went back.
func (c guardCrash) expired() bool { return time.Since(c.Last).Abs() > guardPeriod }

// agentGuard is the guard of the global scanner. It is active in the Agent
// alone: a command that scans, such as agent check, can end during a scan.
var agentGuard = new(guard)

// StartGuard makes the global scanner hold back the targets whose scan the last
// Agent ended during. The Agent calls it before the scanner starts, and stop
// before it exits. SIGINT and SIGTERM stop the guard too. The guard is on for
// Linux alone: the only scan elsewhere is a WMI query, which another process
// runs.
func StartGuard() (stop func()) {
	if runtime.GOOS == "linux" {
		agentGuard.start()
		agentGuard.stopAtSignal()
	}
	return agentGuard.stop
}

// stopAtSignal stops g at the first signal that stops the Agent, then sends the
// signal again: it ends the process unless the Agent handles it, as it does once
// it has started. A signal that the process ignores, such as SIGINT in a
// background job of a script, stays ignored. SIGHUP is left out: where the OTLP
// receiver handles it, the Agent runs on.
func (g *guard) stopAtSignal() {
	c := make(chan os.Signal, 1)
	for _, sig := range []os.Signal{os.Interrupt, syscall.SIGTERM} {
		if !signal.Ignored(sig) {
			signal.Notify(c, sig)
		}
	}
	go func() {
		sig := <-c
		g.stop()
		signal.Stop(c)
		// Both calls succeed for the process itself.
		if p, err := os.FindProcess(os.Getpid()); err == nil {
			_ = p.Signal(sig)
		}
	}()
}

// guardTarget returns the name that the guard gives to the target of request.
func guardTarget(request sbom.ScanRequest) string {
	return request.Collector() + " " + request.ID()
}

func (g *guard) start() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.active = true
}

// stop records that the Agent stops, which cuts the scan in progress short.
func (g *guard) stop() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.active {
		return
	}
	g.active = false
	g.clear()
	if g.lock != nil {
		_ = g.lock.Unlock() // the end of the process frees it too
	}
}

// begin returns what a scan of target may read, and records that it starts
// unless that is nothing, or the Agent stops.
func (g *guard) begin(target string) limit {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.active {
		return g.state.Crashes[target].Count
	}
	if !g.acquire() {
		return noLimit
	}
	if !persistentcache.Exists(guardKey) {
		clear(g.state.Crashes) // its removal lifts the limits
	}
	if g.state.Crashes[target].expired() {
		delete(g.state.Crashes, target)
	}
	l := g.state.Crashes[target].Count
	if l != noLimit {
		g.report(target, l)
	}
	if l != skipLimit {
		g.state.Current = &guardScan{Target: target, Start: time.Now()}
		g.write()
	}
	return l
}

// end records that the scan in progress returned.
func (g *guard) end() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.active {
		g.clear()
	}
}

// holds reports whether the guard held target back in its last scan.
func (g *guard) holds(target string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.state.Crashes[target].Count != noLimit
}

func (g *guard) report(target string, l limit) {
	scan, next := "", "reading its OS packages alone"
	if l == skipLimit {
		scan, next = "the OS packages of ", "skipping it"
	}
	path, _ := persistentcache.GetFileForKey(guardKey) // acquire made its directory
	until := g.state.Crashes[target].Last.Add(guardPeriod).Local().Format("2006-01-02 15:04 MST")
	log.Warnf("The Agent ended during an SBOM scan of %s%s: %s until %s, or until another version of the Agent runs. To lift all limits, remove %s and restart the Agent.", scan, target, next, until, path)
}

// acquire takes the lock and reads the state of the last Agent, unless the
// guard holds the lock. It reports whether the guard holds it.
func (g *guard) acquire() bool {
	if g.lock != nil {
		return true
	}
	path, err := persistentcache.GetFileForKey(guardLockKey)
	if err != nil {
		g.fail(err)
		return false
	}
	lock := flock.New(path)
	locked, err := lock.TryLock()
	if err == nil && !locked {
		err = fmt.Errorf("another Agent holds %s", path)
	}
	if err != nil {
		g.fail(err)
		return false
	}
	g.lock = lock
	g.read()
	return true
}

// read reads the state of the last Agent. Another version of the Agent may
// outlive the scans that the last one ended during.
func (g *guard) read() {
	g.state = guardState{Version: version.AgentVersion, Crashes: make(map[string]guardCrash)}
	data, err := persistentcache.Read(guardKey)
	if err != nil {
		g.fail(err)
	}
	if data == "" {
		return
	}
	var last guardState
	if err := json.Unmarshal([]byte(data), &last); err != nil {
		g.fail(err)
		return
	}
	if last.Version != g.state.Version {
		return
	}
	maps.Copy(g.state.Crashes, last.Crashes)
	maps.DeleteFunc(g.state.Crashes, func(_ string, c guardCrash) bool { return c.expired() })
	if scan := last.Current; scan != nil {
		log.Warnf("The last Agent ended during its SBOM scan of %s", scan.Target)
		// The limit that the scan ran under may have ended since.
		g.state.Crashes[scan.Target] = guardCrash{Count: last.Crashes[scan.Target].Count + 1, Last: scan.Start}
		g.write()
	}
}

// clear removes the scan in progress from the state, and from the file unless
// the file is gone, which lifts the limits.
func (g *guard) clear() {
	g.state.Current = nil
	if g.dirty && persistentcache.Exists(guardKey) {
		g.write()
	}
}

func (g *guard) write() {
	err := g.store(writeAtomic)
	if err != nil {
		g.fail(err)
		// The file may hold a scan that returned. A write in place can succeed
		// where the disk is full, or the directory is read-only.
		g.state.Current = nil
		err = g.store(persistentcache.Write)
	}
	g.dirty = err != nil || g.state.Current != nil
}

func (g *guard) store(write func(key, value string) error) error {
	data, err := json.Marshal(g.state)
	if err != nil {
		return err
	}
	return write(guardKey, string(data))
}

func (g *guard) fail(err error) {
	g.warn.Do(func() {
		log.Warnf("The SBOM scanner cannot use its record of scans, so a scan that ended the Agent can run again: %v", err)
	})
}
