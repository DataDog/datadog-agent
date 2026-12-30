// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build windows

package vdisessionsimpl

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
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
	evtapi "github.com/DataDog/datadog-agent/pkg/util/winutil/eventlog/api"
	eventlogtest "github.com/DataDog/datadog-agent/pkg/util/winutil/eventlog/test"
	"github.com/DataDog/datadog-agent/pkg/vdi/lifecycleevents"
	"github.com/DataDog/datadog-agent/pkg/vdi/workspaces"
)

type hooks []compdef.Hook

func (h *hooks) Append(hook compdef.Hook) { *h = append(*h, hook) }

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
	cfg := config.NewMock(t)
	cfg.SetInTest(dcvEnabledKey, true)
	reqs := Requires{Config: cfg, Lc: &lc, EventPlatform: testPlatform{forwarder}}
	newComponent(reqs, nil, nil, nil, nil)
	require.Empty(t, lc)
	require.Empty(t, forwarder.Purge()[eventplatform.EventTypeEventManagement])
}

func TestInvalidProductDisablesSessionAndDCVEvents(t *testing.T) {
	var lc hooks
	logger := &testLog{}
	forwarder := eventplatformimpl.NewNoopEventPlatformForwarder(nil)
	cfg := config.NewMock(t)
	cfg.SetInTest(enabledKey, true)
	cfg.SetInTest(dcvEnabledKey, true)
	cfg.SetInTest(productKey, "workspaces_personal")
	reqs := Requires{Config: cfg, Lc: &lc, EventPlatform: testPlatform{forwarder}, Log: logger}
	newComponent(reqs, nil, nil, nil, func(context.Context) workspaces.DCVLog {
		t.Fatal("DCV source started with an invalid product")
		return nil
	})
	require.Empty(t, lc)
	require.Empty(t, forwarder.Purge()[eventplatform.EventTypeEventManagement])
	require.Equal(t, []string{"WorkSpaces lifecycle events: vdi_sessions.product must be workspaces; session and DCV events disabled"}, logger.warnings)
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
		name, product, newAccount string
		err                       error
	}{
		{name: "default product"},
		{name: "explicit product", product: "workspaces"},
		{name: "Agent account lookup fails", err: errors.New("account-lookup-private-fixture-marker")},
		{name: "Agent account changes to the cached user", newAccount: `.\ALICE`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testComponentCheckpointAndDrop(t, tc.product, tc.newAccount, tc.err)
		})
	}
}

