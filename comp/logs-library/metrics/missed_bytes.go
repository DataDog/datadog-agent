// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package metrics

import (
	"sort"
	"sync/atomic"
	"time"

	"github.com/benbjohnson/clock"
)

// MissedBytesSummary is one (source, service) tuple's ongoing incident: when it
// started, and what log rotations closed early lost since CountsSince. CountsSince
// is StartedAt until the incident outlasts lossMaxIncident, then the last time its
// totals restarted. Rotations counts every file a rotation closed early; Losses
// counts the rotations that landed within RotationMergeWindow of each other once.
type MissedBytesSummary struct {
	Source      string
	Service     string
	Bytes       int64
	Rotations   int64
	Losses      int64
	StartedAt   time.Time
	CountsSince time.Time
	LastLossAt  time.Time
}

// RotationQuietPeriod is how long a source and service must go without a rotation
// loss for its incident to end, which is what resolves the issue. A file that loses
// data at every hourly rotation records losses 60 minutes apart, give or take a few
// seconds, and an incident ends at exactly this gap, so it sits well above an hour:
// those losses stay one incident instead of clearing and coming back every hour.
const RotationQuietPeriod = 90 * time.Minute

// RotationMergeWindow groups the rotation losses of one source and service that
// land close together into one loss for severity: the files of a wildcard path
// that logrotate rotates in one run, or the replicas of one service on a node,
// each record a loss within seconds of the others. A group runs from its first
// loss, so losses that keep coming still count once every 5 minutes. It sits far
// below the hour between two hourly rotations, which stay separate losses.
const RotationMergeWindow = 5 * time.Minute

// missedBytesTracker keys losses on source and service only; reason and
// destination stay empty.
type missedBytesTracker struct {
	*lossTracker
}

func newMissedBytesTracker(clk clock.Clock) *missedBytesTracker {
	t := newLossTracker(clk, func(lossKey) lossKey {
		return lossKey{source: OverflowLabel, service: OverflowLabel}
	})
	t.quiet = RotationQuietPeriod
	t.mergeWindow = RotationMergeWindow
	return &missedBytesTracker{t}
}

// record counts one rotation that lost bytes. A rotation that lost nothing is not a
// loss and is not counted.
func (t *missedBytesTracker) record(source, service string, bytes int64) {
	if bytes <= 0 {
		return
	}
	t.add(lossKey{source: boundName(source), service: boundName(service)}, lossCounts{count: 1, bytes: bytes})
}

// boundName caps a source or service name at lossMaxNameLen runes.
func boundName(name string) string {
	return boundNameTo(name, lossMaxNameLen)
}

// collectAndPrune returns ongoing incidents sorted by source then service.
func (t *missedBytesTracker) collectAndPrune() []MissedBytesSummary {
	raw := t.lossTracker.collectAndPrune()
	summaries := make([]MissedBytesSummary, 0, len(raw))
	for _, s := range raw {
		summaries = append(summaries, MissedBytesSummary{
			Source:      s.key.source,
			Service:     s.key.service,
			Bytes:       s.counts.bytes,
			Rotations:   s.counts.count,
			Losses:      s.losses,
			StartedAt:   s.startedAt,
			CountsSince: s.countsSince,
			LastLossAt:  s.lastLossAt,
		})
	}
	sort.Slice(summaries, func(i, j int) bool {
		if summaries[i].Source != summaries[j].Source {
			return summaries[i].Source < summaries[j].Source
		}
		return summaries[i].Service < summaries[j].Service
	})
	return summaries
}

// Process-wide because runner.HealthCheckFunc takes no arguments. Like BytesMissed.
var missedBytes = newMissedBytesTracker(clock.New())

// Distinguishes "no loss" from "no logs agent here". One-shot commands wire the
// health platform and share the agent's issue store, so their empty tracker must
// not read as a resolution.
var logsAgentRunning atomic.Bool

// RecordMissedBytes records bytes lost when a rotation closed a file early. Never
// reached on Windows, where the tailer holds no os.File to size the loss with.
func RecordMissedBytes(source, service string, bytes int64) {
	missedBytes.record(source, service, bytes)
}

// MissedBytesSnapshot returns ongoing incidents, sorted by source then service.
func MissedBytesSnapshot() []MissedBytesSummary {
	return missedBytes.collectAndPrune()
}

// MarkLogsAgentRunning records that the logs agent started here. Call only from the
// logs agent's start path: analyze-logs starts a file launcher without one.
func MarkLogsAgentRunning() {
	logsAgentRunning.Store(true)
}

// LogsAgentRunning reports whether the logs agent started in this process.
func LogsAgentRunning() bool {
	return logsAgentRunning.Load()
}
