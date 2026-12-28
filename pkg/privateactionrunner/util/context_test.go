// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package util

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	log "github.com/DataDog/datadog-agent/pkg/privateactionrunner/adapters/logging"
)

func TestHandleTimeoutErrorRequiresConfiguredTimeout(t *testing.T) {
	ctx, cancel := context.WithDeadline(context.Background(), time.Time{})
	defer cancel()
	for _, timeout := range []time.Duration{-time.Second, 0} {
		timedOut, err := HandleTimeoutError(ctx, context.DeadlineExceeded, timeout, log.FromContext(ctx))
		require.False(t, timedOut, "a parent deadline is not a configured task timeout")
		require.NoError(t, err)
	}
	timedOut, err := HandleTimeoutError(ctx, context.DeadlineExceeded, time.Second, log.FromContext(ctx))
	require.True(t, timedOut)
	require.ErrorContains(t, err, "timeout of 1 seconds")
}
