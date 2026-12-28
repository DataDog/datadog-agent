// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package provider

import (
	"errors"
	"maps"
	"slices"
	"sync"

	"github.com/DataDog/datadog-agent/pkg/config/model"
	"github.com/DataDog/datadog-agent/pkg/util/log"
)

// ErrPermaFail is returned by a Constructor when its CNI will never run on
// this node, so that it is not tried again.
var ErrPermaFail = errors.New("permanent failure")

// Factory creates the provider of a CNI.
type Factory struct {
	// Name is the CNI's name, the value of the cni tag, e.g. "cilium".
	Name string
	// DisplayName is the CNI's name for people, e.g. "Cilium".
	DisplayName string
	// Constructor returns the provider when its CNI runs on this node. Any
	// error means it does not, and the constructor is tried again later, as
	// a CNI can start after the Agent; ErrPermaFail means it never will.
	Constructor func(cfg model.Reader) (Provider, error)
}

var (
	registryMu sync.Mutex
	registry   = map[string]Factory{}
)

// Register makes a provider factory available to the cni check. It is meant
// to be called from an init function.
func Register(f Factory) {
	registryMu.Lock()
	defer registryMu.Unlock()

	if _, found := registry[f.Name]; found {
		log.Warnf("CNI provider %q is registered twice, keeping the last one", f.Name)
	}
	registry[f.Name] = f
}

// Factories returns the registered provider factories, by name.
func Factories() []Factory {
	registryMu.Lock()
	defer registryMu.Unlock()

	out := make([]Factory, 0, len(registry))
	for _, name := range slices.Sorted(maps.Keys(registry)) {
		out = append(out, registry[name])
	}
	return out
}
