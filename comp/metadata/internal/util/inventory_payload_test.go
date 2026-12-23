// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

package util

import (
	"context"
	"errors"
	"math/rand/v2"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/comp/core/config"
	"github.com/DataDog/datadog-agent/comp/core/flare/helpers"
	logmock "github.com/DataDog/datadog-agent/comp/core/log/mock"
	"github.com/DataDog/datadog-agent/pkg/serializer/marshaler"
	serializermock "github.com/DataDog/datadog-agent/pkg/serializer/mocks"
	"github.com/DataDog/datadog-agent/pkg/serializer/sizeguard"
)

// Payload handles the JSON unmarshalling of the metadata payload
type testPayload struct{}

func (p *testPayload) PayloadType() marshaler.MetadataPayloadType {
	return marshaler.MetadataPayloadTypeAgent
}

func (p *testPayload) MarshalJSON() ([]byte, error) {
	return []byte("{\"test\": true}"), nil
}

func getTestInventoryPayload(t *testing.T, confOverrides map[string]any) *InventoryPayload {
	i := CreateInventoryPayload(
		config.NewMockWithOverrides(t, confOverrides),
		logmock.New(t),
		serializermock.NewMetricSerializer(t),
		func() marshaler.TypedJSONMarshaler { return &testPayload{} },
		"test.json",
	)
	return &i
}

func TestEnabled(t *testing.T) {
	i := getTestInventoryPayload(t, map[string]any{
		"inventories_enabled": true,
	})

	assert.True(t, i.Enabled)
}

func TestDisabled(t *testing.T) {
	i := getTestInventoryPayload(t, map[string]any{
		"inventories_enabled": false,
	})

	assert.False(t, i.Enabled)
}

func TestDefaultInterval(t *testing.T) {
	i := getTestInventoryPayload(t, nil)

	assert.Equal(t, defaultMinInterval, i.MinInterval)
	assert.Equal(t, defaultMaxInterval, i.MaxInterval)
	assert.Equal(t, 5*time.Second, i.firstRunDelay)
}

func TestProviderSpecificFirstRunDelay(t *testing.T) {
	conf := config.NewMockWithOverrides(t, map[string]any{"inventories_first_run_delay": 3600})
	l := logmock.New(t)
	s := serializermock.NewMetricSerializer(t)
	getPayload := func() marshaler.TypedJSONMarshaler { return &testPayload{} }
	regular := CreateInventoryPayload(conf, l, s, getPayload, "regular.json")
	immediate := CreateInventoryPayload(conf, l, s, getPayload, "immediate.json")
	immediate.SetFirstRunDelay(0)

	assert.Equal(t, time.Hour, regular.firstRunDelay)
	assert.Zero(t, immediate.firstRunDelay)
	assert.Equal(t, time.Duration(3600), conf.GetDuration("inventories_first_run_delay"))
	s.On("SendMetadata", &testPayload{}).Return(nil).Once()
	regular.Collect(t.Context())
	s.AssertNotCalled(t, "SendMetadata", mock.Anything)
	immediate.Collect(t.Context())
	s.AssertNumberOfCalls(t, "SendMetadata", 1)
}

func TestInterval(t *testing.T) {
	i := getTestInventoryPayload(t, map[string]any{
		"inventories_min_interval": 123,
		"inventories_max_interval": 456,
	})

	assert.Equal(t, 123*time.Second, i.MinInterval)
	assert.Equal(t, 456*time.Second, i.MaxInterval)
}

func TestMetadataProvider(t *testing.T) {
	i := getTestInventoryPayload(t, nil)

	i.Enabled = true
	assert.NotNil(t, i.MetadataProvider().Callback)

	i.Enabled = false
	assert.Nil(t, i.MetadataProvider().Callback)
}

func TestFlareProvider(t *testing.T) {
	i := getTestInventoryPayload(t, nil)

	assert.NotNil(t, i.FlareProvider().FlareFiller.Callback)
}

func TestGetAsJSON(t *testing.T) {
	i := getTestInventoryPayload(t, nil)

	i.Enabled = false
	_, err := i.GetAsJSON()
	assert.Error(t, err)
}

