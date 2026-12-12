// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && nvml && test

package trainium

import (
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestCounterRate(t *testing.T) {
	t0 := time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)
	t1 := t0.Add(10 * time.Second)
	snap := func(at time.Time, values ...uint64) counterSnapshot { return counterSnapshot{at: at, values: values} }

	rate, ok := counterRate(snap(t0, 100, 0), snap(t1, 100+9.1e12, 5e12), maxBusyPSPerSecond)
	assert.True(t, ok)
	assert.InDelta(t, 1.41e12, rate, 1, "the sum of the cores' increases per second")

	// An execution of several seconds completing just after a run adds more than the
	// interval: a valid increase, not a reset.
	rate, ok = counterRate(snap(t0, 0), snap(t1, 13e12), maxBusyPSPerSecond)
	assert.True(t, ok)
	assert.InDelta(t, 1.3e12, rate, 1)

	// A counter that wraps around 2^64 still counts up.
	rate, ok = counterRate(snap(t0, math.MaxUint64-5e11), snap(t1, 5e11), maxBusyPSPerSecond)
	assert.True(t, ok)
	assert.InDelta(t, 1e11, rate, 1)

	// A counter that goes back (reset) gives no rate, not a huge or negative one.
	_, ok = counterRate(snap(t0, 9e15), snap(t1, 1e12), maxBusyPSPerSecond)
	assert.False(t, ok)

	_, ok = counterRate(snap(t0, 1, 2), snap(t1, 1), maxBusyPSPerSecond)
	assert.False(t, ok, "different core counts")
	_, ok = counterRate(snap(t1, 1), snap(t1, 2), maxBusyPSPerSecond)
	assert.False(t, ok, "no time elapsed")
	_, ok = counterRate(counterSnapshot{}, snap(t1, 2), maxBusyPSPerSecond)
	assert.False(t, ok, "no previous snapshot")
}
