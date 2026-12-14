// Unless explicitly stated otherwise all files in this repository are licensed
// under the Apache License Version 2.0.
// This product includes software developed at Datadog (https://www.datadoghq.com/).
// Copyright 2026-present Datadog, Inc.

package pinger

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestRunPingContextStopsAnInFlightPing(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)

	start := time.Now()
	// 192.0.2.1 is TEST-NET-1: nothing answers, so only the cancel ends the ping.
	_, err := RunPingContext(ctx, &Config{Count: 3, Interval: time.Second, Timeout: 30 * time.Second}, "192.0.2.1")
	elapsed := time.Since(start)

	if err != nil && !errors.Is(err, context.Canceled) {
		t.Skipf("unprivileged ICMP sockets are not available here: %v", err)
	}
	assert.ErrorIs(t, err, context.Canceled, "the ping ran to completion instead of stopping on cancel")
	assert.Less(t, elapsed, 5*time.Second, "the ping unwinds on cancel instead of waiting out its timeout")
}
