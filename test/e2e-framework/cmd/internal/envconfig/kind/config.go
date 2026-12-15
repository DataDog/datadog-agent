// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package kind describes a local kind cluster without importing runtime clients.
package kind

import (
	"fmt"
	"regexp"

	"github.com/DataDog/datadog-agent/test/e2e-framework/cmd/internal/envconfig/internal/strict"
)

// Config describes the kind cluster, not the agent or anything deployed on it.
type Config struct {
	// Version is the Kubernetes kindest/node version (not the kind CLI
	// version); empty uses the kind CLI default.
	Version string `yaml:"version"`
	// Nodes is the number of additional worker nodes; a control-plane node is
	// always created.
	Nodes int `yaml:"nodes"`
}

var versionPattern = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)

// Default returns the kind defaults applied when the section is silent.
func Default() Config { return Config{} }

// Decode strict-decodes the kind section over the defaults, anchored at path.
func Decode(section []byte, path string) (Config, error) {
	cfg := Default()
	if err := strict.Decode(section, path, &cfg); err != nil {
		return Config{}, err
	}
	if cfg.Version != "" && !versionPattern.MatchString(cfg.Version) {
		return Config{}, fmt.Errorf("%s.version: must be a full Kubernetes version like 1.31.0 (it maps to kindest/node:v%s)", path, cfg.Version)
	}
	if cfg.Nodes < 0 {
		return Config{}, fmt.Errorf("%s.nodes: must not be negative", path)
	}
	return cfg, nil
}
