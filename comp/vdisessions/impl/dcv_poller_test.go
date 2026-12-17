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
		done := make(chan struct{})
		go func() {
			defer close(done)
			pollDCV(ctx, &mu, tracker, source, func(event lifecycleevents.Event) error {
				events = append(events, event.EventType)
				return nil
			}, func() error {
				saved++
				return nil
			}, func(warning string) { warnings = append(warnings, warning) })
		}()
		synctest.Wait()
		require.Equal(t, 1, source.requests)
		require.Equal(t, 1, saved)
		require.Empty(t, events)

		source.log = fixtureDCVConnection(3, true)
		<-time.After(9 * time.Second)
		synctest.Wait()
		require.Equal(t, 1, source.requests)
		<-time.After(time.Second)
		synctest.Wait()
		require.Equal(t, 2, source.requests)
		require.Equal(t, 2, saved)
		require.Equal(t, []string{"connection.connected"}, events)

		source.err = errors.New("private DCV read failure fixture")
		for want := 3; want <= 4; want++ {
			<-time.After(10 * time.Second)
			synctest.Wait()
			require.Equal(t, want, source.requests)
		}
		require.Equal(t, []string{"WorkSpaces lifecycle events: could not read DCV records"}, warnings)
		require.Equal(t, 4, saved)
		cancel()
		<-done
		<-time.After(10 * time.Second)
		require.Equal(t, 4, source.requests)
	})
}
