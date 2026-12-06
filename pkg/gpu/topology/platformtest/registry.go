// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux && nvml

package platformtest

import (
	"fmt"
	"regexp"
	"sync"
)

// platformNamePattern is what a platform name may look like: it names bundle
// directories and subtests.
var platformNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]*$`)

var registry = struct {
	sync.Mutex
	builders map[string]func() *Platform
}{builders: map[string]func() *Platform{}}

// Register adds a synthetic platform. Platform files call it from init; the
// name must be unique and match the platform's Name.
func Register(name string, build func() *Platform) {
	registry.Lock()
	defer registry.Unlock()
	if _, ok := registry.builders[name]; ok {
		panic(fmt.Sprintf("platformtest: platform %q registered twice", name))
	}
	if !platformNamePattern.MatchString(name) {
		panic(fmt.Sprintf("platformtest: platform name %q must match %s", name, platformNamePattern))
	}
	registry.builders[name] = build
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
	registry.Lock()
	defer registry.Unlock()
	if len(registry.builders) == 0 {
		panic("platformtest: no platform registered")
	}
	all := make(map[string]*Platform, len(registry.builders))
	for name, build := range registry.builders {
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
	registry.Lock()
	build, ok := registry.builders[name]
	registry.Unlock()
	if !ok {
		return nil, false
	}
	return build(), true
}
