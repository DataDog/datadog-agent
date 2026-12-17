// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && nvml && test

package platformtest

import (
	"slices"
	"testing"
	"time"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/gpu/resources"
	"github.com/DataDog/datadog-agent/pkg/gpu/safenvml"
)

type mokkaObserved struct {
	Devices  []mokkaDeviceObserved
	Peerings map[string]resources.Peering
}

type mokkaDeviceObserved struct {
	Index           int
	UUID            string
	NVLinkLinkCount int
}

func observeDevices(devices []safenvml.Device) mokkaObserved {
	obs := mokkaObserved{
		Peerings: resources.NewPeeringScanner(time.Hour).Scan(time.Now(), devices),
	}
	for _, dev := range devices {
		info := dev.GetDeviceInfo()
		nvlinkCount := 0
		if phys, ok := dev.(*safenvml.PhysicalDevice); ok {
			nvlinkCount = phys.NVLinkLinkCount
		}
		obs.Devices = append(obs.Devices, mokkaDeviceObserved{
			Index:           info.Index,
			UUID:            info.UUID,
			NVLinkLinkCount: nvlinkCount,
		})
	}
	return obs
}

// mokkaVariants are the mutations of p TestMokka replays, by name.
func mokkaVariants(p *Platform) map[string][]Mutator {
	variants := map[string][]Mutator{
		"as built": nil,
	}
	if len(p.GPUs) > 1 {
		variants["device removed"] = []Mutator{WithDeviceRemoved(len(p.GPUs) - 1)}
	}
	if port := slices.IndexFunc(p.GPUs[0].Links, func(l Link) bool { return l.RemoteType.Ret == nvml.SUCCESS }); port >= 0 {
		variants["link down"] = []Mutator{WithLinkDown(0, port)}
	}
	// A GPU with no link next to linked ones, which Mokka must not link.
	last := len(p.GPUs) - 1
	for port := range p.GPUs[last].Links {
		variants["isolated GPU"] = append(variants["isolated GPU"], WithLinkDown(last, port))
	}
	return variants
}

// TestMokka checks that every platform round-trips builder -> Mokka profile
// -> Mokka's Go engine -> readers: what the readers observe from Mokka
// matches SetupMockNVML replaying MokkaAnswers.
func TestMokka(t *testing.T) {
	for name, p := range All() {
		for variant, mutators := range mokkaVariants(p) {
			t.Run(name+"/"+variant, func(t *testing.T) {
				mutated, err := Apply(p, mutators...)
				require.NoError(t, err)

				ReplayMokka(t, mutated)
				cache := safenvml.NewDeviceCache()
				require.NoError(t, cache.Refresh())
				mokkaDevices, err := cache.AllPhysicalDevices()
				require.NoError(t, err)
				slices.SortFunc(mokkaDevices, func(a, b safenvml.Device) int {
					return a.GetDeviceInfo().Index - b.GetDeviceInfo().Index
				})
				got := observeDevices(mokkaDevices)

				_, mockDevices := replayedDevices(t, MokkaAnswers(mutated))
				want := observeDevices(mockDevices)
				assert.Equal(t, want, got)
			})
		}
	}
}
