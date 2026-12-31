// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Command benchprog is the target for measuring the cost of a probe hit:
// goroutines call probed in a loop and the program prints how many calls
// it makes per second. The difference in time per call with and without a
// probe on probed is the cost of a hit.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"sync/atomic"
	"time"

	"github.com/DataDog/datadog-agent/pkg/dyninst/userspacepoc/goload"
	"github.com/DataDog/datadog-agent/pkg/dyninst/userspacepoc/handoff"
)

// probed is the probe target, with the signature of testprog's.
//
//go:noinline
func probed(worker, seq int, s string, f float64) int {
	return mix(worker, seq) + len(s) + int(f*2)
}

//go:noinline
func mix(a, b int) int { return a ^ b }

// work burns about n loop iterations, to space out the calls to probed.
//
//go:noinline
func work(n int) int {
	x := 0
	for i := 0; i < n; i++ {
		x += i ^ x
	}
	return x
}

type counter struct {
	n atomic.Int64
	_ [56]byte
}

func main() {
	goroutines := flag.Int("g", 1, "goroutines calling probed")
	duration := flag.Duration("duration", 12*time.Second, "run time")
	interval := flag.Duration("interval", 500*time.Millisecond, "report interval")
	spin := flag.Int("work", 0, "loop iterations between calls")
	load := flag.String("load", "", "libdynpoc.so to start with the Go "+
		"loader before the calls begin")
	agentSocket := flag.String("agent-socket", "", "with -load: the agent's "+
		"socket to hand the runtime to")
	flag.Parse()
	if *load != "" {
		image, err := os.ReadFile(*load)
		var rt *goload.Runtime
		if err == nil {
			rt, err = goload.Start(image)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		if *agentSocket != "" {
			h := handoff.Hello{RuntimeID: fmt.Sprintf("benchprog-%d", os.Getpid())}
			go func() {
				_ = handoff.Offer(context.Background(), *agentSocket, h, rt,
					nil /* connected */, nil /* logf */)
			}()
		}
	}
	fmt.Printf("pid %d goroutines %d\n", os.Getpid(), *goroutines)

	counts := make([]counter, *goroutines)
	var stop atomic.Bool
	var acc atomic.Int64
	for w := range counts {
		go func(w int) {
			c := &counts[w]
			x := 0
			for seq := 1; ; seq++ {
				x += probed(w, seq, "tight", float64(seq&1023)+0.5)
				if *spin > 0 {
					x += work(*spin)
				}
				if seq&255 == 0 {
					c.n.Store(int64(seq))
					if stop.Load() {
						acc.Add(int64(x))
						return
					}
				}
			}
		}(w)
	}
	total := func() int64 {
		var t int64
		for i := range counts {
			t += counts[i].n.Load()
		}
		return t
	}
	start := time.Now()
	prev, prevT := total(), start
	for time.Since(start) < *duration {
		time.Sleep(*interval)
		n, t := total(), time.Now()
		fmt.Printf("rate %.2f %.0f\n", t.Sub(start).Seconds(),
			float64(n-prev)/t.Sub(prevT).Seconds())
		prev, prevT = n, t
	}
	stop.Store(true)
	fmt.Println("target OK")
}
