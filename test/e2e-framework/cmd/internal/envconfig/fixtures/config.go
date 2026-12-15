// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package fixtures owns the common fixture options, not provider-specific fields.
package fixtures

import (
	"github.com/DataDog/datadog-agent/test/e2e-framework/cmd/internal/envconfig/internal/strict"
)

// Config holds the fixture switches shared by every environment base.
type Config struct {
	// FakeIntake deploys a fakeintake with the environment: through Pulumi
	// (ECS Fargate) for cloud bases, as a local Docker container for kind.
	// The json tag matters as much as the yaml one: this struct crosses the
	// executor boundary inside the job JSON, where absent and false must not
	// be confused — the core always sends the resolved value.
	FakeIntake bool `yaml:"fakeintake" json:"fakeintake"`
}

// Default returns the fixture defaults applied when the config is silent.
func Default() Config { return Config{FakeIntake: true} }

// Decode strict-decodes a fixtures mapping over the defaults, anchored at path
// for error messages. An empty section keeps every default.
func Decode(section []byte, path string) (Config, error) {
	cfg := Default()
	if err := strict.Decode(section, path, &cfg); err != nil {
		return Config{}, err
	}
	return cfg, nil
}
