// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package main

import (
	"math/rand/v2"
	"runtime"
	"runtime/debug"
	"sync"
	"time"
	_ "unsafe" // for go:linkname
)

// The runtime's stop-the-world, called directly so that the world stays
// stopped for as long as the program chooses. The runtime does not export
// these: the program is built with -ldflags=-checklinkname=0 (run-chaos.sh).
// stwReason and worldStop mirror the runtime's types of Go 1.27.

type stwReason uint8

type worldStop struct {
	reason           stwReason
	startedStopping  int64
	finishedStopping int64
	stoppingCPUTime  int64
}

//go:linkname stopTheWorld runtime.stopTheWorld
func stopTheWorld(reason stwReason) worldStop

//go:linkname startTheWorld runtime.startTheWorld
func startTheWorld(w worldStop)

//go:linkname stopTheWorldGC runtime.stopTheWorldGC
func stopTheWorldGC(reason stwReason) worldStop

//go:linkname startTheWorldGC runtime.startTheWorldGC
func startTheWorldGC(w worldStop)

// stwStorm keeps Go's world stopping until stop closes: one goroutine stops
// it and holds it stopped for up to holdMax, half the time excluding the
// collector as well, while others force collections, read the memory
// statistics and resize the scheduler back to back, each of which stops the
// world too. Probes then run, and the runtime stops threads to patch, right
// before, during and right after Go's stops.
func stwStorm(stop <-chan struct{}, wg *sync.WaitGroup, holdMax time.Duration, stops *int64) {
	stopped := func() bool {
		select {
		case <-stop:
			return true
		default:
			return false
		}
	}
	var mu sync.Mutex
	count := func() {
		mu.Lock()
		*stops++
		mu.Unlock()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for n := 0; !stopped(); n++ {
			hold := time.Duration(rand.Int64N(int64(holdMax) + 1))
			gc := n%2 == 0
			var w worldStop
			if gc {
				w = stopTheWorldGC(0 /* reason: unknown */)
			} else {
				w = stopTheWorld(0 /* reason: unknown */)
			}
			// Spin: the world is stopped, so this goroutine must not block.
			for start := time.Now(); time.Since(start) < hold; {
			}
			if gc {
				startTheWorldGC(w)
			} else {
				startTheWorld(w)
			}
			count()
			// Let the program run between the stops.
			time.Sleep(time.Duration(rand.Int64N(int64(holdMax) + 1)))
		}
	}()
	wg.Add(1)
	go func() {
		defer wg.Done()
		for !stopped() {
			runtime.GC()
			count()
		}
	}()
	wg.Add(1)
	go func() {
		defer wg.Done()
		var ms runtime.MemStats
		for !stopped() {
			runtime.ReadMemStats(&ms)
			count()
		}
	}()
	wg.Add(1)
	go func() {
		defer wg.Done()
		max := runtime.GOMAXPROCS(0)
		defer runtime.GOMAXPROCS(max)
		old := debug.SetGCPercent(1)
		defer debug.SetGCPercent(old)
		for n := 1; !stopped(); n++ {
			runtime.GOMAXPROCS(1 + n%max)
			count()
			time.Sleep(100 * time.Microsecond)
		}
	}()
}
