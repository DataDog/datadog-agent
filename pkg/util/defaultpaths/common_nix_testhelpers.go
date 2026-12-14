// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build test && (netbsd || openbsd || solaris || dragonfly || linux || aix || darwin || freebsd)

package defaultpaths

import "testing"

// SetCommonRootForTest overrides the common root until the test ends.
func SetCommonRootForTest(t testing.TB, root string) {
	t.Helper()
	previous := commonRoot
	commonRoot = root
	t.Cleanup(func() { commonRoot = previous })
}