func TestFillFlare(t *testing.T) {
	f := helpers.NewFlareBuilderMock(t, false)
	i := getTestInventoryPayload(t, nil)
	flareFiller := i.FlareProvider().FlareFiller.Callback

	i.Enabled = false
	flareFiller(context.Background(), f)
	f.AssertFileExists("metadata", "inventory", "test.json")
	f.AssertFileContent("inventory metadata is disabled", "metadata", "inventory", "test.json")

	i.Enabled = true
	flareFiller(context.Background(), f)
	f.AssertFileExists("metadata", "inventory", "test.json")
	f.AssertFileContent("{\n  \"test\": true\n}", "metadata", "inventory", "test.json")
}

func TestCollectRecentLastCollect(t *testing.T) {
	i := getTestInventoryPayload(t, nil)
	i.LastCollect = time.Now()
	i.createdAt = time.Now().Add(-2 * time.Minute)

	interval := i.Collect(context.Background())
	assert.Equal(t, defaultMinInterval, interval)
	// check that no Payload was send since LastCollect is recent
	i.serializer.(*serializermock.MetricSerializer).AssertExpectations(t)
}

func TestCollectStartupTime(t *testing.T) {
	i := getTestInventoryPayload(t, map[string]any{
		"inventories_first_run_delay": 60,
	})

	// testing collect do not send metadata if hasn't elapsed a minute from createdAt time
	createdAt := time.Now().Add(2 * time.Minute)
	i.createdAt = createdAt

	serializerMock := i.serializer.(*serializermock.MetricSerializer)
	duration := 1 * time.Minute

	interval := i.Collect(context.Background())
	assert.Equal(t, duration-time.Since(createdAt).Round(duration), interval.Round(duration))
	assert.Empty(t, serializerMock.Calls)

	// testing with custom values from configuration
	i = getTestInventoryPayload(t, map[string]any{
		"inventories_first_run_delay": 0,
	})

	// reset serializer mock
	serializerMock = serializermock.NewMetricSerializer(t)

	serializerMock.On(
		"SendMetadata",
		mock.MatchedBy(func(m marshaler.JSONMarshaler) bool {
			if _, ok := m.(*testPayload); !ok {
				return false
			}
			return true
		})).Return(nil)

	i.serializer = serializerMock
	interval = i.Collect(context.Background())
	assert.Equal(t, defaultMinInterval, interval)
	serializerMock.AssertExpectations(t)
}

func TestCollect(t *testing.T) {
	i := getTestInventoryPayload(t, nil)

	// Ensure calls to collect do not fail the check for createdAt
	i.createdAt = time.Now().Add(-2 * time.Minute)

	serializerMock := i.serializer.(*serializermock.MetricSerializer)

	// testing collect with LastCollect > MaxInterval

	serializerMock.On(
		"SendMetadata",
		mock.MatchedBy(func(m marshaler.JSONMarshaler) bool {
			if _, ok := m.(*testPayload); !ok {
				return false
			}
			return true
		})).Return(nil)

	// Make sure the minInterval between two payload has expired
	i.LastCollect = time.Now().Add(-1 * time.Hour)

	now := time.Now()
	interval := i.Collect(context.Background())
	assert.Equal(t, defaultMinInterval, interval)
	assert.False(t, i.LastCollect.Before(now))
	i.serializer.(*serializermock.MetricSerializer).AssertExpectations(t)

	// testing collect with LastCollect between MinInterval and MaxInterval

	// reset serializer mock and test that a new call to Collect doesn't trigger a new payload
	serializerMock = serializermock.NewMetricSerializer(t)
	i.serializer = serializerMock

	i.LastCollect = time.Now().Add(-i.MinInterval + 1*time.Second)
	i.Collect(context.Background())
	i.serializer.(*serializermock.MetricSerializer).AssertExpectations(t)

	// testing collect with LastCollect between MinInterval and MaxInterval with forceRefresh being trigger

	i.Refresh()
	assert.True(t, i.forceRefresh.Load())

	serializerMock.On(
		"SendMetadata",
		mock.MatchedBy(func(m marshaler.JSONMarshaler) bool {
			if _, ok := m.(*testPayload); !ok {
				return false
			}
			return true
		})).Return(nil)

	i.Collect(context.Background())
	i.serializer.(*serializermock.MetricSerializer).AssertExpectations(t)
	assert.False(t, i.forceRefresh.Load())
}

