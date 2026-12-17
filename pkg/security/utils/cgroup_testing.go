// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build linux && (functionaltests || test)

package utils

// IsHierarchyRoot reports whether dir is the root directory of the cgroup v2
// hierarchy.
func IsHierarchyRoot(dir string) bool {
	return isHierarchyRoot(dir)
}

// HostRootMount reports whether the mount that holds the agent's root cgroup path
// is the root of the cgroup v2 hierarchy.
func (cfs *CGroupFS) HostRootMount() bool {
	return cfs.hostRootMount
}
