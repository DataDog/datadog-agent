// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package authoredscripts

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/DataDog/datadog-agent/pkg/privateactionrunner/libs/artifactstore"
)

const (
	scriptDirectoryName       = "script"
	dependenciesDirectoryName = "dependencies"
)

// LocalArtifact identifies the local files of an extracted authored-script package.
type LocalArtifact struct {
	Directory string
}

// ResolvedArtifact is a cached LocalArtifact held under a shared lease, which keeps
// it from being repaired or evicted while in use.
type ResolvedArtifact struct {
	LocalArtifact
	lease *artifactstore.Lease
}

// Release releases the cache lease.
func (a *ResolvedArtifact) Release() error {
	if a == nil {
		return nil
	}
	return a.lease.Release()
}

func (a LocalArtifact) ScriptDirectory() string {
	return filepath.Join(a.Directory, scriptDirectoryName)
}

func (a LocalArtifact) DependencyDirectory(name string) string {
	return filepath.Join(a.Directory, dependenciesDirectoryName, name)
}

func ValidateDependencyName(name string) error {
	if name == "" || name == "." || !filepath.IsLocal(name) || strings.ContainsAny(name, `/\\`) {
		return fmt.Errorf("dependency name %q must be a single non-empty path component", name)
	}
	return nil
}
