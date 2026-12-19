// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package driver adapts typed driver implementations into an explicit catalog.
// A driver owns its config section: Decode strict-decodes and validates it
// once at prepare time, and the same decoded value runs the start. Commands
// never switch on the environment type — they look the driver up and call it.
package driver

import (
	"fmt"
	"sort"

	"github.com/DataDog/datadog-agent/test/e2e-framework/cmd/e2ectl/internal/config"
	"github.com/DataDog/datadog-agent/test/e2e-framework/cmd/e2ectl/internal/envstore"
)

// Implementation is the typed extension contract, implemented by the driver
// packages (which never import this package — the registry imports them).
// Decode is the schema shared with any executor: the same bytes are decoded
// again on the other side of a process boundary.
type Implementation[P any] interface {
	ID() string
	Description() string
	// Decode strict-decodes and validates the driver-owned section over its
	// defaults. An empty section is valid when every default is.
	Decode(section []byte, path string) (P, error)
	// Start provisions the environment. Failure marking (status=error) is
	// owned by the command layer, not repeated here.
	Start(P, *config.File, envstore.Entry, *envstore.Store) error
	// Stop tears the environment down and removes its entry. It receives the
	// stored config without re-running Decode: teardown must stay possible
	// after a prerequisite or schema changed.
	Stop(*config.File, envstore.Entry, *envstore.Store) error
}

// Driver is the type-erased catalog entry, implemented by Define, not by
// drivers.
type Driver interface {
	// ID is the environment base: the `environment.base` value, the config
	// section name, and the catalog key — one spelling everywhere.
	ID() string
	// Description is shown by `e2ectl environments`; it must not inspect
	// local infrastructure.
	Description() string
	// Prepare validates the config against this driver and returns the
	// prepared start operation.
	Prepare(*config.File) (*Prepared, error)
	// Stop tears the environment down and removes its entry.
	Stop(envstore.Entry, *envstore.Store) error
}

// Prepared is a validated start: Start runs the same decode result Prepare
// validated.
type Prepared struct {
	Config *config.File
	Start  func(envstore.Entry, *envstore.Store) error
}

type typedDriver[P any] struct {
	impl Implementation[P]
}

// Define adapts a typed implementation into a catalog entry. It is called
// explicitly by registry.go.
func Define[P any](impl Implementation[P]) Driver {
	return &typedDriver[P]{impl: impl}
}

func (d *typedDriver[P]) ID() string          { return d.impl.ID() }
func (d *typedDriver[P]) Description() string { return d.impl.Description() }

func (d *typedDriver[P]) Prepare(cfg *config.File) (*Prepared, error) {
	if cfg.Environment.Base != d.ID() {
		return nil, fmt.Errorf("driver %q cannot prepare base %q", d.ID(), cfg.Environment.Base)
	}
	path := "environment." + d.ID()
	params, err := d.impl.Decode(cfg.Environment.Section, path)
	if err != nil {
		return nil, err
	}
	normal := *cfg
	return &Prepared{
		Config: &normal,
		Start: func(entry envstore.Entry, store *envstore.Store) error {
			return d.impl.Start(params, &normal, entry, store)
		},
	}, nil
}

func (d *typedDriver[P]) Stop(entry envstore.Entry, store *envstore.Store) error {
	// Lenient on purpose: teardown must stay possible after the envelope
	// evolved (see LoadConfigForTeardown).
	cfg, err := entry.LoadConfigForTeardown()
	if err != nil {
		return err
	}
	return d.impl.Stop(cfg, entry, store)
}

// Get returns the driver registered for base.
func Get(base string) (Driver, error) {
	for _, d := range registry {
		if d.ID() == base {
			return d, nil
		}
	}
	return nil, fmt.Errorf("environment.base %q is not supported (registered: %s)", base, IDs())
}

// IDs returns the sorted registry IDs.
func IDs() []string {
	ids := make([]string, 0, len(registry))
	for _, d := range registry {
		ids = append(ids, d.ID())
	}
	sort.Strings(ids)
	return ids
}

// All returns every registered driver, sorted by ID.
func All() []Driver {
	all := make([]Driver, 0, len(registry))
	all = append(all, registry...)
	sort.Slice(all, func(i, j int) bool { return all[i].ID() < all[j].ID() })
	return all
}
