// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux || windows

package packages

import "path/filepath"

// isExperiment reports whether the hook runs on the experiment package.
func (c HookContext) isExperiment() bool {
	return filepath.Base(c.PackagePath) == "experiment"
}
