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
	"fmt"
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

// Toolchains returns the matrix shared with the Bazel fixture builder.
// Non-default entries are optional fixtures for focused compatibility tests.
// The Bazel SDK extension validates the schema; this package depends on its
// validated manifest so even focused Go test builds run that validation.
func Toolchains() ([]Toolchain, error) {
	var entries []Toolchain
	if err := json.Unmarshal(toolchainsJSON, &entries); err != nil {
		return nil, fmt.Errorf("parsing dyninst toolchains: %w", err)
	}
	return entries, nil
}
