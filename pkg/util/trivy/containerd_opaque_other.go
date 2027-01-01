// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build trivy && containerd && !linux

package trivy

import (
	"context"

	ftypes "github.com/aquasecurity/trivy/pkg/fanal/types"
)

// containerdOpaqueDirs returns the directories that each layer marks opaque,
// which overlayfs records on Linux alone.
func containerdOpaqueDirs(context.Context, []ftypes.LayerPath) (map[string][]string, error) {
	return nil, nil
}

// CanReadContainerdOpaqueDirs reports whether the Agent can read the opaque
// directories of containerd layers in place, which it does on Linux alone.
func CanReadContainerdOpaqueDirs() (bool, error) {
	return false, nil
}
