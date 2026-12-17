// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build windows

package vdisessionsimpl

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"

	config "github.com/DataDog/datadog-agent/comp/core/config"
	hostname "github.com/DataDog/datadog-agent/comp/core/hostname/hostnameinterface/def"
	log "github.com/DataDog/datadog-agent/comp/core/log/def"
	compdef "github.com/DataDog/datadog-agent/comp/def"
	eventplatform "github.com/DataDog/datadog-agent/comp/forwarder/eventplatform/def"
	eventplatformimpl "github.com/DataDog/datadog-agent/comp/forwarder/eventplatform/impl"
	configmock "github.com/DataDog/datadog-agent/pkg/config/mock"
	"github.com/DataDog/datadog-agent/pkg/logs/message"
	"github.com/DataDog/datadog-agent/pkg/persistentcache"
	eventlogtest "github.com/DataDog/datadog-agent/pkg/util/winutil/eventlog/test"
	"github.com/DataDog/datadog-agent/pkg/vdi/workspaces"
)

type hooks []compdef.Hook

func (h *hooks) Append(hook compdef.Hook) { *h = append(*h, hook) }

type testConfig struct {
	config.Component
	enabled bool
	dcv     bool
}

func (c testConfig) GetBool(key string) bool {
	return (key == enabledKey && c.enabled) || (key == dcvEnabledKey && c.dcv)
}

type testHostname struct{ hostname.Component }

func (testHostname) Get(context.Context) (string, error) { return "fixture-host", nil }

type testPlatform struct{ forwarder eventplatform.Forwarder }

func (p testPlatform) Get() (eventplatform.Forwarder, bool) { return p.forwarder, true }

type testLog struct {
	log.Component
	warnings []string
}

func (l *testLog) Warn(args ...any) error {
	l.warnings = append(l.warnings, fmt.Sprint(args...))
	return nil
}

func (l *testLog) Warnf(format string, args ...any) error {
	return l.Warn(fmt.Sprintf(format, args...))
}

func TestDisabled(t *testing.T) {
	var lc hooks
	forwarder := eventplatformimpl.NewNoopEventPlatformForwarder(nil)
	reqs := Requires{Config: testConfig{dcv: true}, Lc: &lc, EventPlatform: testPlatform{forwarder}}
	newComponent(reqs, nil, nil, nil, nil)
	require.Empty(t, lc)
	require.Empty(t, forwarder.Purge()[eventplatform.EventTypeEventManagement])
}

type dropFirst struct {
	eventplatform.Forwarder
	attempts int
}

func (f *dropFirst) SendEventPlatformEvent(msg *message.Message, eventType string) error {
	f.attempts++
	if f.attempts == 1 {
		return errors.New("forwarder-private-fixture-marker")
	}
	return f.Forwarder.SendEventPlatformEvent(msg, eventType)
}

func TestComponentCheckpointAndDrop(t *testing.T) {
	for _, tc := range []struct {
		name       string
		newAccount string
		err        error
	}{
		{name: "known Agent account"},
		{name: "Agent account lookup fails", err: errors.New("account-lookup-private-fixture-marker")},
		{name: "Agent account changes to the cached user", newAccount: `.\ALICE`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testComponentCheckpointAndDrop(t, tc.newAccount, tc.err)
		})
	}
}

