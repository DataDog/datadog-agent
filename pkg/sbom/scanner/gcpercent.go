// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package scanner

import (
	"runtime/debug"
	"runtime/metrics"
)

// scanGCPercent is the GC percent of the Agent while an SBOM scan runs.
//
// A scan with the languages analyzer walks a whole root and builds an SBOM of
// thousands of packages. On the root of the Agent image, it allocates about
// 120 MB in a few seconds and keeps almost none of it, so at the default GC
// percent of 100, the heap fills up to twice the live heap of the whole Agent
// before each collection: the scan adds about 70 MiB to the Go memory of the
// Agent while it runs. At 25, it adds about 30 MiB, for about half a second
// of collection CPU per scan.
const scanGCPercent = 25

// lowerGCPercent sets the GC percent to percent when garbage collection is on
// with a higher percent, and returns the function that restores it.
func lowerGCPercent(percent int) (restore func()) {
	if current := gcPercent(); current < 0 || current <= percent {
		return func() {}
	}
	previous := debug.SetGCPercent(percent)
	return func() { debug.SetGCPercent(previous) }
}

// gcPercent returns the GC percent, which is negative when garbage collection
// is off.
func gcPercent() int {
	sample := []metrics.Sample{{Name: "/gc/gogc:percent"}}
	metrics.Read(sample)
	// The metric holds the -1 of GOGC=off as an unsigned integer.
	return int(int32(sample[0].Value.Uint64()))
}
