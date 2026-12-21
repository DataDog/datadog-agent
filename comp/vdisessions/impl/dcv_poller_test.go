// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package vdisessionsimpl

import (
	"context"
	"errors"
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
		readWarning := []string{"WorkSpaces lifecycle events: could not read DCV records"}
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
