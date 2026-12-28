// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

// Package mock creates isolated Agent readers for PAR tests.
package mock

import (
	"github.com/DataDog/datadog-agent/pkg/config/create"
	"github.com/DataDog/datadog-agent/pkg/config/model"
)

// New creates a reader with explicit values and no global configuration state.
// Values use the same types and configured-state semantics as the Agent reader.
func New(values map[string]any) model.BuildableConfig {
	cfg := create.NewConfig("par-test")
	for key := range values {
		cfg.SetDefault(key, nil)
	}
	cfg.BuildSchema()
	cfg.SetTestOnlyDynamicSchema(true)
	for key, value := range values {
		cfg.SetInTest(key, value)
	}
	return cfg
}
