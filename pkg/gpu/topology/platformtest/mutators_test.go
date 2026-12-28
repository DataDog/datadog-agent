// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && nvml && test

package platformtest

import (
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/gpu/resources"
)

func TestMutators(t *testing.T) {
	for name, p := range All() {
		t.Run(name+"/link down", func(t *testing.T) {
			port := slices.IndexFunc(p.GPUs[0].Links, func(l Link) bool { return l.RemoteType.Ret == nvml.SUCCESS })
			require.GreaterOrEqual(t, port, 0, "GPU 0 has no connected port")
			original := p.GPUs[0].Links[port]

			_, beforeDevices := replayedDevices(t, p)
			beforePeerings := resources.NewPeeringScanner(time.Hour).Scan(time.Now(), beforeDevices)

			r := Replay(t, p, WithLinkDown(0, port))
			assert.Equal(t, nvml.FEATURE_DISABLED, r.Platform.GPUs[0].Links[port].State.Value)
			assert.Equal(t, original, p.GPUs[0].Links[port], "the original platform must not change")

			// PeeringScanner reads GetNvLinkRemoteDeviceType rather than
			// GetNvLinkState, so a down link with intact remote info is still
			// reported.
			_, afterDevices := replayedDevices(t, r.Platform)
			afterPeerings := resources.NewPeeringScanner(time.Hour).Scan(time.Now(), afterDevices)
			uuid0 := strings.ToLower(p.GPUs[0].UUID.Value)
			assert.Equal(t,
				len(beforePeerings[uuid0].GPUPeers)+len(beforePeerings[uuid0].Links),
				len(afterPeerings[uuid0].GPUPeers)+len(afterPeerings[uuid0].Links),
			)
		})

		for _, removed := range []int{0, len(p.GPUs) - 1} {
			t.Run(name+"/device removed "+strconv.Itoa(removed), func(t *testing.T) {
				r, devices := replayedDevices(t, p, WithDeviceRemoved(removed))
				require.Len(t, devices, len(p.GPUs)-1)
				removedUUID := p.GPUs[removed].UUID.Value
				for _, device := range devices {
					assert.NotEqual(t, removedUUID, device.GetDeviceInfo().UUID)
				}
				_, ok := r.Platform.Sys.Get(path.Join("bus/pci/devices", BusID(p.GPUs[removed].PCI.Value)))
				assert.False(t, ok, "the removed GPU's sysfs entry must be gone")

				peerings := resources.NewPeeringScanner(time.Hour).Scan(time.Now(), devices)
				assert.NotContains(t, peerings, strings.ToLower(removedUUID))
			})
		}
	}
}

// TestDeviceRemovedLeavesDanglingLinks checks that removing a GPU keeps its
// peers' direct links, which then land on a GPU the agent cannot see, as when
// a GPU falls off the bus.
func TestDeviceRemovedLeavesDanglingLinks(t *testing.T) {
	b := NewBuilder("direct-links")
	rc := b.RootComplex("0000:00", 0)
	for i := range 3 {
		b.GPU(rc, fmt.Sprintf("0000:%02x:00.0", i+1),
			WithUUID(fmt.Sprintf("GPU-%d", i)),
			WithArchitecture(nvml.DEVICE_ARCH_AMPERE),
			WithPorts(3),
			WithNVLinkVersion(4),
		)
	}
	b.NVLink(0, 0, 1, 0)
	b.NVLink(0, 1, 1, 1)
	b.NVLink(1, 2, 2, 0)
	p := b.Build()

	_, devices := replayedDevices(t, p, WithDeviceRemoved(1))
	require.Len(t, devices, 2)

	peerings := resources.NewPeeringScanner(time.Hour).Scan(time.Now(), devices)
	for i, wantLinks := range []int{2, 1} {
		uuid := strings.ToLower(devices[i].GetDeviceInfo().UUID)
		assert.Empty(t, peerings[uuid].GPUPeers, "GPU %d", i)
		assert.Len(t, peerings[uuid].Links, wantLinks, "GPU %d", i)
		for _, link := range peerings[uuid].Links {
			assert.Empty(t, link.RemoteGPUUUID, "GPU %d", i)
		}
	}
}

func TestMutatorErrors(t *testing.T) {
	p, ok := Get("hgx-h100")
	require.True(t, ok)

	_, err := Apply(p, WithLinkDown(-1, 0))
	require.Error(t, err)
	_, err = Apply(p, WithLinkDown(0, 999))
	require.Error(t, err)
	_, err = Apply(p, WithDeviceRemoved(99))
	require.Error(t, err)
}
