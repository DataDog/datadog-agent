// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && nvml

package resources

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/gpu/safenvml"
	ddnvmltestutil "github.com/DataDog/datadog-agent/pkg/gpu/safenvml/testutil"
)

func TestDeviceProviderPublishesAndCachesPerTimestamp(t *testing.T) {
	ddnvmltestutil.SetupMockNVML(t)
	cache := safenvml.NewDeviceCache()
	require.NoError(t, cache.Refresh())
	expected, err := cache.AllPhysicalDevices()
	require.NoError(t, err)
	require.NotEmpty(t, expected)

	p := newTestPublisher(t)
	hostnameCalls := 0
	p.hostnameFn = func(context.Context) (string, error) {
		hostnameCalls++
		return "canonical-host", nil
	}
	dp, err := NewDeviceProvider(cache, p.Options())
	require.NoError(t, err)
	collectCalls := 0
	origCollect := dp.collect
	dp.BaseProvider.collect = func(now time.Time, host string) ([]Resource, bool, error) {
		collectCalls++
		return origCollect(now, host)
	}
	p.RegisterProvider(PriorityGPUDevice, dp)

	sender := &recordingSender{}
	now := time.Unix(1700000000, 0)
	require.NoError(t, p.Publish(now, sender))
	require.Len(t, sender.payloads, len(expected))
	require.Equal(t, 1, hostnameCalls, "hostname should be resolved once per Publish run")
	require.Equal(t, 1, collectCalls, "snapshot should be collected once per timestamp")

	for _, payload := range sender.payloads {
		ev, fields := decodeEvent(t, payload)
		require.Equal(t, TypeGPUDevice, ev.Resource.Type)
		require.Equal(t, "canonical-host", fields["hostname"])
	}
}

func TestPublisherRejectsEmptyHostnameWithoutPruning(t *testing.T) {
	ddnvmltestutil.SetupMockNVML(t)
	cache := safenvml.NewDeviceCache()
	require.NoError(t, cache.Refresh())
	expected, err := cache.AllPhysicalDevices()
	require.NoError(t, err)
	require.NotEmpty(t, expected)

	p := newTestPublisher(t)
	host := "canonical-host"
	p.hostnameFn = func(context.Context) (string, error) { return host, nil }
	dp, err := NewDeviceProvider(cache, p.Options())
	require.NoError(t, err)
	p.RegisterProvider(PriorityGPUDevice, dp)

	sender := &recordingSender{}
	now := time.Unix(1700000000, 0)
	require.NoError(t, p.Publish(now, sender))
	require.Len(t, sender.payloads, len(expected))

	host = "   "
	err = p.Publish(now.Add(time.Second), sender)
	require.ErrorContains(t, err, "hostname is empty")
	require.Len(t, sender.payloads, len(expected))
	require.Len(t, dp.last, len(expected), "failed hostname resolution must preserve prior state")

	host = "canonical-host"
	require.NoError(t, p.Publish(now.Add(2*time.Second), sender))
	require.Len(t, sender.payloads, len(expected), "unchanged devices remain deduped on recovery")
	require.NoError(t, p.Publish(now.Add(5*time.Minute), sender))
	require.Len(t, sender.payloads, 2*len(expected), "refreshes normally once refresh interval elapses")
}
