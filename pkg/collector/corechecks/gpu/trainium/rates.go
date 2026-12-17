// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && nvml

package trainium

import "time"

// counterSnapshot holds per-core counters at a check run.
type counterSnapshot struct {
	at     time.Time
	values []uint64
}

// counterRate returns the rate per second of the sum of per-core counters between two
// snapshots. Each core's delta is computed modulo 2^64, so a counter that wraps around
// still gives its increase. A delta above maxPerSecond per core means the counter was
// reset (driver reload, process restart, a write to the sysfs file): there is no rate
// for that interval. Snapshots with different core counts, or a non-positive interval,
// give no rate either.
func counterRate(prev, cur counterSnapshot, maxPerSecond float64) (float64, bool) {
	seconds := cur.at.Sub(prev.at).Seconds()
	if seconds <= 0 || len(prev.values) == 0 || len(prev.values) != len(cur.values) {
		return 0, false
	}
	total := 0.0
	for i, value := range cur.values {
		delta := float64(value - prev.values[i]) // modulo 2^64: a wrapped counter still counts up
		if delta/seconds > maxPerSecond {
			return 0, false
		}
		total += delta
	}
	return total / seconds, true
}

const (
	// maxBusyPSPerSecond bounds the busy time a core can add per second. The runtime adds
	// an execution's busy time when it completes, so a busy core can add more than the
	// interval in one run (a long execution completing just after a run): the bound only
	// tells a reset (a modulo-2^64 delta of about 1.8e19) from a real increase. Rates are
	// clamped to 100% by the caller.
	maxBusyPSPerSecond = 1e14
)
