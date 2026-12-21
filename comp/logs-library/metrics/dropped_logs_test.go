// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package metrics

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/benbjohnson/clock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	primaryIntake = DropTarget{Kind: EndpointMain, Host: "agent-http-intake.logs.datadoghq.com"}
	euCopy        = DropTarget{Kind: EndpointAdditional, Index: 0, Host: "intake.eu"}
)

func newTestDroppedLogsTracker() (*lossTracker, *clock.Mock) {
	clk := clock.NewMock()
	clk.Set(missedBytesBase)
	return newDroppedLogsTracker(clk), clk
}

func TestDroppedLogsRecordAndSnapshot(t *testing.T) {
	tr, clk := newTestDroppedLogsTracker()
	start := clk.Now()

	recordDroppedLogs(tr, DropReasonAuth, primaryIntake, map[DropOrigin]DropCount{
		{Source: "nginx", Service: "web"}:   {Logs: 3, Bytes: 300},
		{Source: "redis", Service: "cache"}: {Logs: 1, Bytes: 50},
	})
	clk.Add(20 * time.Minute)
	recordDroppedLogs(tr, DropReasonAuth, primaryIntake, map[DropOrigin]DropCount{
		{Source: "nginx", Service: "web"}: {Logs: 2, Bytes: 200},
	})

	got := droppedLogsSnapshot(tr)
	require.Len(t, got, 2)

	// Largest first, and summed over the incident.
	assert.Equal(t, "nginx", got[0].Source)
	assert.Equal(t, "web", got[0].Service)
	assert.Equal(t, DropReasonAuth, got[0].Reason)
	assert.Equal(t, primaryIntake, got[0].Target)
	assert.Equal(t, int64(5), got[0].Logs)
	assert.Equal(t, int64(500), got[0].Bytes)
	assert.Equal(t, start, got[0].StartedAt)
	assert.Equal(t, clk.Now(), got[0].LastDropAt)

	assert.Equal(t, "redis", got[1].Source)
	assert.Equal(t, int64(1), got[1].Logs)
}

// The same origin dropped for two reasons or at two destinations needs two
// remediation branches, so it must stay two keys.
func TestDroppedLogsKeepsReasonAndDestinationApart(t *testing.T) {
	tr, _ := newTestDroppedLogsTracker()
	origin := map[DropOrigin]DropCount{{Source: "nginx", Service: "web"}: {Logs: 1, Bytes: 10}}

	recordDroppedLogs(tr, DropReasonAuth, primaryIntake, origin)
	recordDroppedLogs(tr, DropReasonTooLarge, primaryIntake, origin)
	recordDroppedLogs(tr, DropReasonAuth, euCopy, origin)

	assert.Len(t, droppedLogsSnapshot(tr), 3)
}

// The key holds the endpoint's identity, not its host: the main endpoint and an
// additional one can share a host (a second org on the same site), and so can two
// additional ones.
func TestDroppedLogsKeysOnEndpointNotHost(t *testing.T) {
	tr, _ := newTestDroppedLogsTracker()
	origin := map[DropOrigin]DropCount{{Source: "nginx", Service: "web"}: {Logs: 1, Bytes: 10}}
	host := primaryIntake.Host

	recordDroppedLogs(tr, DropReasonAuth, primaryIntake, origin)
	recordDroppedLogs(tr, DropReasonAuth, DropTarget{Kind: EndpointAdditional, Index: 0, Host: host}, origin)
	recordDroppedLogs(tr, DropReasonAuth, DropTarget{Kind: EndpointAdditional, Index: 1, Host: host}, origin)

	got := droppedLogsSnapshot(tr)
	require.Len(t, got, 3)
	assert.True(t, got[0].Target.Main())
	assert.Equal(t, DropTarget{Kind: EndpointAdditional, Index: 1, Host: host}, got[2].Target, "the display host comes back with the identity")
}

