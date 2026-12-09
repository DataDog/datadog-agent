// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && nvml && test

package platformtest

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/NVIDIA/go-nvml/pkg/nvml"
	"github.com/bazelbuild/rules_go/go/runfiles"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DataDog/datadog-agent/pkg/gpu/resources"
	"github.com/DataDog/datadog-agent/pkg/gpu/safenvml"
)

const (
	// mokkaLibEnv is the runfiles path of Mokka's library, set by BUILD.bazel.
	mokkaLibEnv = "PLATFORMTEST_MOKKA_LIB"
	// mokkaPlatformEnv and mokkaObservedEnv tell TestMokkaChild which platform
	// to replay and where to write what the readers observed.
	mokkaPlatformEnv = "PLATFORMTEST_MOKKA_PLATFORM"
	mokkaVariantEnv  = "PLATFORMTEST_MOKKA_VARIANT"
	mokkaObservedEnv = "PLATFORMTEST_MOKKA_OBSERVED"
)

type mokkaObserved struct {
	Devices  []mokkaDeviceObserved        `json:"devices"`
	Peerings map[string]resources.Peering `json:"peerings"`
}

type mokkaDeviceObserved struct {
	Index           int    `json:"index"`
	UUID            string `json:"uuid"`
	NVLinkLinkCount int    `json:"nvlink_link_count"`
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
		"as built":       nil,
		"device removed": {WithDeviceRemoved(len(p.GPUs) - 1)},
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

// mokkaVariant returns the named variant of the named platform.
func mokkaVariant(t *testing.T, name, variant string) *Platform {
	p, ok := Get(name)
	require.True(t, ok, "no platform %q", name)
	mutators, ok := mokkaVariants(p)[variant]
	require.True(t, ok, "no variant %q", variant)
	p, err := Apply(p, mutators...)
	require.NoError(t, err)
	return p
}

// TestMokka checks that every platform round-trips builder -> Mokka profile
// -> Mokka's libnvidia-ml.so -> readers: what the readers observe from Mokka
// matches SetupMockNVML replaying MokkaAnswers. Each platform runs in a child
// process, which loads the library once.
func TestMokka(t *testing.T) {
	lib := mokkaLibrary(t)
	for name, p := range All() {
		for variant := range mokkaVariants(p) {
			t.Run(name+"/"+variant, func(t *testing.T) {
				p := mokkaVariant(t, name, variant)
				dir := t.TempDir()
				profile, err := MokkaProfile(p)
				require.NoError(t, err)
				profilePath := filepath.Join(dir, "profile.yaml")
				require.NoError(t, os.WriteFile(profilePath, profile, 0o644))
				obsPath := filepath.Join(dir, "observed.json")
				cmd := exec.Command(os.Args[0], "-test.run=^TestMokkaChild$", "-test.v")
				cmd.Env = append(os.Environ(),
					"MOCK_NVML_DEBUG=1",
					MokkaProfileEnv+"="+profilePath,
					mokkaLibEnv+"="+lib,
					mokkaPlatformEnv+"="+name,
					mokkaVariantEnv+"="+variant,
					mokkaObservedEnv+"="+obsPath,
				)
				output, err := cmd.CombinedOutput()
				require.NoError(t, err, "replaying through Mokka:\n%s", output)
				got, err := os.ReadFile(obsPath)
				require.NoError(t, err, "child output:\n%s", output)

				_, devices := replayedDevices(t, MokkaAnswers(p))
				want, err := json.Marshal(observeDevices(devices))
				require.NoError(t, err)
				assert.JSONEq(t, string(want), string(got), "child output:\n%s", output)
			})
		}
	}
}

// TestMokkaChild is TestMokka's child process, and does nothing otherwise.
func TestMokkaChild(t *testing.T) {
	name := os.Getenv(mokkaPlatformEnv)
	if name == "" {
		return
	}
	ReplayMokka(t, mokkaVariant(t, name, os.Getenv(mokkaVariantEnv)), os.Getenv(mokkaLibEnv))

	cache := safenvml.NewDeviceCache()
	require.NoError(t, cache.Refresh())
	devices, err := cache.AllPhysicalDevices()
	require.NoError(t, err)
	slices.SortFunc(devices, func(a, b safenvml.Device) int {
		return a.GetDeviceInfo().Index - b.GetDeviceInfo().Index
	})
	obs, err := json.Marshal(observeDevices(devices))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(os.Getenv(mokkaObservedEnv), obs, 0o644))
}

// mokkaLibrary returns the path of the library //deps/mokka builds.
func mokkaLibrary(t *testing.T) string {
	location := os.Getenv(mokkaLibEnv)
	require.NotEmpty(t, location, "%s is unset: run the test with Bazel, which builds //deps/mokka", mokkaLibEnv)
	lib, err := runfiles.Rlocation(location)
	require.NoError(t, err)
	return lib
}
