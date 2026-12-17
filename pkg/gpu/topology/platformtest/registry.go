// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && nvml

package platformtest

import "fmt"

func platformBuilders() map[string]func() *Platform {
	return map[string]func() *Platform{
		"gb200-nvl72":          GB200NVL72,
		"gb200-nvl72-degraded": GB200NVL72Degraded,
		"hgx-b200":             HGXB200,
		"hgx-h100":             HGXH100,
		"hgx-a100":             HGXA100,
		"azure-a10-vgpu":       AzureA10VGPU,
		"gcp-l4":               GCPL4,
	}
}

// All returns a fresh copy of every registered platform, by name. Platform
// tests range over it:
//
//	for name, p := range platformtest.All() {
//		t.Run(name, func(t *testing.T) { ... })
//	}
//
// All panics when nothing is registered, so a platform test can never pass by
// looping zero times.
func All() map[string]*Platform {
	builders := platformBuilders()
	if len(builders) == 0 {
		panic("platformtest: no platform registered")
	}
	all := make(map[string]*Platform, len(builders))
	for name, build := range builders {
		p := build()
		if p.Name != name {
			panic(fmt.Sprintf("platformtest: platform registered as %q is named %q", name, p.Name))
		}
		all[name] = p
	}
	return all
}

// Get returns a fresh copy of one registered platform.
func Get(name string) (*Platform, bool) {
	build, ok := platformBuilders()[name]
	if !ok {
		return nil, false
	}
	return build(), true
}
