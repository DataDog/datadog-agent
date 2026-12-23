// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package resources

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/gpu/topology/nvswitchproc"
)

func TestFabricSwitchProviderPublishesAndPreservesStateOnFailure(t *testing.T) {
	phys0, phys1 := int32(0), int32(1)
	switches := []nvswitchproc.Switch{
		{
			PCIBusID:    "0000:cf:00.0",
			UUID:        "SWX-179F3529-BB47-9286-9084-5EFCD1CD5E00",
			BIOSVersion: "96.10.6d.00.01",
			PhysicalID:  &phys0,
		},
		{
			PCIBusID:    "0000:d0:00.0",
			UUID:        "SWX-BB65237F-7D01-C545-06B8-C78A6C366DD2",
			BIOSVersion: "96.10.6d.00.01",
			PhysicalID:  &phys1,
		},
	}
	var readErr error
	p := newTestPublisher(t)
	p.hostnameFn = func(context.Context) (string, error) { return "canonical-host", nil }
	sp, err := newFabricSwitchProviderWithReader(p.Options(), func() ([]nvswitchproc.Switch, error) {
		if readErr != nil {
			return nil, readErr
		}
		return switches, nil
	})
	require.NoError(t, err)
	p.RegisterProvider(PriorityFabricSwitch, sp)

	sender := &recordingSender{}
	now := time.Unix(1700000000, 0)
	require.NoError(t, p.Publish(now, sender))
	require.Len(t, sender.payloads, 2)

	ev, fields := decodeEvent(t, sender.payloads[0])
	require.Equal(t, TypeFabricSwitch, ev.Resource.Type)
	require.Equal(t, "swx-179f3529-bb47-9286-9084-5efcd1cd5e00", ev.Resource.Key)
	require.Equal(t, "canonical-host", fields["hostname"])
	require.Equal(t, "swx-179f3529-bb47-9286-9084-5efcd1cd5e00", fields["id"])
	require.Equal(t, "nvswitch_uuid", fields["identity_kind"])
	require.Equal(t, "0000:cf:00.0", fields["pci_bus_id"])
	require.Equal(t, "96.10.6d.00.01", fields["firmware_version"])
	require.Equal(t, float64(0), fields["physical_id"])

	// A failed /proc read returns Healthy: false (complete=false), so nothing is
	// emitted and prior refresh state is preserved.
	sender.payloads = nil
	readErr = errors.New("permission denied")
	err = p.Publish(now.Add(p.Options().RefreshInterval/2), sender)
	require.Error(t, err)
	require.Empty(t, sender.payloads)

	// Recovery within refresh interval does not re-send unchanged switches because
	// refresh state was preserved across the failed scan.
	readErr = nil
	require.NoError(t, p.Publish(now.Add(p.Options().RefreshInterval/2+time.Second), sender))
	require.Empty(t, sender.payloads)
}

func TestFabricSwitchProviderEmptyWhenNoSwitchesVisible(t *testing.T) {
	p := newTestPublisher(t)
	p.hostnameFn = func(context.Context) (string, error) { return "canonical-host", nil }
	sp, err := newFabricSwitchProviderWithReader(p.Options(), func() ([]nvswitchproc.Switch, error) {
		return nil, nil
	})
	require.NoError(t, err)
	p.RegisterProvider(PriorityFabricSwitch, sp)

	sender := &recordingSender{}
	require.NoError(t, p.Publish(time.Unix(1700000000, 0), sender))
	require.Empty(t, sender.payloads)
}

func TestFabricSwitchProviderSharesScanAcrossSwitchesByBDF(t *testing.T) {
	reads := 0
	p := newTestPublisher(t)
	p.hostnameFn = func(context.Context) (string, error) { return "canonical-host", nil }
	sp, err := newFabricSwitchProviderWithReader(p.Options(), func() ([]nvswitchproc.Switch, error) {
		reads++
		return []nvswitchproc.Switch{{
			PCIBusID: "0000:cf:00.0",
			UUID:     "SWX-179F3529-BB47-9286-9084-5EFCD1CD5E00",
		}}, nil
	})
	require.NoError(t, err)
	p.RegisterProvider(PriorityFabricSwitch, sp)

	now := time.Unix(1700000000, 0)
	byBDF, err := sp.SwitchesByBDF(now)
	require.NoError(t, err)
	require.Equal(t, map[string]string{"0000:cf:00.0": "swx-179f3529-bb47-9286-9084-5efcd1cd5e00"}, byBDF)
	require.Equal(t, 1, reads)

	// Publishing at the same interval reuses the cached /proc scan.
	sender := &recordingSender{}
	require.NoError(t, p.Publish(now.Add(time.Second), sender))
	require.Len(t, sender.payloads, 1)
	require.Equal(t, 1, reads)

	// Advancing past RefreshInterval triggers a fresh /proc scan.
	_, err = sp.SwitchesByBDF(now.Add(p.Options().RefreshInterval))
	require.NoError(t, err)
	require.Equal(t, 2, reads)
}