// A good send ends that endpoint's refusals at once, and nothing else: not its
// other reasons, not another endpoint's refusals, not logs dropped before sending.
func TestDroppedLogsEndRefusals(t *testing.T) {
	tr, _ := newTestDroppedLogsTracker()
	origin := map[DropOrigin]DropCount{{Source: "nginx", Service: "web"}: {Logs: 1, Bytes: 10}}
	for _, r := range []DropReason{DropReasonAuth, DropReasonTooLarge, DropReasonMalformed, DropReasonBufferFull} {
		recordDroppedLogs(tr, r, primaryIntake, origin)
	}
	recordDroppedLogs(tr, DropReasonAuth, euCopy, origin)
	recordDroppedLogs(tr, DropReasonTooLarge, DropTarget{Kind: EndpointBeforeSending}, origin)

	endRefusals(tr, primaryIntake)

	type left struct {
		reason DropReason
		kind   EndpointKind
	}
	var got []left
	for _, s := range droppedLogsSnapshot(tr) {
		got = append(got, left{s.Reason, s.Target.Kind})
	}
	assert.ElementsMatch(t, []left{
		{DropReasonBufferFull, EndpointMain},
		{DropReasonAuth, EndpointAdditional},
		{DropReasonTooLarge, EndpointBeforeSending},
	}, got)
}

func TestDroppedLogsSnapshotLargestFirst(t *testing.T) {
	tr, _ := newTestDroppedLogsTracker()
	recordDroppedLogs(tr, DropReasonAuth, primaryIntake, map[DropOrigin]DropCount{
		{Source: "a", Service: "svc"}: {Logs: 1},
		{Source: "z", Service: "svc"}: {Logs: 9},
		{Source: "m", Service: "svc"}: {Logs: 9},
	})

	got := droppedLogsSnapshot(tr)
	require.Len(t, got, 3)
	assert.Equal(t, []string{"m", "z", "a"}, []string{got[0].Source, got[1].Source, got[2].Source}, "ties break on source")
}

func TestDroppedLogsAgesOut(t *testing.T) {
	tr, clk := newTestDroppedLogsTracker()
	recordDroppedLogs(tr, DropReasonSendFailed, primaryIntake, map[DropOrigin]DropCount{
		{Source: "nginx", Service: "web"}: {Logs: 1, Bytes: 10},
	})
	clk.Add(lossQuietPeriod - time.Minute)
	require.Len(t, droppedLogsSnapshot(tr), 1, "still inside the quiet period")

	clk.Add(time.Minute)
	assert.Empty(t, droppedLogsSnapshot(tr), "30 minutes without a drop ends the incident")
	assert.Empty(t, tr.entries, "a quiet key must be dropped from the map, not retained")
}

// A drop after the quiet period starts a new incident even if nothing read the
// tracker in between: the old incident's totals must not carry over.
func TestDroppedLogsNewIncidentAfterQuiet(t *testing.T) {
	tr, clk := newTestDroppedLogsTracker()
	origin := func(n int64) map[DropOrigin]DropCount {
		return map[DropOrigin]DropCount{{Source: "nginx", Service: "web"}: {Logs: n, Bytes: n}}
	}

	recordDroppedLogs(tr, DropReasonAuth, primaryIntake, origin(5))
	clk.Add(lossQuietPeriod + time.Minute)
	restart := clk.Now()
	recordDroppedLogs(tr, DropReasonAuth, primaryIntake, origin(2))

	got := droppedLogsSnapshot(tr)
	require.Len(t, got, 1)
	assert.Equal(t, int64(2), got[0].Logs)
	assert.Equal(t, restart, got[0].StartedAt)
}

// Drops that never stop restart their totals every lossMaxIncident, so the totals
// stay on a one-day scale, but the incident keeps its start time.
func TestDroppedLogsIncidentRollsOver(t *testing.T) {
	tr, clk := newTestDroppedLogsTracker()
	origin := map[DropOrigin]DropCount{{Source: "nginx", Service: "web"}: {Logs: 1, Bytes: 1}}
	start := clk.Now()

	// One drop every 20 minutes for 30 hours: never quiet.
	for i := 0; i < 90; i++ {
		recordDroppedLogs(tr, DropReasonAuth, primaryIntake, origin)
		clk.Add(20 * time.Minute)
	}

	got := droppedLogsSnapshot(tr)
	require.Len(t, got, 1)
	assert.LessOrEqual(t, got[0].Logs, int64(lossMaxIncident/(20*time.Minute)), "at most one day of drops")
	assert.Equal(t, start, got[0].StartedAt, "the incident goes on across the rollover")
}