func testComponentCheckpointAndDrop(t *testing.T, product, newAccount string, accountErr error) {
	t.Helper()
	cfg := config.NewMock(t)
	cfg.SetInTest("run_path", t.TempDir())
	cfg.SetInTest(enabledKey, true)
	if product != "" {
		cfg.SetInTest(productKey, product)
	}
	var lc hooks
	logger := &testLog{}
	fwd := &dropFirst{Forwarder: eventplatformimpl.NewNoopEventPlatformForwarder(nil)}
	reqs := Requires{
		Config: cfg, Lc: &lc, EventPlatform: testPlatform{fwd}, Hostname: testHostname{}, Log: logger,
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
	run(t.Context(), reqs, "workspaces", boot, func() (string, error) { return serviceAccount, nil }, func(_ context.Context, visit func([]byte) error, _ func(), _ streamProgress) {
		require.NoError(t, visit(record(21, 1)))
	}, nil, fwd)

	processed := make(chan error, 1)
	source := func(ctx context.Context, visit func([]byte) error, _ func(), _ streamProgress) {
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
	require.Contains(t, body, `"product":"workspaces"`)
	require.NotContains(t, body, `"coverage_status"`)
	warnings := []string{"WorkSpaces lifecycle events: could not enqueue session.started; event dropped"}
	if accountErr != nil {
		warnings = append(warnings, "WorkSpaces lifecycle events: Agent account unavailable; omitting user attribution")
	}
	if accountErr != nil || newAccount != "" {
		require.NotContains(t, body, `"user"`)
		require.Contains(t, body, "WorkSpaces: Windows session ended")
		require.Contains(t, body, `"message":"Windows session ended on fixture-host."`)
	} else {
		require.Contains(t, body, `"user":{"name":"alice","domain":"EXAMPLE"}`)
		require.Contains(t, body, `WorkSpaces: EXAMPLE\\alice signed out`)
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

	run(t.Context(), reqs, "workspaces", boot, account, func(_ context.Context, visit func([]byte) error, gap func(), _ streamProgress) {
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
		run(t.Context(), reqs, "workspaces", boot, account, func(_ context.Context, visit func([]byte) error, _ func(), _ streamProgress) {
			require.NoError(t, visit(record(24, 4, "")))
		}, nil, fwd)
	}, nil, fwd)

	msgs := fwd.Purge()[eventplatform.EventTypeEventManagement]
	require.Len(t, msgs, 1)
	body := string(msgs[0].GetContent())
	require.Contains(t, body, `"title":"WorkSpaces: Windows session disconnected"`)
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
	cfg := config.NewMock(t)
	cfg.SetInTest("run_path", t.TempDir())
	cfg.SetInTest(enabledKey, true)
	cfg.SetInTest(dcvEnabledKey, enabled)
	synctest.Test(t, func(t *testing.T) {
		var lc hooks
		fwd := eventplatformimpl.NewNoopEventPlatformForwarder(nil)
		reqs := Requires{
			Config: cfg, Lc: &lc,
			EventPlatform: testPlatform{fwd}, Hostname: testHostname{}, Log: &testLog{},
		}
		fixtureBoot := time.Date(2026, 1, 15, 8, 0, 0, 0, time.UTC)
		boot := func() (uint64, error) { return uint64(fixtureBoot.Unix()), nil }
		account := func() (string, error) { return ".\\ddagentuser", nil }
		if !enabled {
			seed, err := workspaces.Restore("", fixtureBoot, "", func() time.Time { return fixtureBoot.Add(time.Minute) })
			require.NoError(t, err)
			enqueue := func(lifecycleevents.Event) error { return nil }
			_, err = seed.Process(workspaces.Observation{
				Kind: workspaces.Logon, RecordID: 1, WindowsSessionID: 7, OccurredAt: fixtureBoot.Add(time.Second).UnixMilli(),
			}, enqueue)
			require.NoError(t, err)
			log := &fixtureDCVInput{file: "fixture-log"}
			_, err = seed.PollDCV(log, enqueue)
			require.NoError(t, err)
			log.log = fixtureDCVBinding(7, fixtureBoot.Add(2*time.Second)) + fixtureDCVBinding(8, fixtureBoot.Add(3*time.Second))
			_, err = seed.PollDCV(log, enqueue)
			require.NoError(t, err)
			checkpoint, err := seed.Checkpoint()
			require.NoError(t, err)
			require.NoError(t, persistentcache.WriteAtomic(stateKey, checkpoint))
		}
		visited := make(chan error, 1)
		source := func(ctx context.Context, visit func([]byte) error, _ func(), _ streamProgress) {
			xml := `<Event><System>
<Provider Name="Microsoft-Windows-TerminalServices-LocalSessionManager"/>
<EventID>21</EventID><EventRecordID>1</EventRecordID>
<TimeCreated SystemTime="2026-01-15T08:00:01Z"/>
</System><UserData><EventXML><User>EXAMPLE\fixture-user</User><SessionID>7</SessionID></EventXML></UserData></Event>`
			if !enabled {
				end := strings.NewReplacer("<EventID>21", "<EventID>23", "<EventRecordID>1", "<EventRecordID>2", "08:00:01Z", "08:00:02Z").Replace(xml)
				visited <- visit([]byte(end))
				xml = strings.NewReplacer("<EventRecordID>1", "<EventRecordID>3", "<SessionID>7", "<SessionID>8", "08:00:01Z", "08:00:02Z").Replace(xml)
			}
			visited <- visit([]byte(xml))
			<-ctx.Done()
		}
		input := &fixtureDCVInput{file: "fixture-log"}
		newComponent(reqs, boot, account, source, func(context.Context) workspaces.DCVLog { return input })
		require.Len(t, lc, 1)
		require.NoError(t, lc[0].OnStart(t.Context()))
		defer func() { require.NoError(t, lc[0].OnStop(t.Context())) }()
		require.NoError(t, <-visited)
		if !enabled {
			require.NoError(t, <-visited)
		}
		synctest.Wait()
		input.log = fixtureDCVBinding(7, fixtureBoot.Add(2*time.Second)) + fixtureDCVConnection(3, true)
		<-time.After(10 * time.Second)
		synctest.Wait()

		checkpoint, err := persistentcache.Read(stateKey)
		require.NoError(t, err)
		msgs := fwd.Purge()[eventplatform.EventTypeEventManagement]
		if !enabled {
			require.Zero(t, input.requests)
			require.Contains(t, checkpoint, `"last_record":3`)
			require.NotContains(t, checkpoint, `"dcv":`)
			require.NotContains(t, checkpoint, `"dcv_link":`)
			require.Len(t, msgs, 2)
			for _, msg := range msgs {
				require.NotContains(t, string(msg.GetContent()), `"dcv":`)
			}
			return
		}
		require.Contains(t, checkpoint, `"last_record":1`)
		require.Equal(t, 2, input.requests)
		require.Contains(t, checkpoint, fmt.Sprintf(`"offset":%d`, len(input.log)))
		require.Len(t, msgs, 2)
		body := string(msgs[1].GetContent())
		require.Contains(t, body, `"event_type":"connection.connected"`)
		require.Contains(t, body, `"product":"workspaces"`)
		require.Contains(t, body, `"title":"WorkSpaces: DCV client connected"`)
		require.NotContains(t, body, `"user"`)
	})
}

const (
	recoveryChannel   = "fixture-lsm"
	recoveryStartTime = "2026-01-15T08:00:01Z"
	recoveryLaterTime = "2026-01-15T08:00:02Z"
)

type recoveryLog struct {
	evtapi.API
	stamp string
}

func (l recoveryLog) EvtSubscribe(session evtapi.EventSessionHandle, signal evtapi.WaitEventHandle, channel, query string, bookmark evtapi.EventBookmarkHandle, flags uint) (evtapi.EventResultSetHandle, error) {
	result, err := l.API.EvtSubscribe(session, signal, channel, query, bookmark, flags)
	if err != nil {
		return 0, err
	}
	// The fake signals only on append, not when subscribing to history.
	if err := windows.SetEvent(windows.Handle(signal)); err != nil {
		evtapi.EvtCloseResultSet(l.API, result)
		return 0, err
	}
	return result, nil
}

func (l recoveryLog) EvtQuery(session evtapi.EventSessionHandle, channel, query string, flags uint) (evtapi.EventResultSetHandle, error) {
	if query == "*[System[EventRecordID >= 1]]" {
		query = "*" // All records in this fixture have IDs >= 1.
	}
	return l.API.EvtQuery(session, channel, query, flags)
}

//revive:disable-next-line:var-naming Name is intended to match the Windows API name
func (l recoveryLog) EvtRenderEventXml(handle evtapi.EventRecordHandle) ([]uint16, error) {
	raw, err := l.API.EvtRenderEventXml(handle)
	if err != nil || l.stamp == "" {
		return raw, err
	}
	xml := windows.UTF16ToString(raw)
	stamp := recoveryLaterTime
	if strings.Contains(xml, "<EventRecordID>1</EventRecordID>") {
		stamp = l.stamp
	}
	return windows.UTF16FromString(addSessionFixtureXML(xml, stamp))
}

func addSessionFixtureXML(raw, stamp string) string {
	raw = strings.Replace(raw, "</System>", `<Provider Name="Microsoft-Windows-TerminalServices-LocalSessionManager"/><TimeCreated SystemTime="`+stamp+`"/></System>`, 1)
	return strings.Replace(raw, "</Event>", `<UserData><EventXML><User>EXAMPLE\alice</User><SessionID>7</SessionID></EventXML></UserData></Event>`, 1)
}

type recoveryState struct {
	Incarnation string `json:"incarnation"`
	Open        map[string]struct {
		UID string `json:"uid"`
	} `json:"open"`
}

func readRecoveryState(t *testing.T) recoveryState {
	t.Helper()
	data, err := persistentcache.Read(stateKey)
	require.NoError(t, err)
	var state recoveryState
	require.NoError(t, json.Unmarshal([]byte(data), &state))
	return state
}

func newBookmarkRecoveryFixture(t *testing.T) (evtapi.API, func(uint), func(context.Context, observationSource), eventplatform.Forwarder) {
	t.Helper()
	configmock.New(t).SetInTest("run_path", t.TempDir())
	ti := eventlogtest.GetAPITesterByName(eventlogtest.FakeAPIName, t)
	const provider = "fixture-provider"
	require.NoError(t, ti.InstallChannel(recoveryChannel))
	require.NoError(t, ti.InstallSource(recoveryChannel, provider))
	api := ti.API()
	handle, err := api.RegisterEventSource(provider)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, api.DeregisterEventSource(handle)) })
	report := func(kind uint) {
		t.Helper()
		require.NoError(t, api.ReportEvent(handle, windows.EVENTLOG_INFORMATION_TYPE, 0, kind, nil, nil, nil))
	}
	fwd := eventplatformimpl.NewNoopEventPlatformForwarder(nil)
	reqs := Requires{Hostname: testHostname{}, Log: &testLog{}}
	boot := func() (uint64, error) { return uint64(time.Date(2026, 1, 15, 8, 0, 0, 0, time.UTC).Unix()), nil }
	account := func() (string, error) { return `.\ddagentuser`, nil }
	collect := func(ctx context.Context, source observationSource) {
		run(ctx, reqs, "workspaces", boot, account, source, nil, fwd)
	}
	collect(t.Context(), func(_ context.Context, visit func([]byte) error, _ func(), _ streamProgress) {
		xml := addSessionFixtureXML("<Event><System><EventID>21</EventID><EventRecordID>1</EventRecordID></System></Event>", recoveryStartTime)
		require.NoError(t, visit([]byte(xml)))
	})
	require.Len(t, fwd.Purge()[eventplatform.EventTypeEventManagement], 1)
	require.False(t, persistentcache.Exists(bookmarkKey))
	return api, report, collect, fwd
}

