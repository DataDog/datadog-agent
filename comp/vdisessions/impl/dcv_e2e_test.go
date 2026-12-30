// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package vdisessionsimpl

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	sysprobeclient "github.com/DataDog/datadog-agent/pkg/system-probe/api/client"
	"github.com/DataDog/datadog-agent/pkg/vdi/lifecycleevents"
	"github.com/DataDog/datadog-agent/pkg/vdi/workspaces"
)

const fixtureDCVSession = "00000000-0000-4000-8000-000000000001"

func fixtureDCVConnection(id int, connect bool) string {
	reason := "fixture-reason"
	if connect {
		reason = ""
	}
	return fixtureDCVConnectionLine(25352, fixtureDCVSession, "raw-prefix-fixture", id, reason)
}

func fixtureDCVConnectionLine(build int, session, prefix string, id int, reason string) string {
	action := "connected to session with ID " + session
	if reason != "" {
		action = "disconnected from session with ID " + session + " with reason " + reason
	}
	return fmt.Sprintf("2026-01-15 08:00:01,125000 [  1000:2000  ] %d INFO  session-manager - Client %d (user: RAW-USER-FIXTURE) %s [connection: '%s-00000000-0000-4000-8000-%012x']\n", build, id, action, prefix, id)
}

func fixtureDCVBinding(id uint32, at time.Time) string {
	stamp := at.In(time.Local).Format("2006-01-02 15:04:05,000000")
	return fmt.Sprintf("%s [  1000:2000  ] 25352 INFO  agentlauncher - Agent of session '%s' launched (mode: 'user', user: 'RAW-USER-FIXTURE', windows-session-id: %d, pid: 3001)\n", stamp, fixtureDCVSession, id)
}

type fixtureDCVInput struct {
	file     string
	log      string
	err      error
	requests int
}

func (l *fixtureDCVInput) ReadFrom(offset, limit int64, skipLine bool) (workspaces.DCVLogChunk, error) {
	l.requests++
	if l.err != nil {
		return workspaces.DCVLogChunk{}, l.err
	}
	return workspaces.ReadDCVChunk(strings.NewReader(l.log), l.file, int64(len(l.log)), workspaces.DCVReadRequest{Offset: offset, Limit: limit, SkipLine: skipLine})
}

type inProcessDCVTransport struct{ handler http.Handler }

func (tr inProcessDCVTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		defer req.Body.Close()
	}
	w := httptest.NewRecorder()
	tr.handler.ServeHTTP(w, req)
	return w.Result(), nil
}

