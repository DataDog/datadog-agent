// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2025-present Datadog, Inc.

//go:build test

package configstreamconsumerimpl

import "testing"

// SetProcessSessionIDFunc stands in for the remoteagent component's RAR session lookup for the test's duration.
func SetProcessSessionIDFunc(t testing.TB, lookup func() (string, bool)) {
	t.Helper()
	previous := processSessionID
	processSessionID = lookup
	t.Cleanup(func() { processSessionID = previous })
}
