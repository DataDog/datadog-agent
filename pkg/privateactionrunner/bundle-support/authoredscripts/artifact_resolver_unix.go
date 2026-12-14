// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build !windows

package authoredscripts

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/DataDog/datadog-agent/pkg/util/defaultpaths"
	"github.com/DataDog/datadog-agent/pkg/util/flavor"
)

const datadogAgentCacheDirectory = "datadog-agent"

func defaultArtifactStoreRoot() (string, error) {
	// With DD_COMMON_ROOT the filesystem outside the root may be read-only, so
	// keep the cache in the run directory, as on Windows.
	if defaultpaths.CommonRootEnabled() {
		return filepath.Join(defaultpaths.GetDefaultRunPath(), authoredScriptCacheDirectory), nil
	}
	if flavor.GetFlavor() == flavor.ClusterAgent {
		if xdgCacheHome := os.Getenv("XDG_CACHE_HOME"); xdgCacheHome != "" {
			return filepath.Join(xdgCacheHome, datadogAgentCacheDirectory, authoredScriptCacheDirectory), nil
		}
		return filepath.Join(os.TempDir(), datadogAgentCacheDirectory, authoredScriptCacheDirectory), nil
	}
	userCacheDirectory, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("could not locate the OS user cache: %w", err)
	}
	return filepath.Join(userCacheDirectory, datadogAgentCacheDirectory, authoredScriptCacheDirectory), nil
}
