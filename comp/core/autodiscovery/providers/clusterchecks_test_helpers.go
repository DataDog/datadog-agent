// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

//go:build test

package providers

import (
	"context"
	"testing"
)

// SetClusterChecksHeartbeatContext makes the cluster checks providers created until the end of the test send their
// extra heartbeats until ctx is done, rather than for the lifetime of the process.
func SetClusterChecksHeartbeatContext(ctx context.Context, t testing.TB) {
	previous := heartbeatContext
	heartbeatContext = func() context.Context { return ctx }
	t.Cleanup(func() {
		heartbeatContext = previous
	})
}
