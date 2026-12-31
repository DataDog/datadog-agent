// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package util

import (
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	"github.com/DataDog/datadog-agent/pkg/remoteconfig/state"
	"github.com/DataDog/datadog-agent/pkg/remoteflags"
	serializermock "github.com/DataDog/datadog-agent/pkg/serializer/mocks"
)

func newTestShortIntervalHandler(t *testing.T) remoteflags.FlagHandler {
	t.Helper()
	t.Cleanup(func() { shortInterval.Store(false) })
	handlers := NewShortIntervalFlagSubscriber(logmock.New(t)).Handlers()
	require.Len(t, handlers, 1)
	return handlers[0]
}

func TestShortIntervalFlagLifecycle(t *testing.T) {
	h := newTestShortIntervalHandler(t)
	i := getTestInventoryPayload(t, nil)
	assert.Equal(t, remoteflags.FlagName("inventory_short_interval"), h.FlagName())
	assert.True(t, h.IsHealthy())
	assert.Equal(t, defaultMaxInterval, i.maxInterval())

	resets := map[string]func(){
		"disabled":    func() { require.NoError(t, h.OnChange(false)) },
		"OnNoConfig":  h.OnNoConfig,
		"SafeRecover": func() { h.SafeRecover(assert.AnError, true) },
	}
	for name, reset := range resets {
		t.Run(name, func(t *testing.T) {
			require.NoError(t, h.OnChange(true))
			assert.Equal(t, shortMaxInterval, i.maxInterval())
			assert.False(t, i.RefreshTriggered(), "the flag doesn't trigger a payload")

			reset()
			assert.Equal(t, defaultMaxInterval, i.maxInterval())
			assert.False(t, i.RefreshTriggered())
		})
	}
}

func TestShortIntervalFlagOnlyReplacesTheDefault(t *testing.T) {
	h := newTestShortIntervalHandler(t)
	require.NoError(t, h.OnChange(true))

	for name, interval := range map[string]time.Duration{
		"shorter than the flag":   5 * time.Minute,
		"equal to the default":    defaultMaxInterval,
		"longer than the default": time.Hour,
	} {
		t.Run("configured "+name, func(t *testing.T) {
			i := getTestInventoryPayload(t, map[string]any{"inventories_max_interval": int(interval.Seconds())})
			assert.Equal(t, interval, i.maxInterval())
		})
	}

	t.Run("set by the embedding type", func(t *testing.T) {
		i := getTestInventoryPayload(t, nil)
		i.MaxInterval = time.Hour
		assert.Equal(t, time.Hour, i.maxInterval())
	})
}

func TestShortIntervalFlagScheduleNext(t *testing.T) {
	h := newTestShortIntervalHandler(t)
	require.NoError(t, h.OnChange(true))
	i := getTestInventoryPayload(t, nil)

	for _, r := range []float64{0, 0.5, 0.999} {
		stubRandFloat(t, r)

		i.scheduleNext(false)
		assert.Equal(t, i.MinInterval+time.Duration(r*float64(shortMaxInterval-i.MinInterval)), i.dueInterval())

		i.scheduleNext(true)
		assert.Equal(t, shortMaxInterval-time.Duration(r*scheduledJitter*float64(shortMaxInterval)), i.dueInterval())
	}
}

// TestShortIntervalFlagFromRemoteConfig sends the flag the way Remote Config does while a payload is being collected,
// and checks the time between payloads.
func TestShortIntervalFlagFromRemoteConfig(t *testing.T) {
	stubRandFloat(t, 0)
	synctest.Test(t, func(t *testing.T) {
		client := remoteflags.NewClient()
		defer client.Stop()
		require.NoError(t, client.SubscribeWithHandler(newTestShortIntervalHandler(t)))
		update := func(flags string) {
			client.OnUpdate(map[string]state.RawConfig{
				"flags": {Config: fmt.Appendf(nil, `{"flags": [%s]}`, flags)},
			}, func(_ string, status state.ApplyStatus) {
				assert.Equal(t, state.ApplyStateAcknowledged, status.State)
			})
			synctest.Wait()
		}

		i := getTestInventoryPayload(t, nil)
		sent := 0
		i.serializer.(*serializermock.MetricSerializer).On("SendMetadata", mock.Anything).
			Run(func(mock.Arguments) { sent++ }).Return(nil)
		// untilNext polls like the metadata runner until a payload is sent, and returns how long it took.
		untilNext := func() time.Duration {
			start, before := time.Now(), sent
			for sent == before {
				require.Less(t, time.Since(start), 2*defaultMaxInterval)
				time.Sleep(i.Collect(t.Context()))
			}
			// Collect returns the delay before the next poll: the payload was sent before the last sleep.
			return time.Since(start)
		}
		untilNext() // the first payload
		untilNext() // the one that follows is due early, to spread the agents
		require.Equal(t, defaultMaxInterval, untilNext())

		update(`{"name": "inventory_short_interval", "enabled": true}`)
		assert.Equal(t, defaultMaxInterval, untilNext(), "the payload already scheduled keeps its time")
		assert.Equal(t, shortMaxInterval, untilNext())
		assert.Equal(t, shortMaxInterval, untilNext())

		update(`{"name": "another_flag", "enabled": true}`)
		assert.Equal(t, shortMaxInterval, untilNext(), "the payload already scheduled keeps its time")
		assert.Equal(t, defaultMaxInterval, untilNext(), "without the flag, back to the default")
	})
}
