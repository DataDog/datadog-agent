// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build linux

package platformtest

import (
	"fmt"
	"sort"
	"sync"
)

// Builder constructs a fresh synthetic Bundle for a platform.
type Builder func() *Bundle

var (
	registryMu sync.RWMutex
	registry   = make(map[string]Builder)
)

// Register registers a named synthetic platform builder.
func Register(name string, builder Builder) {
	registryMu.Lock()
	defer registryMu.Unlock()
	if _, exists := registry[name]; exists {
		panic(fmt.Sprintf("platformtest: duplicate platform %q", name))
	}
	registry[name] = builder
}

// All returns a fresh Bundle for every registered synthetic platform, keyed by name.
func All() map[string]*Bundle {
	registryMu.RLock()
	defer registryMu.RUnlock()
	out := make(map[string]*Bundle, len(registry))
	for name, builder := range registry {
		b := builder()
		if b.Name == "" {
			b.Name = name
		}
		out[name] = b
	}
	return out
}

// Get returns a fresh Bundle for the named synthetic platform.
func Get(name string) (*Bundle, bool) {
	registryMu.RLock()
	defer registryMu.RUnlock()
	builder, ok := registry[name]
	if !ok {
		return nil, false
	}
	b := builder()
	if b.Name == "" {
		b.Name = name
	}
	return b, true
}

// Names returns all registered platform names in sorted order.
func Names() []string {
	registryMu.RLock()
	defer registryMu.RUnlock()
	names := make([]string, 0, len(registry))
	for name := range registry {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}