func testComponentCheckpointAndDrop(t *testing.T, newAccount string, accountErr error) {
	t.Helper()
	configmock.New(t).SetInTest("run_path", t.TempDir())
	var lc hooks
	logger := &testLog{}
	fwd := &dropFirst{Forwarder: eventplatformimpl.NewNoopEventPlatformForwarder(nil)}
	reqs := Requires{
		Config: testConfig{enabled: true}, Lc: &lc, EventPlatform: testPlatform{fwd}, Hostname: testHostname{}, Log: logger,
	}
	record := func(id, seq int) []byte {
		return []byte(fmt.Sprintf(`<Event><System>
<Provider Name="Microsoft-Windows-TerminalServices-LocalSessionManager"/>
<EventID>%d</EventID><EventRecordID>%d</EventRecordID>
<TimeCreated SystemTime="2026-01-15T08:00:0%dZ"/>
</System><UserData><EventXML><User>EXAMPLE\alice</User><SessionID>7</SessionID></EventXML></UserData></Event>`, id, seq, seq))
	}
	boot := func() (uint64, error) { return uint64(time.Date(2026, 1, 15, 8, 0, 0, 0, time.UTC).Unix()), nil }
	const serviceAccount = `.\ddagentuser`
	// Record the account even though the initial event cannot be enqueued.
	run(t.Context(), reqs, boot, func() (string, error) { return serviceAccount, nil }, func(_ context.Context, visit func([]byte) error, _ func()) {
		require.NoError(t, visit(record(21, 1)))
	}, nil, fwd)

	processed := make(chan error, 1)
	source := func(ctx context.Context, visit func([]byte) error, _ func()) {
		processed <- visit(record(23, 2))
		<-ctx.Done()
	}
	account := serviceAccount
	if newAccount != "" {
		account = newAccount
	}
	agentAccount := func() (string, error) { return account, accountErr }
	newComponent(reqs, boot, agentAccount, source, nil)
	require.Len(t, lc, 1)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	require.NoError(t, lc[0].OnStart(ctx))
	t.Cleanup(func() { require.NoError(t, lc[0].OnStop(context.Background())) })
	select {
	case err := <-processed:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal("fake source did not finish")
	}
	require.NoError(t, lc[0].OnStop(ctx))
	data, err := persistentcache.Read(stateKey)
	require.NoError(t, err)
	require.Contains(t, data, `"last_record":2`)
	msgs := fwd.Purge()[eventplatform.EventTypeEventManagement]
	require.Len(t, msgs, 1)
	body := string(msgs[0].GetContent())
	require.Contains(t, body, `"event_type":"session.ended"`)
	require.NotContains(t, body, `"coverage_status"`)
	warnings := []string{"WorkSpaces lifecycle events: could not enqueue session.started; event dropped"}
	if accountErr != nil {
		warnings = append(warnings, "WorkSpaces lifecycle events: Agent account unavailable; omitting user attribution")
	}
	if accountErr != nil || newAccount != "" {
		require.NotContains(t, body, `"user"`)
		require.Contains(t, body, "WorkSpaces Personal: Windows session ended")
		require.Contains(t, body, `"message":"Windows session ended on fixture-host."`)
	} else {
		require.Contains(t, body, `"user":{"name":"alice","domain":"EXAMPLE"}`)
		require.Contains(t, body, `WorkSpaces Personal: EXAMPLE\\alice signed out`)
	}
	require.Equal(t, warnings, logger.warnings)
}

