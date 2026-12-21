// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build test

package metrics

import "github.com/benbjohnson/clock"

// ResetMissedBytesForTest clears process-wide state. It mutates the tracker rather
// than replacing it, so it stays safe while tailer goroutines hold a reference.
func ResetMissedBytesForTest() {
	missedBytes.reset()
	logsAgentRunning.Store(false)
}

// ResetDroppedLogsForTest clears the dropped-logs tracker and the logs-running flag,
// in place for the same reason as ResetMissedBytesForTest.
func ResetDroppedLogsForTest() {
	droppedLogs.reset()
	logsAgentRunning.Store(false)
}

// SetMissedBytesClockForTest makes the rotation-loss tracker read clk, and returns
// a func that restores the real clock. Reset the tracker around it, as with
// SetDroppedLogsClockForTest.
func SetMissedBytesClockForTest(clk clock.Clock) (restore func()) {
	missedBytes.mu.Lock()
	defer missedBytes.mu.Unlock()
	missedBytes.clk = clk
	return func() {
		missedBytes.mu.Lock()
		defer missedBytes.mu.Unlock()
		missedBytes.clk = clock.New()
	}
}

// SetDroppedLogsClockForTest makes the dropped-logs tracker read clk, and returns
// a func that restores the real clock. Reset the tracker around it: its incidents
// are stamped with whichever clock was in place.
func SetDroppedLogsClockForTest(clk clock.Clock) (restore func()) {
	droppedLogs.mu.Lock()
	defer droppedLogs.mu.Unlock()
	droppedLogs.clk = clk
	return func() {
		droppedLogs.mu.Lock()
		defer droppedLogs.mu.Unlock()
		droppedLogs.clk = clock.New()
	}
}