func TestDCVConnectionEventsThroughSystemProbe(t *testing.T) {
	input := fixtureDCVInput{file: "fixture-log"}
	mux := http.NewServeMux()
	stats := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }
	mux.HandleFunc("GET /debug/stats", stats)
	mux.HandleFunc("POST /vdi_sessions/dcv/read", workspaces.ServeDCVRead(func(req workspaces.DCVReadRequest) (workspaces.DCVLogChunk, error) {
		return input.ReadFrom(req.Offset, req.Limit, req.SkipLine)
	}))
	httpClient := &http.Client{Transport: inProcessDCVTransport{handler: mux}}
	source := sysprobeDCVLog{ctx: t.Context(), client: sysprobeclient.NewCheckClient(httpClient, httpClient)}
	boot := time.Date(2026, 1, 15, 8, 0, 0, 0, time.UTC)
	now := func() time.Time { return boot.Add(time.Minute) }
	tracker, err := workspaces.Restore("", boot, "", now)
	require.NoError(t, err)
	var types []string
	var events []lifecycleevents.Event
	enqueue := func(ev lifecycleevents.Event) error {
		data, err := lifecycleevents.BuildPayload("fixture-host", lifecycleevents.ProductWorkSpaces, ev)
		require.NoError(t, err)
		require.Contains(t, string(data), `"product":"workspaces"`)
		for _, marker := range []string{"RAW-USER-FIXTURE", "raw-prefix-fixture", "prod-", "fixture-reason", "evicted", "1000:2000", "pid: 3001", ",125000", `"pid"`, `"Time"`, "server.log"} {
			require.NotContains(t, string(data), marker)
		}
		types = append(types, ev.EventType)
		events = append(events, ev)
		return nil
	}
	apply := func(kind workspaces.Kind, session uint32, record uint64) {
		_, err := tracker.Process(workspaces.Observation{
			Kind: kind, RecordID: record, WindowsSessionID: session,
			OccurredAt: boot.Add(time.Duration(record) * time.Second).UnixMilli(),
			Account:    workspaces.Account{Domain: "EXAMPLE", Name: "fixture-user"},
		}, enqueue)
		require.NoError(t, err)
	}
	poll := func() workspaces.DCVPoll {
		result, err := tracker.PollDCV(source, enqueue)
		require.NoError(t, err)
		return result
	}

	require.Empty(t, poll())
	apply(workspaces.Logon, 7, 1)
	input.log += fixtureDCVConnection(3, true) + fixtureDCVBinding(7, boot.Add(2*time.Second+125*time.Millisecond)) + fixtureDCVConnection(3, false)
	require.Empty(t, poll())
	require.Len(t, events, 4)
	require.Nil(t, events[1].User)
	require.Empty(t, events[1].WindowsSessionUID)
	require.Equal(t, lifecycleevents.ActionDCVLinked, events[2].Action)
	require.Equal(t, events[0].SessionUID, events[2].SessionUID)
	require.Equal(t, &lifecycleevents.DCV{SessionID: fixtureDCVSession}, events[2].DCV)
	require.Nil(t, events[2].User)
	require.Empty(t, events[3].WindowsSessionUID)
	require.Equal(t, events[1].SessionUID, events[3].SessionUID)

	checkpoint, err := tracker.Checkpoint()
	require.NoError(t, err)
	input.err = errors.New("private server.log failure fixture")
	result, err := tracker.PollDCV(source, enqueue)
	require.ErrorIs(t, err, workspaces.ErrDCVRead)
	require.Empty(t, result)
	afterFailure, err := tracker.Checkpoint()
	require.NoError(t, err)
	require.Equal(t, checkpoint, afterFailure)
	require.Len(t, events, 4)

	missingRoute := http.NewServeMux()
	missingRoute.HandleFunc("GET /debug/stats", stats)
	missingClient := &http.Client{Transport: inProcessDCVTransport{handler: missingRoute}}
	missingReader := sysprobeDCVLog{ctx: t.Context(), client: sysprobeclient.NewCheckClient(missingClient, missingClient)}
	result, err = tracker.PollDCV(missingReader, enqueue)
	require.ErrorIs(t, err, workspaces.ErrDCVUnavailable)
	require.Empty(t, result)
	afterFailure, err = tracker.Checkpoint()
	require.NoError(t, err)
	require.Equal(t, checkpoint, afterFailure)

	input.err = nil
	input.log += fixtureDCVConnection(7, true) + fixtureDCVConnection(7, false)
	require.Empty(t, poll())
	require.Len(t, events, 6)
	require.NotNil(t, events[0].User)
	for _, ev := range events[4:] {
		require.Nil(t, ev.User)
		require.Equal(t, events[0].SessionUID, ev.WindowsSessionUID)
		require.NotEqual(t, events[0].SessionUID, ev.SessionUID)
		require.Equal(t, events[1].SessionUID, ev.SessionUID)
		require.Equal(t, "unknown", ev.TimeQuality)
	}
	apply(workspaces.Logoff, 7, 2)
	require.Equal(t, []string{"session.started", "connection.connected", "session.active", "connection.disconnected", "connection.connected", "connection.disconnected", "session.ended"}, types)
	require.Equal(t, &lifecycleevents.DCV{SessionID: fixtureDCVSession}, events[6].DCV)

	checkpoint, err = tracker.Checkpoint()
	require.NoError(t, err)
	tracker, err = workspaces.Restore(checkpoint, boot, "", now)
	require.NoError(t, err)
	require.Empty(t, poll())
	require.Len(t, events, 7)

	apply(workspaces.Logon, 8, 3)
	input.file, input.log = "rotated-fixture-log", fixtureDCVBinding(8, boot.Add(4*time.Second))+fixtureDCVConnection(9, true)
	require.Equal(t, workspaces.DCVPoll{Rotated: true}, poll())
	require.Len(t, events, 8)
	require.Empty(t, poll())
	require.Len(t, events, 10)
	require.Equal(t, lifecycleevents.ActionDCVLinked, events[8].Action)
	require.Equal(t, events[7].SessionUID, events[8].SessionUID)
	require.Equal(t, "connection.connected", events[9].EventType)
	require.Nil(t, events[9].User)
	require.Equal(t, events[7].SessionUID, events[9].WindowsSessionUID)
	require.NotEqual(t, events[7].SessionUID, events[9].SessionUID)

	input.log += fixtureDCVConnectionLine(25353, "console", "prod-placeholder-0", 260, "") +
		fixtureDCVConnectionLine(25353, "console", "prod-placeholder-0", 260, "evicted") +
		fixtureDCVConnectionLine(25353, "console", "prod-placeholder-0", 267, "")
	require.Empty(t, poll())
	require.Len(t, events, 13)
	require.Equal(t, []string{"connection.connected", "connection.disconnected", "connection.connected"}, types[10:])
	for _, ev := range events[10:] {
		require.NotNil(t, ev.DCV)
		require.Equal(t, "console", ev.DCV.SessionID)
		require.Equal(t, events[10].SessionUID, ev.SessionUID)
		require.Nil(t, ev.User)
		require.Empty(t, ev.WindowsSessionUID)
	}
	require.Equal(t, events[10].ConnectionUID, events[11].ConnectionUID)
	require.NotEqual(t, events[10].ConnectionUID, events[12].ConnectionUID)
}