func TestSubmitBypassesCollectionDelays(t *testing.T) {
	for _, tt := range []struct {
		name          string
		firstRunDelay int
	}{
		{name: "startup delay", firstRunDelay: 3600},
		{name: "recent collection"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			i := getTestInventoryPayload(t, map[string]any{
				"inventories_enabled":         true,
				"inventories_first_run_delay": tt.firstRunDelay,
			})
			i.LastCollect = time.Now()
			serializerMock := i.serializer.(*serializermock.MetricSerializer)
			i.Collect(context.Background())
			serializerMock.AssertNotCalled(t, "SendMetadata", mock.Anything)

			serializerMock.On("SendMetadata", &testPayload{}).Return(nil).Twice()
			for range 2 {
				i.Refresh()
				before := time.Now()
				assert.NoError(t, i.Submit())
				assert.False(t, i.LastCollect.Before(before))
				assert.False(t, i.LastCollect.After(time.Now()))
				assert.False(t, i.RefreshTriggered())
			}
			serializerMock.AssertNumberOfCalls(t, "SendMetadata", 2)
			i.Collect(context.Background())
			serializerMock.AssertNumberOfCalls(t, "SendMetadata", 2)
		})
	}
}

func TestSubmitSkippedWithoutCollectionOrSerializer(t *testing.T) {
	for _, tt := range []struct {
		name       string
		enabled    bool
		serializer bool
		wantErr    string
	}{
		{name: "disabled", serializer: true, wantErr: "inventory metadata is disabled"},
		{name: "missing serializer", enabled: true, wantErr: "inventory serializer is nil"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			i := getTestInventoryPayload(t, map[string]any{"inventories_enabled": tt.enabled})
			i.getPayload = func() marshaler.TypedJSONMarshaler {
				t.Fatal("skipped submission must not build a payload")
				return nil
			}
			if !tt.serializer {
				i.serializer = nil
			}
			lastCollect := time.Now().Add(-time.Hour)
			i.LastCollect = lastCollect
			i.forceRefresh.Store(true)
			assert.EqualError(t, i.Submit(), tt.wantErr)
			assert.Equal(t, lastCollect, i.LastCollect)
			assert.True(t, i.forceRefresh.Load())
			if !tt.enabled {
				assert.Nil(t, i.MetadataProvider().Callback)
				i.serializer.(*serializermock.MetricSerializer).AssertNotCalled(t, "SendMetadata", mock.Anything)
			}
		})
	}
}

func TestSubmitRefreshAndScheduledCollection(t *testing.T) {
	i := getTestInventoryPayload(t, map[string]any{"inventories_first_run_delay": 0})
	serializerMock := i.serializer.(*serializermock.MetricSerializer)
	serializerMock.On("SendMetadata", &testPayload{}).Return(nil).Times(3)

	i.Refresh()
	assert.NoError(t, i.Submit())
	assert.False(t, i.RefreshTriggered())
	assert.Equal(t, i.MinInterval, i.Collect(context.Background()))
	serializerMock.AssertNumberOfCalls(t, "SendMetadata", 1)

	i.Refresh()
	assert.Equal(t, i.MinInterval, i.Collect(context.Background()))
	assert.False(t, i.RefreshTriggered())
	serializerMock.AssertNumberOfCalls(t, "SendMetadata", 2)

	i.LastCollect = time.Now().Add(-i.MaxInterval)
	assert.Equal(t, i.MinInterval, i.Collect(context.Background()))
	serializerMock.AssertNumberOfCalls(t, "SendMetadata", 3)
}

func TestSubmitPreservesRefreshTriggeredWhileBuildingPayload(t *testing.T) {
	i := getTestInventoryPayload(t, map[string]any{"inventories_first_run_delay": 0})
	serializerMock := i.serializer.(*serializermock.MetricSerializer)
	serializerMock.On("SendMetadata", &testPayload{}).Return(nil).Twice()
	i.getPayload = func() marshaler.TypedJSONMarshaler {
		i.Refresh()
		return &testPayload{}
	}
	assert.NoError(t, i.Submit())
	assert.True(t, i.RefreshTriggered())

	i.getPayload = func() marshaler.TypedJSONMarshaler { return &testPayload{} }
	i.Collect(context.Background())
	assert.False(t, i.RefreshTriggered())
	serializerMock.AssertNumberOfCalls(t, "SendMetadata", 2)
}