// A proxy that answers 400 to every upload for a day: one minute after the
// rollover, the incident must still span the whole day, or the dropped-logs
// issue would read Warning again until 5 more minutes of refusals.
func TestDroppedLogsRolloverKeepsSpan(t *testing.T) {
	tr, clk := newTestDroppedLogsTracker()
	origin := map[DropOrigin]DropCount{{Source: "nginx", Service: "web"}: {Logs: 1, Bytes: 1}}
	start := clk.Now()

	for clk.Now().Sub(start) <= lossMaxIncident+time.Minute {
		recordDroppedLogs(tr, DropReasonMalformed, primaryIntake, origin)
		clk.Add(time.Minute)
	}

	got := droppedLogsSnapshot(tr)
	require.Len(t, got, 1)
	assert.Equal(t, start, got[0].StartedAt)
	assert.Equal(t, start.Add(lossMaxIncident), got[0].CountsSince, "the totals restarted at the rollover")
	assert.Equal(t, lossMaxIncident+time.Minute, got[0].LastDropAt.Sub(got[0].StartedAt))
	assert.Equal(t, int64(2), got[0].Logs, "totals restarted at the rollover: the drops at 24h and 24h+1m")
}

func TestDroppedLogsIgnoresEmptyInput(t *testing.T) {
	tr, _ := newTestDroppedLogsTracker()
	recordDroppedLogs(tr, DropReasonSendFailed, primaryIntake, nil)
	recordDroppedLogs(tr, DropReasonSendFailed, primaryIntake, map[DropOrigin]DropCount{
		{Source: "nginx", Service: "web"}: {},
	})
	assert.Empty(t, tr.entries, "nothing dropped must not allocate an entry")
}

// Past the cap, source and service fold but reason and destination survive, so the
// remediation for the overflow is still right.
func TestDroppedLogsOverflowKeepsReasonAndDestination(t *testing.T) {
	tr, _ := newTestDroppedLogsTracker()
	extra := euCopy

	for i := 0; i < lossMaxKeys; i++ {
		recordDroppedLogs(tr, DropReasonAuth, primaryIntake, map[DropOrigin]DropCount{
			{Source: fmt.Sprintf("source-%03d", i), Service: "svc"}: {Logs: 1, Bytes: 1},
		})
	}
	recordDroppedLogs(tr, DropReasonAuth, primaryIntake, map[DropOrigin]DropCount{
		{Source: "late-1", Service: "svc"}: {Logs: 2, Bytes: 20},
		{Source: "late-2", Service: "svc"}: {Logs: 3, Bytes: 30},
	})
	recordDroppedLogs(tr, DropReasonBufferFull, extra, map[DropOrigin]DropCount{
		{Source: "late-3", Service: "svc"}: {Logs: 4, Bytes: 40},
	})

	require.Len(t, tr.entries, lossMaxKeys+2, "one overflow key per (reason, destination)")

	var auth, buffer *DroppedLogsSummary
	for _, s := range droppedLogsSnapshot(tr) {
		if s.Source != OverflowLabel {
			continue
		}
		switch s.Reason {
		case DropReasonAuth:
			auth = &s
		case DropReasonBufferFull:
			buffer = &s
		}
	}
	require.NotNil(t, auth)
	require.NotNil(t, buffer)
	assert.Equal(t, int64(5), auth.Logs)
	assert.Equal(t, primaryIntake, auth.Target)
	assert.Equal(t, int64(4), buffer.Logs)
	assert.False(t, buffer.Target.Main())
}

