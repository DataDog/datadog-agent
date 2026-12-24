// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package main

import "fmt"

// unwoundPanic is what unwound panics with.
type unwoundPanic struct{ seq int }

// unwound is a probe target that a recovered panic unwinds on every other
// call: its return never runs then, and dyninst's runtime.recovery probe
// ends the call instead.
//
//go:noinline
func unwound(w, seq int) int {
	if seq%64 == 0 {
		panic(unwoundPanic{seq})
	}
	return mix(w, seq)
}

// checkUnwound calls unwound and recovers its panic.
func checkUnwound(w, seq int) {
	defer func() {
		if e := recover(); e != nil {
			if p, ok := e.(unwoundPanic); !ok || p.seq != seq {
				panic(fmt.Sprintf("unwound(%d, %d): recovered %v", w, seq, e))
			}
		}
	}()
	if got, want := unwound(w, seq), mix(w, seq); got != want {
		panic(fmt.Sprintf("unwound(%d, %d): got %d want %d", w, seq, got, want))
	}
	if seq%64 == 0 {
		panic(fmt.Sprintf("unwound(%d, %d) did not panic", w, seq))
	}
}
