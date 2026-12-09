// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

// Package testprogs provides target-application fixtures and their shared Go
// toolchain matrix for dyninst tests.
package testprogs

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"go/version"
)

//go:embed toolchains.json
var toolchainsJSON []byte

// Toolchain describes a target-application compiler in the shared fixture matrix.
type Toolchain struct {
	Version string `json:"version"`
	Default bool   `json:"default"`
	// ModuleMetadata is empty, "optional", or "required" for the focused test.
	ModuleMetadata string `json:"module_metadata"`
}

// Toolchains returns the matrix shared with the Invoke and Bazel fixture builders.
// Non-default entries are optional fixtures for focused compatibility tests.
func Toolchains() ([]Toolchain, error) {
	return parseToolchains(toolchainsJSON)
}

func parseToolchains(data []byte) ([]Toolchain, error) {
	var entries []Toolchain
	if err := json.Unmarshal(data, &entries); err != nil {
		return nil, fmt.Errorf("parsing dyninst toolchains: %w", err)
	}
	seen := make(map[string]bool)
	var haveDefault, haveMetadata bool
	for _, entry := range entries {
		if !version.IsValid(entry.Version) || seen[entry.Version] {
			return nil, fmt.Errorf("invalid or duplicate dyninst toolchain: %q", entry.Version)
		}
		seen[entry.Version] = true
		haveDefault = haveDefault || entry.Default
		switch entry.ModuleMetadata {
		case "":
		case "optional", "required":
			haveMetadata = true
		default:
			return nil, fmt.Errorf("invalid module_metadata policy for %s: %q", entry.Version, entry.ModuleMetadata)
		}
	}
	if !haveDefault || !haveMetadata {
		return nil, errors.New("dyninst toolchains must include default and module-metadata entries")
	}
	return entries, nil
}
