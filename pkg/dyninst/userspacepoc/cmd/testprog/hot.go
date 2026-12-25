package main

import (
	"fmt"
	"math"
	"strconv"
)

// The hot workload: small functions that run all the time and in which
// every line runs on every call, so that any probe on them fires. The chaos
// agent probes them alone with -pkgs main.hot. Each computes a value that
// the chaos case checks, so that a probe that corrupts a register, the
// floating-point state or the stack shows up.

//go:noinline
func hotLeaf(x uint64) uint64 {
	x ^= x >> 33
	x *= 0xff51afd7ed558ccd
	x ^= x >> 33
	return x
}

//go:noinline
func hotMiddle(x uint64, n int) uint64 {
	s := x
	for i := 0; i < n; i++ {
		s += hotLeaf(s + uint64(i))
	}
	return s
}

//go:noinline
func hotOuter(x uint64) uint64 {
	a := hotMiddle(x, 3)
	b := hotMiddle(a, 2)
	return a ^ b
}

//go:noinline
func hotFloat(x uint64) float64 {
	f := float64(x%1000) / 7
	g := math.Sqrt(f*f + 1)
	h := math.Sin(g) * math.Cos(f)
	return f + g + h
}

//go:noinline
func hotString(x uint64) string {
	s := strconv.FormatUint(x, 36)
	t := s + "/" + strconv.Itoa(len(s))
	return t
}

// hotRecover panics and recovers on three calls in four: return probes on
// hotPanic see their frames unwound. hotPanic returns on the fourth, so that
// every line runs.
//
//go:noinline
func hotRecover(x uint64) (r uint64) {
	defer func() {
		if v, ok := recover().(uint64); ok {
			r = v + 1
		}
	}()
	r = hotPanic(x)
	return r
}

//go:noinline
func hotPanic(x uint64) uint64 {
	y := hotLeaf(x)
	if x%4 != 0 {
		panic(y)
	}
	return y
}

//go:noinline
func hotArgs(a, b, c, d, e, f, g, h, i uint64, s string, fl float64) uint64 {
	t := a + b*3 + c*5 + d*7 + e*11
	u := f*13 + g*17 + h*19 + i*23
	return t ^ u ^ uint64(len(s)) ^ math.Float64bits(fl)
}

// hotRun runs the hot functions for input i and digests their results.
func hotRun(i int) string {
	var acc uint64
	var fsum float64
	var slen int
	for j := 0; j < 400; j++ {
		x := uint64(i*1000 + j)
		acc += hotOuter(x)
		fsum += hotFloat(x)
		slen += len(hotString(x))
		acc ^= hotRecover(x)
		acc += hotArgs(x, x+1, x+2, x+3, x+4, x+5, x+6, x+7, x+8, "hot",
			float64(x)/3)
	}
	return fmt.Sprintf("%x %x %d", acc, math.Float64bits(fsum), slen)
}