// Sustained churn with no reader: what runs when health_platform.enabled is false.
func TestDroppedLogsBoundedWithoutCollect(t *testing.T) {
	tr, clk := newTestDroppedLogsTracker()
	reasons := []DropReason{DropReasonAuth, DropReasonTooLarge, DropReasonSendFailed}

	// 50 new keys every 10 minutes for three days.
	for tick := 0; tick < 3*24*6; tick++ {
		for i := 0; i < 50; i++ {
			recordDroppedLogs(tr, reasons[i%len(reasons)], primaryIntake, map[DropOrigin]DropCount{
				{Source: fmt.Sprintf("churn-%d-%d", tick, i), Service: "svc"}: {Logs: 1, Bytes: 1},
			})
		}
		clk.Add(10 * time.Minute)

		require.LessOrEqual(t, len(tr.entries), lossMaxKeys+len(reasons), "tick %d", tick)
	}
}

// At the cap, keys that went quiet make room before a new key folds into the
// overflow, so a tracker nobody reads still names the sources losing logs now.
func TestDroppedLogsEvictsQuietKeysAtCap(t *testing.T) {
	tr, clk := newTestDroppedLogsTracker()
	for i := 0; i < lossMaxKeys; i++ {
		recordDroppedLogs(tr, DropReasonAuth, primaryIntake, map[DropOrigin]DropCount{
			{Source: fmt.Sprintf("old-%03d", i), Service: "svc"}: {Logs: 1, Bytes: 1},
		})
	}
	clk.Add(lossQuietPeriod)

	recordDroppedLogs(tr, DropReasonAuth, primaryIntake, map[DropOrigin]DropCount{
		{Source: "new", Service: "svc"}: {Logs: 1, Bytes: 1},
	})

	got := droppedLogsSnapshot(tr)
	require.Len(t, got, 1)
	assert.Equal(t, "new", got[0].Source, "not folded into %q", OverflowLabel)
}

// A payload with many new sources at the cap must scan for quiet keys once, not once
// per new key: the scan runs under the tracker's mutex, which every dropping
// destination shares. The cap itself stays 200 keys plus one overflow key.
func TestDroppedLogsEvictsOncePerBatch(t *testing.T) {
	tr, _ := newTestDroppedLogsTracker()
	for i := 0; i < lossMaxKeys; i++ {
		recordDroppedLogs(tr, DropReasonAuth, primaryIntake, map[DropOrigin]DropCount{
			{Source: fmt.Sprintf("old-%03d", i), Service: "svc"}: {Logs: 1, Bytes: 1},
		})
	}
	require.Zero(t, tr.evictScans, "below the cap nothing scans")

	batch := make(map[DropOrigin]DropCount)
	for i := 0; i < 1000; i++ {
		batch[DropOrigin{Source: fmt.Sprintf("new-%04d", i), Service: "svc"}] = DropCount{Logs: 1, Bytes: 1}
	}
	recordDroppedLogs(tr, DropReasonAuth, primaryIntake, batch)

	assert.Equal(t, 1, tr.evictScans, "one scan for the whole batch")
	assert.Len(t, tr.entries, lossMaxKeys+1, "the cap still holds: 200 keys plus the overflow key")
}

// The one scan still happens when the batch itself fills the tracker: a key that went
// quiet is freed for a later key of the same batch, as it was when each new key scanned.
func TestDroppedLogsEvictsQuietKeysFilledMidBatch(t *testing.T) {
	tr, clk := newTestDroppedLogsTracker()
	for i := 0; i < lossMaxKeys-1; i++ {
		recordDroppedLogs(tr, DropReasonAuth, primaryIntake, map[DropOrigin]DropCount{
			{Source: fmt.Sprintf("old-%03d", i), Service: "svc"}: {Logs: 1, Bytes: 1},
		})
	}
	clk.Add(lossQuietPeriod)

	recordDroppedLogs(tr, DropReasonAuth, primaryIntake, map[DropOrigin]DropCount{
		{Source: "new-1", Service: "svc"}: {Logs: 1, Bytes: 1},
		{Source: "new-2", Service: "svc"}: {Logs: 1, Bytes: 1},
		{Source: "new-3", Service: "svc"}: {Logs: 1, Bytes: 1},
	})

	for _, s := range droppedLogsSnapshot(tr) {
		assert.NotEqual(t, OverflowLabel, s.Source)
	}
	assert.Len(t, tr.entries, 3)
}