func TestMissingBookmarkAfterLogCaughtUp(t *testing.T) {
	for _, tc := range []struct {
		name, stamp string
		reset       bool
	}{
		{"same watermark", recoveryStartTime, false},
		{"reused watermark", recoveryLaterTime, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api, report, collect, fwd := newBookmarkRecoveryFixture(t)
			before := readRecoveryState(t).Incarnation
			report(21)
			report(24)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			var atVisit string
			source := eventLogSource(recoveryLog{API: api, stamp: tc.stamp}, recoveryChannel, "*")
			collect(ctx, func(ctx context.Context, visit func([]byte) error, gap func(), progress streamProgress) {
				source(ctx, func(raw []byte) error {
					atVisit = readRecoveryState(t).Incarnation
					defer cancel()
					return visit(raw)
				}, gap, progress)
			})
			require.NotEmpty(t, atVisit)
			msgs := fwd.Purge()[eventplatform.EventTypeEventManagement]
			if tc.reset {
				require.NotEqual(t, before, atVisit, "persist the new stream identity before replay")
				require.Len(t, msgs, 1)
				require.Contains(t, string(msgs[0].GetContent()), `"event_type":"session.started"`)
			} else {
				require.Equal(t, before, atVisit)
				require.Empty(t, msgs)
			}
		})
	}
}

