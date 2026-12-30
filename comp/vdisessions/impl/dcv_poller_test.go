// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package vdisessionsimpl

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/vdi/lifecycleevents"
	"github.com/DataDog/datadog-agent/pkg/vdi/workspaces"
)

func TestDCVPollerCadenceAndCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		source := &fixtureDCVInput{file: "fixture-log"}
		tracker, err := workspaces.Restore("", time.Now(), "", time.Now)
		require.NoError(t, err)
		var mu sync.Mutex
		var saved int
		var events, warnings []string
		check := func(requests, saves int, eventTypes, warningTexts []string) {
			t.Helper()
			synctest.Wait()
			mu.Lock()
			defer mu.Unlock()
			require.Equal(t, requests, source.requests)
			require.Equal(t, saves, saved)
			require.Equal(t, eventTypes, events)
			require.Equal(t, warningTexts, warnings)
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			pollDCV(ctx, &mu, tracker, source, func(event lifecycleevents.Event) error {
				events = append(events, event.EventType)
				return nil
			}, func() error {
				saved++
				return nil
			}, func(warning string) {
				mu.Lock()
				warnings = append(warnings, warning)
				mu.Unlock()
			})
		}()
		check(1, 1, nil, nil)

		mu.Lock()
		source.log = fixtureDCVConnection(3, true)
		mu.Unlock()
		<-time.After(9 * time.Second)
		check(1, 1, nil, nil)
		<-time.After(time.Second)
		connected := []string{"connection.connected"}
		check(2, 2, connected, nil)

		mu.Lock()
		source.err = errors.New("private DCV read failure fixture")
		mu.Unlock()
		readWarning := []string{"WorkSpaces lifecycle events: system-probe could not read DCV server.log"}
		for want := 3; want <= 4; want++ {
			<-time.After(10 * time.Second)
			check(want, want, connected, readWarning)
		}
		cancel()
		<-done
		<-time.After(10 * time.Second)
		check(4, 4, connected, readWarning)
	})
}

type dcvLogFunc func(int64, int64, bool) (workspaces.DCVLogChunk, error)

func (f dcvLogFunc) ReadFrom(offset, limit int64, skip bool) (workspaces.DCVLogChunk, error) {
	return f(offset, limit, skip)
}

func TestDCVPollerWarningCauses(t *testing.T) {
	const prefix = "WorkSpaces lifecycle events: "
	privateErr := errors.New("private fixture details")
	unknownClient := strings.Replace(fixtureDCVConnection(3, true), "connected to session", "authenticated for session", 1)
	var openConnections strings.Builder
	for id := range 65 {
		openConnections.WriteString(fixtureDCVConnection(id+1, true))
	}
	for _, tc := range []struct {
		name, log, warning           string
		readErr, enqueueErr, saveErr error
		invalidChunk, rotated        bool
	}{
		{name: "reader unavailable", readErr: workspaces.ErrDCVUnavailable, warning: "could not reach the system-probe DCV reader; system-probe may still be starting or the vdi_sessions module is off"},
		{name: "read failure", readErr: privateErr, warning: "system-probe could not read DCV server.log"},
		{name: "invalid response", invalidChunk: true, warning: "system-probe returned an invalid DCV read response"},
		{name: "unknown format with build", log: unknownClient, warning: "skipped 1 DCV server.log lines with an unsupported format (DCV build 25352)"},
		{name: "unknown format without build", log: "private fixture line\n", warning: "skipped 1 DCV server.log lines with an unsupported format (DCV build unknown)"},
		{name: "rotation", rotated: true, warning: "DCV server.log was rotated or truncated; records written before the switch may be missing"},
		{name: "enqueue drop", log: fixtureDCVConnection(3, true), enqueueErr: privateErr, warning: "could not enqueue 1 DCV connection events; events dropped"},
		{name: "tracking eviction", log: openConnections.String(), warning: "dropped tracking for 1 open DCV connections; more than 64 are open"},
		{name: "checkpoint failure", saveErr: privateErr, warning: "could not save DCV checkpoint"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				tracker, err := workspaces.Restore("", time.Now(), "", time.Now)
				require.NoError(t, err)
				input := &fixtureDCVInput{file: "fixture-log"}
				var source workspaces.DCVLog = input
				var enqueueErr, saveErr error
				var warnings []string
				var mu sync.Mutex
				go pollDCV(ctx, &mu, tracker, dcvLogFunc(func(offset, limit int64, skip bool) (workspaces.DCVLogChunk, error) {
					return source.ReadFrom(offset, limit, skip)
				}), func(lifecycleevents.Event) error { return enqueueErr }, func() error { return saveErr }, func(warning string) {
					mu.Lock()
					warnings = append(warnings, warning)
					mu.Unlock()
				})
				checkWarnings := func(want []string) {
					t.Helper()
					synctest.Wait()
					mu.Lock()
					defer mu.Unlock()
					require.Equal(t, want, warnings)
				}
				checkWarnings(nil)
				mu.Lock()
				input.log, input.err = tc.log, tc.readErr
				enqueueErr, saveErr = tc.enqueueErr, tc.saveErr
				if tc.rotated {
					input.file = "rotated-fixture-log"
				}
				if tc.invalidChunk {
					source = dcvLogFunc(func(int64, int64, bool) (workspaces.DCVLogChunk, error) {
						return workspaces.DCVLogChunk{}, nil
					})
				}
				mu.Unlock()
				<-time.After(dcvPollInterval)
				checkWarnings([]string{prefix + tc.warning})
			})
		})
	}

	t.Run("counted warnings accumulate until allowed", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			tracker, err := workspaces.Restore("", time.Now(), "", time.Now)
			require.NoError(t, err)
			source := &fixtureDCVInput{file: "fixture-log"}
			var warnings []string
			var mu sync.Mutex
			go pollDCV(ctx, &mu, tracker, source, func(lifecycleevents.Event) error { return privateErr }, func() error { return nil }, func(warning string) {
				mu.Lock()
				warnings = append(warnings, warning)
				mu.Unlock()
			})
			checkWarnings := func(want []string) {
				t.Helper()
				synctest.Wait()
				mu.Lock()
				defer mu.Unlock()
				require.Equal(t, want, warnings)
			}
			appendLog := func(s string) {
				mu.Lock()
				source.log += s
				mu.Unlock()
			}
			checkWarnings(nil)
			appendLog(unknownClient + fixtureDCVConnection(1, true))
			<-time.After(dcvPollInterval)
			want := []string{
				prefix + "skipped 1 DCV server.log lines with an unsupported format (DCV build 25352)",
				prefix + "could not enqueue 1 DCV connection events; events dropped",
			}
			checkWarnings(want)

			appendLog(strings.Replace(unknownClient, " 25352 ", " 25353 ", 1) + fixtureDCVConnection(2, true))
			<-time.After(dcvPollInterval)
			synctest.Wait()
			appendLog("private fixture line\n" + fixtureDCVConnection(3, true))
			<-time.After(5*dcvPollInterval - time.Second)
			checkWarnings(want)
			<-time.After(time.Second)
			want = append(want,
				prefix+"skipped 2 DCV server.log lines with an unsupported format (DCV build 25353)",
				prefix+"could not enqueue 2 DCV connection events; events dropped",
			)
			checkWarnings(want)
			<-time.After(time.Minute)
			checkWarnings(want)
		})
	})
}