func TestDroppedLogsBoundsNames(t *testing.T) {
	tr, _ := newTestDroppedLogsTracker()
	long := strings.Repeat("é", 4096)

	recordDroppedLogs(tr, DropReasonSendFailed, DropTarget{Kind: EndpointMain, Host: strings.Repeat("h", 4096)},
		map[DropOrigin]DropCount{
			{Source: long, Service: long + "a"}: {Logs: 1, Bytes: 1},
			{Source: long, Service: long + "b"}: {Logs: 2, Bytes: 2},
		})

	// Both services share the bounded prefix, so they fold and add up.
	got := droppedLogsSnapshot(tr)
	require.Len(t, got, 1)
	assert.Equal(t, int64(3), got[0].Logs)
	assert.Equal(t, lossMaxNameLen, utf8.RuneCountInString(got[0].Source))
	assert.True(t, strings.HasSuffix(got[0].Source, lossCutMark), "a cut name says so")
	assert.True(t, utf8.ValidString(got[0].Service))
	assert.Len(t, got[0].Target.Host, DroppedLogsMaxHostLen)
	assert.True(t, strings.HasSuffix(got[0].Target.Host, lossCutMark))
}

// Exists for -race.
func TestDroppedLogsConcurrentRecord(t *testing.T) {
	tr, _ := newTestDroppedLogsTracker()

	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
				droppedLogsSnapshot(tr)
			}
		}
	}()

	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 500; i++ {
				recordDroppedLogs(tr, DropReasonSendFailed, primaryIntake, map[DropOrigin]DropCount{
					{Source: fmt.Sprintf("source-%d", (g+i)%4), Service: "svc"}: {Logs: 1, Bytes: 3},
				})
			}
		}(g)
	}
	wg.Wait()
	close(stop)
	<-done

	require.Len(t, droppedLogsSnapshot(tr), 4)
}

// The 403-storm path: every payload of a fully rejected pipeline lands here.
func BenchmarkRecordDroppedLogs(b *testing.B) {
	tr, _ := newTestDroppedLogsTracker()
	drops := make(map[DropOrigin]DropCount, 8)
	for i := 0; i < 8; i++ {
		drops[DropOrigin{Source: fmt.Sprintf("source-%d", i), Service: "svc"}] = DropCount{Logs: 125, Bytes: 125 * 512}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		recordDroppedLogs(tr, DropReasonAuth, primaryIntake, drops)
	}
}

// The OPW flag survives the tracker, so the issue can tell a Worker refusal from
// a Datadog intake one, and a 2xx ends the refusals of the endpoint that sent it.
func TestDroppedLogsKeepsOPWFlag(t *testing.T) {
	tr, _ := newTestDroppedLogsTracker()
	opw := DropTarget{Kind: EndpointMain, Host: "opw.internal", OPW: true}
	recordDroppedLogs(tr, DropReasonAuth, opw, map[DropOrigin]DropCount{{Source: "nginx", Service: "web"}: {Logs: 1, Bytes: 1}})

	got := droppedLogsSnapshot(tr)
	require.Len(t, got, 1)
	assert.Equal(t, opw, got[0].Target)

	endRefusals(tr, opw)
	assert.Empty(t, droppedLogsSnapshot(tr))
}

// Before any rollover, the counts cover the whole incident.
func TestDroppedLogsCountsSinceStart(t *testing.T) {
	tr, _ := newTestDroppedLogsTracker()
	recordDroppedLogs(tr, DropReasonAuth, primaryIntake, map[DropOrigin]DropCount{{Source: "nginx", Service: "web"}: {Logs: 1, Bytes: 1}})
	got := droppedLogsSnapshot(tr)
	require.Len(t, got, 1)
	assert.Equal(t, got[0].StartedAt, got[0].CountsSince)
}
