// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && bpf

package main

import (
	"errors"
	"fmt"
	"log"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cilium/ebpf/ringbuf"

	"github.com/DataDog/datadog-agent/pkg/dyninst/compiler"
	"github.com/DataDog/datadog-agent/pkg/dyninst/loader"
	"github.com/DataDog/datadog-agent/pkg/dyninst/process"
	"github.com/DataDog/datadog-agent/pkg/dyninst/uprobe"
	"github.com/DataDog/datadog-agent/pkg/dyninst/userspacepoc/internal/driver"
	"github.com/DataDog/datadog-agent/pkg/dyninst/userspacepoc/internal/proto"
	ddebpf "github.com/DataDog/datadog-agent/pkg/ebpf"
	"github.com/DataDog/datadog-agent/pkg/util/kernel"
)

// runEBPF runs the program the way system-probe does: dyninst's loader
// loads it into the kernel and it runs from uprobes at the attach points.
// Its ring buffer has the size of the runtime's, so that the two modes drop
// events alike. It returns whether the run checked out.
func runEBPF(
	smp compiler.Program, pid int, bpfDir string, duration time.Duration, k *driver.Sink,
) bool {
	t0 := time.Now()
	cfg := ddebpf.NewConfig()
	if bpfDir != "" {
		cfg.BPFDir = bpfDir
	}
	ld, err := loader.NewLoader(
		loader.WithEbpfConfig(cfg), loader.WithRingBufSize(proto.OutRingCap),
	)
	if err != nil {
		log.Fatal(err)
	}
	defer ld.Close()
	prog, err := ld.Load(smp)
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("loaded the program into the kernel in %v", time.Since(t0))
	defer prog.Close()
	exe, err := process.ResolveExecutable(kernel.ProcFSRoot(), int32(pid))
	if err != nil {
		log.Fatal(err)
	}
	att, err := uprobe.Attach(prog, exe, process.ID{PID: int32(pid)})
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("attached %d uprobes (multi-attach %v); load and attach took %v",
		len(prog.Attachpoints), prog.UseMultiAttach, time.Since(t0))

	// Drop notifications say that an event did not fit in the ring. The
	// sink is not safe for concurrent use, hence mu.
	var dropNotes atomic.Uint64
	var mu sync.Mutex
	go func() {
		dr := ld.DropNotifyReader()
		var rec ringbuf.Record
		for dr.ReadInto(&rec) == nil {
			dropNotes.Add(1)
			mu.Lock()
			k.HandleDrop(rec.RawSample)
			mu.Unlock()
		}
	}()
	rd := ld.OutputReader()
	read := func(until time.Time) {
		rd.SetDeadline(until)
		var rec ringbuf.Record
		for {
			if err := rd.ReadInto(&rec); err != nil {
				if errors.Is(err, os.ErrDeadlineExceeded) {
					return
				}
				log.Fatal(err)
			}
			mu.Lock()
			k.Handle(rec.RawSample)
			mu.Unlock()
		}
	}
	read(time.Now().Add(duration))
	if err := att.Detach(nil); err != nil {
		log.Fatal(err)
	}
	read(time.Now().Add(50 * time.Millisecond))
	mu.Lock()
	defer mu.Unlock()
	k.Flush()

	var hits, throttled uint64
	var cpu time.Duration
	for _, st := range prog.RuntimeStats() {
		hits += st.HitCnt
		throttled += st.ThrottledCnt
		cpu += st.CPU
	}
	var perHit time.Duration
	if hits > 0 {
		perHit = cpu / time.Duration(hits)
	}
	fmt.Printf("ebpf: hits %d, throttled %d, events %d (%d bytes), decode "+
		"errors %d, drop notifications %d, per probe %v, missing types %d, "+
		"program cpu %v (%v per hit)\n",
		hits, throttled, k.Events, k.Bytes, k.DecodeErrs, dropNotes.Load(),
		k.PerProbe, len(k.Missing), cpu, perHit)
	fmt.Printf("ebpf: calls %d, with a return %d, unwound by a panic %d\n",
		k.Calls, k.Returns, k.PanicUnwound)
	if k.DecodeErrs > 0 || k.Events == 0 {
		return false
	}
	fmt.Println("dnagent OK")
	return true
}