func TestBookmarkRecoveryAfterClearWithoutRewind(t *testing.T) {
	for _, tc := range []struct {
		name  string
		empty bool
	}{
		{"higher records already present", false},
		{"retry until a record appears", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api, report, collect, fwd := newBookmarkRecoveryFixture(t)
			before := readRecoveryState(t)
			require.NotEmpty(t, before.Open["7"].UID)
			report(21)
			require.NoError(t, api.EvtClearLog(recoveryChannel))
			appendTransitions := func() {
				report(24)
				report(25)
				report(23)
			}
			if !tc.empty {
				appendTransitions()
			}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			gaps, visits := 0, 0
			source := eventLogSource(recoveryLog{API: api, stamp: recoveryLaterTime}, recoveryChannel, "*")
			collect(ctx, func(ctx context.Context, visit func([]byte) error, gap func(), progress streamProgress) {
				source(ctx, func(raw []byte) error {
					visits++
					if visits == 3 {
						defer cancel()
					}
					return visit(raw)
				}, func() {
					gap()
					gaps++
					if tc.empty && gaps == 2 {
						require.Zero(t, visits)
						require.Equal(t, before, readRecoveryState(t))
						require.Empty(t, fwd.Purge()[eventplatform.EventTypeEventManagement])
						appendTransitions()
					}
				}, progress)
			})
			if tc.empty {
				require.Equal(t, 2, gaps, "empty channel must cause one retry")
			} else {
				require.Equal(t, 1, gaps)
			}
			require.Equal(t, 3, visits)
			after := readRecoveryState(t)
			require.Equal(t, before.Incarnation, after.Incarnation)
			require.Empty(t, after.Open)
			msgs := fwd.Purge()[eventplatform.EventTypeEventManagement]
			require.Len(t, msgs, 3)
			for i, marker := range []string{`"connection_state":"disconnected"`, `"connection_state":"connected"`, `"event_type":"session.ended"`} {
				body := string(msgs[i].GetContent())
				require.Contains(t, body, marker)
				require.Contains(t, body, `"session_uid":"`+before.Open["7"].UID+`"`)
			}
		})
	}
}