func TestSubmitEmptyPayloadAndSerializerError(t *testing.T) {
	for _, tt := range []struct {
		name         string
		emptyPayload bool
		sendError    error
		wantErr      string
	}{
		{name: "empty payload", emptyPayload: true, wantErr: "inventory payload is nil"},
		{name: "serializer error", sendError: errors.New("submission failed"), wantErr: "unable to submit inventories payload: submission failed"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			i := getTestInventoryPayload(t, map[string]any{"inventories_first_run_delay": 0})
			serializerMock := i.serializer.(*serializermock.MetricSerializer)
			if tt.emptyPayload {
				i.getPayload = func() marshaler.TypedJSONMarshaler { return nil }
			} else {
				serializerMock.On("SendMetadata", &testPayload{}).Return(tt.sendError).Once()
			}
			i.Refresh()
			before := time.Now()
			err := i.Submit()
			assert.EqualError(t, err, tt.wantErr)
			if tt.sendError != nil {
				assert.ErrorIs(t, err, tt.sendError)
			}
			assert.False(t, i.LastCollect.Before(before))
			assert.False(t, i.RefreshTriggered())
			lastCollect := i.LastCollect
			i.Collect(context.Background())
			assert.Equal(t, lastCollect, i.LastCollect)
			if tt.emptyPayload {
				serializerMock.AssertNotCalled(t, "SendMetadata", mock.Anything)
			} else {
				serializerMock.AssertNumberOfCalls(t, "SendMetadata", 1)
			}

			i.getPayload = func() marshaler.TypedJSONMarshaler { return &testPayload{} }
			serializerMock.On("SendMetadata", &testPayload{}).Return(nil).Once()
			i.Refresh()
			i.Collect(context.Background())
			assert.False(t, i.RefreshTriggered())
			serializerMock.AssertExpectations(t)
		})
	}
}

func TestCollectRetainsFullAgentTiming(t *testing.T) {
	// The largest jitter draw keeps the next payload MaxInterval after an unscheduled one.
	stubRandFloat(t, 1)
	synctest.Test(t, func(t *testing.T) {
		i := getTestInventoryPayload(t, map[string]any{
			"inventories_first_run_delay": 60,
			"inventories_min_interval":    10,
			"inventories_max_interval":    30,
		})
		s := i.serializer.(*serializermock.MetricSerializer)
		s.On("SendMetadata", &testPayload{}).Return(nil).Times(3)
		assert.Equal(t, time.Minute, i.Collect(t.Context()))
		assert.Empty(t, s.Calls)
		time.Sleep(time.Minute)
		assert.Equal(t, 10*time.Second, i.Collect(t.Context()))
		s.AssertNumberOfCalls(t, "SendMetadata", 1)
		for range 2 {
			time.Sleep(10 * time.Second)
			i.Collect(t.Context())
			s.AssertNumberOfCalls(t, "SendMetadata", 1)
		}
		time.Sleep(10 * time.Second)
		i.Collect(t.Context())
		s.AssertNumberOfCalls(t, "SendMetadata", 2)
		i.Refresh()
		time.Sleep(10 * time.Second)
		i.Collect(t.Context())
		s.AssertNumberOfCalls(t, "SendMetadata", 3)
	})
}

// stubRandFloat makes randFloat return r for the rest of the test.
func stubRandFloat(t *testing.T, r float64) {
	t.Helper()
	previous := randFloat
	randFloat = func() float64 { return r }
	t.Cleanup(func() { randFloat = previous })
}

func expectSendMetadata(i *InventoryPayload) {
	i.serializer.(*serializermock.MetricSerializer).On("SendMetadata", mock.Anything).Return(nil)
}

