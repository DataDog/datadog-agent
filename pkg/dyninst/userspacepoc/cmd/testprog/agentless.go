// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && bpf

package main

import (
	"bufio"
	"bytes"
	"errors"
	"flag"
	"fmt"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/DataDog/datadog-agent/pkg/dyninst/userspacepoc/internal/driver"
)

// Agentless mode: the program is its own agent. It compiles the probes from
// its own executable, loads them into the runtime it started, and decodes
// the snapshots, all in process, as a tracer would without an agent on the
// host.
var (
	agentlessProbes = flag.String("agentless", "", "run these probes "+
		"(the syntax of dnagent -funcs) without an agent: the program "+
		"compiles them, installs them and decodes the snapshots itself")
	agentlessFor = flag.Duration("agentless-duration", 5*time.Second,
		"how long to keep the -agentless probes installed")
	agentlessRate = flag.Float64("agentless-rate", 1000,
		"snapshots per second per -agentless probe")
	agentlessOut = flag.String("agentless-out", "", "file to write the "+
		"-agentless snapshots to, one JSON document per line (the payload a "+
		"tracer would upload)")
)

func agentlessRequested() bool { return *agentlessProbes != "" }

// threadCPU is the CPU time of the calling thread.
func threadCPU() time.Duration {
	var ts unix.Timespec
	_ = unix.ClockGettime(unix.CLOCK_THREAD_CPUTIME_ID, &ts)
	return time.Duration(ts.Nano())
}

// rssBytes is the process's resident set size.
func rssBytes() uint64 {
	b, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return 0
	}
	for _, l := range strings.Split(string(b), "\n") {
		if rest, ok := strings.CutPrefix(l, "VmRSS:"); ok {
			kb, _ := strconv.ParseUint(strings.TrimSuffix(strings.TrimSpace(rest), " kB"), 10, 64)
			return kb << 10
		}
	}
	return 0
}

// runAgentless runs the -agentless probes for -agentless-duration once the
// runtime has started, and returns an error unless every snapshot decoded
// and no probe run was aborted.
func runAgentless() error {
	// The session's work runs on this thread, so that its CPU clock times
	// the work (the GC and allocations of other goroutines aside).
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	const mb = 1 << 20
	var ms0, ms1 runtime.MemStats
	runtime.ReadMemStats(&ms0)
	rss0 := rssBytes()
	t0, cpu0 := time.Now(), threadCPU()

	defs, err := driver.ProbeDefs(strings.Split(*agentlessProbes, ","), *agentlessRate)
	if err != nil {
		return err
	}
	cp, err := driver.Compile(os.Getpid(), defs)
	if err != nil {
		return err
	}
	k, err := cp.Target.NewSink(cp.IR, "testprog")
	if err != nil {
		return err
	}
	compileWall, compileCPU := time.Since(t0), threadCPU()-cpu0
	runtime.ReadMemStats(&ms1)
	rss1 := rssBytes()
	fmt.Printf("agentless: compiled %d probes (%d attach points) in %v, "+
		"thread cpu %v; allocated %d MB, heap in use +%d MB, rss +%d MB\n",
		len(cp.IR.Probes), len(cp.Native.AttachPoints), compileWall.Round(time.Millisecond),
		compileCPU.Round(time.Millisecond), (ms1.TotalAlloc-ms0.TotalAlloc)/mb,
		(int64(ms1.HeapInuse)-int64(ms0.HeapInuse))/mb, (int64(rss1)-int64(rss0))/mb)

	var w *bufio.Writer
	if *agentlessOut != "" {
		f, err := os.Create(*agentlessOut)
		if err != nil {
			return err
		}
		defer f.Close()
		w = bufio.NewWriter(f)
		defer w.Flush()
	}
	shown := map[string]bool{}
	k.Out = func(id string, _, snapshot []byte) {
		if w != nil {
			w.Write(bytes.TrimRight(snapshot, "\n"))
			w.WriteByte('\n')
		}
		if !shown[id] {
			shown[id] = true
			fmt.Printf("agentless: first snapshot from %s (%d bytes)\n", id, len(snapshot))
		}
	}

	t1 := time.Now()
	c, err := driver.Open(os.Getpid(), 5*time.Second)
	if err != nil {
		return err
	}
	ses, err := driver.Attach(c, cp, driver.Options{FaultLimit: 1, Lease: 2 * time.Second})
	if err != nil {
		return err
	}
	fmt.Printf("agentless: attached %d sites in %v\n", ses.Sites(), time.Since(t1).Round(time.Microsecond))

	cpu1 := threadCPU()
	ses.OnDrop = k.HandleDrop
	deadline := time.Now().Add(*agentlessFor)
	for time.Now().Before(deadline) {
		n, err := ses.Poll(1<<16, k.Handle)
		if err != nil {
			return err
		}
		if n == 0 {
			time.Sleep(time.Millisecond)
		}
	}
	if err := ses.Detach(k.Handle); err != nil {
		return err
	}
	k.Flush()
	pollCPU := threadCPU() - cpu1
	st := ses.Stats()
	s := c.S
	var perEvent time.Duration
	if k.Events > 0 {
		perEvent = pollCPU / time.Duration(k.Events)
	}
	fmt.Printf("agentless: hits %d, events %d (%d bytes), decode errors %d, "+
		"ring drops %d, per probe %v; decoding thread cpu %v (%v per event); "+
		"aborted runs %d; faults in displaced instructions %d, int3 hits %d\n",
		st.Hits, k.Events, k.Bytes, k.DecodeErrs, s.OutRing.Dropped, k.PerProbe,
		pollCPU.Round(time.Millisecond), perEvent, s.StatAbortsFault+s.StatAbortsBudget,
		s.StatFaultRemaps, s.StatTrapHits)
	switch {
	case k.Events == 0:
		return errors.New("no snapshots")
	case k.DecodeErrs > 0:
		return errors.New("snapshots failed to decode")
	case s.StatAbortsFault+s.StatAbortsBudget > 0:
		return errors.New("probe runs were aborted")
	}
	fmt.Println("agentless OK")
	return nil
}
