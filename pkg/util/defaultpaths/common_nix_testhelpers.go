// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2016-present Datadog, Inc.

//go:build test && (netbsd || openbsd || solaris || dragonfly || linux || aix || darwin || freebsd)

package defaultpaths

import "testing"

// SetCommonRootForTest overrides the common root for the duration of a test.
//
// DD_COMMON_ROOT is read once in init(), so setting the environment variable
// from a test in another package has no effect. Use this instead. An empty root
// disables the common root layout.
func SetCommonRootForTest(t testing.TB, root string) {
	t.Helper()
	previous := commonRoot
	commonRoot = root
	t.Cleanup(func() { commonRoot = previous })
}