func TestScheduleNext(t *testing.T) {
	i := getTestInventoryPayload(t, nil)
	assert.Equal(t, i.MaxInterval, i.dueInterval(), "MaxInterval until a payload is scheduled")

	for _, r := range []float64{0, 0.5, 0.999} {
		stubRandFloat(t, r)

		i.scheduleNext(false)
		assert.Equal(t, i.MinInterval+time.Duration(r*float64(i.MaxInterval-i.MinInterval)), i.dueInterval(),
			"after an unscheduled payload, anywhere between MinInterval and MaxInterval")

		i.scheduleNext(true)
		assert.Equal(t, i.MaxInterval-time.Duration(r*scheduledJitter*float64(i.MaxInterval)), i.dueInterval(),
			"after a scheduled payload, MaxInterval minus up to scheduledJitter")
	}
}

func TestCollectJittersTheNextPayload(t *testing.T) {
	stubRandFloat(t, 0.5)
	i := getTestInventoryPayload(t, nil)
	i.createdAt = time.Now().Add(-2 * time.Minute)
	expectSendMetadata(i)
	sent := func() int { return len(i.serializer.(*serializermock.MetricSerializer).Calls) }

	// The first payload is unscheduled: the next one is due halfway between MinInterval and MaxInterval.
	i.Collect(context.Background())
	require.Equal(t, 1, sent())
	unscheduled := i.MinInterval + (i.MaxInterval-i.MinInterval)/2
	assert.Equal(t, unscheduled, i.dueInterval())

	i.LastCollect = time.Now().Add(-unscheduled + time.Second)
	i.Collect(context.Background())
	assert.Equal(t, 1, sent(), "not due yet")

	// A scheduled payload: the next one is due after MaxInterval minus half of scheduledJitter.
	i.LastCollect = time.Now().Add(-unscheduled - time.Second)
	i.Collect(context.Background())
	require.Equal(t, 2, sent())
	assert.Equal(t, i.MaxInterval-time.Duration(0.5*scheduledJitter*float64(i.MaxInterval)), i.dueInterval())

	// A refresh is unscheduled again, like the first payload.
	i.Refresh()
	i.Collect(context.Background())
	require.Equal(t, 3, sent())
	assert.Equal(t, unscheduled, i.dueInterval())
}

func TestSubmitJittersTheNextPayload(t *testing.T) {
	stubRandFloat(t, 0.25)
	i := getTestInventoryPayload(t, nil)
	expectSendMetadata(i)
	i.nextInterval = i.MaxInterval

	require.NoError(t, i.Submit())
	assert.Equal(t, i.MinInterval+(i.MaxInterval-i.MinInterval)/4, i.dueInterval())
}

// TestScheduleNextSpreadsAFleet checks that agents sending their first payload at the same time send their next one
// spread over the whole interval rather than in lockstep.
func TestScheduleNextSpreadsAFleet(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	previous := randFloat
	randFloat = rng.Float64
	t.Cleanup(func() { randFloat = previous })

	const agents = 1000
	i := getTestInventoryPayload(t, nil)
	perMinute := make(map[time.Duration]int)
	for range agents {
		i.scheduleNext(false)
		require.GreaterOrEqual(t, i.dueInterval(), i.MinInterval)
		require.LessOrEqual(t, i.dueInterval(), i.MaxInterval)
		perMinute[i.dueInterval().Truncate(time.Minute)]++
	}
	minutes := int((i.MaxInterval - i.MinInterval) / time.Minute)
	assert.Len(t, perMinute, minutes, "every minute of the interval gets payloads")
	for minute, n := range perMinute {
		assert.Less(t, n, 2*agents/minutes, "minute %v gets about its share, not the whole fleet", minute)
	}
}

func TestCollectRegistersRefreshWithSizeGuard(t *testing.T) {
	i := getTestInventoryPayload(t, nil)
	i.createdAt = time.Now().Add(-2 * time.Minute)
	i.LastCollect = time.Now().Add(-1 * time.Hour)
	i.serializer.(*serializermock.MetricSerializer).On("SendMetadata", mock.Anything).Return(nil).Once()

	i.Collect(context.Background())
	require.False(t, i.RefreshTriggered())

	// the serializer asks for a new send of a payload rejected for its size
	require.True(t, sizeguard.DefaultRefreshers.Request(marshaler.MetadataPayloadTypeAgent))
	assert.True(t, i.RefreshTriggered())
}