func TestSourceGapPersistsCheckpointBeforeRestart(t *testing.T) {
	configmock.New(t).SetInTest("run_path", t.TempDir())
	fwd := eventplatformimpl.NewNoopEventPlatformForwarder(nil)
	reqs := Requires{Hostname: testHostname{}, Log: &testLog{}}
	boot := func() (uint64, error) { return uint64(time.Date(2026, 1, 15, 8, 0, 0, 0, time.UTC).Unix()), nil }
	account := func() (string, error) { return `.\ddagentuser`, nil }
	record := func(kind, seq int, name string) []byte {
		return []byte(fmt.Sprintf(`<Event><System>
<Provider Name="Microsoft-Windows-TerminalServices-LocalSessionManager"/>
<EventID>%d</EventID><EventRecordID>%d</EventRecordID>
<TimeCreated SystemTime="2026-01-15T08:00:0%dZ"/>
</System><UserData><EventXML><User>%s</User><SessionID>7</SessionID></EventXML></UserData></Event>`, kind, seq, seq, name))
	}

	run(t.Context(), reqs, boot, account, func(_ context.Context, visit func([]byte) error, gap func()) {
		require.NoError(t, visit(record(21, 1, `EXAMPLE\alice`)))
		require.Len(t, fwd.Purge()[eventplatform.EventTypeEventManagement], 1)
		before, err := persistentcache.Read(stateKey)
		require.NoError(t, err)
		require.Contains(t, before, `"user_name":"alice"`)
		require.NoError(t, persistentcache.WriteAtomic(bookmarkKey, "fixture-bookmark"))

		gap()
		savedBookmark, err := persistentcache.Read(bookmarkKey)
		require.NoError(t, err)
		require.Equal(t, "fixture-bookmark", savedBookmark)
		// Restore before the original source returns and its shutdown save can run.
		run(t.Context(), reqs, boot, account, func(_ context.Context, visit func([]byte) error, _ func()) {
			require.NoError(t, visit(record(24, 4, "")))
		}, nil, fwd)
	}, nil, fwd)

	msgs := fwd.Purge()[eventplatform.EventTypeEventManagement]
	require.Len(t, msgs, 1)
	body := string(msgs[0].GetContent())
	require.Contains(t, body, `"title":"WorkSpaces Personal: Windows session disconnected"`)
	require.NotContains(t, body, `"user"`)
}

func TestDCVPollerSharesCheckpoint(t *testing.T) {
	testDCVPollerCheckpoint(t, true)
}

func TestDCVDisabled(t *testing.T) {
	testDCVPollerCheckpoint(t, false)
}

func testDCVPollerCheckpoint(t *testing.T, enabled bool) {
	t.Helper()
	configmock.New(t).SetInTest("run_path", t.TempDir())
	synctest.Test(t, func(t *testing.T) {
		var lc hooks
		fwd := eventplatformimpl.NewNoopEventPlatformForwarder(nil)
		reqs := Requires{
			Config: testConfig{enabled: true, dcv: enabled}, Lc: &lc,
			EventPlatform: testPlatform{fwd}, Hostname: testHostname{}, Log: &testLog{},
		}
		boot := func() (uint64, error) { return uint64(time.Date(2026, 1, 15, 8, 0, 0, 0, time.UTC).Unix()), nil }
		account := func() (string, error) { return ".\\ddagentuser", nil }
		visited := make(chan error, 1)
		source := func(ctx context.Context, visit func([]byte) error, _ func()) {
			visited <- visit([]byte(`<Event><System>
<Provider Name="Microsoft-Windows-TerminalServices-LocalSessionManager"/>
<EventID>21</EventID><EventRecordID>1</EventRecordID>
<TimeCreated SystemTime="2026-01-15T08:00:01Z"/>
</System><UserData><EventXML><User>EXAMPLE\fixture-user</User><SessionID>7</SessionID></EventXML></UserData></Event>`))
			<-ctx.Done()
		}
		input := &fixtureDCVInput{file: "fixture-log"}
		newComponent(reqs, boot, account, source, func(context.Context) workspaces.DCVLog { return input })
		require.Len(t, lc, 1)
		require.NoError(t, lc[0].OnStart(t.Context()))
		defer func() { require.NoError(t, lc[0].OnStop(t.Context())) }()
		require.NoError(t, <-visited)
		synctest.Wait()
		input.log = fixtureDCVBinding(7) + fixtureDCVConnection(3, true)
		<-time.After(10 * time.Second)
		synctest.Wait()

		checkpoint, err := persistentcache.Read(stateKey)
		require.NoError(t, err)
		require.Contains(t, checkpoint, `"last_record":1`)
		msgs := fwd.Purge()[eventplatform.EventTypeEventManagement]
		if !enabled {
			require.Zero(t, input.requests)
			require.NotContains(t, checkpoint, `"dcv":`)
			require.Len(t, msgs, 1)
			return
		}
		require.Equal(t, 2, input.requests)
		require.Contains(t, checkpoint, fmt.Sprintf(`"offset":%d`, len(input.log)))
		require.Len(t, msgs, 2)
		body := string(msgs[1].GetContent())
		require.Contains(t, body, `"event_type":"connection.connected"`)
		require.Contains(t, body, `"user":{"name":"fixture-user","domain":"EXAMPLE"}`)
	})
}