func TestMissingBookmarkRecovery(t *testing.T) {
	for _, tc := range []struct {
		name       string
		lastRecord uint64
		gaps       int
		resets     int
	}{
		{name: "first run"},
		{name: "ordinary replay", lastRecord: 2, gaps: 1},
		{name: "confirmed reset", lastRecord: 3, gaps: 1, resets: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			configmock.New(t).SetInTest("run_path", t.TempDir())
			ti := eventlogtest.GetAPITesterByName(eventlogtest.FakeAPIName, t)
			const channel, provider = "fixture-lsm", "fixture-provider"
			require.NoError(t, ti.InstallChannel(channel))
			require.NoError(t, ti.InstallSource(channel, provider))
			api := ti.API()
			handle, err := api.RegisterEventSource(provider)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, api.DeregisterEventSource(handle)) })
			for range 2 {
				require.NoError(t, api.ReportEvent(handle, windows.EVENTLOG_INFORMATION_TYPE, 0, 1000, nil, nil, nil))
			}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			var gaps, resets int
			var visited bool
			progress := streamProgress{
				lastRecord: func() (uint64, int64) { return tc.lastRecord, 0 },
				reset: func() error {
					resets++
					return nil
				},
			}
			eventLogSource(recoveryLog{API: api}, channel, "*")(ctx, func(raw []byte) error {
				visited = len(raw) != 0
				require.Equal(t, tc.gaps, gaps, "gap must precede replay")
				require.Equal(t, tc.resets, resets, "reset must precede replay")
				cancel()
				return nil
			}, func() { gaps++ }, progress)
			require.True(t, visited)
		})
	}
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
	emptyProgress := streamProgress{lastRecord: func() (uint64, int64) { return 0, 0 }}
	eventLogSource(api, channel, query)(ctx, func(raw []byte) error {
		rendered = len(raw) != 0
		before, readErr = persistentcache.Read(bookmarkKey)
		cancel()
		return nil
	}, func() { firstRunGaps++ }, emptyProgress)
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
	}, func() { gaps++ }, emptyProgress)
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
			}, func() { gapCount++ }, emptyProgress)
			require.True(t, visited, "the subscription must replay after an invalid bookmark")
			require.Equal(t, 1, gapsAtVisit, "the gap must be marked before replay")
			saved, err := persistentcache.Read(bookmarkKey)
			require.NoError(t, err)
			require.Equal(t, resumed, saved, "replay must replace the invalid bookmark")
		})
	}
}