func TestWindowsSubscriptionSavesBookmarkAfterVisit(t *testing.T) {
	if !slices.Contains(eventlogtest.GetEnabledAPITesters(), "Windows") {
		t.Skip("requires opt-in Windows Event Log tester")
	}
	ti := eventlogtest.GetAPITesterByName("Windows", t)
	api := ti.API()
	channel, provider := "dd-test-workspaces-lifecycle", "dd-test-workspaces-source"
	require.NoError(t, ti.InstallChannel(channel))
	t.Cleanup(func() { require.NoError(t, ti.RemoveChannel(channel)) })
	require.NoError(t, api.EvtClearLog(channel))
	require.NoError(t, ti.InstallSource(channel, provider))
	t.Cleanup(func() { require.NoError(t, ti.RemoveSource(channel, provider)) })
	configmock.New(t).SetInTest("run_path", t.TempDir())
	handle, err := api.RegisterEventSource(provider)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, api.DeregisterEventSource(handle)) })
	require.NoError(t, api.ReportEvent(handle, windows.EVENTLOG_INFORMATION_TYPE, 0, 1000, nil, nil, nil))

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var rendered bool
	var before string
	var readErr error
	var firstRunGaps int
	query := fmt.Sprintf("*[System[Provider[@Name='%s'] and EventID=1000]]", provider)
	eventLogSource(api, channel, query)(ctx, func(raw []byte) error {
		rendered = len(raw) != 0
		before, readErr = persistentcache.Read(bookmarkKey)
		cancel()
		return nil
	}, func() { firstRunGaps++ })
	require.True(t, rendered, "oldest matching test event must be rendered")
	require.Zero(t, firstRunGaps, "the first run has no saved bookmark to lose")
	require.NoError(t, readErr)
	require.Empty(t, before)
	after, err := persistentcache.Read(bookmarkKey)
	require.NoError(t, err)
	require.Contains(t, after, "BookmarkList")

	require.NoError(t, api.EvtClearLog(channel))
	require.NoError(t, api.ReportEvent(handle, windows.EVENTLOG_INFORMATION_TYPE, 0, 1000, nil, nil, nil))
	recoveryCtx, cancelRecovery := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancelRecovery()
	var gaps, gapsBeforeVisit int
	var recovered bool
	eventLogSource(api, channel, query)(recoveryCtx, func(raw []byte) error {
		recovered = len(raw) != 0
		gapsBeforeVisit = gaps
		cancelRecovery()
		return nil
	}, func() { gaps++ })
	require.True(t, recovered, "the subscription must resume without the expired bookmark")
	require.Equal(t, 1, gapsBeforeVisit, "the gap must be marked before the recovered event")
	resumed, err := persistentcache.Read(bookmarkKey)
	require.NoError(t, err)
	require.NotEqual(t, after, resumed)

	for _, tc := range []struct {
		name string
		data string
	}{
		{name: "malformed bookmark", data: "<BookmarkList><"},
		{name: "empty bookmark", data: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, persistentcache.WriteAtomic(bookmarkKey, tc.data))
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			gapCount, gapsAtVisit := 0, 0
			var visited bool
			eventLogSource(api, channel, query)(ctx, func(raw []byte) error {
				visited = len(raw) != 0
				gapsAtVisit = gapCount
				cancel()
				return nil
			}, func() { gapCount++ })
			require.True(t, visited, "the subscription must replay after an invalid bookmark")
			require.Equal(t, 1, gapsAtVisit, "the gap must be marked before replay")
			saved, err := persistentcache.Read(bookmarkKey)
			require.NoError(t, err)
			require.Equal(t, resumed, saved, "replay must replace the invalid bookmark")
		})
	}
}
